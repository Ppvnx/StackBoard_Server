package pty

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// test/retire-resume.test.mjs, re-expressed.
func TestRetireResumeTitle(t *testing.T) {
	run := func(role, csid string) *RetireRun { return &RetireRun{role, csid} }
	task := func(mut func(*RetireTask)) *RetireTask {
		x := &RetireTask{ColumnID: "in_progress", ClaudeSessionID: "abc-1457-s3-table-actual-deletion"}
		if mut != nil {
			mut(x)
		}
		return x
	}
	if got := RetireResumeTitle(run("", "run-title"), task(nil), WorkingColumns); got != "abc-1457-s3-table-actual-deletion" {
		t.Fatal(got)
	}
	if got := RetireResumeTitle(run("worker", "run-title"), task(func(x *RetireTask) { x.ColumnID = "in_testing" }), WorkingColumns); got == "" {
		t.Fatal("worker in_testing")
	}
	if got := RetireResumeTitle(run("", "run-title"), task(func(x *RetireTask) { x.ClaudeSessionID = "" }), WorkingColumns); got != "run-title" {
		t.Fatal(got)
	}
	if RetireResumeTitle(run("", ""), task(func(x *RetireTask) { x.ClaudeSessionID = "" }), WorkingColumns) != "" {
		t.Fatal("neither title")
	}
	for name, mut := range map[string]func(*RetireTask){
		"suppressed":   func(x *RetireTask) { x.AutoResumeSuppressed = true },
		"orchestrator": func(x *RetireTask) { x.Orchestrator = `{"kind":"child"}` },
		"archived":     func(x *RetireTask) { x.Archived = true },
		"in_review":    func(x *RetireTask) { x.ColumnID = "in_review" },
		"done":         func(x *RetireTask) { x.ColumnID = "done" },
	} {
		if RetireResumeTitle(run("", "r"), task(mut), WorkingColumns) != "" {
			t.Errorf("%s must stay stopped", name)
		}
	}
	for _, role := range []string{"pr_reviewer", "verifier", "researcher", "keeper", "meeting", "pr_review", "slack_reply"} {
		if RetireResumeTitle(run(role, "r"), task(nil), WorkingColumns) != "" {
			t.Errorf("role %s must stay stopped", role)
		}
	}
	if RetireResumeTitle(nil, task(nil), WorkingColumns) != "" || RetireResumeTitle(run("", "r"), nil, WorkingColumns) != "" {
		t.Fatal("missing rows")
	}
}

func TestPasteWrap(t *testing.T) {
	short := strings.Repeat("a", 1000)
	if PasteWrap(short) != short {
		t.Fatal("1000 bytes is one read: typed semantics")
	}
	long := strings.Repeat("é", 501) // 1002 UTF-8 bytes, 501 chars — the BYTE count gates
	if got := PasteWrap(long); got != "\x1b[200~"+long+"\x1b[201~" {
		t.Fatal("over 1000 bytes is a bracketed paste")
	}
}

func TestComposerModel(t *testing.T) {
	b := bus.New()
	var flips []bool
	b.On(bus.RunComposerChanged, func(p any) { flips = append(flips, p.(bus.RunComposerChangedPayload).HasText) })
	m := New(Deps{Bus: b})
	m.sessions[1] = &session{runID: 1, taskID: 9}
	type step struct {
		in   string
		want string
	}
	for _, s := range []step{
		{"hello", "hello"},
		{"\x7f\x7f", "hel"},
		{"\x1b[A\x1b[<64;10;5M\x1bOP", "hel"}, // arrows, an SGR wheel report, SS3: dropped
		{"\x1b\r", "hel\n"},                   // alt+Enter keeps a newline
		{"\x1b[200~a\nb\x1b[201~", "hel\na\nb"},
		{"\x15", ""},
		{"x\r", ""}, // submit clears
	} {
		m.updateComposer(1, 9, s.in)
		if got := m.composers[1]; got != s.want {
			t.Fatalf("after %q: composer %q, want %q", s.in, got, s.want)
		}
	}
	// "x\r" types and submits in one write: the line ends where it began, so no flip.
	if len(flips) != 2 || flips[0] != true || flips[1] != false {
		t.Fatalf("has-text flips %v", flips)
	}
}

// /stackboard_clear is caught at the input every harness's session takes — typed key by key, pasted,
// or sent by the composer/queue — and never reaches the TUI (the session has no PTY here: a write
// that got through would panic).
func TestStackboardClearIsCaughtAtTheInput(t *testing.T) {
	var calls [][2]int64
	took := true
	m := New(Deps{Bus: bus.New(), ClearTask: func(task, run int64) bool {
		calls = append(calls, [2]int64{task, run})
		return took
	}})
	s := &session{runID: 1, taskID: 9}
	m.sessions[1] = s
	m.updateComposer(1, 9, "/stackboard_cl")
	if !m.Write(1, "ear\r", true) {
		t.Fatal("typed: not taken")
	}
	m.updateComposer(1, 9, "\x1b[200~/stackboard:stackboard_clear\x1b[201~")
	if !m.Write(1, "\r", true) || !m.WriteAndSubmit(1, " /stackboard_clear\n") {
		t.Fatal("pasted / composer: not taken")
	}
	if len(calls) != 3 || calls[0] != [2]int64{9, 1} {
		t.Fatalf("ClearTask calls %v", calls)
	}
	if m.takeClear(s, "/stackboard_clear now") || m.takeClear(s, "") || len(calls) != 3 {
		t.Error("other text is not the command")
	}
	took = false // a refused card (an orchestrator's): the text goes on to the harness
	if m.takeClear(s, "/stackboard_clear") {
		t.Error("a refusal was swallowed")
	}
}

