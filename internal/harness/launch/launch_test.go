package launch

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/handoff"
	"github.com/Ppvnx/StackBoard_Server/internal/harness/codex"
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

func homes(t *testing.T) string {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("CODEX_HOME", filepath.Join(tmp, "codex"))
	t.Setenv("AGY_HOME", filepath.Join(tmp, "agy"))
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(tmp, "pi"))
	t.Setenv("STACKBOARD_DB", filepath.Join(tmp, "db", "db.sqlite"))
	return tmp
}

func exports() *pty.Env {
	env := pty.NewEnv()
	env.Set("HOOK_BASE_URL", "http://localhost:8452")
	env.Set("STACKBOARD_HOOKS_DIR", "/opt/sb/hooks")
	return env
}

var sb = pty.McpServer{ID: "stackboard", Transport: "stdio", Command: "/bin/stackboard", Args: []string{"mcp", "agent-state"}}

func TestCodexRunsCarryTheirOwnServersAndPrompt(t *testing.T) {
	homes(t)
	cwd := t.TempDir()
	h := Managed(Deps{})["codex"]
	args, err := h.Args(pty.HarnessRun{RunID: 9, Cwd: cwd, AddDirs: []string{"/r2"}, Resume: "sid", McpServers: []pty.McpServer{sb},
		SystemPrompt: "PROMPT", Settings: testSettings(t, ""), Exports: exports()})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"-c", `mcp_servers.stackboard={ command = "/bin/stackboard", args = ["mcp", "agent-state"], env = { HOOK_BASE_URL = "http://localhost:8452", STACKBOARD_RUN_ID = "9" } }`,
		"-c", `developer_instructions="PROMPT"`,
		"-p", "stackboard", "--add-dir", "/r2", "resume", "sid",
	}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("argv\n got %q\nwant %q", args, want)
	}
	for _, a := range args {
		if a == "--settings" {
			t.Fatal("Claude argv on a codex launch: codex dies at parse time")
		}
	}
	if _, err := os.Stat(codex.ProfilePath()); err != nil {
		t.Fatal("the shared profile was not written")
	}
}

func TestAgyRunsWriteTheWorkspaceAndKeepTheCarry(t *testing.T) {
	home := homes(t)
	cwd := t.TempDir()
	global := filepath.Join(home, ".gemini", "config", "mcp_config.json")
	_ = os.MkdirAll(filepath.Dir(global), 0o755)
	_ = os.WriteFile(global, []byte(`{"mcpServers":{"stackboard":{"command":"node","args":["/x/agent-state/server.mjs"]},"mine":{"command":"m"}}}`), 0o644)
	h := Managed(Deps{})["agy"]
	h.Prepare([]string{cwd})
	carried := []handoff.Message{{Role: "user", Text: "before"}}
	args, err := h.Args(pty.HarnessRun{RunID: 4, Cwd: cwd, AddDirs: []string{"/r2"}, Resume: "conv", McpServers: []pty.McpServer{sb},
		SystemPrompt: "P", Fullscreen: true, Settings: testSettings(t, `{"disabled_hooks":["stop-report"],"agy":{"terminal_sandbox":true}}`),
		Exports: exports(), Carried: carried})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"--add-dir", "/r2", "--conversation", "conv", "--settings", filepath.Join(cwd, ".agents", "settings.json")}; !reflect.DeepEqual(args, want) {
		t.Fatalf("argv %q", args)
	}
	hooks, _ := os.ReadFile(filepath.Join(cwd, ".agents", "hooks.json"))
	if !strings.Contains(string(hooks), `\" hook agy SessionStart`) || strings.Contains(string(hooks), `"Stop"`) {
		t.Fatalf("hooks.json: %s", hooks)
	}
	st, _ := os.ReadFile(filepath.Join(cwd, ".agents", "settings.json"))
	if !strings.Contains(string(st), `"altScreenMode": "always"`) || !strings.Contains(string(st), `"enableTerminalSandbox": true`) {
		t.Fatalf("settings.json: %s", st)
	}
	if p, _ := os.ReadFile(filepath.Join(cwd, ".agents", "system_prompt.txt")); string(p) != "P" {
		t.Fatal("prompt")
	}
	if g, _ := os.ReadFile(global); strings.Contains(string(g), "agent-state") || !strings.Contains(string(g), "mine") {
		t.Fatalf("global config: %s", g)
	}
	side, _ := os.ReadFile(filepath.Join(home, "db", "handoffs", "4.json"))
	if string(side) != `[{"role":"user","text":"before"}]` {
		t.Fatalf("sidecar %q", side)
	}
	trust, _ := os.ReadFile(filepath.Join(home, "agy", "settings.json"))
	if !strings.Contains(string(trust), cwd) {
		t.Fatal("workspace trust not seeded")
	}
}

