package orchestrator

import (
	"database/sql"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/git/gittest"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/repos"
	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
	"github.com/Ppvnx/StackBoard_Server/internal/worktrees"
)

// fakeSessions stands in for the PTY manager: a start writes a running agent_run row (the runs table is
// what the cascade's guards read) and marks the task live.
type fakeSessions struct {
	mu       sync.Mutex
	runs     *runs.Store
	live     map[int64]int64
	stopping map[int64]bool
	starts   []startCall
	stops    []int64
}

type startCall struct {
	task int64
	opts pty.StartOpts
}

func (f *fakeSessions) Start(taskID int64, o pty.StartOpts) (int64, error) {
	r, err := f.runs.Create(taskID, runs.CreateOpts{Role: o.Role})
	if err != nil {
		return 0, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.live[taskID] = r.ID
	f.starts = append(f.starts, startCall{taskID, o})
	return r.ID, nil
}

func (f *fakeSessions) Stop(runID int64, _ pty.StopOpts) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stops = append(f.stops, runID)
	for t, r := range f.live {
		if r == runID {
			delete(f.live, t)
			return true
		}
	}
	return false
}

func (f *fakeSessions) LiveRunIDForTask(taskID int64) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.live[taskID]
}

func (f *fakeSessions) IsStopping(runID int64) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stopping[runID]
}

func (f *fakeSessions) OnceExited(_ int64, cb func(), _ time.Duration) { cb() }

func (f *fakeSessions) startsFor(taskID int64) []startCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []startCall
	for _, s := range f.starts {
		if s.task == taskID {
			out = append(out, s)
		}
	}
	return out
}

type fakeKickoffs struct{}

func (fakeKickoffs) DeliverKickoffNow(int64, int64, bool) {}

type env struct {
	t     *testing.T
	o     *Orchestrator
	db    *sql.DB
	ts    *tasks.Service
	ss    *fakeSessions
	notes []Notification
	tmp   string
	mu    sync.Mutex
}

func setup(t *testing.T) *env {
	t.Helper()
	gittest.Isolate(t)
	tmp := t.TempDir()
	t.Setenv("STACKBOARD_WORKTREES", filepath.Join(tmp, ".stackboard", "worktrees"))
	t.Setenv("STACKBOARD_CLAUDE_PROJECTS", filepath.Join(tmp, "claude-projects"))
	d, err := db.Open(filepath.Join(tmp, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	sp := filepath.Join(tmp, "settings.json")
	gittest.Write(t, sp, `{"branch_prefix":"me"}`)
	st, err := settings.Open(sp, settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	b := bus.New()
	ts := &tasks.Service{DB: d, Bus: b, Settings: st}
	rs := &repos.Store{DB: d, Invalidate: ts.InvalidateCache}
	wt := &worktrees.Service{DB: d, Repos: rs, Settings: st, Invalidate: ts.InvalidateCache}
	ts.Worktrees = wt
	rstore := &runs.Store{DB: d}
	ss := &fakeSessions{runs: rstore, live: map[int64]int64{}, stopping: map[int64]bool{}}
	e := &env{t: t, db: d, ts: ts, ss: ss, tmp: tmp}
	e.o = New(Deps{DB: d, Bus: b, Settings: st, Tasks: ts, Repos: rs, Worktrees: wt, Runs: rstore, Sessions: ss,
		Kickoff: fakeKickoffs{}, Notify: func(n Notification) { e.mu.Lock(); e.notes = append(e.notes, n); e.mu.Unlock() }})
	e.o.started = time.Now().Add(-time.Hour) // past the restart grace unless a test says otherwise
	return e
}

func (e *env) exec(q string, args ...any) int64 {
	e.t.Helper()
	res, err := e.db.Exec(q, args...)
	if err != nil {
		e.t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

// repo is a registered local repo with a bare origin.
func (e *env) repo(name string) int64 {
	e.t.Helper()
	dir := gittest.Repo(e.t, e.tmp, name)
	gittest.WithOrigin(e.t, dir)
	r, err := e.o.d.Repos.Add(dir, "")
	if err != nil {
		e.t.Fatal(err)
	}
	return r.ID
}

func (e *env) createProject(title string, repoIDs ...int64) *ProjectDetail {
	e.t.Helper()
	defer e.o.lock()()
	p, err := e.o.createProject(CreateInput{Title: title, Goal: "g", RepoIDs: repoIDs}, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	return p
}

func (e *env) card(projectID int64, fid string, deps ...string) int64 {
	e.t.Helper()
	defer e.o.lock()()
	r, err := e.o.createChildCard(projectID, SubtaskInput{FeatureID: fid, Title: "card " + fid, Verification: "v",
		DependsOn: deps, CardType: "code"}, "")
	if err != nil {
		e.t.Fatal(err)
	}
	return r.ID
}

func (e *env) child(id int64) *ChildMeta {
	e.t.Helper()
	cm := e.o.childMeta(id)
	if cm == nil {
		e.t.Fatalf("task %d has no child blob", id)
	}
	return cm
}

func (e *env) kinds(projectID int64) []string {
	rows, err := e.o.Events(projectID, 500, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for i := len(rows) - 1; i >= 0; i-- {
		out = append(out, rows[i].Kind)
	}
	return out
}

func (e *env) column(id int64) string {
	e.t.Helper()
	var c string
	if err := e.db.QueryRow(`SELECT column_id FROM task WHERE id = ?`, id).Scan(&c); err != nil {
		e.t.Fatal(err)
	}
	return c
}

func (e *env) drain() { e.o.q.pending.Wait() }

// ── stall detection (test/orchestrator/stall-after-restart) ───────────────

func TestStalledRunHoldsJudgementAfterRestart(t *testing.T) {
	e := setup(t)
	task := e.exec(`INSERT INTO task (title, jira_key) VALUES ('t', 'SB-1')`)
	old := e.exec(`INSERT INTO agent_run (task_id, status, started_at) VALUES (?, 'running', unixepoch() - 600)`, task)

	e.o.started = time.Now() // just booted: the in-memory heartbeat was wiped for every survivor
	if e.o.stalledRun(old) {
		t.Fatal("a run must not read stalled within the restart grace")
	}
	e.o.started = time.Now().Add(-3 * time.Minute)
	if !e.o.stalledRun(old) {
		t.Fatal("an idle old run past the grace is stalled")
	}
	young := e.exec(`INSERT INTO agent_run (task_id, status, started_at) VALUES (?, 'running', unixepoch())`, task)
	if e.o.stalledRun(young) {
		t.Error("a run that has not fired its first hook is not stalled")
	}
	e.exec(`UPDATE agent_run SET bg_task_at = unixepoch() WHERE id = ?`, old)
	if e.o.stalledRun(old) {
		t.Error("a turn that ended with a background job running is working, not wedged")
	}
	e.exec(`UPDATE agent_run SET bg_task_at = NULL, pending_question = '{"q":1}' WHERE id = ?`, old)
	if e.o.stalledRun(old) {
		t.Error("a session waiting on a question is not stalled")
	}
}

// ── listing (test/orchestrator/project-order) ─────────────────────────────

func TestListProjectsLiveFirst(t *testing.T) {
	e := setup(t)
	done := e.createProject("done one")
	live := e.createProject("live one")
	stopped := e.createProject("stopped one")
	defer e.o.lock()()
	e.o.updateProject(done.ID, func(m *ProjectMeta) { m.Status = "done" })
	e.o.updateProject(stopped.ID, func(m *ProjectMeta) { m.Stopped = true })
	e.exec(`UPDATE task SET updated_at = 3000 WHERE id = ?`, done.ID)
	e.exec(`UPDATE task SET updated_at = 1000 WHERE id = ?`, live.ID)
	e.exec(`UPDATE task SET updated_at = 2000 WHERE id = ?`, stopped.ID)
	var order []int64
	for _, p := range e.o.listProjects() {
		order = append(order, p.ID)
	}
	if want := []int64{live.ID, done.ID, stopped.ID}; !slices.Equal(order, want) {
		t.Errorf("order %v, want live first then archived by recency %v", order, want)
	}
}

// ── un-park (test/orchestrator/unpark-budget) ─────────────────────────────

func TestUnparkResetsOnlyOnAHumanDragOut(t *testing.T) {
	e := setup(t)
	p := e.createProject("p")
	card := e.card(p.ID, "F0")
	escalate := func() {
		why := "verify attempts exhausted"
		e.o.updateChild(card, func(c *ChildMeta) {
			c.Escalated, c.ParkReason, c.VerifyAttempts, c.ReviewAttempts, c.Respawns = true, &why, 3, 2, 2
		})
	}
	from := func(s string) *string { return &s }
	defer e.o.lock()()

	escalate()
	e.o.onColumnChanged(card, reviewCol, from("in_progress")) // a cascade-internal move
	if cm := e.child(card); !cm.Escalated || cm.VerifyAttempts != 3 {
		t.Fatalf("a cascade-internal move loosened the caps: %+v", cm)
	}
	e.o.onColumnChanged(card, pendingCol, from("awaiting_user_action"))
	if cm := e.child(card); cm.Escalated || cm.VerifyAttempts != 0 || cm.ReviewAttempts != 0 || cm.Respawns != 0 || cm.ParkReason != nil {
		t.Fatalf("a drag out of a parked column must reset every budget: %+v", cm)
	}
	escalate()
	e.o.onColumnChanged(card, "in_progress", from("awaiting_feedback"))
	if cm := e.child(card); cm.Escalated || cm.VerifyAttempts != 0 {
		t.Fatalf("the drag back to In Progress resets: %+v", cm)
	}
	if got := e.kinds(p.ID); !slices.Equal(got, []string{"resumed", "resumed"}) {
		t.Errorf("ledger %v", got)
	}
	// An agent-initiated park (no escalated flag) dragged back routes by pipeline position.
	e.o.updateChild(card, func(c *ChildMeta) { c.PRApproved = true })
	e.o.onColumnChanged(card, "in_progress", from("awaiting_user_action"))
	if c := e.column(card); c != pendingCol {
		t.Errorf("an approved card resumes at verification, got %s", c)
	}
}

// ── blockers ──────────────────────────────────────────────────────────────

func TestBlockersFileAndClear(t *testing.T) {
	e := setup(t)
	p := e.createProject("p")
	card := e.card(p.ID, "F0")
	msg := e.o.ReportBlocked(card, BlockerInput{Type: "decision", Label: "pick", Question: "which?"}, nil)
	if !strings.Contains(msg, "decision") || len(e.notes) != 1 || !strings.Contains(e.notes[0].Title, "needs your decision: which?") {
		t.Fatalf("message %q notes %+v", msg, e.notes)
	}
	if e.o.ClearBlocker(card, 1, "") {
		t.Error("a missing index clears nothing")
	}
	if !e.o.ClearBlocker(card, 0, "  yes  ") || e.o.ClearBlocker(card, 0, "again") {
		t.Fatal("clear once, then a conflict")
	}
	if b := e.child(card).Blockers[0]; b.Answer != "yes" || b.ClearedAt == nil {
		t.Errorf("blocker %+v", b)
	}
	if got := e.kinds(p.ID); !slices.Equal(got, []string{"blocked", "unblocked"}) {
		t.Errorf("ledger %v", got)
	}
}

// ── the keeper (test/orchestrator/keeper) ─────────────────────────────────

func TestKeeperLifecycle(t *testing.T) {
	e := setup(t)
	repo := e.repo("app")
	p := e.createProject("Shop", repo) // createProject syncs the keeper
	_, meta := e.o.project(p.ID)
	if meta.KeeperTaskID == nil {
		t.Fatal("a project with a repo gets its keeper at creation")
	}
	keeper := *meta.KeeperTaskID
	var useWorktree, judge, manager int
	if err := e.db.QueryRow(`SELECT w.use_worktree, t.judge_enabled, t.manager_enabled FROM workspace w JOIN task t ON t.id = w.task_id WHERE w.task_id = ?`, keeper).
		Scan(&useWorktree, &judge, &manager); err != nil {
		t.Fatal(err)
	}
	if useWorktree != 0 || judge != 0 || manager != 0 {
		t.Errorf("keeper runs in the repo root with judge/manager off: wt=%d judge=%d manager=%d", useWorktree, judge, manager)
	}
	starts := e.ss.startsFor(keeper)
	if len(starts) != 1 || starts[0].opts.Role != "keeper" || starts[0].opts.OrchestratorTools {
		t.Fatalf("keeper starts %+v", starts)
	}
	q, _ := e.ts.QueuedMessages(t.Context(), keeper)
	if len(q) != 1 || !strings.HasPrefix(q[0], "/goal ") || !strings.Contains(q[0], p.JiraKey) {
		t.Errorf("keeper kickoff %q", q)
	}
	func() {
		defer e.o.lock()()
		e.o.syncKeeper(p.ID) // live: nothing to do
		if len(e.ss.startsFor(keeper)) != 1 {
			t.Error("a live keeper is not respawned")
		}
		e.o.updateProject(p.ID, func(m *ProjectMeta) { m.Stopped = true })
		e.o.syncKeeper(p.ID)
	}()
	if e.ss.LiveRunIDForTask(keeper) != 0 || e.column(keeper) != "done" {
		t.Error("a stopped project stands its keeper down (stop + Done)")
	}
}

func TestKeeperKickoffTemplate(t *testing.T) {
	tpl := agents.Prompt("keeper_kickoff_template")
	if !strings.HasPrefix(tpl, "/goal ") {
		t.Fatal("the keeper kickoff must START with /goal")
	}
	line, _, _ := strings.Cut(tpl, "\n")
	if strings.Contains(tpl, "\n") || len(line) >= 120 {
		t.Errorf("the keeper's goal must stay one short line: %q", tpl)
	}
	for _, m := range varRe.FindAllStringSubmatch(tpl, -1) {
		if !slices.Contains([]string{"project_key", "project_id", "title"}, m[1]) {
			t.Errorf("keeper kickoff asks for {%s}, which syncKeeper never supplies", m[1])
		}
	}
}

// ── the feature branch (test/orchestrator/feature-branch) ─────────────────

func TestKickoffsNeverNameTheDefaultBranch(t *testing.T) {
	e := setup(t)
	for _, n := range []string{"discovery", "review", "design", "plan", "worker", "pr_review", "verify", "audit", "keeper"} {
		if strings.Contains(agents.Prompt(n+"_kickoff_template"), "<default-branch>") {
			t.Errorf("%s kickoff points an agent at origin/<default-branch>", n)
		}
	}
	// Every builder whose template names {base_branch} supplies it — an unknown var ships verbatim.
	rendered := []string{
		e.o.designKickoff("p", "d", repoContext{}, false, nil, "epic/x"),
		e.o.workerKickoff(workerArgs{baseBranch: "epic/x"}),
		e.o.verifyKickoff("F", "t", "", "p", "", "code", "epic/x"),
		e.o.prReviewKickoff("F", "t", "", "", "code", "epic/x"),
		e.o.auditKickoff("p", nil, 1, 3, "", nil, "epic/x"),
		e.o.discoveryKickoff("t", "g", repoContext{}, "p", false, nil, nil, ""),
		e.o.reviewKickoff("p", 1, 3, nil),
		e.o.planKickoff("p", nil, "", ""),
	}
	for i, r := range rendered {
		if strings.Contains(r, "{base_branch}") {
			t.Errorf("kickoff %d left {base_branch} unrendered", i)
		}
	}
}

func TestFeatureBranch(t *testing.T) {
	e := setup(t)
	repo := e.repo("app")
	p := e.createProject("Shop", repo)
	branch := "epic/" + strings.ToLower(p.JiraKey)
	if p.IntegrationBranch == nil || *p.IntegrationBranch != branch {
		t.Fatalf("integration branch %v, want %s", p.IntegrationBranch, branch)
	}
	r := e.o.repo(repo)
	if out := gittest.Git(t, r.Path, "ls-remote", "--heads", "origin", branch); out == "" {
		t.Fatal("the feature branch must exist on origin from the moment the project has a repo")
	}
	card := e.card(p.ID, "F0")
	base := func() string {
		var b string
		if err := e.db.QueryRow(`SELECT base_branch FROM workspace WHERE task_id = ?`, card).Scan(&b); err != nil {
			t.Fatal(err)
		}
		return b
	}
	if base() != branch {
		t.Fatalf("cards are cut from the feature branch, got %s", base())
	}
	defer e.o.lock()()
	e.o.updateChild(card, func(c *ChildMeta) { c.Respawns = 2 })
	if err := e.ts.SetEpicIntegrationBranch(t.Context(), p.ID, false, ""); err != nil {
		t.Fatal(err)
	}
	if moved := e.o.applyFeatureBranchToCards(p.ID); moved != 1 || base() != "main" {
		t.Errorf("clearing the branch falls back to the repo default: moved=%d base=%s", moved, base())
	}
	if e.child(card).Respawns != 0 {
		t.Error("a switch hands every card a clean respawn budget")
	}
	if e.o.kickoffBaseBranch(p.ID) != "main" {
		t.Errorf("{base_branch} without a feature branch is the repo default, got %s", e.o.kickoffBaseBranch(p.ID))
	}
}

// ── dispatch ──────────────────────────────────────────────────────────────

func TestDispatchLaunchesReadyWorkersAndSurfacesHumanCards(t *testing.T) {
	e := setup(t)
	repo := e.repo("app")
	p := e.createProject("Shop", repo)
	f0 := e.card(p.ID, "F0")
	f1 := e.card(p.ID, "F1", "F0")
	var human int64
	func() {
		defer e.o.lock()()
		r, err := e.o.createChildCard(p.ID, SubtaskInput{FeatureID: "H0", Title: "sign up", CardType: "human"}, "")
		if err != nil {
			t.Fatal(err)
		}
		human = r.ID
		e.o.finalizePlan(p.ID, "the spec")
		e.o.dispatchProject(p.ID)
		e.o.dispatchProject(p.ID) // pendingLaunch: a second pass must not double-launch
	}()
	e.drain()
	if s := e.ss.startsFor(f0); len(s) != 1 || s[0].opts.Role != "worker" || !s[0].opts.OrchestratorTools {
		t.Fatalf("F0 worker starts %+v", s)
	}
	if len(e.ss.startsFor(f1)) != 0 {
		t.Error("F1 waits on F0")
	}
	if e.column(f0) != "in_progress" || e.column(human) != "awaiting_user_action" {
		t.Errorf("columns f0=%s human=%s", e.column(f0), e.column(human))
	}
	if len(e.ss.startsFor(human)) != 0 {
		t.Error("a human card never gets a worker")
	}
	kinds := e.kinds(p.ID)
	for _, k := range []string{"plan_finalized", "your_turn", "worker_started"} {
		if !slices.Contains(kinds, k) {
			t.Errorf("ledger %v lacks %s", kinds, k)
		}
	}
	q, _ := e.ts.QueuedMessages(t.Context(), f0)
	if len(q) != 1 || !strings.Contains(q[0], "epic/") {
		t.Errorf("the worker kickoff names the feature branch: %q", q)
	}
}

func TestPrReviewConflictSpendsNoAttempt(t *testing.T) {
	e := setup(t)
	repo := e.repo("app")
	p := e.createProject("Shop", repo)
	card := e.card(p.ID, "F0")
	func() {
		defer e.o.lock()()
		e.o.updateProject(p.ID, func(m *ProjectMeta) { m.Status = "building" })
		e.o.updateChild(card, func(c *ChildMeta) { c.ReviewAttempts = 1 })
	}()
	e.o.FinishPrReview(card, false, "rebase please", nil, false, "conflict", "")
	if cm := e.child(card); cm.ReviewAttempts != 1 {
		t.Errorf("a conflict bounce consumed a review attempt: %d", cm.ReviewAttempts)
	}
	e.o.FinishPrReview(card, false, "bug", nil, false, "", "")
	msg := e.o.FinishPrReview(card, false, "still a bug", nil, false, "", "")
	if !strings.Contains(msg, "escalated") || e.column(card) != "awaiting_user_action" || !e.child(card).Escalated {
		t.Errorf("the third defect bounce parks: %q, column %s", msg, e.column(card))
	}
	if !slices.Contains(e.kinds(p.ID), "parked") {
		t.Error("a park lands on the ledger")
	}
}

// ── the audit ─────────────────────────────────────────────────────────────

func TestAuditExhaustedNotifiesOnce(t *testing.T) {
	e := setup(t)
	p := e.createProject("p")
	defer e.o.lock()()
	e.o.updateProject(p.ID, func(m *ProjectMeta) {
		m.Status = "building"
		m.Audit = &AuditState{Round: AuditMaxRounds, MaxRounds: AuditMaxRounds, Status: "idle"}
	})
	e.o.launchAuditor(p.ID, "")
	e.o.launchAuditor(p.ID, "")
	if n := len(e.o.notes); n != 1 {
		t.Errorf("the exhausted audit notifies ONCE, got %d", n)
	}
	if _, m := e.o.project(p.ID); m.Audit.Status != "exhausted" || m.Status != "review" {
		t.Errorf("audit %+v status %s", m.Audit, m.Status)
	}
}

func TestFinishAuditDeliversTheProject(t *testing.T) {
	e := setup(t)
	p := e.createProject("p")
	card := e.card(p.ID, "F0")
	func() {
		defer e.o.lock()()
		_ = e.ts.SetEpicIntegrationBranch(t.Context(), p.ID, false, "") // no PR to open in a test
		e.o.updateProject(p.ID, func(m *ProjectMeta) { m.Status = "review" })
	}()
	e.exec(`UPDATE task SET column_id = 'done' WHERE id = ?`, card)
	msg := e.o.FinishAudit(p.ID, true, "all there", nil)
	if !strings.Contains(msg, "delivered") || e.column(p.ID) != "done" {
		t.Fatalf("%q, epic column %s", msg, e.column(p.ID))
	}
	if _, m := e.o.project(p.ID); m.Status != "done" {
		t.Errorf("status %s", m.Status)
	}
}

// ── phases (test/orchestrator/parallel-phases) ────────────────────────────

func TestStartReadyPhaseTreatsAStoppingPlannerAsFree(t *testing.T) {
	e := setup(t)
	p := e.createProject("mission")
	m1card := e.card(p.ID, "M1-F0")
	run := e.exec(`INSERT INTO agent_run (task_id, status, role) VALUES (?, 'running', 'planner')`, p.ID)
	e.ss.live[p.ID] = run
	defer e.o.lock()()
	e.o.updateProject(p.ID, func(m *ProjectMeta) {
		m.Status, m.MissionPath, m.PRDPath = "building", "docs/prds/x.master.md", "docs/prds/x.m1.md"
		m.Phases = []Phase{{ID: "M1", Status: "active", PRDPath: "docs/prds/x.m1.md"}, {ID: "M2", Status: "queued"}}
	})
	e.o.updateChild(m1card, func(c *ChildMeta) { c.Phase = "M1" })
	if got, _ := e.o.startReadyPhase(p.ID); got != "" {
		t.Fatal("a busy epic session refuses the parallel start")
	}
	e.ss.stopping[run] = true
	got, err := e.o.startReadyPhase(p.ID)
	if got != "M2" || err != nil {
		t.Fatalf("a merely-stopping planner is free: %q %v", got, err)
	}
	_, m := e.o.project(p.ID)
	if m.Status != "building" {
		t.Errorf("a sibling phase is building, so the stage must stay building, got %s", m.Status)
	}
	if !e.o.otherPhaseBuilding(p.ID, "M2") || e.o.otherPhaseBuilding(p.ID, "M1") {
		t.Error("otherPhaseBuilding counts only ACTIVE phases that already carry cards")
	}
}

// ── dissolve ──────────────────────────────────────────────────────────────

func TestDissolveKeepsTheCards(t *testing.T) {
	e := setup(t)
	p := e.createProject("p")
	f0 := e.card(p.ID, "F0")
	f1 := e.card(p.ID, "F1", "F0")
	defer e.o.lock()()
	if ids := e.o.dissolve(p.ID); !slices.Equal(ids, []int64{f0, f1}) {
		t.Fatalf("card ids %v", ids)
	}
	if deps, _ := e.ts.DependenciesOf(t.Context(), f1); len(deps) != 0 {
		t.Error("edges go")
	}
	if e.o.getProject(p.ID) != nil || e.o.childMeta(f0) != nil {
		t.Error("blobs go")
	}
	if e.o.task(f0) == nil {
		t.Error("cards stay on the board")
	}
}
