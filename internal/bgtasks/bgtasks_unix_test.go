//go:build !windows

package bgtasks

import (
	"os/exec"
	"syscall"
	"testing"
	"time"
)

// TestTerminate signals a process group: POSIX-only (no Setpgid or Kill on Windows).
func TestTerminate(t *testing.T) {
	s, _ := rig(t)
	cwd := outputTree(t, map[string]string{"b-live": "", "b-dead": "done\n"})
	s.RecordStart(1, "b-live", "loop", "", cwd, 0)
	s.RecordStart(1, "b-dead", "done", "", cwd, 0)
	s.RecordStart(1, "b-nolog", "x", "", "", 0)

	live, _ := s.Get(1, "b-live")
	cmd := exec.Command("sh", "-c", `while :; do sleep 1; done >> "$1"`, "sh", *live.OutputPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // its own group, like Claude Code's
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	time.Sleep(300 * time.Millisecond)

	outcome, row, err := s.Terminate(1, "b-live")
	if err != nil || outcome != Signalled || row.Status != "killed" {
		t.Fatalf("terminate %s %+v %v", outcome, row, err)
	}
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		t.Fatal("the group writing the log must be signalled")
	}
	if outcome, row, _ := s.Terminate(1, "b-dead"); outcome != AlreadyFinished || row.Status != "completed" {
		t.Fatalf("nothing writes the log: already finished, got %s", outcome)
	}
	if outcome, _, _ := s.Terminate(1, "b-nolog"); outcome != Unsupported {
		t.Fatalf("no log to find the group by: %s", outcome)
	}
	if outcome, row, _ := s.Terminate(1, "b-unknown"); outcome != "" || row != nil {
		t.Fatal("an unknown id is nil (404)")
	}
}
