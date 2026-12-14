package supervisor

import (
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/ledger"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/platform"
)

const (
	keepLogs      = 5
	sigkillGrace  = 8 * time.Second // after SIGTERM, guarded on "still running"
	crashWindow   = 60 * time.Second
	crashMax      = 3
	shutdownGrace = 3 * time.Second // the worker's own bound on a graceful Shutdown
	// envSupervisor marks the worker the supervisor spawned. Verified against the parent pid and
	// unset at once, so nothing the worker spawns inherits it.
	envSupervisor = "STACKBOARD_SUPERVISOR_PID"
	// How a supervisor learns its macOS login session ended: the PTY daemon's rule (armed by a probe
	// that succeeded, then consecutive failures), at a faster beat — the desktop app, relaunched at
	// login, is waiting on the answer to replace this host.
	sessionProbeEvery = 10 * time.Second
	sessionStrikes    = 3
)

// Config is `stackboard serve`.
type Config struct {
	Addr    string // the worker's listen address, e.g. ":8442"
	Mode    string // "prod" | "dev": the ledger row's mode and the log file prefix
	Root    string // the tree served from (the ledger row's root; logs resolve under it)
	LogsDir string // "" = paths.Logs(Root)
}

var supervisorPID atomic.Int64

// Main is `stackboard serve`. In the process the user (or `stackboard start`) ran, it supervises: it
// re-executes this binary with the same arguments as its worker. In that worker it serves handler()
// on cfg.Addr. Returns the exit code.
func Main(cfg Config, handler func() (http.Handler, error)) int {
	if v := os.Getenv(envSupervisor); v != "" {
		os.Unsetenv(envSupervisor)
		if pid, _ := strconv.Atoi(v); pid > 1 && pid == os.Getppid() {
			supervisorPID.Store(int64(pid))
			h, err := handler()
			if err == nil {
				err = Serve(cfg.Addr, h)
			}
			if err != nil {
				log.Print(err)
				return 1
			}
			return 0
		}
	}
	return Supervise(cfg)
}

// supervisor is the pid restart signals: this worker's parent while it is the supervisor that spawned
// it, else 0 (unsupervised, or orphaned — the parent is then init/launchd).
func supervisor() int {
	if pid := int(supervisorPID.Load()); pid > 1 && pid == os.Getppid() {
		return pid
	}
	return 0
}

type child struct {
	name      string
	argv, env []string
	dir, port string

	proc      *os.Process
	done      chan struct{} // closed when proc has exited
	recycling bool
	crashes   []time.Time
}

type exited struct {
	c    *child
	code int
	sig  string
}

