package pty

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// start(): the task's workspaces, launcher and resume key become the argv, env and run of a managed
// Claude session (the launcher prints its argv, so the assertions read what the PTY was handed).
func TestStartBuildsTheClaudeSession(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home) // folder trust writes ~/.claude.json
	t.Setenv("STACKBOARD_DB", filepath.Join(home, "db.sqlite"))
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"projects":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	r := newRig(t)
	var raw map[string]any
	if err := json.Unmarshal(settings.Stringify(r.store.Get().Doc(), ""), &raw); err != nil {
		t.Fatal(err)
	}
	launchers := append(raw["launchers"].([]any), map[string]any{"name": "echo-argv", "provider": "claude-sub",
		"cmd": `sh -c 'echo "ARGV $*"; echo "RUN=$STACKBOARD_RUN_ID NE=${NODE_ENV:-none}"; exec cat' argv`},
		map[string]any{"name": "agent-argv", "provider": "claude-sub", "cmd": `sh -c 'echo "AGENT NE=x"; exec cat'`})
	patch, _ := json.Marshal(map[string]any{"launchers": launchers})
	if _, err := r.store.Patch(patch); err != nil {
		t.Fatal(err)
	}
	primary, second := t.TempDir(), t.TempDir()
	for _, q := range []string{
		`INSERT INTO repo (id, name, path) VALUES (1, 'a', '` + primary + `'), (2, 'b', '` + second + `')`,
		`INSERT INTO workspace (task_id, repo_id, use_worktree, is_primary) VALUES (1, 2, 0, 0), (1, 1, 0, 1)`,
		`UPDATE task SET launcher_name = 'echo-argv' WHERE id = 1`,
	} {
		if _, err := r.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("NODE_ENV", "production")
	m := r.manager(Deps{Start: StartDeps{HooksFile: func(agents.EffectiveLauncher, settings.Settings, int64, string) string { return "/hooks.json" }}})

	// The agent's launcher (its role's) is only a default: the task's own pick wins.
	run, err := m.Start(1, StartOpts{ResumeTitle: "no-such-session", LauncherName: "agent-argv"})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the argv echo", func() bool { return strings.Contains(r.out(run), "NE=") })
	out := r.out(run)
	for _, want := range []string{"--settings /hooks.json --mcp-config", "--add-dir " + second, "RUN=" + itoa(run), "NE=none"} {
		if !strings.Contains(out, want) {
			t.Errorf("session output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "--resume") {
		t.Error("an unknown title must start fresh, not --resume (it pops a picker)")
	}
	// The unknown title is re-owned: a fresh session fenced until SessionStart renames it.
	if st := m.GetBufferState(run); !st.InputLocked || m.TakePendingAutoRename(run) != "no-such-session" {
		t.Fatalf("fresh start fences for the rename: %+v", st)
	}
	var last string
	_ = r.db.QueryRow(`SELECT last_launched_with FROM task WHERE id = 1`).Scan(&last)
	if last != "echo-argv" {
		t.Fatalf("last_launched_with %q", last)
	}
	trust, _ := os.ReadFile(filepath.Join(home, ".claude.json"))
	if !strings.Contains(string(trust), primary) || !strings.Contains(string(trust), `"hasTrustDialogAccepted": true`) {
		t.Fatalf("folder trust not seeded: %s", trust)
	}

	// Restart resumes the task's own session by default (Relaunch defaults to start()). Seed a
	// transcript so the resume decision says "resume".
	pool := PoolDirForCwd(primary)
	_ = os.MkdirAll(pool, 0o755)
	_ = os.WriteFile(filepath.Join(pool, "11111111-2222-4333-8444-555555555555.jsonl"), []byte("{}\n"), 0o600)
	_, _ = r.db.Exec(`UPDATE task SET claude_session_id = '11111111-2222-4333-8444-555555555555' WHERE id = 1`)
	next, err := m.Restart(run, "")
	if err != nil || next == 0 {
		t.Fatalf("restart %d %v", next, err)
	}
	waitUntil(t, "the resumed argv", func() bool { return strings.Contains(r.out(next), "NE=") })
	if !strings.Contains(r.out(next), "--resume 11111111-2222-4333-8444-555555555555") {
		t.Fatalf("restart resumes: %s", r.out(next))
	}
	m.Stop(next, StopOpts{Silent: true})
	waitUntil(t, "the exit", func() bool { return !m.Alive(next) })
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }
