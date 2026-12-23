package hooks

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

func runAgy(t *testing.T, base, stdin string, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	if code := Agy(args, strings.NewReader(stdin), &out, envOf(map[string]string{"HOOK_BASE_URL": base, "STACKBOARD_RUN_ID": "42"}), stubPR); code != 0 {
		t.Fatalf("exit %d", code)
	}
	return out.String()
}

func TestAgyGuard(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	create := `{"cwd":"/w","toolCall":{"name":"run_command","args":{"CommandLine":"gh pr create --fill"}}}`
	srv, got := recorder(t, `{"hookSpecificOutput":{"permissionDecision":"deny","permissionDecisionReason":"use pr"}}`, 200)
	if out := runAgy(t, srv.URL, create, "PreToolUse", "run_command"); out != `{"decision":"deny","reason":"use pr"}` {
		t.Errorf("relayed deny %s", out)
	}
	if r := got(); len(r) != 1 || r[0] != "/api/agent-hooks/PreToolUse?run=42 "+create {
		t.Errorf("posted %q", r)
	}
	// An MCP call is reshaped as Claude's for the document gate; agy double-encodes the values.
	mcp := `{"cwd":"/w","toolCall":{"name":"call_mcp_tool","args":{"ServerName":"\"jira\"","ToolName":"edit","Arguments":"{\"k\":1}"}}}`
	runAgy(t, srv.URL, mcp, "PreToolUse", "mcp")
	if r := got(); !strings.HasSuffix(r[1], `"tool_name":"mcp__jira__edit","tool_input":{"k":1}}`) {
		t.Errorf("mcp shape %q", r[1])
	}
	// No verdict: a PR write is denied locally, anything else allowed.
	dead := "http://127.0.0.1:1"
	if out := runAgy(t, dead, create, "PreToolUse", "run_command"); out != `{"decision":"deny","reason":"host down: create"}` {
		t.Errorf("host down %s", out)
	}
	if out := runAgy(t, dead, `{"toolCall":{"args":{"CommandLine":"ls"}}}`, "PreToolUse"); out != `{"decision":"allow"}` {
		t.Errorf("host down, not a PR write: %s", out)
	}
	var out bytes.Buffer
	Agy([]string{"PreToolUse"}, strings.NewReader(create), &out, envOf(map[string]string{"HOOK_BASE_URL": dead}), stubPR)
	if out.String() != `{"decision":"allow"}` {
		t.Errorf("not a StackBoard session: %s", out.String())
	}
}

func TestAgyLifecycle(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	srv, got := recorder(t, "{}", 200)
	ws := t.TempDir()
	_ = os.MkdirAll(filepath.Join(ws, ".agents"), 0o755)
	_ = os.WriteFile(filepath.Join(ws, ".agents", "system_prompt.txt"), []byte("\n  Be <brief>.\n"), 0o644)
	tr := filepath.Join(ws, "transcript.jsonl")
	_ = os.WriteFile(tr, []byte(`{"input_tokens":1500,"cache_read_tokens":40000}`+"\n"+`{"type":"GENERIC","content":"https://github.com/a/b/pull/1"}`+"\n"), 0o644)

	in := `{"cwd":"` + ws + `","modelName":"gemini","transcriptPath":"` + tr + `"}`
	if out := runAgy(t, srv.URL, in, "SessionStart"); out != `{"injectSteps":[{"systemMessage":{"systemMessage":"Be <brief>."}}]}` {
		t.Errorf("SessionStart %s", out)
	}
	want := []string{
		"/api/agent-hooks/SessionStart?run=42 " + in,
		`/api/runs/context?run=42 {"cwd":"` + ws + `","tokens":41500}`,
		`/api/runs/model?run=42 {"cwd":"` + ws + `","modelId":"gemini","modelName":"gemini"}`,
	}
	if r := got(); strings.Join(slices.Sorted(slices.Values(r)), "\n") != strings.Join(want, "\n") {
		t.Errorf("reports\n got %q\nwant %q", r, want)
	}
	if out := runAgy(t, srv.URL, `{"transcriptPath":"`+tr+`"}`, "PostToolUse", "run_command"); out != "{}" {
		t.Errorf("PostToolUse %s", out)
	}
	if r := got(); !strings.HasSuffix(r[3], `"tool_response":{"content":"https://github.com/a/b/pull/1","stdout":"https://github.com/a/b/pull/1"}}`) {
		t.Errorf("PostToolUse posted %q", r[3])
	}
	runAgy(t, srv.URL, `{"terminationReason":"ERROR","error":"RESOURCE_EXHAUSTED"}`, "Stop")
	if r := got(); r[4] != `/api/agent-hooks/StopFailure?run=42 {"terminationReason":"ERROR","error":"rate_limit","error_details":"RESOURCE_EXHAUSTED"}` {
		t.Errorf("StopFailure %q", r[4])
	}
}

// pi's extension asks the binary for the host-down deny of a bash command: the reason, or nothing.
func TestPRDeny(t *testing.T) {
	for cmd, want := range map[string]string{"gh pr " + "create --fill": "host down: create", "ls": ""} {
		var out bytes.Buffer
		if RunCLI([]string{"pr-deny"}, strings.NewReader(cmd), &out, nil, nil, stubPR) != 0 || out.String() != want {
			t.Errorf("%q → %q", cmd, out.String())
		}
	}
}

// agy's Stop carries Claude's background_tasks: a step that went async and has not ended.
func TestAgyBackground(t *testing.T) {
	tr := filepath.Join(t.TempDir(), "transcript.jsonl")
	start := func(id, cmd string) string {
		return `{"type":"GENERIC","status":"RUNNING","created_at":"2026-12-20T08:07:56Z","content":"Created At: x\nTool is running as a background task with task id: c/` + id + `\nTask Description: ` + cmd + `\nTask logs are available at: file:///l"}`
	}
	msg := func(id, content string) string {
		return `{"type":"SYSTEM_MESSAGE","content":"<SYSTEM_MESSAGE>\n[Message] timestamp=t sender=c/` + id + ` priority=MESSAGE_PRIORITY_HIGH content=` + content + `"}`
	}
	lines := func(l ...string) { _ = os.WriteFile(tr, []byte(strings.Join(l, "\n")), 0o644) }
	stop := func() string {
		srv, got := recorder(t, "{}", 200)
		runAgy(t, srv.URL, `{"transcriptPath":"`+tr+`"}`, "Stop")
		r := got()[0]
		return r[strings.Index(r, `"background_tasks":`):]
	}
	lines(
		start("task-1", "make deploy"), start("task-2", "npm test"), start("task-3", "sleep 9"), start("task-4", "sleep 8"),
		start("task-5", "Timer: 5m, Prompt: check"), start("task-6", "Timer: 9m, Prompt: later"), start("task-7", "Timer: 10m, Prompt: x"),
		msg("task-1", `Background command is still running after 600s: make deploy`), // not an end
		msg("task-2", `Task id \"c/task-2\" finished with result:\nok`),
		msg("task-3", `Task id \"c/task-3\" was canceled with result:\nTool`),
		`{"type":"GENERIC","content":"Created At: x\nCompleted At: x\nTask \"c/task-4\" cancelled."}`,
		`{"type":"GENERIC","content":"Created At: x\nCompleted At: x\nTask \"c/task-7\" is not running (status: DONE); nothing to kill."}`,
		msg("task-5", `check`), // a timer fires by sending its prompt
		`{"type":"PLANNER_RESPONSE","content":"Task id \"c/task-1\" finished"}`, // the model's words end nothing
	)
	want := `"background_tasks":[{"id":"c/task-1","type":"shell","status":"running","command":"make deploy","started_at":1797754076},` +
		`{"id":"c/task-6","type":"timer","status":"running","command":"Timer: 9m, Prompt: later","started_at":1797754076}]}`
	if got := stop(); got != want {
		t.Errorf("Stop posted\n got %s\nwant %s", got, want)
	}
	// A conditional timer (fire only while task-2 runs) ends with task-2; one on a live task stays.
	sched := func(cond string) string {
		return `{"type":"PLANNER_RESPONSE","tool_calls":[{"name":"run_command","args":{}},{"name":"schedule","args":{"DurationSeconds":"45","TimerCondition":"\"c/` + cond + `\""}}]}`
	}
	lines(
		start("task-1", "make deploy"), start("task-2", "npm test"),
		sched("task-2"), start("task-3", "Timer: 45s, Prompt: read task-2"),
		sched("task-1"), start("task-4", "Timer: 45s, Prompt: read task-1"),
		msg("task-2", `Task id \"c/task-2\" finished with result:\nok`),
	)
	if got := stop(); !strings.Contains(got, `"c/task-4"`) || strings.Contains(got, `"c/task-3"`) {
		t.Errorf("conditional timers %s", got)
	}
	// transcript_full.jsonl writes the args raw (a number among them), not JSON-encoded once more.
	lines(
		start("task-2", "npm test"),
		`{"type":"PLANNER_RESPONSE","tool_calls":[{"name":"schedule","args":{"DurationSeconds":90,"TimerCondition":"c/task-2"}}]}`,
		start("task-3", "Timer: 1m 30s, Prompt: read task-2"),
		msg("task-2", `Task id \"c/task-2\" finished with result:\nok`),
	)
	if got := stop(); got != `"background_tasks":[]}` {
		t.Errorf("raw-args conditional timer %s", got)
	}
	// agy's server restarted: every task it had is gone.
	lines(start("task-1", "make deploy"), `{"type":"SYSTEM_MESSAGE","content":"content=[Notice] All your subagents and background tasks have been stopped due to server restart."}`)
	if got := stop(); got != `"background_tasks":[]}` {
		t.Errorf("after restart %s", got)
	}
}

