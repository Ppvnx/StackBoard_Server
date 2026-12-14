package daemon

import (
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/platform"
)

// startTestServer runs the daemon's serve loop in-process on a temp socket.
func startTestServer(t *testing.T) string {
	t.Helper()
	// Not t.TempDir(): it embeds the test's name, and a unix socket path caps at 104 bytes on macOS.
	dir, err := os.MkdirTemp("", "sbd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	stop, err := ServeInProcess(sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	return sock
}

func waitFor(t *testing.T, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !fn() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// The client and the daemon end to end: spawn, offsets, write echo, list, replay, resize, kill.
func TestClientDaemonRoundTrip(t *testing.T) {
	sock := startTestServer(t)
	c := NewClient(sock)
	c.spawnDaemon = func() bool { t.Error("the daemon is up; nothing should spawn one"); return true }

	var mu sync.Mutex
	var got strings.Builder
	var next int64
	exited := make(chan Exit, 1)
	fs := false
	h := c.Spawn(5, SpawnSpec{File: "/bin/sh", Args: []string{"-c", "printf READY; exec cat"}, Cwd: os.TempDir(),
		Env: map[string]string{"PATH": os.Getenv("PATH"), "CLAUDECODE": "1"}, Cols: 100, Rows: 30,
		Meta: Meta{TaskID: 9, Cwd: "/w", Fullscreen: &fs}},
		func(d string, off int64) {
			mu.Lock()
			defer mu.Unlock()
			if off != next {
				t.Errorf("offset %d, want contiguous %d", off, next)
			}
			next = off + int64(Len16(d))
			got.WriteString(d)
		}, func(e Exit) { exited <- e })
	text := func() string { mu.Lock(); defer mu.Unlock(); return got.String() }
	waitFor(t, "READY", func() bool { return strings.Contains(text(), "READY") })
	h.Write("héllo😀\n")
	waitFor(t, "the echo", func() bool { return strings.Count(text(), "héllo😀") >= 1 })

	list := c.List()
	if len(list) != 1 || list[0].Key != 5 || list[0].Cols != 100 || list[0].Rows != 30 {
		t.Fatalf("list %+v", list)
	}
	if m := list[0].ParsedMeta(); m == nil || m.TaskID != 9 || m.Cwd != "/w" || m.Fullscreen == nil || *m.Fullscreen {
		t.Fatalf("meta %+v", list[0].ParsedMeta())
	}
	if h.Pid() == 0 {
		t.Fatal("spawned frame carries the pid")
	}
	data, total, alive, err := c.Buffer(5)
	if err != nil || !alive || int64(Len16(data)) != total || !strings.Contains(data, "READY") {
		t.Fatalf("replay %q %d %v %v", data, total, alive, err)
	}
	h.Resize(1, 0) // clamped to 2x1, recorded as sent
	waitFor(t, "the resize", func() bool { l := c.List(); return len(l) == 1 && l[0].Cols == 1 && l[0].Rows == 0 })

	h.Kill("")
	select {
	case e := <-exited:
		if e.Signal != 15 {
			t.Fatalf("exit %+v, want SIGTERM", e)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no exit frame")
	}
	if l := c.List(); len(l) != 0 {
		t.Fatalf("session still listed after exit: %+v", l)
	}
	if _, _, alive, _ := c.Buffer(5); alive {
		t.Fatal("replay of an exited session reports alive")
	}
}

// A duplicate spawn key is ignored; a failed spawn answers exit code 1.
func TestSpawnEdges(t *testing.T) {
	sock := startTestServer(t)
	c := NewClient(sock)
	h := c.Spawn(1, SpawnSpec{File: "/bin/sh", Args: []string{"-c", "exec sleep 30"}, Cwd: os.TempDir(), Env: map[string]string{}}, nil, nil)
	waitFor(t, "spawned", func() bool { return h.Pid() != 0 })
	pid := h.Pid()
	c.Spawn(1, SpawnSpec{File: "/bin/sh", Args: []string{"-c", "exec sleep 30"}, Cwd: os.TempDir()}, nil, nil)
	if l := c.List(); len(l) != 1 || l[0].Pid != pid {
		t.Fatalf("duplicate key must be ignored: %+v", l)
	}
	exited := make(chan Exit, 1)
	c.Spawn(2, SpawnSpec{File: "/no/such/binary", Cwd: os.TempDir()}, nil, func(e Exit) { exited <- e })
	select {
	case e := <-exited:
		if e.ExitCode != 1 {
			t.Fatalf("failed spawn exit %+v", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a failed spawn must answer an exit frame")
	}
}

// A handle the daemon does not hold (its old daemon was killed without exit frames) exits on connect
// and is handed to OnRetired; a held one stays.
func TestReconnectExitsSessionsTheDaemonLost(t *testing.T) {
	sock := startTestServer(t)
	c := NewClient(sock)
	c.spawnDaemon = func() bool { t.Error("the daemon is up; nothing should spawn one"); return true }
	retired := make(chan []int64, 1)
	c.OnRetired(func(keys []int64) { retired <- keys })
	exited := make(chan Exit, 1)
	c.Attach(7, 4242, func(string, int64) {}, func(e Exit) { exited <- e })
	c.Attach(-3, 4243, func(string, int64) {}, func(Exit) {})
	c.List() // connects
	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		t.Fatal("the lost session never exited")
	}
	select {
	case keys := <-retired:
		if len(keys) != 1 || keys[0] != 7 {
			t.Fatalf("retired %v, want [7] (aux panes are not resumed)", keys)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("OnRetired not called")
	}
}

// A spawn that is a fresh client's first frame races the reconcile its connect starts: the handle
// is registered before the daemon holds the session, and must not be exited as lost.
func TestReconcileSparesASpawnInFlight(t *testing.T) {
	sock := startTestServer(t)
	for i := range 40 {
		c := NewClient(sock)
		c.spawnDaemon = func() bool { return true }
		var mu sync.Mutex
		ready := false
		exited := make(chan Exit, 1)
		c.Spawn(int64(i+1), SpawnSpec{File: "/bin/sh", Args: []string{"-c", "printf READY; exec cat"}, Cwd: os.TempDir(), Env: map[string]string{}},
			func(d string, _ int64) { mu.Lock(); ready = ready || strings.Contains(d, "READY"); mu.Unlock() },
			func(e Exit) { exited <- e })
		waitFor(t, "READY or an exit", func() bool { mu.Lock(); defer mu.Unlock(); return ready || len(exited) > 0 })
		c.List() // reconcile's list went out before this one, so its answer is in by now
		select {
		case e := <-exited:
			t.Fatalf("spawn %d was exited as lost: %+v", i+1, e)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// A spawn refused (a dead login session) is asked again next cycle, not latched: one probe that
// failed must not leave a live host with no daemon until it restarts.
func TestRefusedSpawnIsRetried(t *testing.T) {
	dir, err := os.MkdirTemp("", "sbd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	c := NewClient(filepath.Join(dir, "none.sock"))
	var mu sync.Mutex
	asked := 0
	c.spawnDaemon = func() bool { mu.Lock(); asked++; mu.Unlock(); return false }
	c.ensure()
	waitFor(t, "a second spawn attempt", func() bool { mu.Lock(); defer mu.Unlock(); return asked >= 2 })
}

// A daemon born into a dead login session is retired by a host in a live one, never adopted: its runs
// exit into OnRetired once a fresh daemon is up (2026-12-14: a host adopted one and every run it
// started had no DNS for hours).
func TestALiveHostRetiresADaemonBornDead(t *testing.T) {
	if !platform.LoginSessionAlive(runtime.GOOS) {
		t.Skip("this test's own login session has ended")
	}
	dir, err := os.MkdirTemp("", "sbd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	exited := make(chan int, 1)
	dead := &server{sock: sock, sessions: map[int64]*session{}, clients: map[*outbox]bool{}, listener: ln,
		exit: func(code int) { // what a real exit does to its connections
			mu.Lock()
			for _, c := range conns {
				c.Close()
			}
			mu.Unlock()
			exited <- code
		}}
	dead.bornDead.Store(true)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()
			go dead.serveConn(conn)
		}
	}()
	t.Cleanup(func() { dead.signalAll(syscall.SIGKILL) })
	key := int64(7)
	dead.spawn(&msg{T: "spawn", Key: &key, File: "/bin/sh", Args: []string{"-c", "exec sleep 60"}, Cwd: os.TempDir()})

	c := NewClient(sock)
	c.spawnDaemon = func() bool {
		stop, err := ServeInProcess(sock)
		if err == nil {
			t.Cleanup(stop)
		}
		return err == nil
	}
	retired := make(chan []int64, 1)
	c.OnRetired(func(keys []int64) { retired <- keys })
	c.ensure()
	select {
	case code := <-exited:
		if code != 0 {
			t.Fatalf("the dead daemon exited %d", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the daemon born dead was adopted, not retired")
	}
	select {
	case keys := <-retired:
		if len(keys) != 1 || keys[0] != 7 {
			t.Fatalf("retired %v, want [7]", keys)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("OnRetired not called once a fresh daemon was up")
	}
	if got := c.List(); len(got) != 0 {
		t.Fatalf("the fresh daemon holds %v", got)
	}
}
