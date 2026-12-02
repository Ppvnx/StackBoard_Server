//go:build !windows

package toolbox

import (
	"os"
	"syscall"
)

func signalHangup(p *os.Process) error { return p.Signal(syscall.SIGHUP) }
