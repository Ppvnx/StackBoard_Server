package daemon

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Exit is how a PTY's process ended, as node-pty reports it: Signal is the terminating signal (0
// when it exited), ExitCode its status (0 when signalled).
type Exit struct {
	ExitCode int
	Signal   int
}

// Proc is one local PTY child — the slice of node-pty's IPty every surface uses. Output arrives on
// the onData callback as decoded text, in order, from one goroutine; onExit fires once, after the
// last onData.
type Proc struct {
	Pid    int
	master *os.File
	writes chan string
	done   chan struct{}
}

// destroyAfterExit is how long output may still drain after the process exits before the master is
// closed anyway — node-pty's DESTROY_SOCKET_TIMEOUT_MS: a grandchild holding the tty open must not
// keep the session from ever reporting its exit.
const destroyAfterExit = 200 * time.Millisecond

// Spawn starts file in a new PTY of cols x rows, with TERM forced to xterm-256color (node-pty's
// `name`). env is the child's whole environment; file is looked up on env's PATH, as execvp in the
// child does. The child gets its own session and the PTY as its controlling terminal.
func Spawn(file string, args []string, cwd string, env map[string]string, cols, rows int,
	onData func(string), onExit func(Exit)) (*Proc, error) {
	if env == nil {
		env = map[string]string{}
	}
	env["TERM"] = "xterm-256color"
	path, err := lookPath(file, env["PATH"])
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(path, args...)
	cmd.Args[0] = file
	cmd.Dir = cwd
	cmd.Env = make([]string, 0, len(env))
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	master, err := startPty(cmd, cols, rows)
	if err != nil {
		return nil, err
	}
	p := &Proc{Pid: cmd.Process.Pid, master: master, writes: make(chan string, 4096), done: make(chan struct{})}
	go p.writer()

	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		var dec Decoder
		buf := make([]byte, 64*1024)
		for {
			n, err := master.Read(buf)
			if n > 0 {
				if s := dec.Decode(buf[:n]); s != "" {
					onData(s)
				}
			}
			if err != nil {
				if s := dec.Flush(); s != "" {
					onData(s)
				}
				return
			}
		}
	}()
	go func() {
		st := cmd.Wait()
		select {
		case <-readDone:
		case <-time.After(destroyAfterExit):
			master.Close() // unblocks the reader
			<-readDone
		}
		master.Close()
		close(p.done)
		onExit(exitOf(cmd.ProcessState, st))
	}()
	return p, nil
}

func exitOf(ps *os.ProcessState, err error) Exit {
	if ps == nil {
		return Exit{ExitCode: 1}
	}
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return Exit{Signal: int(ws.Signal())}
	}
	return Exit{ExitCode: ps.ExitCode()}
}

// Write queues data for the PTY's input, in order. Never blocks on a child that is not reading.
func (p *Proc) Write(data string) {
	select {
	case <-p.done:
	case p.writes <- data:
	}
}

func (p *Proc) writer() {
	for {
		select {
		case <-p.done:
			return
		case s := <-p.writes:
			if _, err := p.master.Write([]byte(s)); err != nil {
				return
			}
		}
	}
}

// Resize sets the PTY's window size (a SIGWINCH to the foreground group when it changes).
func (p *Proc) Resize(cols, rows int) error {
	select {
	case <-p.done:
		return errors.New("pty exited")
	default:
	}
	return setSize(p.master, cols, rows)
}

// Exited is closed once the process has exited and its output drained.
func (p *Proc) Exited() <-chan struct{} { return p.done }

// lookPath resolves file against pathEnv the way execvp does (a name with a slash is itself).
func lookPath(file, pathEnv string) (string, error) {
	if strings.Contains(file, "/") {
		return file, nil
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			dir = "."
		}
		p := filepath.Join(dir, file)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return exec.LookPath(file) // the host's PATH, as a last resort
}
