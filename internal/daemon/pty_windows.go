package daemon

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// ponytail: no ConPTY yet — the host has never run on Windows. A PTY spawn fails there with this
// error; add a ConPTY backend (creack/pty's or go-winio's) when a Windows host is real.
var errNoPty = errors.New("PTY sessions are not supported on Windows yet")

func startPty(*exec.Cmd, int, int) (*os.File, error) { return nil, errNoPty }
func setSize(*os.File, int, int) error               { return errNoPty }

// Kill ends the process (Windows has no signals to deliver).
func (p *Proc) Kill(syscall.Signal) error {
	pr, err := os.FindProcess(p.Pid)
	if err != nil {
		return err
	}
	return pr.Kill()
}

// Signals are the names a kill frame may carry; on Windows every one ends the process.
var Signals = map[string]syscall.Signal{
	"SIGHUP": syscall.SIGHUP, "SIGINT": syscall.SIGINT, "SIGKILL": syscall.SIGKILL, "SIGTERM": syscall.SIGTERM,
}

func detach(*exec.Cmd) {}
