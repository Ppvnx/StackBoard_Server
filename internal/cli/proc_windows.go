//go:build windows

package cli

import (
	"os"
	"os/exec"
	"syscall"

	"github.com/mattn/go-isatty"
)

var quitSignals = []os.Signal{os.Interrupt}

// terminate ends a process (Windows has no SIGTERM; Node's process.kill is TerminateProcess too).
func terminate(pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}

const (
	createNewProcessGroup = 0x00000200
	detachedProcess       = 0x00000008
)

// detach starts cmd with no console of its own, outside this CLI's process group.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNewProcessGroup | detachedProcess}
}

func ignoreSigpipe() {}

func isTerminal(f *os.File) bool {
	return isatty.IsTerminal(f.Fd()) || isatty.IsCygwinTerminal(f.Fd())
}

// ponytail: the console width is not read on Windows; help wraps at 80 there.
func terminalColumns(*os.File) int { return 0 }