func TestPiRunsGetTheirConfigPromptAndSkills(t *testing.T) {
	home := homes(t)
	cwd, plugin := t.TempDir(), t.TempDir()
	_ = os.MkdirAll(filepath.Join(plugin, "skills"), 0o755)
	env := exports()
	h := Managed(Deps{LangfuseEnv: func() map[string]string { return map[string]string{"LF_B": "2", "LF_A": "1"} }})["pi"]
	args, err := h.Args(pty.HarnessRun{RunID: 12, Cwd: cwd, AddDirs: []string{"/r2"}, Resume: "pid", McpServers: []pty.McpServer{sb},
		PluginDirs: []string{plugin, "/bare"}, SystemPrompt: "PROMPT", Settings: testSettings(t, ""), Exports: env})
	if err != nil {
		t.Fatal(err)
	}
	runs := filepath.Join(home, "db", "pi-runs")
	want := []string{"--session-id", "pid", "-e", "/opt/sb/hooks/pi-extension.mjs", "--append-system-prompt", filepath.Join(runs, "12.prompt.md"),
		"--skill", filepath.Join(plugin, "skills"), "--skill", "/bare"}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("argv\n got %q\nwant %q", args, want)
	}
	if cfg, _ := env.Get("STACKBOARD_PI_CONFIG"); cfg != filepath.Join(runs, "12.json") {
		t.Fatalf("STACKBOARD_PI_CONFIG %q", cfg)
	}
	var cfg struct {
		RunID       int64  `json:"runId"`
		HookBaseURL string `json:"hookBaseUrl"`
		AddDirs     []string
		McpServers  []map[string]any
	}
	b, _ := os.ReadFile(filepath.Join(runs, "12.json"))
	_ = json.Unmarshal(b, &cfg)
	if cfg.RunID != 12 || cfg.HookBaseURL != "http://localhost:8452" || len(cfg.McpServers) != 1 || !reflect.DeepEqual(cfg.AddDirs, []string{"/r2"}) {
		t.Fatalf("config %s", b)
	}
	if v, _ := env.Get("LF_A"); v != "1" {
		t.Fatal("langfuse env")
	}
	for _, a := range args {
		if a == "--no-extensions" || a == "--no-mcp" {
			t.Fatal("either flag turns off pi's MCP")
		}
	}
}

func TestUnmanagedPieces(t *testing.T) {
	home := homes(t)
	h := Unmanaged(&pty.Harness{ResolveLocalResume: func(string, string) string { return "resume" }})
	if h.ResolveLocalResume == nil {
		t.Fatal("a seam it does not own was dropped")
	}
	p := h.PiGuardConfig("chat-3", "http://h", "chat=3", []string{"SessionStart"}, nil)
	if p != filepath.Join(home, "db", "pi-runs", "chat-3.json") {
		t.Fatalf("guard config %s", p)
	}
	// The aux-hooks sink knows a pi pane by it: pi's Langfuse turns are the host's to send.
	if b, _ := os.ReadFile(p); !strings.Contains(string(b), `"activityScope": "chat=3&harness=pi"`) {
		t.Fatalf("guard config %s", b)
	}
	if args := h.PiLaunchArgs("sid"); len(args) != 4 || args[0] != "--session-id" || !strings.HasSuffix(args[3], "pi-extension.mjs") {
		t.Fatalf("pi args %q", args)
	}
	if h.AgySessionExists("x") || h.PiSessionExists(t.TempDir(), "x") {
		t.Fatal("sessions on nothing")
	}
}

func TestSettingsServersForTheAgyCleanup(t *testing.T) {
	s := testSettings(t, `{"mcp":{"servers":[{"id":"pw","enabled":true,"transport":"stdio","command":"npx","args":["@playwright/mcp"]},{"id":"web","enabled":true,"transport":"http","url":""}]}}`)
	got := Deps{}.settingsServers(s)
	if len(got) != 1 || got[0].ID != "pw" {
		t.Fatalf("%+v", got)
	}
	resolved := Deps{ResolveMcp: func(id string) (pty.McpServer, bool) { return pty.McpServer{ID: id + "!"}, id == "web" }}.settingsServers(s)
	if len(resolved) != 1 || resolved[0].ID != "web!" {
		t.Fatalf("%+v", resolved)
	}
}

