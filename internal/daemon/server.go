package daemon

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/ledger"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/platform"
)

// The PTY daemon — `stackboard pty-daemon`, the port of scripts/pty-daemon.mjs. It owns the PTY
// children of managed runs and aux panes so they outlive a host restart: the host re-attaches over
// the socket instead of resuming anything. Only an explicit signal, a login-session retire or a
// reboot ends it.

type session struct {
	proc      *Proc
	replay    Replay
	meta      json.RawMessage // echoed verbatim on `list`; null when spawned without one
	cols      int
	rows      int
	startedAt int64
}

type server struct {
	sock string

	mu       sync.Mutex // sessions, clients, and every append+broadcast pair
	sessions map[int64]*session
	order    []int64 // spawn order (a JS Map iterates in insertion order)
	clients  map[*outbox]bool
	ledger   *ledger.Handle
	listener net.Listener
	exit     func(int)
	// bornDead: every probe since we started says our login session is dead. Said in each `sessions`
	// reply, so a host in a live session retires us rather than adopting us (Client.adoptable).
	bornDead atomic.Bool
}

func logf(format string, a ...any) {
	fmt.Fprintf(os.Stdout, "[pty-daemon %s] %s\n", time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), fmt.Sprintf(format, a...))
}

// RunServer is `stackboard pty-daemon`: hand off to a live incumbent, else listen and serve until
// signalled or retired. Returns the process exit code.
func RunServer() int {
	// The one choke point every local PTY child passes through: scrub the nesting markers from our
	// own env (the fallback when a spawn sends none) — each spawn's env is scrubbed as it arrives.
	platform.ScrubProcessEnv()
	sock := paths.PtySock()

	// Probe BEFORE touching the socket file: unlinking a bound path does not make listen fail on
	// POSIX — the incumbent would keep its unnamed inode and every session it holds would be stranded.
	switch probe(sock) {
	case "live":
		logf("a daemon is already live on the socket — exiting")
		return 0
	case "stale":
		if paths.IsFilesystemSocket(sock) {
			_ = os.Remove(sock)
		}
	}
	if paths.IsFilesystemSocket(sock) {
		_ = os.MkdirAll(filepath.Dir(sock), 0o755)
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		if errors.Is(err, syscall.EADDRINUSE) {
			logf("socket already in use — another daemon is live; exiting")
			return 0
		}
		logf("server error: %v", err)
		return 1
	}
	s := &server{sock: sock, sessions: map[int64]*session{}, clients: map[*outbox]bool{}, listener: ln, exit: os.Exit}
	logf("listening on %s", sock)
	s.ledger = ledger.RegisterProcess("pty_daemon", ledger.PtyDaemon{Sock: sock, Sessions: []ledger.Session{}})

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigs
		s.shutdown()
	}()
	// Never signal.Ignore anything here: an ignored disposition survives exec into every session — a
	// login shell that ignores SIGHUP can no longer be stopped. Detached in our own session, no
	// terminal will send us a hangup anyway.
	go s.watchdog()

	for {
		c, err := ln.Accept()
		if err != nil {
			select {} // closed by shutdown, which exits the process
		}
		go s.serveConn(c)
	}
}

// ServeInProcess runs the daemon's serve loop inside this process on sock — no watchdog, no ledger
// row, no signal handling — for tests that need a real daemon. stop closes it and SIGKILLs its sessions.
func ServeInProcess(sock string) (stop func(), err error) {
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return nil, err
	}
	s := &server{sock: sock, sessions: map[int64]*session{}, clients: map[*outbox]bool{}, listener: ln, exit: func(int) {}}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serveConn(c)
		}
	}()
	return func() {
		ln.Close()
		s.signalAll(syscall.SIGKILL)
	}, nil
}

// probe connects to sock: "live" when something answers, "stale" for a dead inode, else "absent".
func probe(sock string) string {
	c, err := net.DialTimeout("unix", sock, 2*time.Second)
	if err == nil {
		c.Close()
		return "live"
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return "stale"
	}
	return "absent"
}