// opencode's /new (alias /clear) is reported as the clear it is when typed — its plugin only hears of
// the new session with the next prompt — and, unlike agy's, never answered with a typed /rename (the
// plugin names the session).
func TestOpencodeTypedClearIsReported(t *testing.T) {
	cleared := make(chan [2]int64, 4)
	m := New(Deps{Bus: bus.New(), ConversationCleared: func(task, run int64) { cleared <- [2]int64{task, run} },
		TitleFor: func(int64) string { t.Error("a typed /rename for opencode"); return "x" }})
	s := &session{runID: 1, taskID: 9, kind: "opencode"}
	m.sessions[1] = s
	m.renameAfterClear(s, "hello")
	m.renameAfterClear(s, " /new ")
	m.renameAfterClear(s, "/clear")
	for i := 0; i < 2; i++ {
		select {
		case c := <-cleared:
			if c != [2]int64{9, 1} {
				t.Errorf("cleared %v", c)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("the /new was not reported")
		}
	}
	if len(cleared) != 0 {
		t.Error("plain text read as a clear")
	}
}

func TestDedupReplies(t *testing.T) {
	m := New(Deps{Bus: bus.New()})
	s := &session{}
	if got := m.dedupReplies(s, "\x1b[?12;40R"); got != "\x1b[?12;40R" {
		t.Fatal("first CPR forwarded")
	}
	if got := m.dedupReplies(s, "x\x1b[12;41Ry"); got != "xy" {
		t.Fatalf("repeat CPR stripped, got %q", got)
	}
	if got := m.dedupReplies(s, "\x1b[>0;276;0c"); got != "\x1b[>0;276;0c" {
		t.Fatal("first DA forwarded")
	}
	if got := m.dedupReplies(s, "\x1b[A"); got != "\x1b[A" {
		t.Fatal("keystrokes never match")
	}
}

func TestLaunchLine(t *testing.T) {
	env := NewEnv()
	env.Set("A", "x y")
	env.Set("B", "it's")
	got := buildLaunchLine("  claude --model opus  ", []string{"--settings", "/p q/s.json", ""}, env.Pairs())
	want := `export A='x y'; export B='it'\''s'; exec claude --model opus --settings '/p q/s.json' ''`
	if got != want {
		t.Fatalf("\n got %s\nwant %s", got, want)
	}
	if buildLaunchLine("", nil, nil) != "claude" {
		t.Fatal("empty cmd is claude")
	}
	file, args := BuildRemoteLaunch("box", "/w t", "claude", []string{"--resume", "x"}, NewEnv())
	if file != "ssh" || args[len(args)-2] != "box" || args[len(args)-3] != "-tt" ||
		!strings.HasPrefix(args[len(args)-1], `exec "$SHELL" -lc 'cd '\''/w t'\'' || {`) {
		t.Fatalf("remote launch %q", args)
	}
}

func TestMcpJSON(t *testing.T) {
	got := McpServersToJSON([]McpServer{
		{ID: "stackboard", Transport: "stdio", Command: "sb", Args: []string{"mcp", "agent-state"}},
		{ID: "web", Transport: "http", URL: "https://x/<mcp>", Headers: map[string]string{"A": "1"}},
		{ID: "playwright", Transport: "stdio", Command: "npx"},
	}, "/r/bin/stackboard", "http://localhost:9/mcp")
	want := `{"mcpServers":{"stackboard":{"command":"/r/bin/stackboard","args":["mcp","agent-state","--remote"]},"web":{"type":"http","url":"https://x/<mcp>","headers":{"A":"1"}},"playwright":{"type":"http","url":"http://localhost:9/mcp"}}}`
	if got != want {
		t.Fatalf("\n got %s\nwant %s", got, want)
	}
}

func TestStripAnsi(t *testing.T) {
	if got := StripAnsiForScan("\x1b[1;32mok\x1b[0m \x1b]0;title\x07done"); got != "ok done" {
		t.Fatal(got)
	}
}

func TestClaudeArgsOrder(t *testing.T) {
	v, _ := settings.Parse([]byte(`{"mcp":{"stackboard":true,"strict":true},"terminal":{"remote_control":true}}`))
	store, _ := settings.Open(t.TempDir()+"/s.json", settings.Options{})
	if _, err := store.Update(v.(*settings.Obj)); err != nil {
		t.Fatal(err)
	}
	env := NewEnv()
	got := ClaudeArgs(ClaudeStart{HooksFile: "/h.json", AppendSystemPrompt: "BE BRIEF", PluginDirs: []string{"/p"},
		AddDirs: []string{"/a", "/b"}, ResumeTitle: "sb-1"}, store.Get(), env)
	want := []string{"--remote-control", "--settings", "/h.json", "--mcp-config", `{"mcpServers":{}}`,
		"--append-system-prompt", SystemPrompt + "\n\nBE BRIEF", "--strict-mcp-config", "--plugin-dir", "/p",
		"--add-dir", "/a", "--add-dir", "/b", "--resume", "sb-1"}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("\n got %q\nwant %q", got, want)
	}
	if v, _ := env.Get("STACKBOARD_REMOTE_CONTROL"); v != "1" {
		t.Fatal("remote control stamps the statusline flag")
	}
	m := ManagedEnv(agents.EffectiveLauncher{Name: "l", Env: map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "tok"}}, store.Get(),
		ManagedEnvOpts{Orchestrator: true, GHToken: "gh"})
	RunEnv(m, 7, []string{"a", "b"})
	for k, want := range map[string]string{"ANTHROPIC_AUTH_TOKEN": "tok", "STACKBOARD_ORCHESTRATOR": "1", "GH_TOKEN": "gh",
		"STACKBOARD_RUN_ID": "7", "CC_LANGFUSE_TRACE_TAGS": "a,b", "CLAUDE_CODE_ENABLE_TODO_TOOLS": "1", "STACKBOARD_LAUNCHER_NAME": "l"} {
		if got, _ := m.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if afk, _ := m.Get("CLAUDE_AFK_TIMEOUT_MS"); afk == "" {
		t.Error("the AFK timeout is always exported")
	}
}