// Supervise runs the worker until told to stop: tees its output to
// <logs>/<mode>-YYYYMMDD-HHMMSS.log (keeping 5), keeps the ledger host row (pid = this supervisor,
// worker_pid following every respawn), recycles on the restart trigger — SIGTERM, SIGKILL 8 s later
// if still running, free the port, respawn — and respawns an unexpected death at most 3 times in
// 60 s before giving up loudly. The PTY daemon is never its child and is never touched.
func Supervise(cfg Config) int {
	ignoreSigpipe()
	port := cfg.Addr
	if _, p, err := net.SplitHostPort(cfg.Addr); err == nil {
		port = p
	}
	portNum, _ := strconv.Atoi(port)
	dir := cfg.LogsDir
	if dir == "" {
		dir = paths.Logs(cfg.Root)
	}
	logf := openLog(dir, cfg.Mode+"-")
	defer logf.Close()
	say := func(format string, a ...any) {
		msg := fmt.Sprintf(format, a...)
		_, _ = io.WriteString(os.Stdout, msg)
		_, _ = io.WriteString(logf, msg)
	}
	say("\n=== stackboard serve (%s) %s → %s ===\n", cfg.Mode, iso(), logf.Name())

	exe, err := os.Executable()
	if err != nil {
		say("[serve] cannot find this binary: %v\n", err)
		return 1
	}
	worker := &child{
		name: "worker", argv: append([]string{exe}, os.Args[1:]...), port: port,
		env: append(os.Environ(), fmt.Sprintf("%s=%d", envSupervisor, os.Getpid())),
	}
	children := []*child{worker}

	exits := make(chan exited, len(children))
	start := func(c *child, again bool) {
		verb := "started"
		if again {
			verb = "(re)started"
		}
		say("\n=== %s %s %s ===\n", c.name, verb, iso())
		cmd := exec.Command(c.argv[0], c.argv[1:]...)
		cmd.Dir, cmd.Env, cmd.Stdin = c.dir, c.env, os.Stdin
		cmd.Stdout, cmd.Stderr = tee{os.Stdout, logf}, tee{os.Stderr, logf}
		// A grandchild that inherited the output pipe must not hold the exit hostage: the exit is the
		// child's, as Node's "exit" event is.
		cmd.WaitDelay = time.Second
		c.done = make(chan struct{})
		if err := cmd.Start(); err != nil {
			say("\n=== %s failed to spawn: %v ===\n", c.name, err)
			c.proc = nil
			close(c.done)
			go func() { exits <- exited{c, 1, ""} }()
			return
		}
		c.proc = cmd.Process
		done := c.done
		go func() {
			_ = cmd.Wait()
			close(done)
			e := exited{c: c, code: cmd.ProcessState.ExitCode()}
			if e.code < 0 { // killed by a signal
				e.sig = strings.TrimPrefix(cmd.ProcessState.String(), "signal: ")
			}
			exits <- e
		}()
	}
	// stop signals a running child and escalates to SIGKILL after the grace if it is STILL running —
	// a worker wedged on an open SSE stream releases the port but never exits, and without this the
	// pair survives `stop` as a headless zombie.
	stop := func(c *child, sig os.Signal) {
		if c.proc == nil {
			return
		}
		forward(c.proc, sig)
		go func(p *os.Process, done chan struct{}) {
			select {
			case <-done:
			case <-time.After(sigkillGrace):
				_ = p.Kill()
			}
		}(c.proc, c.done)
	}
	running := func(c *child) bool {
		if c.proc == nil {
			return false
		}
		select {
		case <-c.done:
			return false
		default:
			return true
		}
	}

	for _, c := range children {
		start(c, false)
	}
	var row *ledger.Handle
	sessionEnded := false
	hostRow := func() ledger.Host {
		pid := 0
		if worker.proc != nil {
			pid = worker.proc.Pid
		}
		return ledger.Host{WorkerPID: pid, Port: portNum, Mode: cfg.Mode, Root: cfg.Root, LoginSessionEnded: sessionEnded}
	}
	row = ledger.RegisterProcess("host", hostRow())
	defer row.Unregister()

	restart := make(chan string, 1)
	uninstall := installTrigger(ResolveTrigger(runtime.GOOS, port), func(reason string) {
		select {
		case restart <- reason:
		default:
		}
	})
	defer uninstall()
	quit := make(chan os.Signal, 2)
	signal.Notify(quit, quitSignals...)
	defer signal.Stop(quit)

	ended := watchLoginSession(func() bool { return platform.LoginSessionAlive(runtime.GOOS) }, sessionProbeEvery, sessionStrikes)

	userQuit := false
	finalCode := 0
	finish := func() (int, bool) { // everything has exited after a quit or a give-up
		for _, c := range children {
			if running(c) {
				return 0, false
			}
		}
		return finalCode, true
	}
	for {
		select {
		case sig := <-quit:
			userQuit = true
			for _, c := range children {
				if running(c) {
					stop(c, sig)
				}
			}
		case <-ended:
			// Nothing in this session can be fixed from inside it — a respawn would be born dead too —
			// so say so where the desktop app looks (the ledger row) and keep serving until it acts.
			ended, sessionEnded = nil, true
			say("\n=== the macOS login session this host was started in has ended — nothing it spawns can resolve users, DNS or the keychain; the desktop app replaces it at its next check (%s) ===\n", iso())
			row.Update(hostRow())
		case reason := <-restart:
			if userQuit || anyRecycling(children) {
				continue
			}
			say("\n=== recycling — %s (PTY daemon keeps task sessions alive) at %s ===\n", reason, iso())
			for _, c := range children {
				if running(c) {
					c.recycling = true
					stop(c, termSignal)
				}
			}
		case e := <-exits:
			c := e.c
			say("\n=== %s exited code=%s signal=%s at %s ===\n", c.name, codeString(e), e.sig, iso())
			if c == worker && userQuit && finalCode == 0 {
				finalCode = exitCode(e)
			}
			if userQuit {
				if code, done := finish(); done {
					return code
				}
				continue
			}
			if c.recycling {
				// Free the port first: a dying worker can still hold it, and the respawn must not EADDRINUSE.
				c.recycling = false
				freePort(runtime.GOOS, c.port)
				start(c, true)
			} else {
				now := time.Now()
				kept := c.crashes[:0]
				for _, t := range c.crashes {
					if now.Sub(t) < crashWindow {
						kept = append(kept, t)
					}
				}
				c.crashes = append(kept, now)
				if len(c.crashes) <= crashMax {
					say("\n=== %s died unexpectedly — respawning (%d/%d in %ds) ===\n", c.name, len(c.crashes), crashMax, int(crashWindow.Seconds()))
					freePort(runtime.GOOS, c.port)
					start(c, true)
				} else {
					say("\n=== %s crash-looping (%d+ deaths in %ds) — giving up ===\n", c.name, crashMax, int(crashWindow.Seconds()))
					userQuit, finalCode = true, exitCode(e)
					for _, o := range children {
						if running(o) {
							stop(o, termSignal)
						}
					}
					if code, done := finish(); done {
						return code
					}
					continue
				}
			}
			if c == worker {
				row.Update(hostRow())
			}
		}
	}
}