func (s *server) serveConn(c net.Conn) {
	out := newOutbox(c)
	s.mu.Lock()
	s.clients[out] = true
	n := len(s.clients)
	s.mu.Unlock()
	logf("client connected (%d)", n)
	r := bufio.NewReaderSize(c, 64*1024)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 1 || (len(line) == 1 && line[0] != '\n') {
			var m msg
			if json.Unmarshal(line, &m) == nil {
				s.handle(&m, out)
			}
		}
		if err != nil {
			break
		}
	}
	s.mu.Lock()
	delete(s.clients, out)
	n, live := len(s.clients), len(s.sessions)
	s.mu.Unlock()
	out.close()
	c.Close()
	logf("client disconnected (%d) — %d sessions kept alive", n, live)
}

// broadcastLocked sends a frame to every client. Skipped when none is connected — the replay buffer
// already holds the bytes. Callers hold s.mu.
func (s *server) broadcastLocked(v any) {
	if len(s.clients) == 0 {
		return
	}
	b := frame(v)
	for c := range s.clients {
		c.send(b)
	}
}

func (s *server) handle(m *msg, from *outbox) {
	defer func() {
		if r := recover(); r != nil {
			logf("handler error: %v", r)
		}
	}()
	switch m.T {
	case "spawn":
		s.spawn(m)
	case "write":
		if sess := s.get(m.Key); sess != nil && m.Data != nil {
			sess.proc.Write(*m.Data)
		}
	case "resize":
		if sess := s.get(m.Key); sess != nil {
			c, r := jsInt(m.Cols), jsInt(m.Rows)
			if sess.proc.Resize(max(2, c), max(1, r)) == nil {
				s.mu.Lock()
				sess.cols, sess.rows = c, r
				s.mu.Unlock()
			}
		}
	case "kill":
		if sess := s.get(m.Key); sess != nil {
			name := "SIGTERM"
			var sig string
			if json.Unmarshal(m.Signal, &sig) == nil && sig != "" {
				name = sig
			}
			if sg, ok := Signals[name]; ok {
				_ = sess.proc.Kill(sg)
			}
		}
	case "list":
		s.mu.Lock()
		list := make([]SessionInfo, 0, len(s.order))
		for _, k := range s.order {
			x := s.sessions[k]
			list = append(list, SessionInfo{Key: k, Pid: x.proc.Pid, Cols: x.cols, Rows: x.rows, TotalBytes: x.replay.Total, Meta: x.meta})
		}
		from.send(frame(struct {
			T         string          `json:"t"`
			ReqID     json.RawMessage `json:"reqId,omitempty"`
			Pid       int             `json:"pid"`
			Sessions  []SessionInfo   `json:"sessions"`
			LoginDead bool            `json:"loginDead,omitempty"`
		}{"sessions", m.ReqID, os.Getpid(), list, s.bornDead.Load()}))
		s.mu.Unlock()
	case "replay":
		s.mu.Lock()
		var key json.RawMessage
		if m.Key != nil {
			key = json.RawMessage(strconv.FormatInt(*m.Key, 10))
		}
		reply := struct {
			T     string          `json:"t"`
			ReqID json.RawMessage `json:"reqId,omitempty"`
			Key   json.RawMessage `json:"key,omitempty"`
			Data  string          `json:"data"`
			Total int64           `json:"totalBytes"`
			Alive bool            `json:"alive"`
		}{T: "buffer", ReqID: m.ReqID, Key: key}
		if m.Key != nil {
			if x := s.sessions[*m.Key]; x != nil {
				reply.Data, reply.Total, reply.Alive = x.replay.Read(), x.replay.Total, true
			}
		}
		from.send(frame(reply)) // under the lock: ordered against every data frame for this client
		s.mu.Unlock()
	case "retire":
		// Only a daemon born dead: nothing a client says may end a healthy daemon's sessions.
		if s.bornDead.CompareAndSwap(true, false) {
			go s.retire("a host in a live login session replaced it")
		}
	default:
		logf("unknown message type: %s", m.T)
	}
}

