//go:build conformance

package conformance_test

// The PTY daemon must HAND OFF to a live incumbent, never displace it. The daemon used to unlink the
// socket path unconditionally and trust listen() to fail with EADDRINUSE if a daemon was live; on
// POSIX it does not fail: the incumbent keeps its now-unnamed inode, the newcomer binds the freed
// path, and every session the incumbent holds is stranded. This pins the three startup cases against
// a REAL `stackboard pty-daemon` on a temp socket:
//
//	live incumbent → newcomer exits 0, incumbent still answers `list`
//	stale inode    → (incumbent SIGKILLed) newcomer unlinks it and listens
//	absent         → newcomer listens
//
// The ptyDaemon* helpers below are shared with pty_daemon_ledger_test.go and pty_daemon_retire_test.go.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

// ptyDaemonProc is one `stackboard pty-daemon` with its combined output captured.
type ptyDaemonProc struct {
	cmd  *exec.Cmd
	mu   sync.Mutex
	out  bytes.Buffer
	done chan struct{}
	code int
}

func (d *ptyDaemonProc) Write(p []byte) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.out.Write(p)
}
func (d *ptyDaemonProc) Out() string { d.mu.Lock(); defer d.mu.Unlock(); return d.out.String() }
func (d *ptyDaemonProc) Pid() int    { return d.cmd.Process.Pid }

// Exited reports whether the daemon has exited, and its code.
func (d *ptyDaemonProc) Exited() (bool, int) {
	select {
	case <-d.done:
		return true, d.code
	default:
		return false, 0
	}
}

// Wait is the daemon's exit code, failing t when it outlives timeout.
func (d *ptyDaemonProc) Wait(t *testing.T, timeout time.Duration) int {
	t.Helper()
	select {
	case <-d.done:
		return d.code
	case <-time.After(timeout):
		t.Fatalf("daemon outlived the deadline:\n%s", d.Out())
		return 0
	}
}

// ptyDaemonStart spawns the binary's pty-daemon on sock, its ledger under dir (never ~/.stackboard),
// extra env on top; t's cleanup SIGKILLs it.
func ptyDaemonStart(t *testing.T, dir, sock string, extra ...string) *ptyDaemonProc {
	t.Helper()
	d := &ptyDaemonProc{done: make(chan struct{})}
	d.cmd = exec.Command(H.Bin, "pty-daemon")
	d.cmd.Env = append(os.Environ(),
		"STACKBOARD_PTY_SOCK="+sock,
		"STACKBOARD_DB="+filepath.Join(dir, "db.sqlite"),
		"STACKBOARD_PROCESSES="+filepath.Join(dir, "processes"))
	d.cmd.Env = append(d.cmd.Env, extra...)
	d.cmd.Stdout, d.cmd.Stderr = d, d
	d.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // its sessions die with it
	if err := d.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = d.cmd.Wait()
		d.code = d.cmd.ProcessState.ExitCode()
		close(d.done)
	}()
	t.Cleanup(func() { _ = syscall.Kill(-d.Pid(), syscall.SIGKILL) })
	return d
}

// ptyDaemonAsk sends one request and returns the first reply of type waitFor.
func ptyDaemonAsk(sock string, msg J, waitFor string) (V, error) {
	conn, err := net.DialTimeout("unix", sock, 2*time.Second)
	if err != nil {
		return V{}, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, ok := msg["reqId"]; !ok {
		msg["reqId"] = 1
	}
	b, _ := json.Marshal(msg)
	if _, err := conn.Write(append(b, '\n')); err != nil {
		return V{}, err
	}
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		if v := Parse(sc.Bytes()); v.Get("t").Str() == waitFor {
			return v, nil
		}
	}
	return V{}, sc.Err()
}

// ptyDaemonList is one `list` round-trip; false while nothing answers.
func ptyDaemonList(sock string) (V, bool) {
	v, err := ptyDaemonAsk(sock, J{"t": "list"}, "sessions")
	return v, err == nil && !v.Null()
}

