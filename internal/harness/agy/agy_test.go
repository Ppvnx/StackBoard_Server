package agy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/pty"
)

// golden is what the TypeScript host answers (../testdata/golden.mjs over lib/agy.ts).
type golden struct {
	Agy struct {
		Hooks []struct {
			Disabled []string
			Out      string
		}
		Settings []struct {
			In struct {
				Fullscreen        bool     `json:"fullscreen"`
				TerminalSandbox   bool     `json:"terminalSandbox"`
				DisabledHooks     []string `json:"disabledHooks"`
				StatusLineCommand string   `json:"statusLineCommand"`
			}
			Out string
		}
		Exchange struct {
			Lines []string
			Out   *Exchange
		}
		Usage struct {
			Text string
			Out  []SeatUsage
		}
	}
}

func TestMatchesTheTypeScriptGolden(t *testing.T) {
	b, err := os.ReadFile("../testdata/golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var g golden
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	if len(g.Agy.Hooks) == 0 || len(g.Agy.Settings) == 0 || g.Agy.Exchange.Out == nil || len(g.Agy.Usage.Out) == 0 {
		t.Fatal("golden did not decode")
	}
	for _, h := range g.Agy.Hooks {
		// TS ran `node <hooks dir>/agy-hook.mjs`; the binary is that script now.
		want := strings.ReplaceAll(h.Out, `node \"/h/agy-hook.mjs\"`, `\"/bin/sb\" hook agy`)
		if got := RenderHooksJSON(Config{DisabledHooks: h.Disabled, Exe: "/bin/sb"}); got != want {
			t.Errorf("hooks.json %v:\n got %s\nwant %s", h.Disabled, got, want)
		}
	}
	for _, s := range g.Agy.Settings {
		c := Config{Fullscreen: s.In.Fullscreen, TerminalSandbox: s.In.TerminalSandbox, DisabledHooks: s.In.DisabledHooks, StatusLine: s.In.StatusLineCommand}
		if got := RenderSettingsJSON(c); got != s.Out {
			t.Errorf("settings.json %+v:\n got %s\nwant %s", s.In, got, s.Out)
		}
	}
	if got := ExchangeFromLines(g.Agy.Exchange.Lines); !reflect.DeepEqual(got, g.Agy.Exchange.Out) {
		t.Errorf("exchange %+v, want %+v", got, g.Agy.Exchange.Out)
	}
	if got := ParseUsageOutput(g.Agy.Usage.Text, "a@example.com"); !reflect.DeepEqual(got, g.Agy.Usage.Out) {
		t.Errorf("usage\n got %+v\nwant %+v", got, g.Agy.Usage.Out)
	}
}

func TestHooksNameNoRunAndAlwaysGateMCP(t *testing.T) {
	raw := RenderHooksJSON(Config{Exe: "/opt/StackBoard Server"})
	if strings.Contains(raw, "run=") || strings.Contains(raw, "http") {
		t.Fatal("a run or URL baked into hooks.json")
	}
	var doc struct {
		Stackboard struct {
			PreToolUse []struct{ Matcher string }
		}
	}
	_ = json.Unmarshal([]byte(RenderHooksJSON(Config{DisabledHooks: []string{"pretool-bash", "pretool-ask"}})), &doc)
	if len(doc.Stackboard.PreToolUse) != 1 {
		t.Fatalf("pre groups %+v", doc.Stackboard.PreToolUse)
	}
	for _, name := range []string{"mcp_tool", "call_mcp_tool"} {
		if !regexp.MustCompile(`^(?:` + doc.Stackboard.PreToolUse[0].Matcher + `)$`).MatchString(name) {
			t.Fatalf("%s escapes the document gate", name)
		}
	}
	if !strings.Contains(raw, `\"/opt/StackBoard Server\" hook agy SessionStart || echo \"{}\"`) {
		t.Fatalf("hook command: %s", raw)
	}
}

func withHome(t *testing.T) (home, ws string) {
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("AGY_HOME", "")
	return home, t.TempDir()
}

func readJSON(t *testing.T, p string, v any) {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatal(err)
	}
}

var (
	sb      = pty.McpServer{ID: "stackboard", Transport: "stdio", Command: "/bin/stackboard", Args: []string{"mcp", "agent-state"}}
	memecho = pty.McpServer{ID: "memecho", Transport: "http", URL: "https://memecho.example/api/mcp", Headers: map[string]string{"X-A": "1"},
		OAuth: json.RawMessage(`{"clientId":"cid","callbackPort":3100}`)}
)

