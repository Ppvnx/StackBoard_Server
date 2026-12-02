//go:build !windows

package platform

import (
	"os/exec"
	"syscall"
)

// KillPid SIGKILLs a pid (TerminateProcess on Windows).
func KillPid(pid int) error    { return syscall.Kill(pid, syscall.SIGKILL) }
func termGroup(pgid int) error { return syscall.Kill(-pgid, syscall.SIGTERM) }
func ownPgrp() int             { return syscall.Getpgrp() }
func detach(cmd *exec.Cmd)     { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }
