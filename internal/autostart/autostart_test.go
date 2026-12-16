package autostart

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

type fakeSessions struct {
	mu      sync.Mutex
	live    map[int64]int64 // taskID → runID
	pending bool
	writes  []string
	starts  []pty.StartOpts
}

func (f *fakeSessions) LiveRunIDForTask(taskID int64) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.live[taskID]
}
func (f *fakeSessions) Start(taskID int64, o pty.StartOpts) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts = append(f.starts, o)
	f.live[taskID] = 77
	return 77, nil
}
func (f *fakeSessions) HasPendingInput(int64) bool { return f.pending }
func (f *fakeSessions) Write(_ int64, data string, fromUser bool) bool {
	if fromUser {
		panic("a wake is never the user's keystrokes")
	}
	f.writes = append(f.writes, data)
	return true
}

type fakeQueue struct {
	parked  bool
	flushes [][2]int64
}

func (q *fakeQueue) ParkedOnBgTask(int64) bool { return q.parked }
func (q *fakeQueue) Flush(taskID, runID int64) {
	q.flushes = append(q.flushes, [2]int64{taskID, runID})
}
func (q *fakeQueue) reset(parked bool) *fakeQueue { q.parked, q.flushes = parked, nil; return q }

type rig struct {
	a        *AutoStart
	d        *sql.DB
	ss       *fakeSessions
	q        *fakeQueue
	working  bool
	cascade  bool
	notified []pty.Notification
	read     []int64
	bus      *bus.Bus
}

func newRig(t *testing.T, settingsJSON string) *rig {
	t.Helper()
	Settle = 0
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("STACKBOARD_DB", filepath.Join(dir, "db.sqlite"))
	d, err := db.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	sp := filepath.Join(dir, "settings.json")
	_ = os.WriteFile(sp, []byte(settingsJSON), 0o644)
	st, err := settings.Open(sp, settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO task (id, title, column_id, jira_key) VALUES (1, 'Fix login', 'in_progress', 'SB-1')`); err != nil {
		t.Fatal(err)
	}
	r := &rig{d: d, ss: &fakeSessions{live: map[int64]int64{}}, q: &fakeQueue{}, bus: bus.New()}
	ts := &tasks.Service{DB: d, Settings: st, Bus: r.bus}
	r.a = New(Deps{Tasks: ts, Runs: &runs.Store{DB: d}, Sessions: r.ss, Queue: r.q,
		Working:        func(int64) bool { return r.working },
		CascadeManaged: func(*tasks.Task) bool { return r.cascade },
		Notify:         func(_ context.Context, n pty.Notification) { r.notified = append(r.notified, n) },
	})
	return r
}

const noSpawn = `{"launcher_roles":{"interactive_medium":"codex"}}`

func (r *rig) injected(t *testing.T) []string {
	t.Helper()
	rows, err := r.d.Query(`SELECT source FROM injected_prompt ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		out = append(out, s)
	}
	return out
}

func TestRenderTemplate(t *testing.T) {
	// Sequential, in the pairs' order: a value carrying {b} is filled by the later b.
	if got := RenderTemplate("{a}|{b}|{c}", [][2]string{{"a", "{b}"}, {"b", "B"}}); got != "B|B|{c}" {
		t.Fatalf("got %q", got)
	}
	if got := RenderTemplate("{a}|{b}|{a}", [][2]string{{"b", "B"}, {"a", "{b}"}}); got != "{b}|B|{b}" {
		t.Fatalf("got %q", got)
	}
}

func TestWakeInjectOnly(t *testing.T) {
	r := newRig(t, noSpawn)
	ctx := context.Background()
	r.ss.live[1] = 5
	if _, err := r.d.Exec(`INSERT INTO agent_run (id, task_id, status) VALUES (5, 1, 'running')`); err != nil {
		t.Fatal(err)
	}

	r.ss.pending = true
	if r.a.Wake(ctx, WakeOpts{Rule: RuleBgTaskCheck, TaskID: 1, Prompt: "p", Reason: "r", InjectOnly: true, Notify: true}) {
		t.Fatal("never paste over the user's unsent draft")
	}
	if len(r.notified) != 0 || r.a.claimed(1) {
		t.Fatal("a skipped wake neither claims nor notifies")
	}

	r.ss.pending = false
	if !r.a.Wake(ctx, WakeOpts{Rule: RuleBgTaskCheck, TaskID: 1, Prompt: "check your tasks", Reason: "bg check", InjectOnly: true, Notify: true}) {
		t.Fatal("inject_only into a live session")
	}
	if !slices.Equal(r.ss.writes, []string{"check your tasks"}) {
		t.Fatalf("writes: %v", r.ss.writes)
	}
	var pendingAt *int64
	_ = r.d.QueryRow(`SELECT injected_pending_at FROM agent_run WHERE id = 5`).Scan(&pendingAt)
	if pendingAt == nil {
		t.Fatal("an unsent inject is marked pending")
	}
	if !slices.Equal(r.injected(t), []string{RuleBgTaskCheck}) {
		t.Fatalf("injected_prompt: %v", r.injected(t))
	}
	if len(r.notified) != 1 || r.notified[0].Type != "auto_start" || *r.notified[0].TaskID != 1 || *r.notified[0].RunID != 5 ||
		r.notified[0].Title != "Started sb-1-fix-login: bg check" {
		t.Fatalf("notification: %+v", r.notified)
	}
	if !r.a.IsAutoStartBusy(1) {
		t.Fatal("a fired wake claims the task")
	}
}

func TestWakeQueued(t *testing.T) {
	r := newRig(t, noSpawn)
	ctx := context.Background()
	r.ss.live[1] = 5
	wake := func() bool {
		return r.a.Wake(ctx, WakeOpts{Rule: RuleScheduled, TaskID: 1, Prompt: "hello", Reason: "x"})
	}
	if !wake() || !slices.Equal(r.q.flushes, [][2]int64{{1, 5}}) {
		t.Fatalf("idle: flush now: %v", r.q.flushes)
	}
	q, _ := r.a.d.Tasks.QueuedMessages(ctx, 1)
	if !slices.Equal(q, []string{"hello"}) {
		t.Fatalf("queued on the task: %v", q)
	}
	r.working = true
	if !wake() || len(r.q.reset(false).flushes) != 0 {
		t.Fatal("mid-turn: left for run.idle")
	}
	if !wake() || len(r.q.flushes) != 0 {
		t.Fatal("mid-turn: no flush")
	}
	r.q.reset(true)
	if !wake() || len(r.q.flushes) != 1 {
		t.Fatal("parked on a background task is sendable")
	}
	if len(r.notified) != 0 {
		t.Fatal("notify:false stays silent")
	}
}

func TestWakeSpawnAndCascade(t *testing.T) {
	r := newRig(t, noSpawn)
	ctx := context.Background()
	if r.a.Wake(ctx, WakeOpts{Rule: RuleActionItem, TaskID: 1, Prompt: "p"}) {
		t.Fatal("no live PTY and no auto-restart: skip")
	}
	if r.a.Wake(ctx, WakeOpts{Rule: RuleActionItem, TaskID: 404, Prompt: "p", AutoRestartPty: true}) {
		t.Fatal("unknown task")
	}
	if !r.a.Wake(ctx, WakeOpts{Rule: RuleActionItem, TaskID: 1, Prompt: "p", AutoRestartPty: true}) {
		t.Fatal("spawn then queue")
	}
	if len(r.ss.starts) != 1 || r.ss.starts[0].AutoTitle != "sb-1-fix-login" || r.ss.starts[0].ResumeTitle != "" {
		t.Fatalf("a fresh session gets its auto title: %+v", r.ss.starts)
	}
	r.ss.live = map[int64]int64{}
	_, _ = r.d.Exec(`UPDATE task SET claude_session_id = 'sb-1-fix-login' WHERE id = 1`)
	r.a.Wake(ctx, WakeOpts{Rule: RuleActionItem, TaskID: 1, Prompt: "p", AutoRestartPty: true})
	if r.ss.starts[1].ResumeTitle != "sb-1-fix-login" || r.ss.starts[1].AutoTitle != "" {
		t.Fatalf("a parked session resumes by its key: %+v", r.ss.starts[1])
	}

	r.cascade = true
	for _, rule := range []string{RuleCIFailure, RulePRReview, RuleBranchConflicts} {
		if r.a.Wake(ctx, WakeOpts{Rule: rule, TaskID: 1, Prompt: "p"}) {
			t.Fatalf("%s stands down on a cascade-managed card", rule)
		}
	}
	if !r.a.Wake(ctx, WakeOpts{Rule: RuleAutoCompact, TaskID: 1, Prompt: "/compact"}) {
		t.Fatal("the token-saving sweeps still run on a cascade card")
	}
}

func TestIsAutoStartBusy(t *testing.T) {
	r := newRig(t, noSpawn)
	if r.a.IsAutoStartBusy(1) {
		t.Fatal("no PTY, no claim: free")
	}
	r.a.markClaim(1)
	if !r.a.IsAutoStartBusy(1) {
		t.Fatal("claimed")
	}
	r.a.mu.Lock()
	r.a.claims[1] = time.Now().Add(-ClaimTTL)
	r.a.mu.Unlock()
	if r.a.IsAutoStartBusy(1) {
		t.Fatal("an expired claim frees the task")
	}
	r.ss.live[1] = 5
	if _, err := r.d.Exec(`INSERT INTO agent_run (id, task_id, status, last_activity_at, injected_pending_at) VALUES (5, 1, 'running', 100, 200)`); err != nil {
		t.Fatal(err)
	}
	if !r.a.IsAutoStartBusy(1) {
		t.Fatal("an unsent inject_only draft")
	}
	_, _ = r.d.Exec(`UPDATE agent_run SET last_activity_at = 300 WHERE id = 5`)
	if r.a.IsAutoStartBusy(1) {
		t.Fatal("a turn after the inject clears it")
	}
	r.working = true
	if !r.a.IsAutoStartBusy(1) {
		t.Fatal("mid-turn")
	}
	r.q.reset(true)
	if r.a.IsAutoStartBusy(1) {
		t.Fatal("parked on a background task is not mid-turn")
	}
}
