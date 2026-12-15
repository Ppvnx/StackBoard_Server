package opencode

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/pty"
)

// fakeDB is opencode's database, the columns this package reads (opencode 1.x's names).
func fakeDB(t *testing.T) *sql.DB {
	t.Helper()
	t.Setenv("OPENCODE_DB", filepath.Join(t.TempDir(), "opencode.db"))
	db, err := sql.Open("sqlite", DBPath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for _, q := range []string{
		`CREATE TABLE session (id text PRIMARY KEY, parent_id text, directory text NOT NULL, time_updated integer NOT NULL)`,
		`CREATE TABLE message (id text PRIMARY KEY, session_id text NOT NULL, data text NOT NULL)`,
		`CREATE TABLE part (id text PRIMARY KEY, message_id text NOT NULL, data text NOT NULL)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func exec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatal(err)
	}
}

func js(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestReadsASessionFromTheDatabase(t *testing.T) {
	db := fakeDB(t)
	exec(t, db, `INSERT INTO session VALUES ('ses_a', NULL, '/wt', 1), ('ses_b', NULL, '/wt', 2), ('ses_kid', 'ses_b', '/wt', 3), ('ses_c', NULL, '/other', 4)`)
	msg := func(id, role string, parts ...map[string]any) {
		exec(t, db, `INSERT INTO message VALUES (?, 'ses_b', ?)`, id, js(map[string]any{"role": role}))
		for i, p := range parts {
			exec(t, db, `INSERT INTO part VALUES (?, ?, ?)`, id+"_p"+string(rune('0'+i)), id, js(p))
		}
	}
	msg("msg_1", "user", map[string]any{"type": "text", "text": "first ask"})
	msg("msg_2", "assistant", map[string]any{"type": "text", "text": "first reply"})
	msg("msg_3", "user", map[string]any{"type": "text", "text": "fix it"}, map[string]any{"type": "text", "text": "file body", "synthetic": true})
	msg("msg_4", "assistant", map[string]any{"type": "reasoning", "text": "hmm"},
		map[string]any{"type": "tool", "tool": "bash", "state": map[string]any{"status": "completed", "input": map[string]any{"command": "ls"}, "output": "a.go\n"}})
	msg("msg_5", "assistant", map[string]any{"type": "text", "text": "fixed"})

	if !SessionExists("", "ses_b") || SessionExists("", "ses_zz") || SessionExists("", "ses_b' OR 1=1") {
		t.Error("SessionExists")
	}
	// The newest TOP-LEVEL session in the cwd — never a subagent's, never another dir's.
	if got := FindSession("/wt"); got != "ses_b" {
		t.Errorf("FindSession = %q", got)
	}
	msgs := Messages("ses_b")
	if len(msgs) != 5 || msgs[2].Text() != "fix it" || len(msgs[3].Parts) != 2 || msgs[3].Parts[1].State.Output != "a.go\n" {
		t.Fatalf("Messages = %+v", msgs)
	}
	if ex := ExtractExchange("ses_b"); ex == nil || *ex != (Exchange{"fix it", "fixed"}) {
		t.Errorf("ExtractExchange = %+v", ex)
	}

	t.Setenv("OPENCODE_DB", filepath.Join(t.TempDir(), "none.db"))
	if SessionExists("", "ses_b") || Messages("ses_b") != nil || FindSession("/wt") != "" {
		t.Error("no database is no session")
	}
}

func TestWriteRun(t *testing.T) {
	t.Setenv("STACKBOARD_DB", filepath.Join(t.TempDir(), "db.sqlite"))
	skill := t.TempDir()
	_ = os.MkdirAll(filepath.Join(skill, "skills", "x"), 0o755)
	cfg, plugin, err := WriteRun(Run{RunID: 42, Resume: "ses_r", HookBaseURL: "http://h", PluginFile: "/hooks/opencode-plugin.mjs",
		SystemPrompt: "be good", PluginDirs: []string{skill, "/gone"}, AddDirs: []string{"/repo2"}, DisabledHooks: []string{"user-prompt"},
		McpServers: []pty.McpServer{
			{ID: "stackboard", Transport: "stdio", Command: "sb", Args: []string{"mcp"}},
			{ID: "web", Transport: "http", URL: "https://x", Headers: map[string]string{"A": "b"}},
		}})
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(cfg) != filepath.Dir(plugin) || !strings.Contains(cfg, "opencode-runs") {
		t.Fatalf("paths %s %s", cfg, plugin)
	}
	var oc struct {
		Autoupdate   *bool
		Plugin       []string
		Instructions []string
		Skills       struct{ Paths []string }
		Permission   struct {
			External map[string]string `json:"external_directory"`
		}
		Mcp map[string]struct {
			Type, URL   string
			Command     []string
			Environment map[string]string
			Headers     map[string]string
		}
	}
	b, _ := os.ReadFile(cfg)
	if err := json.Unmarshal(b, &oc); err != nil {
		t.Fatal(err)
	}
	if oc.Autoupdate == nil || *oc.Autoupdate || !reflect.DeepEqual(oc.Plugin, []string{"file:///hooks/opencode-plugin.mjs"}) {
		t.Errorf("autoupdate/plugin %s", b)
	}
	if p, _ := os.ReadFile(oc.Instructions[0]); string(p) != "be good" {
		t.Errorf("prompt %q", p)
	}
	if !reflect.DeepEqual(oc.Skills.Paths, []string{filepath.Join(skill, "skills")}) {
		t.Errorf("skills %v", oc.Skills.Paths)
	}
	if oc.Permission.External["/repo2/*"] != "allow" {
		t.Errorf("other repos %v", oc.Permission.External)
	}
	sb, web := oc.Mcp["stackboard"], oc.Mcp["web"]
	if sb.Type != "local" || !reflect.DeepEqual(sb.Command, []string{"sb", "mcp"}) || sb.Environment["STACKBOARD_RUN_ID"] != "42" || sb.Environment["HOOK_BASE_URL"] != "http://h" {
		t.Errorf("stackboard server %+v", sb)
	}
	if web.Type != "remote" || web.URL != "https://x" || web.Headers["A"] != "b" {
		t.Errorf("http server %+v", web)
	}
	if st, _ := os.Stat(cfg); st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v: a server's env can carry tokens", st.Mode())
	}

	var pc map[string]any
	b, _ = os.ReadFile(plugin)
	_ = json.Unmarshal(b, &pc)
	if pc["runId"] != float64(42) || pc["resume"] != "ses_r" || pc["guardOnly"] != nil || !reflect.DeepEqual(pc["mcpServers"], []any{"stackboard", "web"}) ||
		!reflect.DeepEqual(pc["disabledHooks"], []any{"user-prompt"}) {
		t.Errorf("plugin config %s", b)
	}

	// A pane: guard-only, keyed by name, no run.
	_, plugin, _ = WriteRun(Run{Key: "aux-7", HookBaseURL: "http://h", PluginFile: "/p.mjs", ActivityScope: "aux=7", ActivityEvents: []string{"Stop"}})
	b, _ = os.ReadFile(plugin)
	pc = nil
	_ = json.Unmarshal(b, &pc)
	if filepath.Base(filepath.Dir(plugin)) != "aux-7" || pc["guardOnly"] != true || pc["activityScope"] != "aux=7" || pc["runId"] != nil {
		t.Errorf("guard config %s at %s", b, plugin)
	}
}

func TestLaunchArgs(t *testing.T) {
	if LaunchArgs("") != nil || !reflect.DeepEqual(LaunchArgs("ses_x"), []string{"--session", "ses_x"}) {
		t.Error("LaunchArgs")
	}
}