func (s *server) get(key *int64) *session {
	if key == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[*key]
}

func orDefault(n, def int) int {
	if n == 0 {
		return def
	}
	return n
}

func (s *server) spawn(m *msg) {
	if m.Key == nil {
		return
	}
	key := *m.Key
	s.mu.Lock()
	_, dup := s.sessions[key]
	s.mu.Unlock()
	if dup {
		logf("spawn: key=%d already exists — ignoring duplicate", key)
		return
	}
	env := m.Env
	if env == nil {
		env = platform.EnvMap() // already scrubbed at startup
	}
	platform.StripClaudeNesting(env)
	cols, rows := orDefault(jsInt(m.Cols), 120), orDefault(jsInt(m.Rows), 40)
	cwd := m.Cwd
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	meta := m.Meta
	if len(meta) == 0 {
		meta = json.RawMessage("null")
	}
	sess := &session{meta: meta, cols: cols, rows: rows, startedAt: time.Now().UnixMilli()}

	// Hold the lock across the spawn so no output can be appended before the session is in the map.
	s.mu.Lock()
	proc, err := Spawn(m.File, m.Args, cwd, env, cols, rows,
		func(data string) {
			s.mu.Lock()
			off := sess.replay.Append(data)
			s.broadcastLocked(struct {
				T      string `json:"t"`
				Key    int64  `json:"key"`
				Data   string `json:"data"`
				Offset int64  `json:"offset"`
			}{"data", key, data, off})
			s.mu.Unlock()
		},
		func(e Exit) {
			s.mu.Lock()
			if s.sessions[key] == sess {
				delete(s.sessions, key)
				s.order = without(s.order, key)
			}
			s.syncLedgerLocked()
			s.broadcastLocked(struct {
				T        string `json:"t"`
				Key      int64  `json:"key"`
				ExitCode int    `json:"exitCode"`
				Signal   int    `json:"signal"`
			}{"exit", key, e.ExitCode, e.Signal})
			s.mu.Unlock()
			sig := ""
			if e.Signal != 0 {
				sig = strconv.Itoa(e.Signal)
			}
			logf("exit key=%d code=%d signal=%s", key, e.ExitCode, sig)
		})
	if err != nil {
		s.mu.Unlock()
		logf("spawn key=%d failed: %v", key, err)
		s.mu.Lock()
		s.broadcastLocked(struct {
			T        string `json:"t"`
			Key      int64  `json:"key"`
			ExitCode int    `json:"exitCode"`
		}{"exit", key, 1})
		s.mu.Unlock()
		return
	}
	sess.proc = proc
	s.sessions[key] = sess
	s.order = append(s.order, key)
	s.syncLedgerLocked()
	s.broadcastLocked(struct {
		T   string `json:"t"`
		Key int64  `json:"key"`
		Pid int    `json:"pid"`
	}{"spawned", key, proc.Pid})
	n := len(s.sessions)
	s.mu.Unlock()
	logf("spawned key=%d pid=%d (%d live)", key, proc.Pid, n)
}

func without(s []int64, k int64) []int64 {
	out := s[:0:0]
	for _, v := range s {
		if v != k {
			out = append(out, v)
		}
	}
	return out
}

// syncLedgerLocked rewrites our ledger row with the sessions we hold — on every spawn and exit,
// never on a timer, so a host NOT connected to us can still see what stopping us would end.
func (s *server) syncLedgerLocked() {
	if s.ledger == nil {
		return
	}
	rows := make([]ledger.Session, 0, len(s.order))
	for _, k := range s.order {
		x := s.sessions[k]
		row := ledger.Session{Key: k, PID: x.proc.Pid, StartedAt: x.startedAt}
		var m struct {
			TaskID *int64  `json:"taskId"`
			Cwd    *string `json:"cwd"`
		}
		if json.Unmarshal(x.meta, &m) == nil {
			row.TaskID, row.Cwd = m.TaskID, m.Cwd
		}
		rows = append(rows, row)
	}
	s.ledger.Update(ledger.PtyDaemon{Sock: s.sock, Sessions: rows})
}

