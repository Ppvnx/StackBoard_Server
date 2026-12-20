package hooks

import (
	"bytes"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func runCursor(t *testing.T, env map[string]string, stdin string, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	if code := Cursor(args, strings.NewReader(stdin), &out, envOf(env), stubPR); code != 0 {
		t.Fatalf("exit %d", code)
	}
	return out.String()
}

func TestCursorPreToolUse(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	srv, got := recorder(t, `{"hookSpecificOutput":{"permissionDecision":"deny","permissionDecisionReason":"use pr"}}`, 200)
	env := map[string]string{"HOOK_BASE_URL": srv.URL, "STACKBOARD_RUN_ID": "42"}
	shell := `{"tool_name":"Shell","tool_input":{"command":"gh pr create --fill","cwd":""},"workspace_roots":["/w"]}`
	if out := runCursor(t, env, shell, "preToolUse"); out != `{"permission":"deny","user_message":"use pr","agent_message":"use pr"}` {
		t.Errorf("relayed deny %s", out)
	}
	if r := got(); len(r) != 1 || !strings.HasPrefix(r[0], "/api/agent-hooks/PreToolUse?run=42 ") ||
		!strings.Contains(r[0], `"tool_name":"Bash","tool_input":{"command":"gh pr create --fill"}`) || !strings.Contains(r[0], `"cwd":"/w"`) {
		t.Errorf("posted %q", r)
	}
	// A plugin server's MCP call is the document gate's mcp__<settings id>__<tool>.
	runCursor(t, env, `{"tool_name":"MCP:edit","mcp_server_name":"plugin-stackboard-jira","tool_input":{"k":1}}`, "preToolUse")
	if r := got(); len(r) != 2 || !strings.Contains(r[1], `"tool_name":"mcp__jira__edit"`) {
		t.Errorf("mcp shape %q", r)
	}
	// Other tools, and Bash with pretool-bash off, are not reported.
	runCursor(t, env, `{"tool_name":"Read","tool_input":{"path":"a"}}`, "preToolUse")
	if out := runCursor(t, env, shell, "preToolUse", "no-bash"); out != "{}" {
		t.Errorf("no-bash answered %s", out)
	}
	if r := got(); len(r) != 2 {
		t.Errorf("reported %d, want 2", len(r))
	}
	// No verdict: a PR write is denied locally; anything else gets no answer (never an explicit allow).
	dead := map[string]string{"HOOK_BASE_URL": "http://127.0.0.1:1", "STACKBOARD_RUN_ID": "42"}
	if out := runCursor(t, dead, shell, "preToolUse"); !strings.Contains(out, `"permission":"deny","user_message":"host down: create"`) {
		t.Errorf("host down %s", out)
	}
	if out := runCursor(t, dead, `{"tool_name":"Shell","tool_input":{"command":"ls"}}`, "preToolUse"); out != "{}" {
		t.Errorf("host down, not a PR write: %s", out)
	}
	if out := runCursor(t, map[string]string{"HOOK_BASE_URL": srv.URL}, shell, "preToolUse"); out != "{}" || len(got()) != 2 {
		t.Errorf("not a StackBoard session: %s", out)
	}
}

func TestCursorLifecycle(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	srv, got := recorder(t, `{"decision":"block","reason":"keep going"}`, 200)
	dir := t.TempDir()
	prompt := filepath.Join(dir, "prompt.md")
	_ = os.WriteFile(prompt, []byte("\n Be brief.\n"), 0o644)
	env := map[string]string{"HOOK_BASE_URL": srv.URL, "STACKBOARD_RUN_ID": "7", "STACKBOARD_CURSOR_PROMPT": prompt}

	if out := runCursor(t, env, `{"session_id":"s1","model":"grok","workspace_roots":["/w"]}`, "sessionStart"); out != `{"additional_context":"Be brief."}` {
		t.Errorf("sessionStart %s", out)
	}
	_ = os.WriteFile(prompt, []byte(strings.Repeat("x", cursorContextMax+1)), 0o644)
	if out := runCursor(t, env, `{"session_id":"s1"}`, "sessionStart", "no-report"); !strings.Contains(out, "Read that whole file") || !strings.Contains(out, prompt) {
		t.Errorf("an over-cap prompt is a pointer: %s", out)
	}
	// A completed turn is Stop, and a blocking reply its followup; an error is StopFailure; an abort nothing.
	if out := runCursor(t, env, `{"session_id":"s1","status":"completed","input_tokens":15597}`, "stop"); out != `{"followup_message":"keep going"}` {
		t.Errorf("stop %s", out)
	}
	runCursor(t, env, `{"session_id":"s1","status":"error"}`, "stop")
	runCursor(t, env, `{"session_id":"s1","status":"aborted"}`, "stop")
	runCursor(t, env, `{"session_id":"s1","status":"error"}`, "stop", "no-failure")
	runCursor(t, env, `{"tool_name":"Shell","tool_input":{"command":"gh pr view"},"tool_output":"{\"output\":\"https://github.com/a/b/pull/1\",\"exitCode\":0}"}`, "postToolUse")
	runCursor(t, env, `{"tool_name":"MCP:write_page","mcp_server_name":"plugin-stackboard-docs","tool_input":{"p":1},"tool_output":"saved"}`, "postToolUse")

	var routes []string
	for _, r := range got() {
		routes = append(routes, strings.SplitN(r, "?", 2)[0])
	}
	sort.Strings(routes) // the model and context reports are concurrent
	want := "/api/agent-hooks/PostToolUse /api/agent-hooks/PostToolUse /api/agent-hooks/SessionStart /api/agent-hooks/Stop /api/agent-hooks/StopFailure /api/runs/context /api/runs/model"
	if strings.Join(routes, " ") != want {
		t.Errorf("routes %v", routes)
	}
	all := strings.Join(got(), "\n")
	for _, s := range []string{`"hook_event_name":"StopFailure"`, `"error":"server_error"`, `"tool_response":{"content":"https://github.com/a/b/pull/1","stdout":"https://github.com/a/b/pull/1","exit_code":0}`,
		`"tool_name":"mcp__docs__write_page"`, `"hook_event_name":"PostToolUse","tool_response":{"content":"saved"}`} {
		if !strings.Contains(all, s) {
			t.Errorf("missing %s in %s", s, all)
		}
	}
}