// A task started before this run was killed by agy's exit (a resume reopens the transcript).
func TestDropBgBefore(t *testing.T) {
	p, _ := parsePayload([]byte(`{"background_tasks":[{"id":"old","started_at":99},{"id":"new","started_at":100},{"id":"claude"}]}`))
	dropBgBefore(p, 100)
	if bg, _ := background(p); len(bg) != 2 || bg[0].id != "new" || bg[1].id != "claude" {
		t.Errorf("kept %+v", bg)
	}
}

// agy has no compaction hooks: a typed /compact is reported as PreCompact (never a prompt), and the
// Stop that ends on its CHECKPOINT adds PostCompact — with no context read off the CHECKPOINT.
func TestAgyCompact(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	srv, got := recorder(t, "{}", 200)
	tr := filepath.Join(t.TempDir(), "transcript.jsonl")
	_ = os.WriteFile(tr, []byte(`{"type":"PLANNER_RESPONSE","input_tokens":2000,"cache_read_tokens":80000}`+"\n"+
		`{"type":"USER_INPUT","content":"/compact"}`+"\n"+
		`{"type":"CHECKPOINT","input_tokens":82000,"cache_read_tokens":0,"output_tokens":3400}`+"\n"), 0o644)

	runAgy(t, srv.URL, `{"lastUserInput":" /compact keep the plan "}`, "PreInvocation")
	runAgy(t, srv.URL, `{"transcriptPath":"`+tr+`"}`, "Stop")
	want := []string{
		`/api/agent-hooks/PreCompact?run=42 {"lastUserInput":" /compact keep the plan ","trigger":"manual","custom_instructions":"keep the plan"}`,
		`/api/agent-hooks/Stop?run=42 {"transcriptPath":"` + tr + `","background_tasks":[]}`,
		`/api/agent-hooks/PostCompact?run=42 {"transcriptPath":"` + tr + `","trigger":"manual"}`,
	}
	if r := got(); strings.Join(r, "\n") != strings.Join(want, "\n") {
		t.Errorf("posted\n got %q\nwant %q", r, want)
	}

	// Not a /compact: a prompt, and a Stop on a model turn adds nothing.
	_ = os.WriteFile(tr, []byte(`{"type":"PLANNER_RESPONSE","input_tokens":2000,"cache_read_tokens":20000}`+"\n"), 0o644)
	runAgy(t, srv.URL, `{"prompt":"/compactly explain"}`, "PreInvocation")
	runAgy(t, srv.URL, `{"transcriptPath":"`+tr+`"}`, "Stop")
	r := got()[3:]
	slices.Sort(r) // the context report races the hook's own post
	if len(r) != 3 || !strings.HasPrefix(r[0], "/api/agent-hooks/Stop?") ||
		!strings.HasPrefix(r[1], "/api/agent-hooks/UserPromptSubmit?") || !strings.HasPrefix(r[2], "/api/runs/context?run=42 ") {
		t.Errorf("plain turn posted %q", r)
	}
}

// PreInvocation fires before every model call: only call 0 of a turn the user opened is their
// prompt; a follow-up call is the heartbeat, a self-woken turn a harness notification (and a stale
// lastUserInput "/compact" on it is not another compaction).
func TestAgyInvocations(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	srv, got := recorder(t, "{}", 200)
	tr := filepath.Join(t.TempDir(), "transcript.jsonl")
	_ = os.WriteFile(tr, []byte(`{"step_index":0,"type":"USER_INPUT"}`+"\n"+`{"step_index":1,"type":"CHECKPOINT","input_tokens":5}`+"\n"+
		`{"step_index":2,"type":"SYSTEM_MESSAGE"}`+"\n"), 0o644)
	call := func(n, initial int) string {
		runAgy(t, srv.URL, fmt.Sprintf(`{"invocationNum":%d,"initialNumSteps":%d,"lastUserInput":"/compact","transcriptPath":%q}`, n, initial, tr), "PreInvocation")
		r := got()
		for i := len(r) - 1; i >= 0; i-- {
			if strings.HasPrefix(r[i], "/api/agent-hooks/") {
				return r[i]
			}
		}
		return ""
	}
	if r := call(0, 3); !strings.HasPrefix(r, "/api/agent-hooks/UserPromptSubmit?") || !strings.Contains(r, `"prompt":"<agy-wake></agy-wake>"`) {
		t.Errorf("a wake: %s", r)
	}
	if r := call(4, 3); !strings.HasPrefix(r, "/api/agent-hooks/PreInvocation?") {
		t.Errorf("a follow-up call: %s", r)
	}
	if r := call(0, 1); !strings.HasPrefix(r, "/api/agent-hooks/PreCompact?") {
		t.Errorf("the user's /compact: %s", r)
	}
	if r := call(0, 9); !strings.HasPrefix(r, "/api/agent-hooks/PreCompact?") {
		t.Errorf("an opener not yet written reads as the user's turn: %s", r)
	}
}

func TestAgyAbortErrorAndOwnServer(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	srv, got := recorder(t, `{}`, 200)
	runAgy(t, srv.URL, `{"terminationReason":"USER_CANCELED"}`, "Stop")
	if r := got(); len(r) != 1 || !strings.Contains(r[0], `"aborted":true`) {
		t.Errorf("an Escape is an aborted Stop: %q", r)
	}
	tr := filepath.Join(t.TempDir(), "t.jsonl")
	_ = os.WriteFile(tr, []byte(`{"type":"GENERIC","content":"boom"}`+"\n"), 0o644)
	runAgy(t, srv.URL, `{"transcriptPath":"`+tr+`","error":"exit status 1"}`, "PostToolUse", "run_command")
	if r := got(); !strings.Contains(r[len(r)-1], `"is_error":true`) {
		t.Errorf("a failed command: %q", r[len(r)-1])
	}
	if s := mcpToolShape(settings.NewObj("ServerName", "stackboard_stackboard", "ToolName", "jira_propose")); s.Get("tool_name") != "mcp__stackboard__jira_propose" {
		t.Errorf("StackBoard's own server: %v", s.Get("tool_name"))
	}
}

// agy's ask_question (questions JSON-encoded once more, options as plain strings) is recorded in
// Claude's shape — the pending question the client, voice and `task answer` decode.
func TestAgyQuestionIsClaudesShape(t *testing.T) {
	f := newFixture(t, `{"providers":[{"id":"g","label":"Antigravity","type":"agy","env":{}}],"launchers":[{"name":"g","provider":"g"}]}`)
	task, run := f.card("in_progress")
	_, _ = f.db.Exec(`UPDATE task SET last_launched_with = 'g' WHERE id = ?`, task)
	q := `[{\"is_multi_select\":false,\"options\":[\"Repo setup\",\"Both\"],\"question\":\"How?\"}]`
	f.hook("PreToolUse", run, `{"toolCall":{"name":"ask_question","args":{"questions":"`+q+`"}}}`)
	got := f.scalar(`SELECT pending_question FROM agent_run WHERE id = ?`, run)
	want := `{"questions":[{"multiSelect":false,"options":[{"label":"Repo setup"},{"label":"Both"}],"question":"How?"}]}`
	if s, _ := got.(string); s != want {
		t.Errorf("pending question\n got %v\nwant %s", got, want)
	}
}