// watchLoginSession closes the channel it returns once alive, having answered true at least once,
// answers false strikes times running. A session never seen alive never closes it: the app cannot run
// in a dead session, so a host started into one was started by hand there, and replacing it on every
// check would be a loop on a machine whose probe never passes.
func watchLoginSession(alive func() bool, every time.Duration, strikes int) <-chan struct{} {
	ended := make(chan struct{})
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		armed, missed := false, 0
		for range t.C {
			switch {
			case alive():
				armed, missed = true, 0
			case armed:
				if missed++; missed >= strikes {
					close(ended)
					return
				}
			}
		}
	}()
	return ended
}

func anyRecycling(cs []*child) bool {
	for _, c := range cs {
		if c.recycling {
			return true
		}
	}
	return false
}

// exitCode is the code the supervisor exits with for a child's exit: its code, or 1 for a signal.
func exitCode(e exited) int {
	if e.code < 0 {
		return 1
	}
	return e.code
}

func codeString(e exited) string {
	if e.code < 0 {
		return "null"
	}
	return strconv.Itoa(e.code)
}

// tee writes a child's output to the console and the log; a console that went away never stops the log.
type tee struct{ console, log io.Writer }

func (t tee) Write(p []byte) (int, error) {
	_, _ = t.console.Write(p)
	_, _ = t.log.Write(p)
	return len(p), nil
}

func iso() string { return time.Now().UTC().Format("2006-01-02T15:04:05.000Z") }

// openLog rotates <dir>/<prefix>*.log down to the newest keepLogs-1 and opens a new
// <prefix>YYYYMMDD-HHMMSS.log (local time, lex-sortable). A log that cannot be opened is discarded
// output, never a failed boot.
func openLog(dir, prefix string) *os.File {
	_ = os.MkdirAll(dir, 0o755)
	type entry struct {
		path string
		mod  time.Time
	}
	var old []entry
	if des, err := os.ReadDir(dir); err == nil {
		for _, d := range des {
			if strings.HasPrefix(d.Name(), prefix) && strings.HasSuffix(d.Name(), ".log") {
				if fi, err := d.Info(); err == nil {
					old = append(old, entry{filepath.Join(dir, d.Name()), fi.ModTime()})
				}
			}
		}
	}
	sort.Slice(old, func(i, j int) bool { return old[i].mod.After(old[j].mod) })
	for i := keepLogs - 1; i < len(old); i++ {
		_ = os.Remove(old[i].path)
	}
	f, err := os.OpenFile(filepath.Join(dir, prefix+time.Now().Format("20060102-150405")+".log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		f, _ = os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	}
	return f
}