// launcher-auth, todo-tools-env, jira-session-env and the process-name launch (source pins in TS).
func TestLaunchEnvRules(t *testing.T) {
	home := t.TempDir()
	t.Setenv("STACKBOARD_DB", filepath.Join(home, "db.sqlite"))
	t.Setenv("STACKBOARD_HOOK_URL", "")
	v, _ := settings.Parse([]byte(`{"token_saving":{"cache_1h":true},"jira":{"host":"https://j.example/","email":"e@x","api_token":"t"}}`))
	store, _ := settings.Open(filepath.Join(home, "s.json"), settings.Options{})
	if _, err := store.Update(v.(*settings.Obj)); err != nil {
		t.Fatal(err)
	}
	l := agents.EffectiveLauncher{Name: "l", ResetLocalEnv: true, Env: map[string]string{"ANTHROPIC_AUTH_TOKEN": "mine", "CLAUDE_CODE_OAUTH_TOKEN": "o"}}
	env := LauncherEnv(l, store.Get())
	for k, want := range map[string]string{"ANTHROPIC_AUTH_TOKEN": "mine", "CLAUDE_CODE_ENABLE_TODO_TOOLS": "1",
		"ENABLE_PROMPT_CACHING_1H": "1", "ENABLE_PROMPT_CACHING_1H_BEDROCK": "1", "JIRA_HOST": "https://j.example",
		"JIRA_EMAIL": "e@x", "JIRA_API_TOKEN": "t", "HOOK_BASE_URL": ""} {
		if got, ok := env.Get(k); !ok || got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	// reset_local_env drops the AMBIENT credentials; the launcher's own survive into the session.
	t.Setenv("ANTHROPIC_API_KEY", "ambient")
	t.Setenv("NODE_ENV", "production")
	sess := SessionEnv(l, env)
	if _, ok := sess["ANTHROPIC_API_KEY"]; ok || sess["ANTHROPIC_AUTH_TOKEN"] != "mine" || sess["TERM"] != "xterm-256color" {
		t.Fatalf("session env %v", sess["ANTHROPIC_API_KEY"])
	}
	if _, ok := sess["NODE_ENV"]; ok {
		t.Fatal("NODE_ENV never reaches a session")
	}

	// A binary on PATH is exec'd through its own "StackBoard Sessions" hardlink, with the updater off.
	bin := filepath.Join(home, "path")
	_ = os.MkdirAll(bin, 0o755)
	exe, _ := os.ReadFile("/bin/echo")
	if err := os.WriteFile(filepath.Join(bin, "fakeclaude"), exe, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	file, args := BuildLaunch("fakeclaude --effort high", []string{"--x"}, NewEnv())
	line := args[1]
	if file != "bash" || !strings.HasPrefix(line, "export DISABLE_AUTOUPDATER=1; exec ") ||
		!strings.Contains(line, filepath.Join("bin", "fakeclaude", "StackBoard Sessions")+"' --effort high --x") {
		t.Fatalf("launch line %s", line)
	}
	if _, args := BuildLaunch("no-such-binary-xyz", nil, NewEnv()); strings.Contains(args[1], "DISABLE_AUTOUPDATER") {
		t.Fatal("no link, no updater override")
	}
}
