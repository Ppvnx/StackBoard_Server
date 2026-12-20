package chat

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/daemon"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
)

// A chat lives on the daemon, so a new host (a restart, an upgrade) re-attaches the SAME process
// under the same id; a row the daemon no longer holds is dropped.
func TestChatSurvivesAHostRestart(t *testing.T) {
	dir, err := os.MkdirTemp("", "sbc") // a unix socket path caps at 104 bytes on macOS
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	stop, err := daemon.ServeInProcess(sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)

	m, _, repo := rig(t, `sh -c 'echo "CHAT=$STACKBOARD_CHAT_ID"; exec cat' argv`)
	m.d.Daemon = daemon.NewClient(sock)
	s, err := m.Start(&repo, Opts{})
	if err != nil {
		t.Fatal(err)
	}
	out := func(m *Manager) string { d, _ := m.get(s.id).local.State(); return d }
	waitFor(t, "the chat's output", func() bool { return strings.Contains(out(m), "CHAT=1") })
	m.SetClaudeSessionID(s.id, "conv-1")
	m.exec(`INSERT INTO chat_session (cwd) VALUES ('/nowhere')`) // a chat whose PTY the daemon lost

	// The new host: its own manager and daemon connection, the same DB.
	m2 := New(Deps{DB: m.d.DB, Bus: m.d.Bus, Settings: m.d.Settings, Daemon: daemon.NewClient(sock)})
	m2.HoldForReattach()
	m2.ReattachAll()
	if l := m2.List(); len(l) != 1 || l[0].ID != s.id || l[0].ClaudeSessionID == nil || *l[0].ClaudeSessionID != "conv-1" {
		t.Fatalf("re-attached: %+v", l)
	}
	if !strings.Contains(out(m2), "CHAT=1") {
		t.Fatalf("the replay is seeded from the daemon: %q", out(m2))
	}
	m2.WriteTo(s.id, "still-here\n")
	waitFor(t, "the same process answering", func() bool { return strings.Contains(out(m2), "still-here") })
	var n int
	_ = m.d.DB.QueryRow(`SELECT COUNT(*) FROM chat_session`).Scan(&n)
	if n != 1 {
		t.Fatalf("the lost chat's row is dropped: %d rows", n)
	}
	if next, _ := m2.Start(&repo, Opts{}); next.id <= s.id+1 {
		t.Fatalf("an id is never reused: %d after %d and a dropped one", next.id, s.id)
	}
}

// The daemon died under an agent chat (a reboot): it starts again on the launcher it ran on,
// resuming its conversation, never on whatever its agent resolves to today.
func TestAgentChatRestartsOnItsLauncherAfterTheDaemonDied(t *testing.T) {
	dir, err := os.MkdirTemp("", "sbc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	stop, err := daemon.ServeInProcess(sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)

	m, _, _ := rig(t, `sh -c 'echo "ARGV $*"; exec cat' argv`)
	m.d.Daemon = daemon.NewClient(sock)
	m.ensureTable()
	m.exec(`INSERT INTO chat_session (cwd, agent, launcher_name, kind, claude_session_id) VALUES ('/gone', 'bbot', 'echo', 'claude', 'conv-9')`)
	pool := pty.PoolDirForCwd(agentChatCwd("bbot"))
	_ = os.MkdirAll(pool, 0o755)
	_ = os.WriteFile(filepath.Join(pool, "conv-9.jsonl"), []byte("{}\n"), 0o600)

	m.HoldForReattach()
	m.ReattachAll()
	l := m.List()
	if len(l) != 1 || l[0].Agent == nil || *l[0].Agent != "bbot" || l[0].LauncherName != "echo" {
		t.Fatalf("restarted: %+v", l)
	}
	waitFor(t, "the resume", func() bool { d, _ := m.get(l[0].ID).local.State(); return strings.Contains(d, "--resume conv-9") })
}