// PostToolUse reads the call's own result (the transcript's last step can be the call before), and a
// command that went async is Claude's run_in_background start: the sink tracks it from here, so a
// backgrounded test holds In Testing instead of reading as a finished foreground one.
func TestAgyBackgroundStartsAtPostToolUse(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	srv, got := recorder(t, "{}", 200)
	tr := filepath.Join(t.TempDir(), "t.jsonl")
	_ = os.WriteFile(tr, []byte(`{"type":"GENERIC","content":"the call before"}`+"\n"), 0o644)
	result := "Created At: x\nTool is running as a background task with task id: c/task-9\nTask Description: npm test\nTask logs are available at: file:///l"
	runAgy(t, srv.URL, fmt.Sprintf(`{"transcriptPath":%q,"result":%q}`, tr, result), "PostToolUse", "run_command")
	r := got()
	if len(r) != 1 || !strings.Contains(r[0], `"backgroundTaskId":"c/task-9"`) || strings.Contains(r[0], "the call before") {
		t.Fatalf("posted %q", r)
	}

	f := newFixture(t, `{"providers":[{"id":"g","label":"Antigravity","type":"agy","env":{}}],"launchers":[{"name":"g","provider":"g"}],"detect":{"testing_command_patterns":["npm test"]}}`)
	task, run := f.card("in_progress")
	_, _ = f.db.Exec(`UPDATE task SET last_launched_with = 'g' WHERE id = ?`, task)
	call := `"toolCall":{"name":"run_command","args":{"CommandLine":"npm test"}}`
	f.hook("PreToolUse", run, `{`+call+`}`)
	f.hook("PostToolUse", run, r[0][strings.Index(r[0], " ")+1:len(r[0])-1]+`,`+call+`}`)
	if c := f.task(task).ColumnID; c != "in_testing" {
		t.Errorf("a backgrounded test left In Testing: %s", c)
	}
	if f.scalar(`SELECT COUNT(*) FROM background_task WHERE task_id = ? AND bg_id = 'c/task-9' AND status = 'running'`, task) != int64(1) {
		t.Error("the background task is not tracked from its start")
	}
	// An Escape keeps the list: a live background task still holds the run working.
	_ = os.WriteFile(tr, []byte(`{"type":"GENERIC","content":`+fmt.Sprintf("%q", result)+`}`+"\n"), 0o644)
	runAgy(t, srv.URL, fmt.Sprintf(`{"transcriptPath":%q,"terminationReason":"USER_CANCELED"}`, tr), "Stop")
	if r := got(); !strings.Contains(r[len(r)-1], `"background_tasks":[{"id":"c/task-9"`) || !strings.Contains(r[len(r)-1], `"aborted":true`) {
		t.Errorf("an Escape dropped the background list: %q", r[len(r)-1])
	}
}

