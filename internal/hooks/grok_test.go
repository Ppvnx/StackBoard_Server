package hooks

import (
	"bytes"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func runGrok(t *testing.T, env map[string]string, stdin string, event string) string {
	t.Helper()
	var out bytes.Buffer
	if code := Grok([]string{event}, strings.NewReader(stdin), &out, envOf(env), stubPR); code != 0 {
		t.Fatalf("exit %d", code)
	}
	return out.String()
}

// Fixtures follow Grok's hook docs (docs/user-guide/10-hooks.md): a camelCase envelope with Claude's
// snake_case aliases beside it.
func TestGrokToolCalls(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	deny := `{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"use pr"}}`
	srv, got := recorder(t, deny, 200)
	env := map[string]string{"HOOK_BASE_URL": srv.URL, "STACKBOARD_RUN_ID": "42"}
	shell := `{"hookEventName":"pre_tool_use","hook_event_name":"PreToolUse","session_id":"s1","cwd":"/w","toolName":"run_terminal_command","tool_name":"run_terminal_command","tool_input":{"command":"gh pr create --fill","timeout_ms":1000}}`
	if out := runGrok(t, env, shell, "PreToolUse"); out != deny {
		t.Errorf("deny not relayed: %s", out)
	}
	if r := got(); len(r) != 1 || !strings.HasPrefix(r[0], "/api/agent-hooks/PreToolUse?run=42 ") ||
		!strings.Contains(r[0], `"tool_name":"Bash","tool_input":{"command":"gh pr create --fill"}`) {
		t.Errorf("posted %q", r)
	}
	// An MCP call is Claude's mcp__server__tool: the outbound guard, the Jira deny and the doc gate read it.
	runGrok(t, env, `{"tool_name":"jira__editJiraIssue","tool_input":{"k":1}}`, "PreToolUse")
	runGrok(t, env, `{"tool_name":"mcp__docs__write","tool_input":{}}`, "PreToolUse")
	// The Cursor preset's question tool is AskUserQuestion, every question with a multiSelect.
	runGrok(t, env, `{"tool_name":"AskQuestion","tool_input":{"questions":[{"id":"q","prompt":"Which?","options":[{"id":"a","label":"A"},{"id":"b","label":"B"}],"allow_multiple":true},{"prompt":"Sure?","options":[{"label":"yes"}]}]}}`, "PreToolUse")
	runGrok(t, env, `{"tool_name":"ask_user_question","tool_input":{"questions":[{"question":"Go?","options":[{"label":"go","preview":"p"}],"multi_select":false}]}}`, "PostToolUse")
	// A tool StackBoard does not hook, and a session that is not StackBoard's, report nothing.
	runGrok(t, env, `{"tool_name":"read_file","tool_input":{"target_file":"a"}}`, "PreToolUse")
	if out := runGrok(t, map[string]string{"HOOK_BASE_URL": srv.URL}, shell, "PreToolUse"); out != "" {
		t.Errorf("not a StackBoard session: %s", out)
	}
	r := got()
	if len(r) != 5 {
		t.Fatalf("reported %d, want 5: %q", len(r), r)
	}
	for i, want := range []string{
		`"tool_name":"mcp__jira__editJiraIssue"`,
		`"tool_name":"mcp__docs__write"`,
		`"tool_name":"AskUserQuestion","tool_input":{"questions":[{"id":"q","multiSelect":true,"options":[{"id":"a","label":"A"},{"id":"b","label":"B"}],"question":"Which?"},{"multiSelect":false,"options":[{"label":"yes"}],"question":"Sure?"}]}`,
		`/api/agent-hooks/PostToolUse?run=42 `,
	} {
		if !strings.Contains(r[i+1], want) {
			t.Errorf("report %d: missing %s in %s", i+1, want, r[i+1])
		}
	}
	if !strings.Contains(r[4], `"questions":[{"multiSelect":false,"options":[{"label":"go","preview":"p"}],"question":"Go?"}]`) {
		t.Errorf("native question %s", r[4])
	}
	// No verdict from a dead host: a PR write is denied locally, as for Claude.
	dead := map[string]string{"HOOK_BASE_URL": "http://127.0.0.1:1", "STACKBOARD_RUN_ID": "42"}
	if out := runGrok(t, dead, shell, "PreToolUse"); !strings.Contains(out, `"permissionDecision":"deny"`) || !strings.Contains(out, "host down: create") {
		t.Errorf("host down %s", out)
	}
}

func TestGrokShellResult(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	srv, got := recorder(t, `{}`, 200)
	env := map[string]string{"HOOK_BASE_URL": srv.URL, "STACKBOARD_RUN_ID": "42"}
	// A failed command still fires PostToolUse; its exit code makes it read as failed.
	runGrok(t, env, `{"tool_name":"run_terminal_command","tool_input":{"command":"make"},"tool_response":{"type":"Bash","command":"make","exit_code":2,"output_for_prompt":"boom","total_bytes":4}}`, "PostToolUse")
	// Over 128 KiB the result is a string.
	runGrok(t, env, `{"tool_name":"run_terminal_command","tool_input":{"command":"gh pr view"},"tool_response":"https://github.com/a/b/pull/1"}`, "PostToolUse")
	// The Cursor preset's Shell answers the runtime's {output, exitCode}, as JSON text.
	runGrok(t, env, `{"tool_name":"Shell","tool_input":{"command":"ls"},"tool_response":"{\"output\":\"a\",\"exitCode\":0}"}`, "PostToolUse")
	// A command sent to the background answers its task: Claude's background start.
	runGrok(t, env, `{"tool_name":"run_terminal_command","tool_input":{"command":"npm run dev","is_background":true},"tool_response":{"type":"BackgroundTaskStarted","task_id":"t7","pid":321}}`, "PostToolUse")
	r := got()
	if len(r) != 4 {
		t.Fatalf("reported %d: %q", len(r), r)
	}
	for i, want := range []string{
		`"tool_response":{"content":"boom","stdout":"boom","exit_code":2}`,
		`"tool_response":{"content":"https://github.com/a/b/pull/1","stdout":"https://github.com/a/b/pull/1"}`,
		`"tool_response":{"content":"a","stdout":"a","exit_code":0}`,
		`"tool_input":{"command":"npm run dev","run_in_background":true}`,
	} {
		if !strings.Contains(r[i], want) {
			t.Errorf("report %d: missing %s in %s", i, want, r[i])
		}
	}
	if !strings.Contains(r[3], `"backgroundTaskId":"t7","pid":321`) {
		t.Errorf("background start %s", r[3])
	}
}

func TestGrokLifecycle(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	home := t.TempDir()
	t.Setenv("GROK_HOME", home)
	sess := filepath.Join(home, "sessions", "%2Fw", "019b0000-0000-7000-8000-000000000001")
	_ = os.MkdirAll(sess, 0o755)
	_ = os.WriteFile(filepath.Join(sess, "updates.jsonl"), []byte(
		`{"params":{"update":{"sessionUpdate":"usage_update","used":91000,"size":200000}}}`+"\n"+
			`{"params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"done"}}}}`+"\n"), 0o644)
	srv, got := recorder(t, `{"decision":"block","reason":"keep going"}`, 200)
	env := map[string]string{"HOOK_BASE_URL": srv.URL, "STACKBOARD_RUN_ID": "7"}
	sid := `"session_id":"019b0000-0000-7000-8000-000000000001","cwd":"/w"`

	runGrok(t, env, `{`+sid+`,"source":"load","modelId":"grok-code-fast"}`, "SessionStart")
	runGrok(t, env, `{`+sid+`,"prompt":"/compact"}`, "UserPromptSubmit")
	runGrok(t, env, `{`+sid+`,"prompt":"fix it"}`, "UserPromptSubmit")
	if out := runGrok(t, env, `{`+sid+`,"reason":"end_turn","backgroundTasks":[{"id":"t7","type":"shell","status":"running","command":"npm run dev"}]}`, "Stop"); out != `{"decision":"block","reason":"keep going"}` {
		t.Errorf("stop block not relayed: %s", out)
	}
	runGrok(t, env, `{`+sid+`,"reason":"channel_closed"}`, "Stop")
	runGrok(t, env, `{`+sid+`,"reason":"end_turn","subagentType":"explore"}`, "Stop")
	runGrok(t, env, `{`+sid+`,"hookEventName":"stop_cancelled","reason":"user_interrupt"}`, "StopCancelled")
	runGrok(t, env, `{`+sid+`,"error":"rate_limit","errorDetails":"429"}`, "StopFailure")
	runGrok(t, env, `{`+sid+`,"subagentId":"a1","subagentType":"explore","childSessionId":"019b0000-0000-7000-8000-000000000001"}`, "SubagentStart")

	var routes []string
	for _, r := range got() {
		routes = append(routes, strings.SplitN(r, "?", 2)[0])
	}
	sort.Strings(routes) // the model and context reports are concurrent
	want := "/api/agent-hooks/SessionStart /api/agent-hooks/Stop /api/agent-hooks/Stop /api/agent-hooks/StopFailure /api/agent-hooks/SubagentStart /api/agent-hooks/UserPromptSubmit /api/runs/context /api/runs/model"
	if strings.Join(routes, " ") != want {
		t.Errorf("routes %v", routes)
	}
	all := strings.Join(got(), "\n")
	for _, s := range []string{`"source":"resume"`, `"modelName":"grok-code-fast"`, `"prompt":"fix it"`,
		`"background_tasks":[{"id":"t7","type":"shell","status":"running","command":"npm run dev"}]`,
		`"hook_event_name":"Stop","aborted":true`, `"error":"rate_limit"`, `{"cwd":"/w","tokens":91000}`,
		`"agent_id":"a1","agent_type":"explore","agent_transcript_path":"` + filepath.Join(sess, "updates.jsonl") + `"`} {
		if !strings.Contains(all, s) {
			t.Errorf("missing %s in %s", s, all)
		}
	}
}

// Under Grok, a .cursor/hooks.json left in the worktree must not report the session a second time.
func TestCursorSilentUnderGrok(t *testing.T) {
	srv, got := recorder(t, `{}`, 200)
	env := map[string]string{"HOOK_BASE_URL": srv.URL, "STACKBOARD_RUN_ID": "7", "GROK_HOOK_EVENT": "Stop"}
	if out := runCursor(t, env, `{"session_id":"s1","status":"completed"}`, "stop"); out != "{}" || len(got()) != 0 {
		t.Errorf("answered %s, reported %q", out, got())
	}
}

// A permission prompt reaches the sink's park, and the context it carries is reported.
func TestGrokPermissionPrompt(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	srv, got := recorder(t, `{}`, 200)
	env := map[string]string{"HOOK_BASE_URL": srv.URL, "STACKBOARD_RUN_ID": "8"}
	runGrok(t, env, `{"session_id":"s","cwd":"/w","hook_event_name":"Notification","notification_type":"permission_prompt","context_tokens":42000}`, "Notification")
	all := strings.Join(got(), "\n")
	if !strings.Contains(all, `/api/agent-hooks/Notification?run=8 {"session_id":"s","cwd":"/w","hook_event_name":"Notification","notification_type":"permission_prompt"`) ||
		!strings.Contains(all, `/api/runs/context?run=8 {"cwd":"/w","tokens":42000}`) {
		t.Errorf("%s", all)
	}
}
