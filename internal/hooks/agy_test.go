package hooks

import (
	"bytes"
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
