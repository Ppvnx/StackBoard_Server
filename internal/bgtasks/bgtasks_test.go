package bgtasks

import (
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
)

// test/background-tasks.test.mjs's store half, re-expressed (the conformance file drives it through
// agent-driver's hook route).

func rig(t *testing.T) (*Store, *[]int64) {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	if _, err := d.Exec(`INSERT INTO task (id, title, jira_key) VALUES (1, 't', 'SB-1')`); err != nil {
		t.Fatal(err)
	}
	b := bus.New()
	var emits []int64
	b.On(bus.TaskBackgroundTasksChanged, func(p any) { emits = append(emits, p.(bus.TaskRef).TaskID) })
	return &Store{DB: d, Bus: b}, &emits
}

// outputTree lays down <real /tmp>/claude-<uid>/<slug(cwd)>/<session>/tasks/<bg>.output under a session
// id the caller never passes — the case a derived path gets wrong.
func outputTree(t *testing.T, logs map[string]string) (cwd string) {
	t.Helper()
	cwd = filepath.Join(os.TempDir(), fmt.Sprintf("sb-bgtask-go-%d-%d", os.Getpid(), rand.Int()))
	tmp, _ := filepath.EvalSymlinks("/tmp")
	project := filepath.Join(tmp, fmt.Sprintf("claude-%d", os.Getuid()), regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(cwd, "-"))
	dir := filepath.Join(project, "adopted-from-an-earlier-session", "tasks")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(project) })
	for id, body := range logs {
		_ = os.WriteFile(filepath.Join(dir, id+".output"), []byte(body), 0o644)
	}
	return cwd
}

func status(t *testing.T, s *Store, bg string) string {
	t.Helper()
	r, err := s.Get(1, bg)
	if err != nil || r == nil {
		t.Fatalf("row %s: %v", bg, err)
	}
	return r.Status
}

func TestRecordAndReconcile(t *testing.T) {
	s, emits := rig(t)
	cwd := outputTree(t, map[string]string{"b-build": "compiling…\n"})

	s.RecordStart(1, "b-build", "npm run build", "build", cwd)
	r, _ := s.Get(1, "b-build")
	if r == nil || r.Status != "running" || *r.Type != "shell" || r.OutputPath == nil {
		t.Fatalf("a start is visible before any Stop, with its scanned log: %+v", r)
	}
	if tail := ReadTail(*r.OutputPath, 1<<18); tail == nil || tail.Content != "compiling…\n" || tail.Truncated {
		t.Fatalf("tail %+v", tail)
	}

	// Stop reports one PostToolUse never did (a subagent: no log), still running the first.
	s.Reconcile(1, []Live{{ID: "b-build", Type: "shell", Status: "running"}, {ID: "b-agent", Type: "subagent", Status: "running"}}, cwd)
	if status(t, s, "b-agent") != "running" {
		t.Fatal("adopted")
	}
	n := len(*emits)
	s.Reconcile(1, []Live{{ID: "b-build", Type: "shell", Status: "running"}, {ID: "b-agent", Type: "subagent", Status: "running"}}, cwd)
	if len(*emits) != n {
		t.Fatal("an unchanged Stop must not emit (every task frame refetches the list)")
	}
	// A shorter list finishes what it dropped; a terminal status it reports itself is kept.
	s.Reconcile(1, []Live{{ID: "b-build", Type: "shell", Status: "failed"}}, cwd)
	if status(t, s, "b-agent") != "completed" || status(t, s, "b-build") != "failed" {
		t.Fatal("absence completes; a reported terminal status stays")
	}
	if ResolveOutputPath(cwd, "../etc/passwd") != "" || ResolveOutputPath(cwd, "a/b") != "" {
		t.Fatal("a path-like id must never resolve")
	}

	// <task-notification> settles mid-turn; an unknown status is left alone.
	s.RecordStart(1, "b-suite", "npm test", "", cwd)
	s.RecordStart(1, "b-odd", "x", "", cwd)
	s.SettleFromPrompt(1, "<task-notification><task-id>b-suite</task-id><status>completed</status></task-notification>"+
		"<task-notification><task-id>b-odd</task-id><status>paused</status></task-notification>")
	if status(t, s, "b-suite") != "completed" || status(t, s, "b-odd") != "running" {
		t.Fatal("task-notification settle")
	}

	// A monitor listed running is SERVED as watching; the session's end settles every open row.
	s.Reconcile(1, []Live{{ID: "b-odd", Type: "shell", Status: "running"}, {ID: "b-watch", Type: "monitor", Status: "running"}}, "")
	if status(t, s, "b-watch") != "watching" {
		t.Fatal("monitor → watching")
	}
	s.Reconcile(1, nil, "")
	for _, id := range []string{"b-odd", "b-watch"} {
		if status(t, s, id) != "completed" {
			t.Fatalf("%s must settle at the session's end", id)
		}
	}
	list, _ := s.List(1)
	if len(list) != 5 || list[0].BgID != "b-watch" {
		t.Fatalf("newest first: %+v", list)
	}
}

func TestTerminate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("process groups are POSIX-only")
	}
	s, _ := rig(t)
	cwd := outputTree(t, map[string]string{"b-live": "", "b-dead": "done\n"})
	s.RecordStart(1, "b-live", "loop", "", cwd)
	s.RecordStart(1, "b-dead", "done", "", cwd)
	s.RecordStart(1, "b-nolog", "x", "", "")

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
