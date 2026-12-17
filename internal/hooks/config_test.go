package hooks

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// testdata/ts-golden.json is the TypeScript host's own output (lib/hooks.ts filterHooksConfig,
// describeHooks and the resolve*HooksConfigPath writers; lib/platform/hooks.mjs resolveHooksConfig),
// produced by running it on the committed files. TS's exec form runs `node <hooks>/post-hook.mjs`;
// the Go host's is `<exe> hook post` — the one intended difference, mapped by toGoExec.
type tsGolden struct {
	Config map[string]json.RawMessage `json:"config"`
	Files  map[string]string          `json:"files"`
}

func loadGolden(t *testing.T) tsGolden {
	t.Helper()
	b, err := os.ReadFile("testdata/ts-golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var g tsGolden
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	return g
}

// toGoExec rewrites TS's `node …/post-hook.mjs <template> [--retry-refused]` and `node
// …/statusline-command.mjs` entries into the Go binary's `/EXE hook post …` and `/EXE hook statusline`.
func toGoExec(t *testing.T, text string) string {
	t.Helper()
	v, err := settings.Parse([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	var walk func(any)
	walk = func(v any) {
		switch x := v.(type) {
		case *settings.Obj:
			if args, ok := x.Get("args").([]any); ok && x.Get("command") == "node" && len(args) > 0 {
				switch a0, _ := args[0].(string); {
				case strings.HasSuffix(a0, "/post-hook.mjs"):
					x.Set("command", "/EXE").Set("args", append([]any{"hook", "post"}, args[1:]...))
				case strings.HasSuffix(a0, "/statusline-command.mjs"):
					x.Set("command", "/EXE").Set("args", []any{"hook", "statusline"})
				}
			}
			for _, k := range x.Keys() {
				walk(x.Get(k))
			}
		case []any:
			for _, e := range x {
				walk(e)
			}
		}
	}
	walk(v)
	return string(settings.Stringify(v, "  "))
}

var families = []string{FamilyTask, FamilyChat, FamilyAux}

func TestFilterMatchesTS(t *testing.T) {
	g := loadGolden(t)
	for _, f := range families {
		var c struct {
			Filtered [][2]json.RawMessage `json:"filtered"`
		}
		if err := json.Unmarshal(g.Config[f], &c); err != nil {
			t.Fatal(err)
		}
		for _, pair := range c.Filtered {
			var ids []string
			var want string
			_ = json.Unmarshal(pair[0], &ids)
			_ = json.Unmarshal(pair[1], &want)
			set := map[string]bool{}
			for _, id := range ids {
				set[id] = true
			}
			cfg, err := parseConfig(Base(f))
			if err != nil {
				t.Fatal(err)
			}
			if got := string(settings.Stringify(FilterConfig(cfg, set), "  ")); got != want {
				t.Errorf("%s disabled %v:\ngot  %s\nwant %s", f, ids, got, want)
			}
		}
	}
}

func TestEmptyFilterIsTheCommittedFile(t *testing.T) {
	for _, f := range families {
		cfg, _ := parseConfig(Base(f))
		if got := string(settings.Stringify(FilterConfig(cfg, nil), "  ")) + "\n"; got != string(Base(f)) {
			t.Errorf("%s: a no-op filter changed the file", f)
		}
	}
}

func TestResolveMatchesTS(t *testing.T) {
	g := loadGolden(t)
	for _, f := range families {
		var c struct{ Darwin, Win32 string }
		if err := json.Unmarshal(g.Config[f], &c); err != nil {
			t.Fatal(err)
		}
		for goos, want := range map[string]string{"darwin": c.Darwin, "windows": c.Win32} {
			cfg, _ := parseConfig(Base(f))
			got := string(settings.Stringify(ResolveConfig(goos, cfg, "/EXE"), "  "))
			if want := toGoExec(t, want); got != want {
				t.Errorf("%s on %s:\ngot  %s\nwant %s", f, goos, got, want)
			}
		}
	}
}

// Off Windows only PreToolUse changes, every report survives on Windows, and nothing there needs a
// shell (the platform/hooks.test.mjs tripwires).
func TestResolveTripwires(t *testing.T) {
	for _, f := range families {
		cfg, _ := parseConfig(Base(f))
		darwin := string(settings.Stringify(ResolveConfig("darwin", cfg, "/EXE"), ""))
		if strings.Contains(darwin, "PreToolUse?") && strings.Count(darwin, `"/EXE"`) == 0 {
			t.Errorf("%s: PreToolUse is not in exec form", f)
		}
		win := string(settings.Stringify(ResolveConfig("windows", cfg, "/EXE"), ""))
		for _, bad := range []string{"bash ", "cat |", "|| true"} {
			if strings.Contains(win, bad) {
				t.Errorf("%s on windows still runs %q", f, bad)
			}
		}
		if n, m := strings.Count(string(Base(f)), "$HOOK_BASE_URL/api/"), strings.Count(win, "$HOOK_BASE_URL/api/"); n != m {
			t.Errorf("%s on windows dropped a report: %d of %d", f, m, n)
		}
	}
}

func testSettings(t *testing.T, doc string) settings.Settings {
	t.Helper()
	p := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(p, []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := settings.Open(p, settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return st.Get()
}

func TestSettingsFilesMatchTS(t *testing.T) {
	g := loadGolden(t)
	dir := t.TempDir()
	w := &Writer{Dir: dir, Exe: "/EXE", HooksDir: "/HOOKS", GOOS: "darwin"}
	reset := settings.NewObj("CLAUDE_CODE_USE_BEDROCK", "", "ANTHROPIC_MODEL", "x")
	s1 := testSettings(t, `{"disabled_hooks":["subagent-stop","status-line"],"theme":"dark","token_saving":{"clear_context_on_plan_accept":true,"auto_continue_at_usage_limit":false,"cross_session_messaging":true}}`)
	s2 := testSettings(t, `{"disabled_hooks":[],"theme":"light","token_saving":{"clear_context_on_plan_accept":false,"auto_continue_at_usage_limit":true,"cross_session_messaging":true}}`)
	cases := []struct{ name, path string }{
		{"session_noidle", w.Session(s1, reset, false)},
		{"session_idle", w.Session(s2, nil, true)},
		{"chat", w.Family("chat", testSettings(t, `{"theme":"dark","token_saving":{"clear_context_on_plan_accept":false,"auto_continue_at_usage_limit":true,"cross_session_messaging":true}}`), nil)},
	}
	for _, c := range cases {
		if filepath.Dir(c.path) != dir {
			t.Fatalf("%s written to %q, not beside the DB", c.name, c.path)
		}
		got, _ := os.ReadFile(c.path)
		if want := toGoExec(t, g.Files[c.name]); string(got) != want {
			t.Errorf("%s:\ngot  %s\nwant %s", c.name, got, want)
		}
	}
	if a, b := cases[0].path, cases[1].path; a == b {
		t.Error("idle and no-idle task files share a path: concurrent spawns would race")
	}
}

// Cross-session messaging off (the default) refuses every peer message and denies ListAgents; on
// leaves both to the user's own Claude settings (the TS goldens above run with it on).
func TestCrossSessionMessaging(t *testing.T) {
	w := &Writer{Dir: t.TempDir(), Exe: "/EXE", HooksDir: "/HOOKS", GOOS: "darwin"}
	for _, on := range []bool{false, true} {
		doc := `{}`
		if on {
			doc = `{"token_saving":{"cross_session_messaging":true}}`
		}
		b, _ := os.ReadFile(w.Family("chat", testSettings(t, doc), nil))
		var got map[string]any
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatal(err)
		}
		inbound, deny := got["crossSessionInbound"], mustJSON(got["permissions"])
		if on && (inbound != nil || deny != "null") {
			t.Errorf("on: want both keys unset, got %v %s", inbound, deny)
		}
		if !on && (inbound != "refuse" || deny != `{"deny":["ListAgents"]}`) {
			t.Errorf("off: got %v %s", inbound, deny)
		}
	}
}

func TestDescribeMatchesTS(t *testing.T) {
	g := loadGolden(t)
	var want []map[string]any
	var raw string
	_ = json.Unmarshal(g.Config["describe"], &raw)
	if err := json.Unmarshal([]byte(raw), &want); err != nil {
		t.Fatal(err)
	}
	for _, m := range want {
		delete(m, "commandIncludes") // the v2 schema strips it
	}
	got, _ := json.Marshal(Describe(testSettings(t, `{"disabled_hooks":["status-line","subagent-stop"]}`)))
	var gotV []map[string]any
	_ = json.Unmarshal(got, &gotV)
	if a, b := mustJSON(gotV), mustJSON(want); a != b {
		t.Errorf("describe:\ngot  %s\nwant %s", a, b)
	}
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestBuildResetEnv(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	l := agents.EffectiveLauncher{ResetLocalEnv: true, Env: map[string]string{"ANTHROPIC_MODEL": "opus"}}
	if BuildResetEnv(l) != nil {
		t.Error("no ~/.claude/settings.json: nothing to reset")
	}
	_ = os.MkdirAll(filepath.Join(home, ".claude"), 0o755)
	_ = os.WriteFile(filepath.Join(home, ".claude", "settings.json"),
		[]byte(`{"env":{"CLAUDE_CODE_USE_BEDROCK":"1","ANTHROPIC_MODEL":"haiku"}}`), 0o644)
	got := string(settings.Stringify(BuildResetEnv(l), ""))
	if want := `{"CLAUDE_CODE_USE_BEDROCK":"","ANTHROPIC_MODEL":"opus"}`; got != want {
		t.Errorf("reset env %s, want %s (user keys blanked unless the launcher sets them, in order)", got, want)
	}
	l.ResetLocalEnv = false
	if BuildResetEnv(l) != nil {
		t.Error("reset_local_env off: the user-scope env stands")
	}
	// Agent teams are off in every --settings env, spread LAST.
	env := string(settings.Stringify(SessionEnvOverrides(settings.NewObj(agentTeamsOff, "1", "X", "y"), nil), ""))
	if env != `{"CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS":"0","X":"y"}` {
		t.Errorf("env %s", env)
	}
}

// A write failure falls back to the committed copy, never to a session without hooks.
func TestWriteFailureFallsBack(t *testing.T) {
	hooksDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(hooksDir, "settings.json"), Base(FamilyTask), 0o644)
	blocker := filepath.Join(t.TempDir(), "file")
	_ = os.WriteFile(blocker, nil, 0o644)
	w := &Writer{Dir: filepath.Join(blocker, "sub"), Exe: "/EXE", HooksDir: hooksDir, GOOS: "darwin"}
	if got := w.Session(testSettings(t, `{}`), nil, true); got != filepath.Join(hooksDir, "settings.json") {
		t.Errorf("fallback %q", got)
	}
}