func TestCursorRunsUnderGrokWriteTheGrokWorkspace(t *testing.T) {
	home := homes(t)
	bin := t.TempDir()
	_ = os.WriteFile(filepath.Join(bin, "cursor-agent"), []byte("#!/bin/sh\necho 'grok 2.0.25 (abc) [unified]'\n"), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	cwd := t.TempDir()
	env := exports()
	carried := []handoff.Message{{Role: "user", Text: "before"}}
	args, err := Managed(Deps{})["cursor"].Args(pty.HarnessRun{RunID: 5, Cwd: cwd, AddDirs: []string{"/r2"}, Resume: "sid",
		McpServers: []pty.McpServer{sb}, SystemPrompt: "P", Settings: testSettings(t, ""), Exports: env, Carried: carried, Cmd: "cursor-agent"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"--trust", "--rules", "P", "--resume", "sid"}; !reflect.DeepEqual(args, want) {
		t.Fatalf("argv %q", args)
	}
	for _, f := range []string{".grok/hooks/stackboard.json", ".grok/config.toml"} {
		if _, err := os.Stat(filepath.Join(cwd, f)); err != nil {
			t.Error(err)
		}
	}
	if _, err := os.Stat(filepath.Join(cwd, ".cursor", "hooks.json")); err == nil {
		t.Error("cursor-agent's hooks written for a Grok session")
	}
	trust, _ := env.Get("GROK_FOLDER_TRUST")
	ask, _ := env.Get("GROK_ASK_USER_QUESTION_TIMEOUT_ENABLED")
	if trust != "0" || ask != "0" {
		t.Error("Grok env not exported")
	}
	if side, _ := os.ReadFile(filepath.Join(home, "db", "handoffs", "5.json")); string(side) != `[{"role":"user","text":"before"}]` {
		t.Fatalf("sidecar %q", side)
	}
}

// An agent chat (BBot) takes its prompt and servers on every harness, each its own way.
func TestAgentArgs(t *testing.T) {
	homes(t)
	s := testSettings(t, "")
	ocu := pty.McpServer{ID: "ocu", Transport: "stdio", Command: "npx", Args: []string{"ocu", "mcp"}}
	a := pty.AgentChat{Prompt: "You are BBot.", Mcp: []pty.McpServer{ocu}}
	h := Unmanaged(nil)

	args, err := h.AgentArgs("codex", "chat-1", t.TempDir(), "codex", a, s)
	if j := strings.Join(args, " "); err != nil || !strings.Contains(j, "mcp_servers.ocu=") || !strings.Contains(j, `developer_instructions="You are BBot."`) {
		t.Errorf("codex %v %q", err, args)
	}

	args, err = h.AgentArgs("pi", "chat-1", t.TempDir(), "pi", a, s)
	if err != nil || len(args) != 2 || args[0] != "--append-system-prompt" {
		t.Fatalf("pi %v %q", err, args)
	}
	if b, _ := os.ReadFile(args[1]); string(b) != "You are BBot." {
		t.Errorf("pi prompt file %q", b)
	}
	if b, _ := os.ReadFile(h.PiGuardConfig("chat-1", "http://h", "chat=1", nil, a.Mcp)); !strings.Contains(string(b), `"ocu"`) {
		t.Errorf("pi guard config without the server: %s", b)
	}

	cwd := t.TempDir()
	args, err = h.AgentArgs("agy", "chat-1", cwd, "agy", a, s)
	if err != nil || strings.Join(args, " ") != "--settings "+filepath.Join(cwd, ".agents", "settings.json") {
		t.Errorf("agy %v %q", err, args)
	}
	if b, _ := os.ReadFile(filepath.Join(cwd, ".agents", "system_prompt.txt")); string(b) != "You are BBot." {
		t.Errorf("agy prompt %q", b)
	}

	// Not Grok Build (a cmd not on PATH reads as the old cursor-agent): no way in, said so.
	if _, err := h.AgentArgs("cursor", "chat-1", t.TempDir(), "sb-no-such-cursor-agent", a, s); err == nil {
		t.Error("cursor-agent has no way to take a chat's prompt, and said nothing")
	}

	env := exports()
	h.OpencodeGuard("chat-1", "chat=1", nil, "", a, env)
	cfg, _ := env.Get("OPENCODE_CONFIG")
	if b, _ := os.ReadFile(cfg); !strings.Contains(string(b), `"ocu"`) || !strings.Contains(string(b), `"instructions"`) {
		t.Errorf("opencode config %s", b)
	}
}
