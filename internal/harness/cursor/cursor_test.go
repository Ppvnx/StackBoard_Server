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

func TestRenderHooksJSON(t *testing.T) {
	var all struct {
		Version int                                   `json:"version"`
		Hooks   map[string][]struct{ Command string } `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(RenderHooksJSON(nil, "/bin/sb")), &all); err != nil {
		t.Fatal(err)
	}
	if all.Version != 1 || len(all.Hooks) != 7 {
		t.Fatalf("version %d, %d events: %v", all.Version, len(all.Hooks), all.Hooks)
	}
	if got := all.Hooks["stop"][0].Command; got != `"/bin/sb" hook cursor stop || echo "{}"` {
		t.Errorf("stop = %q", got)
	}

	var off struct {
		Hooks map[string][]struct{ Command string } `json:"hooks"`
	}
	_ = json.Unmarshal([]byte(RenderHooksJSON([]string{"user-prompt", "stop-failure", "pretool-bash", "session-start-report"}, "sb")), &off)
	if _, ok := off.Hooks["beforeSubmitPrompt"]; ok {
		t.Error("user-prompt off still hooks beforeSubmitPrompt")
	}
	for ev, flag := range map[string]string{"stop": "no-failure", "preToolUse": "no-bash", "sessionStart": "no-report"} {
		if c := off.Hooks[ev][0].Command; !strings.Contains(c, " "+ev+" "+flag+" ") {
			t.Errorf("%s = %q, want flag %s", ev, c, flag)
		}
	}
}

func TestWriteRun(t *testing.T) {
	t.Setenv("STACKBOARD_DB", filepath.Join(t.TempDir(), "db.sqlite"))
	skill := t.TempDir()
	_ = os.MkdirAll(filepath.Join(skill, "skills", "x"), 0o755)
	plugin, prompt, err := WriteRun(Run{RunID: 42, HookBaseURL: "http://h", SystemPrompt: "be good", PluginDirs: []string{skill},
		McpServers: []pty.McpServer{
			{ID: "stackboard", Transport: "stdio", Command: "sb", Args: []string{"mcp"}},
			{ID: "web", Transport: "http", URL: "https://x", Headers: map[string]string{"A": "b"}},
		}})
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(plugin) != Plugin {
		t.Errorf("plugin dir %s: cursor names its servers after it", plugin)
	}
	var mcp struct {
		McpServers map[string]struct {
			Command string
			Env     map[string]string
			URL     string
			Headers map[string]string
		} `json:"mcpServers"`
	}
	b, _ := os.ReadFile(filepath.Join(plugin, ".mcp.json"))
	if err := json.Unmarshal(b, &mcp); err != nil {
		t.Fatal(err)
	}
	if e := mcp.McpServers["stackboard"].Env; e["STACKBOARD_RUN_ID"] != "42" || e["HOOK_BASE_URL"] != "http://h" {
		t.Errorf("stackboard env not pinned: %v", e)
	}
	if w := mcp.McpServers["web"]; w.URL != "https://x" || w.Headers["A"] != "b" {
		t.Errorf("http server = %+v", w)
	}
	if b, _ := os.ReadFile(prompt); string(b) != "be good" {
		t.Errorf("prompt = %q", b)
	}
	if target, _ := os.Readlink(filepath.Join(plugin, "skills", filepath.Base(skill))); target != filepath.Join(skill, "skills") {
		t.Errorf("skill link → %q", target)
	}
	if _, err := os.Stat(filepath.Join(plugin, ".cursor-plugin", "plugin.json")); err != nil {
		t.Error(err)
	}
}

func TestWriteWorkspaceHooks(t *testing.T) {
	cwd := t.TempDir()
	_ = os.MkdirAll(filepath.Join(cwd, ".cursor"), 0o755)
	_ = os.WriteFile(filepath.Join(cwd, ".cursor", ".gitignore"), []byte("rules/local.mdc"), 0o644)
	for range 2 {
		if err := WriteWorkspaceHooks(cwd, nil); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(filepath.Join(cwd, ".cursor", ".gitignore"))
	if got := strings.Split(strings.TrimSpace(string(b)), "\n"); !slices.Equal(got, []string{"rules/local.mdc", "hooks.json", ".gitignore"}) {
		t.Errorf(".gitignore = %q", got)
	}
}

func TestLaunchArgs(t *testing.T) {
	got := LaunchArgs("/p", []string{"/r2"}, "abc")
	want := []string{"--trust", "--approve-mcps", "--plugin-dir", "/p", "--add-dir", "/r2", "--resume", "abc"}
	if !slices.Equal(got, want) {
		t.Errorf("%v", got)
	}
	if SessionExists("", "../x") || TranscriptPath("*") != "" {
		t.Error("an id that is a path or a glob must not match")
	}
}

func TestExchangeFromLines(t *testing.T) {
	lines := []string{
		`{"role":"user","message":{"content":[{"type":"text","text":"<timestamp>Mon</timestamp>\n<user_query>\nfirst\n</user_query>"}]}}`,
		`{"role":"assistant","message":{"content":[{"type":"text","text":"old"}]}}`,
		`{"role":"user","message":{"content":[{"type":"text","text":"<timestamp>Mon</timestamp>\n<user_query>\nfix the bug\n</user_query>"}]}}`,
		`{"role":"assistant","message":{"content":[{"type":"text","text":"Looking."},{"type":"tool_use","name":"Shell","input":{"command":"ls"}}]}}`,
		`{"role":"assistant","message":{"content":[{"type":"text","text":"Fixed."}]}}`,
		`{"type":"turn_ended","status":"success"}`,
	}
	ex := ExchangeFromLines(lines)
	if ex == nil || ex.User != "fix the bug" || ex.Assistant != "Looking.\nFixed." {
		t.Errorf("%+v", ex)
	}
	if ExchangeFromLines(lines[5:]) != nil {
		t.Error("no user turn should be no exchange")
	}
}
