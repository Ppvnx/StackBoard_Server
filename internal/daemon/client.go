package daemon

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/paths"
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

	// spawnDaemon starts a daemon (swapped by tests).
	spawnDaemon func()
}

// NewClient returns a client for the daemon at sock (paths.PtySock()). Nothing connects until first use.
func NewClient(sock string) *Client {
	c := &Client{sock: sock, pending: map[int64]chan *msg{}, handlers: map[int64]*Remote{}}
	c.spawnDaemon = func() { SpawnDaemon(sock) }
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
				spawned = true
				c.spawnDaemon()
			}
			time.Sleep(backoff)
			backoff = min(backoff*2, 2*time.Second)
			continue
		}
		backoff, spawned = 100*time.Millisecond, false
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
		r := bufio.NewReaderSize(conn, 256*1024)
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

func (c *Client) send(v any) {
	c.ensure()
	b := frame(v)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.out != nil {
		c.out.send(b)
	} else {
		c.queue = append(c.queue, b)
	}
}

func (c *Client) request(v map[string]any, timeout time.Duration) (*msg, error) {
	c.mu.Lock()
	c.reqSeq++
	id := c.reqSeq
	ch := make(chan *msg, 1)
	c.pending[id] = ch
	c.mu.Unlock()
	v["reqId"] = id
	c.send(v)
	select {
	case m := <-ch:
		return m, nil
	case <-time.After(timeout):
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, fmt.Errorf("pty-daemon request timed out: %v", v["t"])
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
// registered before the request goes out, so not even an instant exit frame can be missed.
func (c *Client) Spawn(key int64, s SpawnSpec, onData func(data string, offset int64), onExit func(Exit)) *Remote {
	h := c.handle(key, onData, onExit)
	args := s.Args
	if args == nil {
		args = []string{}
	}
	c.send(map[string]any{"t": "spawn", "key": key, "file": s.File, "args": args, "cwd": s.Cwd,
		"env": s.Env, "cols": s.Cols, "rows": s.Rows, "meta": s.Meta})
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
