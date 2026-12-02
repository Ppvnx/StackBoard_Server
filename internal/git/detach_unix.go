//go:build unix

package git

import (
	"os/exec"
	"syscall"
)

const localSweepSupported = true

func detach(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }
