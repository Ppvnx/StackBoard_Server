//go:build windows

package ledger

import (
	"errors"
	"os"
	"syscall"
)

const stillActive = 259

// PidAlive reports whether pid names a live process. Access denied still means it exists.
func PidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := syscall.OpenProcess(0x1000 /* PROCESS_QUERY_LIMITED_INFORMATION */, false, uint32(pid))
	if err != nil {
		return errors.Is(err, syscall.ERROR_ACCESS_DENIED)
	}
	defer syscall.CloseHandle(h)
	var code uint32
	return syscall.GetExitCodeProcess(h, &code) == nil && code == stillActive
}

// terminate is TerminateProcess — what Node's process.kill(pid, "SIGTERM") does on Windows.
func terminate(pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}
