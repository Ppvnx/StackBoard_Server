package daemon

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/platform"
)

// Client is the host's ONE connection to the PTY daemon (lib/pty_daemon.ts): it spawns the daemon
// when nothing listens, reconnects with backoff, queues frames while disconnected, routes data/exit
// frames to per-key handles and matches list/replay replies by reqId. Managed runs (positive keys)
// and aux panes (negative keys) share it.
type Client struct {
	sock string

	mu        sync.Mutex
	out       *outbox // nil while disconnected
	queue     [][]byte
	pending   map[int64]chan *msg
	reqSeq    int64
	handlers  map[int64]*Remote
	retiring  bool
	retired   []int64
	onRetired func([]int64)
	started   bool

	// spawnDaemon starts a daemon, false when it did not (swapped by tests).
	spawnDaemon func() bool
}

// NewClient returns a client for the daemon at sock (paths.PtySock()). Nothing connects until first use.
func NewClient(sock string) *Client {
	c := &Client{sock: sock, pending: map[int64]chan *msg{}, handlers: map[int64]*Remote{}}
	warned := false // only ever called from loop's goroutine
	c.spawnDaemon = func() bool {
		// A daemon born into a dead login session stays up holding sessions that cannot resolve
		// users, DNS or the keychain — and the live host that replaces this one would adopt it. Spawn
		// none; the loop asks again next cycle. ponytail: a probe per ≤2 s backoff while dead, which
		// lasts until the desktop app replaces this host (the supervisor's ledger row says when).
		if !platform.LoginSessionAlive(runtime.GOOS) {
			if !warned {
				log.Printf("[pty-daemon-client] login session has ended — not spawning a PTY daemon into it")
			}
			warned = true
			return false
		}
		warned = false
		SpawnDaemon(sock)
		return true
	}
	return c
}

// OnRetired registers what happens to the runs a daemon retire dropped, called once the replacement
// daemon is connected (so a resume has somewhere to spawn). One handler.
func (c *Client) OnRetired(fn func(keys []int64)) {
	c.mu.Lock()
	c.onRetired = fn
	c.mu.Unlock()
}

// SpawnDaemon starts `<this binary> pty-daemon` detached, in its own session, logging to
// <logs>/pty-daemon.log.
func SpawnDaemon(sock string) {
	exe, err := os.Executable()
	if err != nil {
		log.Printf("[pty-daemon-client] failed to spawn daemon: %v", err)
		return
	}
	if strings.HasSuffix(exe, ".test") || strings.HasSuffix(exe, ".test.exe") {
		// A `go test` binary given "pty-daemon" would run its whole suite again, recursively.
		log.Printf("[pty-daemon-client] not spawning a daemon from a test binary")
		return
	}
	cmd := exec.Command(exe, "pty-daemon")
	cmd.Env = append(os.Environ(), "STACKBOARD_PTY_SOCK="+sock)
	if dir := paths.Logs(paths.Root()); os.MkdirAll(dir, 0o755) == nil {
		if f, err := os.OpenFile(filepath.Join(dir, "pty-daemon.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
			cmd.Stdout, cmd.Stderr = f, f
			defer f.Close()
		}
	}
	detach(cmd)
	if err := cmd.Start(); err != nil {
		log.Printf("[pty-daemon-client] failed to spawn daemon: %v", err)
		return
	}
	log.Printf("[pty-daemon-client] spawned daemon (pid %d)", cmd.Process.Pid)
	_ = cmd.Process.Release()
}

func (c *Client) ensure() {
	c.mu.Lock()
	if !c.started {
		c.started = true
		go c.loop()
	}
	c.mu.Unlock()
}

func (c *Client) loop() {
	backoff := 100 * time.Millisecond
	spawned := false
	for {
		conn, err := net.Dial("unix", c.sock)
		if err != nil {
			// Nothing listening — bring the daemon up, once per backoff cycle.
			if (errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ENOENT)) && !spawned {
				spawned = c.spawnDaemon()
			}
			time.Sleep(backoff)
			backoff = min(backoff*2, 2*time.Second)
			continue
		}
		backoff, spawned = 100*time.Millisecond, false
		r := bufio.NewReaderSize(conn, 256*1024)
		if !c.adoptable(conn, r) {
			conn.Close()
			continue
		}
		out := newOutbox(conn)
		c.mu.Lock()
		c.out = out
		for _, b := range c.queue {
			out.send(b)
		}
		c.queue = nil
		var retired []int64
		var fn func([]int64)
		if len(c.retired) > 0 {
			retired, c.retired, fn = c.retired, nil, c.onRetired
		}
		c.mu.Unlock()
		if fn != nil {
			go fn(retired)
		}
		go c.reconcile()
		for {
			line, err := r.ReadBytes('\n')
			if len(line) > 1 {
				var m msg
				if json.Unmarshal(line, &m) == nil {
					c.dispatch(&m)
				}
			}
			if err != nil {
				break
			}
		}
		out.close()
		conn.Close()
		c.mu.Lock()
		c.out = nil
		c.retiring = false
		c.mu.Unlock()
		time.Sleep(backoff)
		backoff = min(backoff*2, 2*time.Second)
	}
}