// A subagent's own hooks run under the session's env: they are its subagent's, never its turn, prompt,
// model, context or resume key. The parent's invoke_subagent and the wake its subagent sends record it
// too (its hooks may never fire), and a running one keeps the session working at Stop.
func TestAgySubagents(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	srv, got := recorder(t, "{}", 200)
	ws := t.TempDir()
	_ = os.MkdirAll(filepath.Join(ws, ".agents"), 0o755)
	_ = os.WriteFile(filepath.Join(ws, ".agents", "system_prompt.txt"), []byte("Be brief."), 0o644)
	sub := filepath.Join(t.TempDir(), "sub.jsonl")
	_ = os.WriteFile(sub, []byte(`{"type":"PLANNER_RESPONSE","input_tokens":900}`+"\n"), 0o644)
	common := fmt.Sprintf(`"cwd":%q,"conversationId":"s-1","rootConversationId":"p-1","parentConversationId":"p-1","agentName":"research","modelName":"gemini","transcriptPath":%q`, ws, sub)
	tail := fmt.Sprintf(`,"agent_id":"s-1","agent_type":"research","agent_transcript_path":%q,"session_id":"p-1"}`, sub)
	n := 0
	last := func() []string { r := got(); defer func() { n = len(r) }(); return r[n:] }
	for event, want := range map[string]string{"SessionStart": "SubagentStart", "PreInvocation": "PreInvocation", "Stop": "SubagentStop", "PreToolUse": "PreToolUse"} {
		out := runAgy(t, srv.URL, `{`+common+`}`, event)
		if r := last(); len(r) != 1 || r[0] != "/api/agent-hooks/"+want+"?run=42 {"+common+tail {
			t.Errorf("%s posted %q", event, r)
		}
		if event == "SessionStart" && out != "{}" {
			t.Errorf("a subagent got the session's system prompt: %s", out)
		}
	}

	parent := filepath.Join(t.TempDir(), "parent.jsonl")
	created := "Created At: x\nCreated the following subagent:\n{\n  \"conversationId\":  \"0e1f2a3b-0000-4000-8000-000000000001\",\n  \"logAbsoluteUri\":  \"file:///b/0e1f/transcript.jsonl\",\n  \"workspaceUris\":  []\n}\nThe subagent will send you a message when it has completed its task."
	call := `"toolCall":{"name":"invoke_subagent","args":{"TypeName":"\"research\"","Prompt":"\"look\""}}`
	runAgy(t, srv.URL, fmt.Sprintf(`{%s,"result":%q}`, call, created), "PostToolUse")
	if r := last(); len(r) != 2 || !strings.HasSuffix(r[1], `"agent_id":"0e1f2a3b-0000-4000-8000-000000000001","agent_type":"research","agent_transcript_path":"/b/0e1f/transcript.jsonl"}`) ||
		!strings.HasPrefix(r[1], "/api/agent-hooks/SubagentStart?") {
		t.Errorf("invoke_subagent posted %q", r)
	}

	// At the parent's Stop it is still running: the session is not idle.
	_ = os.WriteFile(parent, []byte(fmt.Sprintf(`{"step_index":0,"type":"USER_INPUT"}`+"\n"+`{"step_index":1,"type":"GENERIC","created_at":"2026-12-20T08:07:56Z","content":%q}`+"\n", created)), 0o644)
	runAgy(t, srv.URL, fmt.Sprintf(`{"transcriptPath":%q}`, parent), "Stop")
	if r := last(); !strings.Contains(r[0], `"background_tasks":[{"id":"0e1f2a3b-0000-4000-8000-000000000001","type":"subagent","status":"running"`) {
		t.Errorf("a running subagent is not live work: %q", r)
	}
	// Its message wakes the parent: the wake, and the subagent's end; at the next Stop it is gone.
	msg := `<SYSTEM_MESSAGE>\n[Message] timestamp=t sender=0e1f2a3b-0000-4000-8000-000000000001 priority=MESSAGE_PRIORITY_HIGH content=done`
	f, _ := os.OpenFile(parent, os.O_APPEND|os.O_WRONLY, 0o644)
	fmt.Fprintf(f, `{"step_index":2,"type":"SYSTEM_MESSAGE","content":%q}`+"\n", msg)
	f.Close()
	runAgy(t, srv.URL, fmt.Sprintf(`{"invocationNum":0,"initialNumSteps":3,"transcriptPath":%q}`, parent), "PreInvocation")
	r := last()
	slices.Sort(r)
	if len(r) != 2 || !strings.HasPrefix(r[0], "/api/agent-hooks/SubagentStop?") || !strings.Contains(r[0], `"agent_id":"0e1f2a3b-0000-4000-8000-000000000001"`) ||
		!strings.Contains(r[1], "<agy-wake>") {
		t.Errorf("a subagent's wake posted %q", r)
	}
	runAgy(t, srv.URL, fmt.Sprintf(`{"transcriptPath":%q}`, parent), "Stop")
	if r := last(); !strings.Contains(r[0], `"background_tasks":[]`) {
		t.Errorf("an answered subagent still live: %q", r)
	}
}

