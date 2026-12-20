package codex

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

func testSettings(t *testing.T, patch string) settings.Settings {
	t.Helper()
	store, err := settings.Open(filepath.Join(t.TempDir(), "s.json"), settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if patch != "" {
		v, err := settings.Parse([]byte(patch))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Update(v.(*settings.Obj)); err != nil {
			t.Fatal(err)
		}
	}
	return store.Get()
}

type server struct {
	ID        string            `json:"id"`
	Transport string            `json:"transport"`
	Command   string            `json:"command"`
	Args      []string          `json:"args"`
	Env       map[string]string `json:"env"`
	URL       string            `json:"url"`
	Headers   map[string]string `json:"headers"`
	OAuth     json.RawMessage   `json:"oauth"`
}

func (s server) pty() pty.McpServer {
	return pty.McpServer{ID: s.ID, Transport: s.Transport, Command: s.Command, Args: s.Args, Env: s.Env, URL: s.URL, Headers: s.Headers, OAuth: s.OAuth}
}

// golden is what the TypeScript host answered (lib/codex.ts, codex_mcp.mjs).
type golden struct {
	Codex struct {
		Profiles []struct{ Web, Summary, Out string }
		Inline   []struct {
			Server server
			Out    string
		}
		IDs struct {
			Text string
			Out  []string
		}
		Overrides []struct {
			Strict bool
			Out    []string
		}
		Toml     [][2]string
		Exchange struct {
			Lines []string
			Out   *Exchange
		}
	}
}

func load(t *testing.T) golden {
	t.Helper()
	b, err := os.ReadFile("../testdata/golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var g golden
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	return g
}

func TestMatchesTheTypeScriptGolden(t *testing.T) {
	g := load(t).Codex
	if len(g.Profiles) == 0 || len(g.Inline) == 0 || len(g.Overrides) == 0 || g.Exchange.Out == nil {
		t.Fatal("golden did not decode")
	}
	HookExe = "/h/stackboard"
	t.Cleanup(func() { HookExe = "" })
	for _, p := range g.Profiles {
		s := testSettings(t, `{"codex":{"web_search":"`+p.Web+`","reasoning_summary":"`+p.Summary+`"}}`)
		if got := RenderProfile(s); got != p.Out {
			t.Errorf("profile %s/%s:\n got %q\nwant %q", p.Web, p.Summary, got, p.Out)
		}
	}
	var all []pty.McpServer
	for _, c := range g.Inline {
		all = append(all, c.Server.pty())
		if got := McpServerInline(c.Server.pty()); got != c.Out {
			t.Errorf("inline %s:\n got %s\nwant %s", c.Server.ID, got, c.Out)
		}
	}
	if got := TomlMcpServerIDs(g.IDs.Text); !reflect.DeepEqual(got, g.IDs.Out) {
		t.Errorf("ids %q, want %q", got, g.IDs.Out)
	}
	for _, o := range g.Overrides {
		if got := McpOverrides(all, g.IDs.Text, o.Strict); !reflect.DeepEqual(got, o.Out) {
			t.Errorf("overrides strict=%v:\n got %q\nwant %q", o.Strict, got, o.Out)
		}
	}
	for _, c := range g.Toml {
		if got := TomlStr(c[0]); got != c[1] {
			t.Errorf("tomlStr(%q) = %s, want %s", c[0], got, c[1])
		}
	}
	if got := ExchangeFromRolloutLines(g.Exchange.Lines); !reflect.DeepEqual(got, g.Exchange.Out) {
		t.Errorf("exchange %+v, want %+v", got, g.Exchange.Out)
	}
}

func TestStatusLineLeadsWithContext(t *testing.T) {
	if StatusLineItems[0] != "context-used" {
		t.Fatal("context must lead: codex truncates the line from the end")
	}
}

// The trust Codex writes into the profile survives a respawn — the [hooks.state] TABLES only, never
// a trailing table (a duplicated [mcp_servers.*] killed every Codex session with `duplicate key`).
func TestWriteProfileCarriesOnlyTheTrustTables(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	s := testSettings(t, "")
	prior := RenderProfile(s) + `[hooks.state."/p:PreToolUse:0:0"]
trusted_hash = "sha256:aa"

[mcp_servers.leftover]
command = "x"
  [ hooks.state."/p:Stop:0:0" ]
trusted_hash = "sha256:bb"
`
	if err := os.WriteFile(ProfilePath(), []byte(prior), 0o644); err != nil {
		t.Fatal(err)
	}
	for range 2 { // twice: the second render must not double what the first carried
		if _, err := WriteProfile(s, nil, Session{RunID: 1, Cwd: t.TempDir()}); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := os.ReadFile(ProfilePath())
	want := RenderProfile(s) + "[hooks.state.\"/p:PreToolUse:0:0\"]\ntrusted_hash = \"sha256:aa\"\n\n  [ hooks.state.\"/p:Stop:0:0\" ]\ntrusted_hash = \"sha256:bb\"\n"
	if string(got) != want {
		t.Fatalf("profile:\n%s\nwant:\n%s", got, want)
	}
	seen := map[string]bool{}
	for _, l := range strings.Split(string(got), "\n") {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, "[") && !strings.HasPrefix(l, "[[") {
			if seen[l] {
				t.Fatalf("duplicate table header %s", l)
			}
			seen[l] = true
		}
	}
	// A first-ever spawn (no profile) renders with nothing carried.
	os.Remove(ProfilePath())
	if _, err := WriteProfile(s, nil, Session{RunID: 1, Cwd: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(ProfilePath()); string(got) != RenderProfile(s) {
		t.Fatal("a fresh profile carried something")
	}
}

// Per-run values ride argv, never the shared profile: the stackboard server's env is pinned with the
// run id, the prompt is developer_instructions, and the user's own config.toml servers are left alone.
func TestWriteProfileArgvIsPerRun(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	_ = os.WriteFile(filepath.Join(home, "config.toml"), []byte("[mcp_servers.mine]\ncommand = \"m\"\n[mcp_servers.docs]\ncommand = \"d\"\n"), 0o644)
	s := testSettings(t, `{"mcp":{"strict":true}}`)
	sb := pty.McpServer{ID: "stackboard", Transport: "stdio", Command: "/bin/stackboard", Args: []string{"mcp", "agent-state"}}
	docs := pty.McpServer{ID: "docs", Transport: "http", URL: "https://d"}
	args, err := WriteProfile(s, []pty.McpServer{sb, docs}, Session{RunID: 7, HookBaseURL: "http://localhost:9", Cwd: t.TempDir(), SystemPrompt: "BE \"BRIEF\"\n"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"-c", `mcp_servers.stackboard={ command = "/bin/stackboard", args = ["mcp", "agent-state"], env = { HOOK_BASE_URL = "http://localhost:9", STACKBOARD_RUN_ID = "7" } }`,
		"-c", "mcp_servers.mine.enabled=false",
		"-c", `developer_instructions="BE \"BRIEF\"\n"`,
	}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("argv\n got %q\nwant %q", args, want)
	}
	if sb.Env != nil {
		t.Fatal("pinning mutated the caller's server")
	}
	if prof, _ := os.ReadFile(ProfilePath()); strings.Contains(string(prof), "mcp_servers") || strings.Contains(string(prof), "BRIEF") {
		t.Fatal("a per-run value landed in the shared profile")
	}
	if got := LaunchArgs([]string{"/a", "/b"}, "sid"); !reflect.DeepEqual(got, []string{"-p", "stackboard", "--add-dir", "/a", "--add-dir", "/b", "resume", "sid"}) {
		t.Fatalf("launch args %q", got)
	}
}

func TestSkillsAreLinkedUnderOneFolder(t *testing.T) {
	t.Setenv("CODEX_HOME", t.TempDir())
	cwd, src := t.TempDir(), t.TempDir()
	plugin, bare := filepath.Join(src, "plugin"), filepath.Join(src, "bare")
	_ = os.MkdirAll(filepath.Join(plugin, "skills", "a"), 0o755)
	_ = os.MkdirAll(bare, 0o755)
	if _, err := WriteProfile(testSettings(t, ""), nil, Session{Cwd: cwd, PluginDirs: []string{plugin, bare, filepath.Join(src, "missing")}}); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(cwd, ".agents", "skills", "stackboard")
	if dst, _ := os.Readlink(filepath.Join(root, "plugin")); dst != filepath.Join(plugin, "skills") {
		t.Fatalf("plugin link → %q", dst)
	}
	if dst, _ := os.Readlink(filepath.Join(root, "bare")); dst != bare {
		t.Fatalf("bare link → %q", dst)
	}
	if gi, _ := os.ReadFile(filepath.Join(cwd, ".agents", ".gitignore")); string(gi) != "skills/stackboard/\n" {
		t.Fatalf("gitignore %q", gi)
	}
	// Toggled off: gone by the next spawn.
	if _, err := WriteProfile(testSettings(t, ""), nil, Session{Cwd: cwd}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatal("the skills folder outlived its entries")
	}
}

// The rollout filename is the resume key: SessionExists, RolloutPath and FindTranscript all key on
// sessions/YYYY/MM/DD/rollout-<stamp>-<id>.jsonl.
func TestRolloutLookup(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	dir := filepath.Join(home, "sessions", "2026", "11", "20")
	_ = os.MkdirAll(dir, 0o755)
	f := filepath.Join(dir, "rollout-2026-11-20T10-00-00-abc-123.jsonl")
	_ = os.WriteFile(f, []byte(`{"type":"session_meta","payload":{"id":"abc-123","cwd":"/w"}}`+"\n"), 0o644)
	old := filepath.Join(home, "sessions", "2025", "01", "01")
	_ = os.MkdirAll(old, 0o755)
	g := filepath.Join(old, "rollout-2025-01-01T00-00-00-zzz.jsonl")
	_ = os.WriteFile(g, []byte(`{"type":"session_meta","payload":{"id":"zzz","cwd":"/other"}}`+"\n"), 0o644)
	_ = os.Chtimes(g, time.Now().Add(-time.Hour), time.Now().Add(-time.Hour))
	if !SessionExists(" abc-123 ") || SessionExists("abc") || SessionExists("") {
		t.Fatal("SessionExists")
	}
	if RolloutPath("abc-123") != f || RolloutPath("nope") != "" {
		t.Fatal("RolloutPath")
	}
	if FindTranscript("/w") != f || FindTranscript("/other") != g || FindTranscript("/none") != "" {
		t.Fatal("FindTranscript")
	}
}

func TestRemoteTailDropsThePartialFirstLine(t *testing.T) {
	line := `{"type":"event_msg","payload":{"type":"user_message","message":"hi"}}`
	if ex := ExchangeFromRemoteTail(line + "\n"); ex == nil || ex.User != "hi" {
		t.Fatalf("short tail: %+v", ex)
	}
	full := strings.Repeat("x", TailBytes-len(line)-1) + "\n" + line
	if ex := ExchangeFromRemoteTail(line + "\n" + full); ex == nil {
		t.Fatal("a full buffer still parses after its partial first line")
	}
}

// Settings → Hooks reaches Codex too: a switched-off hook is not in the profile, as it is not in
// Claude's settings file.
func TestProfileLeavesOutDisabledHooks(t *testing.T) {
	on := RenderProfile(testSettings(t, ""))
	off := RenderProfile(testSettings(t, `{"disabled_hooks":["pretool-bash","permission-prompt","subagent-stop"]}`))
	for _, gone := range []string{"[[hooks.PermissionRequest]]", "[[hooks.SubagentStop]]", "[[hooks.PreToolUse]]\nmatcher = \"Bash\""} {
		if !strings.Contains(on, gone) || strings.Contains(off, gone) {
			t.Errorf("%q: on %v, off %v", gone, strings.Contains(on, gone), strings.Contains(off, gone))
		}
	}
	if !strings.Contains(off, "matcher = \"mcp__.*\"") || !strings.Contains(off, "[[hooks.Stop]]") {
		t.Error("the hooks left on are gone too")
	}
}

// Codex 0.173 writes no event_msg user_message: the request is the last user item Codex did not
// inject itself — never a <subagent_notification> or <current_time_reminder> after it.
func TestExchangeSkipsInjectedUserItems(t *testing.T) {
	item := func(role, text string) string {
		b, _ := json.Marshal(map[string]any{"type": "response_item", "payload": map[string]any{"type": "message", "role": role,
			"content": []map[string]string{{"type": "input_text", "text": text}}}})
		return string(b)
	}
	lines := []string{
		item("user", "<environment_context>\n  <cwd>/w</cwd>\n</environment_context>"),
		item("user", "fix the <div> layout"),
		item("assistant", "spawning a helper"),
		item("user", "<subagent_notification>\n{\"agent_id\":\"a\"}\n</subagent_notification>"),
		item("user", "<current_time_reminder>12:00</current_time_reminder>"),
		item("assistant", "fixed"),
	}
	got := ExchangeFromRolloutLines(lines)
	if got == nil || got.User != "fix the <div> layout" || got.Assistant != "spawning a helper\nfixed" {
		t.Fatalf("%+v", got)
	}
}

// A chat or aux pane gets its family's hooks — above all the outbound guard — in a profile of its
// own (never the task profile, whose hooks would post to a run), trust carried like the task's.
func TestPaneProfiles(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	s := testSettings(t, "")
	for _, pane := range []string{"chat", "aux"} {
		args := PaneArgs(pane, s)
		if !slices.Equal(args, []string{"-p", "stackboard-" + pane}) {
			t.Fatalf("%s argv %v", pane, args)
		}
		path := filepath.Join(home, "stackboard-"+pane+".config.toml")
		b, _ := os.ReadFile(path)
		got := string(b)
		if testing.Verbose() {
			t.Log(got)
		}
		for _, want := range []string{"[[hooks.PreToolUse]]\nmatcher = \"Bash\"", "[[hooks.PreToolUse]]\nmatcher = \"mcp__.*\"",
			"/api/agent-hooks/PreToolUse?guard=1", "/api/aux-hooks/UserPromptSubmit?" + pane + "=$STACKBOARD_" + strings.ToUpper(pane) + "_ID"} {
			if !strings.Contains(got, want) {
				t.Errorf("%s profile lacks %q", pane, want)
			}
		}
		if strings.Contains(got, "?run=") {
			t.Errorf("%s profile posts to a run", pane)
		}
		_ = os.WriteFile(path, []byte(got+"[hooks.state.\"/p:PreToolUse:0:0\"]\ntrusted_hash = \"sha256:aa\"\n"), 0o644)
		PaneArgs(pane, s)
		if b, _ := os.ReadFile(path); !strings.Contains(string(b), "sha256:aa") {
			t.Errorf("%s trust not carried", pane)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(home, "stackboard-aux.config.toml")); !strings.Contains(string(b), "[[hooks.Stop]]") ||
		!strings.Contains(string(b), "/api/aux-hooks/Stop?harness=codex&aux=$STACKBOARD_AUX_ID") {
		t.Error("an aux pane's activity dot and Langfuse trace need its Stop")
	}
}
