//go:build unix

package ledger

import (
	"errors"
	"syscall"
)

// PidAlive reports whether pid names a live process. Signal 0 is the existence probe; EPERM means
// it exists but belongs to someone else, which is still alive.
func PidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func terminate(pid int) error { return syscall.Kill(pid, syscall.SIGTERM) }
