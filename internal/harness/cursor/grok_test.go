package cursor

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/pty"
)

func TestIsGrok(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"cursor-agent", "old-agent"} {
		_ = os.WriteFile(filepath.Join(dir, n), []byte("#!/bin/sh\n"), 0o755)
	}
	t.Setenv("PATH", dir)
	asked := 0
	orig := grokVersion
	grokVersion = func(bin string) string {
		asked++
		if filepath.Base(bin) == "cursor-agent" {
			return "grok 2.0.25 (abc) [unified]\n"
		}
		return "2026.12.15-99da7c2\n"
	}
	t.Cleanup(func() { grokVersion = orig })
	if !IsGrok("cursor-agent --foo") || !IsGrok("cursor-agent") || IsGrok("old-agent") || IsGrok("missing") || IsGrok("") {
		t.Error("misread")
	}
	if asked != 2 {
		t.Errorf("asked %d times, want once per binary", asked)
	}
}

func TestGrokLaunchArgs(t *testing.T) {
	if got := GrokLaunchArgs([]string{"/r2"}, "", "be good"); !slices.Equal(got, []string{"--trust", "--rules", "be good", "--add-dir", "/r2"}) {
		t.Errorf("fresh %v", got)
	}
	// A resumed session keeps its folders: --add-dir beside --resume is an error. The prompt is re-sent.
	if got := GrokLaunchArgs([]string{"/r2"}, "abc", "be good"); !slices.Equal(got, []string{"--trust", "--rules", "be good", "--resume", "abc"}) {
		t.Errorf("resume %v", got)
	}
}

func TestRenderGrokHooks(t *testing.T) {
	type handler struct {
		Command    string
		Args       []string
		Timeout    int
		FailClosed bool
	}
	var all struct {
		Hooks map[string][]struct {
			Matcher string
			Hooks   []handler
		}
	}
	if err := json.Unmarshal([]byte(RenderGrokHooks(nil, "/bin/sb")), &all); err != nil {
		t.Fatal(err)
	}
	if len(all.Hooks) != 13 || len(all.Hooks["PreToolUse"]) != 3 {
		t.Fatalf("%d events, %d PreToolUse groups", len(all.Hooks), len(all.Hooks["PreToolUse"]))
	}
	pre := all.Hooks["PreToolUse"]
	if pre[0].Matcher != "Bash" || pre[2].Matcher != "mcp__.*" || !pre[0].Hooks[0].FailClosed ||
		!slices.Equal(pre[0].Hooks[0].Args, []string{"hook", "grok", "PreToolUse"}) || pre[0].Hooks[0].Command != "/bin/sb" {
		t.Errorf("PreToolUse %+v", pre)
	}
	if h := all.Hooks["Stop"][0].Hooks[0]; h.Timeout != 60 || h.FailClosed {
		t.Errorf("Stop %+v", h)
	}
	if all.Hooks["Notification"][0].Matcher != "permission_prompt" {
		t.Error("Notification is the permission prompt only")
	}

	var off struct {
		Hooks map[string][]struct{ Matcher string }
	}
	_ = json.Unmarshal([]byte(RenderGrokHooks([]string{"pretool-bash", "stop-report", "user-prompt"}, "sb")), &off)
	if _, ok := off.Hooks["UserPromptSubmit"]; ok {
		t.Error("user-prompt off still hooks UserPromptSubmit")
	}
	if _, ok := off.Hooks["StopCancelled"]; ok {
		t.Error("stop-report off still hooks StopCancelled")
	}
	if len(off.Hooks["PreToolUse"]) != 2 || off.Hooks["PreToolUse"][1].Matcher != "mcp__.*" {
		t.Errorf("the MCP guard is always on: %+v", off.Hooks["PreToolUse"])
	}
}

