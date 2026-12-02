//go:build conformance

package conformance_test

// The PTY daemon keeps its row in the process ledger current — on listen, on every spawn and exit,
// and gone on shutdown — and names itself on `list`, which is how a host tells the daemon it is
// connected to from a stray. Against a REAL daemon on a temp socket, its ledger in a temp dir.

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

func TestPtyDaemonLedger(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "pty.sock")
	daemon := ptyDaemonStart(t, dir, sock)
	rowPath := filepath.Join(dir, "processes", fmt.Sprintf("pty_daemon-%d.json", daemon.Pid()))
	row := func() V { b, _ := os.ReadFile(rowPath); return Parse(b) }

	t.Run("registers on listen, names itself on `list`", func(t *testing.T) {
		var reply V
		Until(t, "the daemon to listen", 5*time.Second, func() bool { var ok bool; reply, ok = ptyDaemonList(sock); return ok })
		Eq(t, reply.Get("pid"), daemon.Pid(), "`list` carries the daemon's own pid")
		Until(t, "the ledger row", 5*time.Second, func() bool { return ptyDaemonExists(rowPath) })
		r := row()
		Eq(t, r.Get("kind"), "pty_daemon")
		Eq(t, r.Get("pid"), daemon.Pid())
		Eq(t, r.Get("sock"), sock)
		Eq(t, r.Get("sessions"), A{})
		Eq(t, r.Get("started_at").Type(), "number")
	})

	t.Run("a spawn and an exit each rewrite the row's sessions", func(t *testing.T) {
		spawned, err := ptyDaemonAsk(sock, J{
			"t": "spawn", "key": 7, "file": "cat", "args": A{}, "cwd": dir, "env": J{"PATH": os.Getenv("PATH")},
			"cols": 80, "rows": 24, "meta": J{"taskId": 42, "cwd": dir},
		}, "spawned")
		True(t, err == nil, "spawn: %v", err)
		Eq(t, spawned.Get("key"), 7)
		Until(t, "the session on the ledger", 5*time.Second, func() bool { return row().Get("sessions").Len() == 1 })
		s := row().Get("sessions", 0)
		Eq(t, s.Get("key"), 7)
		Eq(t, s.Get("pid"), spawned.Get("pid"))
		Eq(t, s.Get("task_id"), 42)
		Eq(t, s.Get("cwd"), dir)
		_, err = ptyDaemonAsk(sock, J{"t": "kill", "key": 7}, "exit")
		True(t, err == nil, "kill: %v", err)
		Until(t, "the session off the ledger", 5*time.Second, func() bool { return row().Get("sessions").Len() == 0 })
	})

	t.Run("unregisters on SIGTERM", func(t *testing.T) {
		_ = daemon.cmd.Process.Signal(syscall.SIGTERM)
		daemon.Wait(t, 5*time.Second)
		True(t, !ptyDaemonExists(rowPath), "row removed on shutdown")
	})
}