func TestWorkspaceConfig(t *testing.T) {
	_, ws := withHome(t)
	WriteWorkspaceConfig(ws, Config{SystemPrompt: "Custom prompt"})
	dir := filepath.Join(ws, ".agents")
	var st struct {
		StatusLine struct{ Enabled bool }
	}
	readJSON(t, filepath.Join(dir, "settings.json"), &st)
	if !st.StatusLine.Enabled {
		t.Fatal("statusline")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "system_prompt.txt")); string(b) != "Custom prompt" {
		t.Fatalf("prompt %q", b)
	}
	gi, _ := os.ReadFile(filepath.Join(dir, ".gitignore"))
	for _, e := range []string{"hooks.json", "settings.json", "system_prompt.txt", "plugins/stackboard/"} {
		if !slices.Contains(strings.Split(string(gi), "\n"), e) {
			t.Fatalf("%s not ignored: %q", e, gi)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "plugins.json")); !os.IsNotExist(err) {
		t.Fatal("plugins.json written")
	}
	// No prompt: the last one must not be re-injected into every later session.
	WriteWorkspaceConfig(ws, Config{})
	if _, err := os.Stat(filepath.Join(dir, "system_prompt.txt")); !os.IsNotExist(err) {
		t.Fatal("a stale system prompt survived")
	}
}

func TestPluginCarriesExactlyTheTasksServers(t *testing.T) {
	home, ws := withHome(t)
	plugin := filepath.Join(ws, ".agents", "plugins", "stackboard")
	WriteWorkspaceConfig(ws, Config{McpServers: []pty.McpServer{sb, memecho}})
	var cfg struct{ McpServers map[string]map[string]any }
	readJSON(t, filepath.Join(plugin, "mcp_config.json"), &cfg)
	if !reflect.DeepEqual(cfg.McpServers["stackboard"], map[string]any{"command": "/bin/stackboard", "args": []any{"mcp", "agent-state"}}) {
		t.Fatalf("stackboard entry %+v", cfg.McpServers["stackboard"])
	}
	if !reflect.DeepEqual(cfg.McpServers["memecho"], map[string]any{"url": memecho.URL, "headers": map[string]any{"X-A": "1"}, "oauth": map[string]any{"clientId": "cid"}}) {
		t.Fatalf("memecho entry %+v", cfg.McpServers["memecho"])
	}
	var manifest struct{ Name string }
	readJSON(t, filepath.Join(plugin, "plugin.json"), &manifest)
	if manifest.Name != "stackboard" {
		t.Fatal("plugin name")
	}
	WriteWorkspaceConfig(ws, Config{McpServers: []pty.McpServer{sb}})
	cfg.McpServers = nil
	readJSON(t, filepath.Join(plugin, "mcp_config.json"), &cfg)
	if len(cfg.McpServers) != 1 {
		t.Fatalf("toggled-off server merged back: %v", cfg.McpServers)
	}
	WriteWorkspaceConfig(ws, Config{})
	if _, err := os.Stat(plugin); !os.IsNotExist(err) {
		t.Fatal("an empty plugin was written")
	}

	// A server the user's own global config defines is left to it — unless StackBoard wrote it there.
	global := filepath.Join(home, ".gemini", "config", "mcp_config.json")
	_ = os.MkdirAll(filepath.Dir(global), 0o755)
	_ = os.WriteFile(global, []byte(`{"mcpServers":{"memecho":{"command":"/x/sync.sh","args":["--mcp","agy"]}}}`), 0o644)
	WriteWorkspaceConfig(ws, Config{McpServers: []pty.McpServer{sb, memecho}})
	cfg.McpServers = nil
	readJSON(t, filepath.Join(plugin, "mcp_config.json"), &cfg)
	if _, ok := cfg.McpServers["memecho"]; ok || len(cfg.McpServers) != 1 {
		t.Fatalf("the user's memecho was shadowed: %v", cfg.McpServers)
	}
	_ = os.WriteFile(global, []byte(`{"mcpServers":{"memecho":{"url":"https://memecho.example/api/mcp","disabled":false}}}`), 0o644)
	WriteWorkspaceConfig(ws, Config{McpServers: []pty.McpServer{memecho}})
	if _, err := os.Stat(filepath.Join(plugin, "mcp_config.json")); err != nil {
		t.Fatal("an entry StackBoard wrote counted as the user's")
	}
}