// ptyDaemonClient keeps its socket open and collects every frame the daemon sends.
type ptyDaemonClient struct {
	conn   net.Conn
	mu     sync.Mutex
	frames []V
}

func ptyDaemonDial(t *testing.T, sock string) *ptyDaemonClient {
	t.Helper()
	conn, err := net.DialTimeout("unix", sock, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	c := &ptyDaemonClient{conn: conn}
	t.Cleanup(func() { conn.Close() })
	go func() {
		sc := bufio.NewScanner(conn)
		sc.Buffer(make([]byte, 1<<20), 16<<20)
		for sc.Scan() {
			c.mu.Lock()
			c.frames = append(c.frames, Parse(sc.Bytes()))
			c.mu.Unlock()
		}
	}()
	return c
}

func (c *ptyDaemonClient) Send(msg J) {
	b, _ := json.Marshal(msg)
	_, _ = c.conn.Write(append(b, '\n'))
}

// Frames is a snapshot of every frame so far, as a JSON array.
func (c *ptyDaemonClient) Frames() V {
	c.mu.Lock()
	defer c.mu.Unlock()
	return Of(c.frames)
}

// Index is the position of the first frame matching pred (-1 when none does).
func (c *ptyDaemonClient) Index(pred func(V) bool) int {
	for i, f := range c.Frames().Arr() {
		if pred(f) {
			return i
		}
	}
	return -1
}

func ptyDaemonExists(p string) bool { _, err := os.Stat(p); return err == nil }

func TestPtyDaemonHandoff(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "pty.sock")
	incumbent := ptyDaemonStart(t, dir, sock)
	Until(t, "incumbent to listen", 5*time.Second, func() bool { _, ok := ptyDaemonList(sock); return ok })

	t.Run("a newcomer exits and leaves a live incumbent on the socket", func(t *testing.T) {
		newcomer := ptyDaemonStart(t, dir, sock)
		code := newcomer.Wait(t, 5*time.Second)
		Eq(t, code, 0, "newcomer should exit 0: %s", newcomer.Out())
		Match(t, newcomer.Out(), `already live`)
		exited, _ := incumbent.Exited()
		True(t, !exited, "incumbent must still be alive")
		reply, ok := ptyDaemonList(sock)
		True(t, ok)
		Eq(t, reply.Get("t"), "sessions", "incumbent still answers on the socket")
		NoMatch(t, incumbent.Out(), `EADDRINUSE|server error`)
	})

	t.Run("a stale inode (SIGKILLed incumbent) is unlinked and the newcomer listens", func(t *testing.T) {
		_ = incumbent.cmd.Process.Signal(syscall.SIGKILL)
		incumbent.Wait(t, 5*time.Second)
		True(t, ptyDaemonExists(sock), "SIGKILL leaves the socket file behind")
		next := ptyDaemonStart(t, dir, sock)
		Until(t, "newcomer to take over the stale socket", 5*time.Second, func() bool { _, ok := ptyDaemonList(sock); return ok })
		exited, _ := next.Exited()
		True(t, !exited)
		Match(t, next.Out(), `listening on`)
		_ = next.cmd.Process.Signal(syscall.SIGTERM)
		next.Wait(t, 5*time.Second)
	})

	t.Run("an absent socket is simply bound", func(t *testing.T) {
		True(t, !ptyDaemonExists(sock), "SIGTERM shutdown removed the socket file")
		fresh := ptyDaemonStart(t, dir, sock)
		Until(t, "daemon to listen on an absent path", 5*time.Second, func() bool { _, ok := ptyDaemonList(sock); return ok })
		Match(t, fresh.Out(), `listening on`)
		_ = fresh.cmd.Process.Signal(syscall.SIGTERM)
		fresh.Wait(t, 5*time.Second)
	})
}