// In the sink: a subagent's events never touch the session's resume key or idle its card, and its
// row keeps the transcript its start recorded.
func TestAgySubagentEventsAreNotTheSession(t *testing.T) {
	f := newFixture(t, `{"providers":[{"id":"g","label":"Antigravity","type":"agy","env":{}}],"launchers":[{"name":"g","provider":"g"}]}`)
	task, run := f.card("in_progress")
	_, _ = f.db.Exec(`UPDATE task SET last_launched_with = 'g' WHERE id = ?`, task)
	f.hook("PreToolUse", run, `{"conversationId":"p-1","toolCall":{"name":"run_command","args":{"CommandLine":"ls"}}}`)
	f.hook("SubagentStart", run, `{"conversationId":"p-1","agent_id":"s-1","agent_type":"research","agent_transcript_path":"/b/s-1/transcript.jsonl"}`)
	f.hook("PreToolUse", run, `{"conversationId":"s-1","session_id":"p-1","agent_id":"s-1","toolCall":{"name":"run_command","args":{"CommandLine":"ls"}}}`)
	f.hook("SubagentStop", run, `{"conversationId":"p-1","agent_id":"s-1","agent_transcript_path":""}`)
	f.hook("SubagentStop", run, `{"conversationId":"p-1","agent_id":"unknown"}`) // Claude's internal kind: nothing recorded
	if got := f.scalar(`SELECT claude_session_id FROM task WHERE id = ?`, task); got != "p-1" {
		t.Errorf("resume key %v", got)
	}
	if got := f.scalar(`SELECT group_concat(status || ' ' || transcript_path || ' ' || agent_type) FROM subagent WHERE task_id = ?`, task); got != "completed /b/s-1/transcript.jsonl research" {
		t.Errorf("subagent row %v", got)
	}
	if f.task(task).ColumnID != "in_progress" || len(f.notes) != 0 {
		t.Errorf("a subagent's end moved the card or pinged: %s %v", f.task(task).ColumnID, f.notes)
	}
}

// agy fires SessionStart only when a conversation starts: a second one in a run on another
// conversation is a /clear — one picked off the slash menu included — and a typed one is not
// counted twice.
func TestAgyNewConversationIsAClear(t *testing.T) {
	f := newFixture(t, `{"providers":[{"id":"g","label":"Antigravity","type":"agy","env":{}}],"launchers":[{"name":"g","provider":"g"}]}`)
	task, run := f.card("in_progress")
	_, _ = f.db.Exec(`UPDATE task SET last_launched_with = 'g' WHERE id = ?`, task)
	f.hook("SessionStart", run, `{"conversationId":"c-1"}`)
	f.hook("PreInvocation", run, `{"conversationId":"c-1","invocationNum":1}`)
	if c := f.task(task).ColumnID; c != "in_progress" {
		t.Fatalf("a first start is not a clear: %s", c)
	}
	f.hook("SessionStart", run, `{"conversationId":"c-2"}`)
	if c := f.task(task).ColumnID; c != "pending_done" || f.scalar(`SELECT cleared_at IS NOT NULL FROM agent_run WHERE id = ?`, run) != int64(1) {
		t.Errorf("a new conversation is a /clear: %s", c)
	}

	// Typed: the PTY reports it first, and the new conversation's SessionStart does not clear again.
	task, run = f.card("in_progress")
	_, _ = f.db.Exec(`UPDATE task SET last_launched_with = 'g' WHERE id = ?`, task)
	f.hook("SessionStart", run, `{"conversationId":"d-1"}`)
	f.sink.ConversationCleared(task, run)
	_, _ = f.ts.Move(context.Background(), task, "in_progress")
	f.hook("SessionStart", run, `{"conversationId":"d-2"}`)
	f.sink.ConversationCleared(task, run)
	if c := f.task(task).ColumnID; c != "in_progress" {
		t.Errorf("one /clear handled twice: %s", c)
	}
}

// An agent chat on agy (BBot) has no run: its SessionStart reports the conversation to the chat and
// injects the prompt; everything else stays silent.
func TestAgyAgentChat(t *testing.T) {
	srv, got := recorder(t, "{}", 200)
	ws := t.TempDir()
	_ = os.MkdirAll(filepath.Join(ws, ".agents"), 0o755)
	_ = os.WriteFile(filepath.Join(ws, ".agents", "system_prompt.txt"), []byte("You are BBot."), 0o644)
	env := envOf(map[string]string{"HOOK_BASE_URL": srv.URL, "STACKBOARD_CHAT_ID": "7"})
	in := `{"workspacePaths":["` + ws + `"],"session_id":"conv-1"}`
	var out bytes.Buffer
	Agy([]string{"SessionStart"}, strings.NewReader(in), &out, env, stubPR)
	if out.String() != `{"injectSteps":[{"systemMessage":{"systemMessage":"You are BBot."}}]}` {
		t.Errorf("SessionStart %s", out.String())
	}
	out.Reset()
	Agy([]string{"Stop"}, strings.NewReader(in), &out, env, stubPR)
	if r := got(); len(r) != 1 || r[0] != "/api/aux-hooks/SessionStart?chat=7 "+in || out.String() != "{}" {
		t.Errorf("reports %q, Stop answered %s", r, out.String())
	}
}