func TestPluginCopiesSkills(t *testing.T) {
	_, ws := withHome(t)
	src := t.TempDir()
	mk := func(dir string) {
		_ = os.MkdirAll(dir, 0o755)
		_ = os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: x\n---\n"), 0o644)
	}
	mk(filepath.Join(src, "claude-plugin", "skills", "alpha"))
	_ = os.MkdirAll(filepath.Join(src, "claude-plugin", "skills", "alpha", ".git"), 0o755)
	mk(filepath.Join(src, "bare"))
	_ = os.Symlink(filepath.Join(src, "bare"), filepath.Join(src, "linked"))
	WriteWorkspaceConfig(ws, Config{PluginDirs: []string{filepath.Join(src, "claude-plugin"), filepath.Join(src, "linked"), filepath.Join(src, "missing")}})
	skills := filepath.Join(ws, ".agents", "plugins", "stackboard", "skills")
	ents, _ := os.ReadDir(skills)
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
		if e.Type()&os.ModeSymlink != 0 {
			t.Fatalf("%s is a symlink: agy skips those", e.Name())
		}
	}
	if !reflect.DeepEqual(names, []string{"alpha", "linked"}) {
		t.Fatalf("skills %v", names)
	}
	if _, err := os.Stat(filepath.Join(skills, "linked", "SKILL.md")); err != nil {
		t.Fatal("a linked skill was not copied through")
	}
	if _, err := os.Stat(filepath.Join(skills, "alpha", ".git")); !os.IsNotExist(err) {
		t.Fatal(".git copied")
	}
	if _, err := os.Stat(filepath.Join(ws, ".agents", "plugins", "stackboard", "mcp_config.json")); !os.IsNotExist(err) {
		t.Fatal("no servers, but an mcp_config.json")
	}
}

func TestCleanGlobalMcpTakesOutOnlyWhatStackBoardWrote(t *testing.T) {
	home, _ := withHome(t)
	global := filepath.Join(home, ".gemini", "config", "mcp_config.json")
	_ = os.MkdirAll(filepath.Dir(global), 0o755)
	_ = os.WriteFile(global, []byte(`{"theme":"x","mcpServers":{
  "stackboard":{"command":"node","args":["/old/mcp-servers/agent-state/server.mjs"],"env":{"STACKBOARD_RUN_ID":"4332"}},
  "goboard":{"command":"/usr/local/bin/stackboard","args":["mcp","agent-state"]},
  "playwright":{"command":"npx","args":["@playwright/mcp@latest"],"disabled":false},
  "memecho":{"command":"/x/sync.sh","args":["--mcp","agy"]},
  "mine":{"command":"foo"}},"z":1}`), 0o644)
	playwright := pty.McpServer{ID: "playwright", Transport: "stdio", Command: "npx", Args: []string{"@playwright/mcp@latest"}}
	goboard := pty.McpServer{ID: "goboard", Transport: "stdio", Command: "/usr/local/bin/stackboard", Args: []string{"mcp", "agent-state"}}
	CleanGlobalMcp([]pty.McpServer{playwright, memecho, goboard})
	b, _ := os.ReadFile(global)
	want := "{\n  \"theme\": \"x\",\n  \"mcpServers\": {\n    \"memecho\": {\n      \"command\": \"/x/sync.sh\",\n      \"args\": [\n        \"--mcp\",\n        \"agy\"\n      ]\n    },\n    \"mine\": {\n      \"command\": \"foo\"\n    }\n  },\n  \"z\": 1\n}"
	if string(b) != want {
		t.Fatalf("cleaned:\n%s", b)
	}
	// The Go binary's own agent-state server is recognised too, under the stackboard id.
	_ = os.WriteFile(global, []byte(`{"mcpServers":{"stackboard":{"command":"/x/stackboard","args":["mcp","agent-state"]}}}`), 0o644)
	CleanGlobalMcp(nil)
	if b, _ := os.ReadFile(global); strings.Contains(string(b), "agent-state") {
		t.Fatal("the Go agent-state entry lingered")
	}
	// A file it cannot parse (agy accepts JSONC) is never rewritten.
	_ = os.WriteFile(global, []byte("{ // mine\n \"mcpServers\": {} }"), 0o644)
	CleanGlobalMcp([]pty.McpServer{playwright})
	if b, _ := os.ReadFile(global); !strings.Contains(string(b), "// mine") {
		t.Fatal("a JSONC file was rewritten")
	}
}

func TestWorkspaceTrustAndSessions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGY_HOME", home)
	_ = os.WriteFile(filepath.Join(home, "settings.json"), []byte(`{"model":"m","trustedWorkspaces":["/a"]}`), 0o644)
	EnsureWorkspaceTrust([]string{"/a", "/b", ""})
	if b, _ := os.ReadFile(filepath.Join(home, "settings.json")); string(b) != "{\n  \"model\": \"m\",\n  \"trustedWorkspaces\": [\n    \"/a\",\n    \"/b\"\n  ]\n}" {
		t.Fatalf("settings %s", b)
	}
	if SessionExists("") || SessionExists("  ") || SessionExists("c1") {
		t.Fatal("SessionExists on nothing")
	}
	_ = os.MkdirAll(filepath.Join(home, "brain", "c1"), 0o755)
	if !SessionExists("c1") {
		t.Fatal("a brain dir is a session")
	}
	if got := LaunchArgs([]string{"/r1"}, "c1", "/s.json"); !reflect.DeepEqual(got, []string{"--add-dir", "/r1", "--conversation", "c1", "--settings", "/s.json"}) {
		t.Fatalf("args %q", got)
	}
	if got := LaunchArgs(nil, "", ""); len(got) != 0 {
		t.Fatalf("args %q", got)
	}
}