// adoptable says whether this host may adopt the daemon on conn. A daemon born into a dead login
// session (spawned by a host stranded in one, or by a build from before NewClient refused to) holds
// sessions that cannot resolve users, DNS or the keychain, and it outlives that host: 2026-12-14, a
// fresh host adopted one and every run it started was offline for hours. A host in a LIVE session has
// it retire instead; the retire and exit frames are dispatched like any retire's, so OnRetired resumes
// those runs in the daemon this host spawns next. Runs before the queue is flushed: nothing queued
// reaches the dying daemon.
func (c *Client) adoptable(conn net.Conn, r *bufio.Reader) bool {
	if !platform.LoginSessionAlive(runtime.GOOS) {
		return true // a respawn would be born dead too; the desktop app replaces this host
	}
	defer conn.SetDeadline(time.Time{})
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write(frame(map[string]any{"t": "list"})); err != nil {
		return true
	}
	for { // its `sessions` reply; frames for sessions this client already holds may come first
		line, err := r.ReadBytes('\n')
		if err != nil {
			return true // ponytail: unanswered = adopt, as before this check; the next reconnect asks again
		}
		var m msg
		if json.Unmarshal(line, &m) != nil {
			continue
		}
		if m.T != "sessions" {
			c.dispatch(&m)
			continue
		}
		if !m.LoginDead {
			return true
		}
		log.Printf("[pty-daemon-client] daemon pid %d was born into a dead login session — retiring it, its %d session(s) resume in a new one", m.Pid, len(m.Sessions))
		break
	}
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second)) // a retire takes ≤ 6 s, then ≤ 1 s to drain
	_, _ = conn.Write(frame(map[string]any{"t": "retire"}))
	for { // its retire frame and an exit per session, until it hangs up
		line, err := r.ReadBytes('\n')
		var m msg
		if len(line) > 1 && json.Unmarshal(line, &m) == nil {
			c.dispatch(&m)
		}
		if err != nil {
			break
		}
	}
	c.mu.Lock()
	c.retiring = false
	c.mu.Unlock()
	return false
}

func (c *Client) dispatch(m *msg) {
	key := int64(0)
	if m.Key != nil {
		key = *m.Key
	}
	switch m.T {
	case "data":
		c.mu.Lock()
		h := c.handlers[key]
		c.mu.Unlock()
		if h != nil && m.Data != nil {
			h.data(*m.Data, m.Offset)
		}
	case "exit":
		c.mu.Lock()
		h := c.handlers[key]
		delete(c.handlers, key)
		if c.retiring {
			c.retired = append(c.retired, key)
		}
		c.mu.Unlock()
		if h != nil {
			var sig int
			_ = json.Unmarshal(m.Signal, &sig)
			h.exit(Exit{ExitCode: m.ExitCode, Signal: sig})
		}
	case "spawned":
		c.mu.Lock()
		h := c.handlers[key]
		c.mu.Unlock()
		if h != nil {
			h.pid.Store(int64(m.Pid))
		}
	case "sessions", "buffer":
		var id int64
		if json.Unmarshal(m.ReqID, &id) == nil {
			c.mu.Lock()
			ch := c.pending[id]
			delete(c.pending, id)
			c.mu.Unlock()
			if ch != nil {
				ch <- m
			}
		}
	case "retire":
		// The daemon's login session ended; the exit frames that follow are the retire's, collected
		// and handed to OnRetired once a replacement daemon is connected.
		log.Printf("[pty-daemon-client] daemon retired: %s", m.Reason)
		c.mu.Lock()
		c.retiring = true
		c.mu.Unlock()
	}
}

