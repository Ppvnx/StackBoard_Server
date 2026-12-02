//go:build unix

package cli

import (
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"github.com/mattn/go-isatty"
	"golang.org/x/sys/unix"
)

// quitSignals end a following `logs` cleanly (exit 0), as Ctrl-C and `kill` did the TS one.
var quitSignals = []os.Signal{os.Interrupt, syscall.SIGTERM}

// terminate is SIGTERM.
func terminate(pid int) error { return syscall.Kill(pid, syscall.SIGTERM) }

// detach starts cmd in its own session, so it outlives this CLI and its terminal.
func detach(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }

// ignoreSigpipe makes a write to a closed stdout/stderr fail with EPIPE instead of killing the
// process — Go's default for fds 1 and 2. HANDLED, never signal.Ignore: an ignored SIGPIPE survives
// exec into every child.
func ignoreSigpipe() { signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE) }

func isTerminal(f *os.File) bool { return isatty.IsTerminal(f.Fd()) }

// terminalColumns is the terminal's width (process.stdout.columns), 0 when unknown.
func terminalColumns(f *os.File) int {
	ws, err := unix.IoctlGetWinsize(int(f.Fd()), unix.TIOCGWINSZ)
	if err != nil {
		return 0
	}
	return int(ws.Col)
}
