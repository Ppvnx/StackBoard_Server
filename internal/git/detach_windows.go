//go:build windows

package git

import (
	"os/exec"
	"syscall"
)

// ponytail: no local cwd sweep on Windows — it does not expose another process's cwd. The upgrade
// path is killing the session PTY's process tree by pid (taskkill /T), which lives with the PTY layer.
const localSweepSupported = false

func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x00000008 /* DETACHED_PROCESS */}
}
