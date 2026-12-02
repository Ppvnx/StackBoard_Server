package platform

import (
	"errors"
	"os"
	"os/exec"
)

// KillPid ends a process.
func KillPid(pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}

// Windows has no process groups to signal; TerminateBackgroundTask never gets a group there anyway.
func termGroup(int) error { return errors.New("process groups are POSIX-only") }
func ownPgrp() int        { return -1 }
func detach(*exec.Cmd)    {}
