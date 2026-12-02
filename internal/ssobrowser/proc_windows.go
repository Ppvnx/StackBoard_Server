//go:build windows

package ssobrowser

import (
	"os"
	"os/exec"
)

// pidAlive: Windows has no signal 0; a process FindProcess can open is alive. (Chrome's Windows
// profile lock is a file, not the symlink lockHolder reads, so this is rarely asked.)
func pidAlive(pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	_ = p.Release()
	return true
}

func killPid(pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}

func detach(*exec.Cmd) {}

// killGroup: no process groups here — the browser process itself.
func killGroup(pid int) { _ = killPid(pid) }