// reconcile exits every handle the daemon just connected to does not hold. A daemon that dies
// without sending exit frames (killed, crashed) leaves its sessions' handles registered here, so the
// host would show them running forever against a replacement daemon that never had them; they are
// handed to OnRetired, like a retire's, to be resumed.
func (c *Client) reconcile() {
	// Judge only the handles registered when the list request is queued, under the same lock: a
	// spawn's frame is queued with its handle (Spawn), so each of them is ahead of the list.
	c.mu.Lock()
	if len(c.handlers) == 0 {
		c.mu.Unlock()
		return
	}
	before := maps.Clone(c.handlers)
	ch, id := c.requestLocked(map[string]any{"t": "list"})
	c.mu.Unlock()
	m, err := c.await(ch, id, "list", 5*time.Second)
	if err != nil {
		return // ponytail: unanswered = unknown, not gone; the next reconnect checks again
	}
	held := map[int64]bool{}
	for _, s := range m.Sessions {
		held[s.Key] = true
	}
	c.mu.Lock()
	var gone []*Remote
	var keys []int64
	for key, h := range before {
		if !held[key] && c.handlers[key] == h {
			gone = append(gone, h)
			delete(c.handlers, key)
			if key > 0 {
				keys = append(keys, key)
			}
		}
	}
	fn := c.onRetired
	c.mu.Unlock()
	if len(gone) == 0 {
		return
	}
	log.Printf("[pty-daemon-client] daemon holds none of %d session(s) it was attached to — exiting them", len(gone))
	for _, h := range gone {
		h.exit(Exit{ExitCode: -1, Signal: 9})
	}
	if fn != nil && len(keys) > 0 {
		fn(keys)
	}
}

func (c *Client) send(v any) {
	c.ensure()
	b := frame(v)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sendLocked(b)
}

// sendLocked queues a frame in order; c.mu is held.
func (c *Client) sendLocked(b []byte) {
	if c.out != nil {
		c.out.send(b)
	} else {
		c.queue = append(c.queue, b)
	}
}

func (c *Client) request(v map[string]any, timeout time.Duration) (*msg, error) {
	c.ensure()
	c.mu.Lock()
	ch, id := c.requestLocked(v)
	c.mu.Unlock()
	return c.await(ch, id, v["t"], timeout)
}

// requestLocked queues a request and the channel its reply lands on; c.mu is held.
func (c *Client) requestLocked(v map[string]any) (chan *msg, int64) {
	c.reqSeq++
	id := c.reqSeq
	ch := make(chan *msg, 1)
	c.pending[id] = ch
	v["reqId"] = id
	c.sendLocked(frame(v))
	return ch, id
}

func (c *Client) await(ch chan *msg, id int64, what any, timeout time.Duration) (*msg, error) {
	select {
	case m := <-ch:
		return m, nil
	case <-time.After(timeout):
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, fmt.Errorf("pty-daemon request timed out: %v", what)
	}
}

// Remote is a handle on one daemon session (node-pty-shaped: write, resize, kill, pid, data, exit).
type Remote struct {
	c   *Client
	Key int64
	pid atomic.Int64

	mu     sync.Mutex
	onData func(data string, offset int64)
	onExit func(Exit)
}

