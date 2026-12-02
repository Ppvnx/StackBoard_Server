//go:build !windows

package ssobrowser

import (
	"errors"
	"os/exec"
	"syscall"
)

// pidAlive is kill(pid, 0): EPERM means the pid exists and belongs to someone else — alive.
func pidAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func killPid(pid int) error { return syscall.Kill(pid, syscall.SIGKILL) }

// detach starts Chrome in its own process group, so killGroup takes every helper with it.
func detach(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }

func killGroup(pid int) { _ = syscall.Kill(-pid, syscall.SIGKILL) }
