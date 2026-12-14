//go:build conformance

package conformance_test

// The PTY daemon must RETIRE when the macOS login session it was born in dies under it — and stay up
// when it was born into a dead one. 2026-10-19: a daemon from Oct 5 outlived its login session; every
// child it spawned from then on got getpwuid → NULL, no DNS and a dead keychain, so every task
// session failed at `git push`/`gh` while the board looked healthy. The probe is `id -un`; here a
// fake `id` on PATH answers a name until a flag file appears, then the bare uid.
//
//	alive, then dead → `retire` frame, an `exit` frame per session, exit 0
//	dead from birth  → keeps serving (a respawn would be born dead too) and lists itself loginDead, so a
//	                   host in a live session retires it instead of adopting it; arms later

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

func TestPtyDaemonRetire(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the login-session probe exists on macOS only")
	}
	dir := t.TempDir()
	bin, dead := filepath.Join(dir, "bin"), filepath.Join(dir, "dead")
	_ = os.Mkdir(bin, 0o755)
	_ = os.WriteFile(filepath.Join(bin, "id"), []byte(fmt.Sprintf("#!/bin/sh\nif [ -e %q ]; then echo 502; exit 1; fi\necho tester\n", dead)), 0o755)
	start := func(t *testing.T, sock string) *ptyDaemonProc {
		return ptyDaemonStart(t, dir, filepath.Join(dir, sock), "PATH="+bin+":"+os.Getenv("PATH"), "STACKBOARD_LOGIN_PROBE_MS=40")
	}
	spawn := func(key int, script string) J {
		return J{"t": "spawn", "key": key, "file": "/bin/sh", "args": A{"-c", script}, "cwd": os.TempDir(),
			"env": J{"PATH": os.Getenv("PATH"), "HOME": os.Getenv("HOME")}, "cols": 80, "rows": 24, "meta": nil}
	}
	isFrame := func(kind string, key int) func(V) bool {
		return func(f V) bool { return f.Get("t").Str() == kind && (key < 0 || f.Get("key").Is(key)) }
	}
	outMatches := func(d *ptyDaemonProc, re string) func() bool {
		return func() bool { return regexp.MustCompile(re).MatchString(d.Out()) }
	}

	t.Run("a daemon whose login session dies retires: retire frame, exit per session, exit 0", func(t *testing.T) {
		sock := filepath.Join(dir, "a.sock")
		daemon := start(t, "a.sock")
		Until(t, "daemon listening", 5*time.Second, func() bool { return ptyDaemonExists(sock) })
		c := ptyDaemonDial(t, sock)
		c.Send(spawn(7, "sleep 60"))
		Until(t, "spawned frame", 5*time.Second, func() bool { return c.Index(isFrame("spawned", 7)) >= 0 })
		// The watchdog only acts on a session it SAW alive — wait for that, don't guess a sleep.
		Until(t, "first healthy probe", 5*time.Second, outMatches(daemon, `watchdog armed`))
		_ = os.WriteFile(dead, nil, 0o644)
		defer os.Remove(dead)
		Eq(t, daemon.Wait(t, 8*time.Second), 0, daemon.Out())
		Match(t, daemon.Out(), `retiring: login session ended`)
		Until(t, "the frames to drain", 2*time.Second, func() bool { return c.Index(isFrame("exit", 7)) >= 0 })
		ri, ei := c.Index(isFrame("retire", -1)), c.Index(isFrame("exit", 7))
		True(t, ri >= 0, "no retire frame in %s", c.Frames())
		Eq(t, c.Frames().Get(ri, "reason"), "login session ended")
		True(t, ri < ei, "retire is announced before the sessions go")
		True(t, !ptyDaemonExists(sock), "socket unlinked so the client respawns rather than reconnects")
	})

	t.Run("a session that traps SIGTERM is SIGKILLed after the grace — its exit frame still goes out", func(t *testing.T) {
		sock := filepath.Join(dir, "c.sock")
		daemon := start(t, "c.sock")
		Until(t, "daemon listening", 5*time.Second, func() bool { return ptyDaemonExists(sock) })
		c := ptyDaemonDial(t, sock)
		// What Claude Code's TUI does for longer than the grace: without its exit frame the host kept the
		// run live — a frozen terminal that ate keystrokes, with no Resume and no notification.
		c.Send(spawn(9, `trap "" TERM; exec sleep 60`))
		Until(t, "spawned frame", 5*time.Second, func() bool { return c.Index(isFrame("spawned", 9)) >= 0 })
		Until(t, "first healthy probe", 5*time.Second, outMatches(daemon, `watchdog armed`))
		_ = os.WriteFile(dead, nil, 0o644)
		defer os.Remove(dead)
		Eq(t, daemon.Wait(t, 10*time.Second), 0, daemon.Out())
		Match(t, daemon.Out(), `1 session\(s\) ignored SIGTERM — SIGKILL`)
		Until(t, "the frames to drain", 2*time.Second, func() bool { return c.Index(isFrame("exit", 9)) >= 0 })
		exit := c.Frames().Get(c.Index(isFrame("exit", 9)))
		True(t, exit.Get("signal").Is(9) || exit.Get("exitCode").Is(137), "not reported as a kill: %s", exit)
	})

	t.Run("a daemon born into a dead login session stays up and says so once", func(t *testing.T) {
		_ = os.WriteFile(dead, nil, 0o644)
		sock := filepath.Join(dir, "b.sock")
		daemon := start(t, "b.sock")
		Until(t, "daemon listening", 5*time.Second, func() bool { return ptyDaemonExists(sock) })
		Until(t, "the start-probe notice", 5*time.Second, outMatches(daemon, `probe failing since start`))
		// This one has to be a sleep: "says so ONCE" is a claim about what does not happen next.
		time.Sleep(300 * time.Millisecond) // ≥ 7 more probe ticks — far past three strikes
		exited, _ := daemon.Exited()
		True(t, !exited, daemon.Out())
		Eq(t, strings.Count(daemon.Out(), "probe failing since start"), 1, daemon.Out())
		reply, ok := ptyDaemonList(sock)
		True(t, ok, "list reply")
		Eq(t, reply.Get("pid"), daemon.Pid())
		True(t, reply.Get("loginDead").Is(true), "a daemon born dead must say so: %s", reply)
		// ...and keeps probing: the watchdog arms as soon as the session reads alive.
		_ = os.Remove(dead)
		Until(t, "late arming", 5*time.Second, outMatches(daemon, `watchdog armed`))
		reply, _ = ptyDaemonList(sock)
		True(t, reply.Get("loginDead").Null(), "armed, it is no longer born dead: %s", reply)
	})
}