func (h *Remote) data(s string, off int64) {
	h.mu.Lock()
	fn := h.onData
	h.mu.Unlock()
	if fn != nil {
		fn(s, off)
	}
}

func (h *Remote) exit(e Exit) {
	h.mu.Lock()
	fn := h.onExit
	h.mu.Unlock()
	if fn != nil {
		fn(e)
	}
}

// Pid is the session leader's pid (0 until the daemon reports it).
func (h *Remote) Pid() int { return int(h.pid.Load()) }

func (h *Remote) Write(data string) {
	h.c.send(map[string]any{"t": "write", "key": h.Key, "data": data})
}

func (h *Remote) Resize(cols, rows int) {
	h.c.send(map[string]any{"t": "resize", "key": h.Key, "cols": cols, "rows": rows})
}

// Kill sends a signal by name ("" = SIGTERM).
func (h *Remote) Kill(signal string) {
	if signal == "" {
		signal = "SIGTERM"
	}
	h.c.send(map[string]any{"t": "kill", "key": h.Key, "signal": signal})
}

// Dispose drops this handle's frame routing (force-evict paths). Does not kill the PTY.
func (h *Remote) Dispose() {
	h.c.mu.Lock()
	if h.c.handlers[h.Key] == h {
		delete(h.c.handlers, h.Key)
	}
	h.c.mu.Unlock()
}

func (c *Client) handle(key int64, onData func(string, int64), onExit func(Exit)) *Remote {
	h := &Remote{c: c, Key: key, onData: onData, onExit: onExit}
	c.mu.Lock()
	c.handlers[key] = h
	c.mu.Unlock()
	return h
}

// SpawnSpec is a spawn request.
type SpawnSpec struct {
	File string
	Args []string
	Cwd  string
	Env  map[string]string
	Cols int
	Rows int
	Meta Meta
}

// Spawn asks the daemon for a fresh session under key and returns its handle. The handlers are
// registered before the request goes out, so not even an instant exit frame can be missed — and in
// the same lock as it is queued, so reconcile never sees the handle without the frame ahead of it.
func (c *Client) Spawn(key int64, s SpawnSpec, onData func(data string, offset int64), onExit func(Exit)) *Remote {
	args := s.Args
	if args == nil {
		args = []string{}
	}
	b := frame(map[string]any{"t": "spawn", "key": key, "file": s.File, "args": args, "cwd": s.Cwd,
		"env": s.Env, "cols": s.Cols, "rows": s.Rows, "meta": s.Meta})
	c.ensure()
	h := &Remote{c: c, Key: key, onData: onData, onExit: onExit}
	c.mu.Lock()
	c.handlers[key] = h
	c.sendLocked(b)
	c.mu.Unlock()
	return h
}

// Attach builds a handle for an ALREADY-RUNNING session (a re-attach). Spawns nothing.
func (c *Client) Attach(key int64, pid int, onData func(data string, offset int64), onExit func(Exit)) *Remote {
	h := c.handle(key, onData, onExit)
	h.pid.Store(int64(pid))
	return h
}

// List is the sessions the daemon holds (empty when it does not answer within 5 s).
func (c *Client) List() []SessionInfo {
	m, err := c.request(map[string]any{"t": "list"}, 5*time.Second)
	if err != nil {
		log.Printf("[pty-daemon-client] list failed: %v", err)
		return nil
	}
	return m.Sessions
}

// DaemonPID is the pid of the daemon this host is connected to; 0 when nothing answers.
func (c *Client) DaemonPID() int {
	m, err := c.request(map[string]any{"t": "list"}, 5*time.Second)
	if err != nil {
		return 0
	}
	return m.Pid
}

// Buffer fetches a session's replay and all-time length. 30 s: it runs during the restore storm.
func (c *Client) Buffer(key int64) (data string, total int64, alive bool, err error) {
	m, err := c.request(map[string]any{"t": "replay", "key": key}, 30*time.Second)
	if err != nil {
		return "", 0, false, err
	}
	data = ""
	if m.Data != nil {
		data = *m.Data
	}
	return data, m.Total, m.Alive, nil
}