func TestWriteGrokWorkspace(t *testing.T) {
	cwd, skill := t.TempDir(), t.TempDir()
	_ = os.MkdirAll(filepath.Join(skill, "skills", "x"), 0o755)
	r := Run{RunID: 42, HookBaseURL: "http://h", PluginDirs: []string{skill}, McpServers: []pty.McpServer{
		{ID: "stackboard", Transport: "stdio", Command: "sb", Args: []string{"mcp", `a"b`}, Env: map[string]string{"X": "1"}},
		{ID: "web", Transport: "http", URL: "https://x", Headers: map[string]string{"Authorization": "Bearer t"}},
	}}
	for range 2 {
		if err := WriteGrokWorkspace(cwd, r, nil); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(filepath.Join(cwd, ".grok", "config.toml"))
	for _, s := range []string{`[mcp_servers."stackboard"]`, `command = "sb"`, `args = ["mcp", "a\"b"]`,
		`env = { "HOOK_BASE_URL" = "http://h", "STACKBOARD_RUN_ID" = "42", "X" = "1" }`,
		`[mcp_servers."web"]`, `url = "https://x"`, `headers = { "Authorization" = "Bearer t" }`} {
		if !strings.Contains(string(b), s) {
			t.Errorf("config.toml missing %s:\n%s", s, b)
		}
	}
	if st, _ := os.Stat(filepath.Join(cwd, ".grok", "config.toml")); st.Mode().Perm() != 0o600 {
		t.Errorf("config.toml mode %v: a header can carry a token", st.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(cwd, ".grok", "hooks", "stackboard.json")); err != nil {
		t.Error(err)
	}
	if target, _ := os.Readlink(filepath.Join(cwd, ".grok", "skills", filepath.Base(skill))); target != filepath.Join(skill, "skills") {
		t.Errorf("skill link → %q", target)
	}
	g, _ := os.ReadFile(filepath.Join(cwd, ".grok", ".gitignore"))
	if got := strings.Split(strings.TrimSpace(string(g)), "\n"); !slices.Equal(got, []string{"hooks/stackboard.json", "config.toml", "skills/", ".gitignore"}) {
		t.Errorf(".gitignore = %q", got)
	}
}

func TestGrokSessionLog(t *testing.T) {
	home := t.TempDir()
	t.Setenv("GROK_HOME", home)
	id := "019b0000-0000-7000-8000-000000000001"
	dir := filepath.Join(home, "sessions", "%2Fw", id)
	_ = os.MkdirAll(dir, 0o755)
	up := func(kind, rest string) string {
		return `{"timestamp_us":1000000,"params":{"update":{"sessionUpdate":"` + kind + `"` + rest + `}}}`
	}
	text := func(s string) string { return `,"content":{"type":"text","text":"` + s + `"}` }
	lines := []string{
		up("user_message_chunk", text("first")),
		up("agent_message_chunk", text("old")),
		up("usage_update", `,"used":5000,"size":200000`),
		up("user_message_chunk", text("fix ")),
		up("user_message_chunk", text("the bug")),
		up("agent_thought_chunk", text("hmm")),
		up("agent_message_chunk", text("Look")),
		up("agent_message_chunk", text("ing.")),
		up("tool_call", `,"title":"ls","rawInput":{"command":"ls"}`),
		up("tool_call_update", `,"status":"completed"`),
		up("agent_message_chunk", text("Fixed.")),
		up("usage_update", `,"used":12345,"size":200000`),
	}
	path := filepath.Join(dir, "updates.jsonl")
	_ = os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644)

	if !SessionExists("", id) || TranscriptPath(id) != path || SessionExists("", "019b0000-0000-7000-8000-00000000000f") {
		t.Error("a Grok session is found by id")
	}
	msgs := GrokMessages(lines)
	if len(msgs) != 4 || msgs[2].Text != "fix the bug" || msgs[3].Text != "Looking.\nFixed." || !slices.Equal(msgs[3].Tools, []string{`[tool: ls] {"command":"ls"}`}) || msgs[3].At != 1000 {
		t.Errorf("%+v", msgs)
	}
	// A hook's transcript_path names a file in the session folder; the log beside it is read.
	if ex := ExtractExchange(filepath.Join(dir, "chat_history.jsonl")); ex == nil || ex.User != "fix the bug" || ex.Assistant != "Looking.\nFixed." {
		t.Errorf("%+v", ex)
	}
	if n, ok := GrokContextTokens(path); !ok || n != 12345 {
		t.Errorf("context %v %v", n, ok)
	}
}