// watchdog retires the daemon when the macOS login session it was born in dies under it: a child
// spawned after that cannot resolve users, DNS or the keychain. Three strikes after a probe that
// succeeded; born into a dead session it stays up (a respawn would be born dead too) and keeps
// probing, arming the moment one succeeds — and says so (bornDead) to every host that lists it, so the
// first host in a live session retires it. STACKBOARD_LOGIN_PROBE_MS is for the test only.
func (s *server) watchdog() {
	every := 60 * time.Second
	if ms, err := strconv.Atoi(os.Getenv("STACKBOARD_LOGIN_PROBE_MS")); err == nil && ms > 0 {
		every = time.Duration(ms) * time.Millisecond
	}
	seenAlive, warnedDead, strikes := false, false, 0
	t := time.NewTicker(every)
	defer t.Stop()
	for ; ; <-t.C { // the first probe at once: a host connecting now asks whether we were born dead
		if platform.LoginSessionAlive(runtime.GOOS) {
			if !seenAlive {
				logf("login session probe ok — watchdog armed")
			}
			seenAlive, strikes = true, 0
			s.bornDead.Store(false)
			continue
		}
		if !seenAlive {
			if !warnedDead {
				logf("login session probe failing since start — children can't resolve users/DNS/keychain; a host in a live login session retires this daemon when it connects")
			}
			warnedDead = true
			s.bornDead.Store(true)
			continue
		}
		if strikes++; strikes < 3 {
			continue
		}
		s.retire("login session ended")
		return
	}
}

func (s *server) signalAll(sig syscall.Signal) {
	s.mu.Lock()
	procs := make([]*Proc, 0, len(s.sessions))
	for _, x := range s.sessions {
		procs = append(procs, x.proc)
	}
	s.mu.Unlock()
	for _, p := range procs {
		_ = p.Kill(sig)
	}
}

func (s *server) live() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions)
}

// retire stops every session and exits, so the host respawns a daemon in ITS session. Each kill
// must land as a real `exit` frame — the only thing that tells the host the run is dead — so a child
// that traps SIGTERM (Claude's TUI does) is SIGKILLed after 3 s rather than abandoned; leave once the
// last frame is out, or after 6 s.
func (s *server) retire(reason string) {
	logf("retiring: %s — stopping %d session(s)", reason, s.live())
	s.mu.Lock()
	s.broadcastLocked(struct {
		T      string `json:"t"`
		Reason string `json:"reason"`
	}{"retire", reason})
	s.mu.Unlock()
	s.signalAll(syscall.SIGTERM)
	t0 := time.Now()
	escalated := false
	for {
		time.Sleep(50 * time.Millisecond)
		waited := time.Since(t0)
		if n := s.live(); !escalated && waited > 3*time.Second && n > 0 {
			escalated = true
			logf("%d session(s) ignored SIGTERM — SIGKILL", n)
			s.signalAll(syscall.SIGKILL)
		}
		if s.live() == 0 || waited > 6*time.Second {
			s.shutdown()
			return
		}
	}
}

// shutdown unregisters, closes the socket and exits 0. The children are not killed explicitly:
// closing their masters on exit hangs them up — the one path that drops sessions, on purpose.
func (s *server) shutdown() {
	if s.ledger != nil {
		s.ledger.Unregister()
	}
	s.listener.Close()
	if paths.IsFilesystemSocket(s.sock) {
		_ = os.Remove(s.sock)
	}
	s.mu.Lock()
	clients := make([]*outbox, 0, len(s.clients))
	for c := range s.clients {
		clients = append(clients, c)
	}
	s.mu.Unlock()
	for _, c := range clients {
		c.drain(time.Second) // every exit frame already queued reaches its client
	}
	s.exit(0)
}
