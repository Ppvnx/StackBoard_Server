package tasks

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
)

func row(t *testing.T, s *Service, q string, args ...any) (out []any) {
	t.Helper()
	r := s.DB.QueryRow(q, args...)
	var a, b, c, d any
	if err := r.Scan(&a, &b, &c, &d); err != nil {
		t.Fatal(err)
	}
	return []any{a, b, c, d}
}

func TestMoveStampsAndEmitsAfterCommit(t *testing.T) {
	s := testService(t, "{}")
	s.Bus = bus.New()
	ctx := context.Background()
	var seen []bus.TaskColumnChangedPayload
	s.Bus.On(bus.TaskColumnChanged, func(p any) {
		// emitted only after commit: the listener reads the new column on another connection
		var col string
		if err := s.DB.QueryRow(`SELECT column_id FROM task WHERE id = 1`).Scan(&col); err != nil || col != p.(bus.TaskColumnChangedPayload).Column {
			t.Errorf("listener saw %q (%v), payload %v", col, err, p)
		}
		seen = append(seen, p.(bus.TaskColumnChangedPayload))
	})
	tk, err := s.Create(ctx, CreateInput{Title: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if tk.JiraKey != "SB-1" || tk.SeenAt == nil {
		t.Fatalf("create: key %q seen_at %v", tk.JiraKey, tk.SeenAt)
	}
	s.DB.Exec(`UPDATE task SET archived = 1 WHERE id = 1`)

	steps := []struct {
		col                          string
		firstIP, done, blocked, arch bool
	}{
		{"in_progress", true, false, false, false}, // a non-terminal move un-archives
		{"done", true, true, false, false},
		{"obsolete", true, true, false, false}, // terminal → terminal keeps done_at
		{"blocked", true, false, true, false},
		{"blocked", true, false, true, false}, // re-affirm re-stamps (checked below)
		{"backlog", true, false, false, false},
	}
	for _, st := range steps {
		ok, err := s.Move(ctx, 1, st.col)
		if err != nil || !ok {
			t.Fatalf("move %s: %v %v", st.col, ok, err)
		}
		r := row(t, s, `SELECT first_in_progress_at, done_at, blocked_at, archived FROM task WHERE id = 1`)
		got := []bool{r[0] != nil, r[1] != nil, r[2] != nil, r[3] != int64(0)}
		if want := []bool{st.firstIP, st.done, st.blocked, st.arch}; !reflect.DeepEqual(got, want) {
			t.Errorf("after %s: stamps %v, want %v", st.col, got, want)
		}
	}
	if len(seen) != len(steps) || *seen[0].From != "backlog" || *seen[4].From != "blocked" {
		t.Errorf("emits: %+v", seen)
	}
	if ok, _ := s.Move(ctx, 99, "done"); ok {
		t.Error("moving a missing task reported a change")
	}
	if len(seen) != len(steps) {
		t.Error("a move that changed no row emitted")
	}
}

func TestCreateDedupesReposAndKeys(t *testing.T) {
	s := testService(t, "{}")
	ctx := context.Background()
	s.DB.Exec(`INSERT INTO repo (name, path) VALUES ('a', '/a'), ('b', '/b')`)
	s.DB.Exec(`INSERT INTO task (title, jira_key) VALUES ('x', 'SB-41'), ('y', 'SB-9z'), ('z', 'ABC-500')`)
	tk, err := s.Create(ctx, CreateInput{Title: "t", RepoIDs: []int64{2, 1, 2}, NoWorktreeRepoIDs: []int64{1}})
	if err != nil {
		t.Fatal(err)
	}
	if tk.JiraKey != "SB-42" {
		t.Errorf("key %q, want SB-42 (max over GLOB SB-[0-9]*)", tk.JiraKey)
	}
	if len(tk.Workspaces) != 2 || tk.Workspaces[0].RepoID != 2 || !tk.Workspaces[0].IsPrimary || tk.Workspaces[1].UseWorktree {
		t.Errorf("workspaces %+v", tk.Workspaces)
	}
	if _, err := s.Create(ctx, CreateInput{Title: "t", RepoIDs: []int64{7}}); !errors.As(err, new(ErrUnknownRepo)) {
		t.Errorf("unknown repo: %v", err)
	}
	var n int
	s.DB.QueryRow(`SELECT COUNT(*) FROM task`).Scan(&n)
	if n != 4 {
		t.Errorf("a refused create wrote a row: %d tasks", n)
	}
}

func TestDuplicateTitleNumbering(t *testing.T) {
	s := testService(t, "{}")
	ctx := context.Background()
	for _, title := range []string{"A 1", "A 2", "A 3", "Ab 9"} {
		if _, err := s.Create(ctx, CreateInput{Title: title}); err != nil {
			t.Fatal(err)
		}
	}
	s.DB.Exec(`UPDATE task SET judge_enabled = 0, folder_id = 5 WHERE id = 1`)
	cp, err := s.Duplicate(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if cp.Title != "A 4" || cp.ColumnID != "backlog" || cp.JudgeEnabled != 0 || cp.FolderID == nil || *cp.FolderID != 5 {
		t.Errorf("duplicate: %q %s judge=%d folder=%v", cp.Title, cp.ColumnID, cp.JudgeEnabled, cp.FolderID)
	}
}

// Reset wipes what the sessions made and keeps what the card IS; a second task's rows are untouched.
func TestResetKeepsTheCardAndDropsItsWork(t *testing.T) {
	s := testService(t, "{}")
	ctx := context.Background()
	a, _ := s.Create(ctx, CreateInput{Title: "a", Description: "keep me"})
	b, _ := s.Create(ctx, CreateInput{Title: "b"})
	for _, q := range []string{
		`INSERT INTO agent_run (task_id, status) VALUES (?, 'running')`,
		`INSERT INTO task_document (task_id, url) VALUES (?, 'https://x/doc')`,
		`INSERT INTO subagent (task_id, agent_id) VALUES (?, 'sa')`,
		`INSERT INTO action_item (kind, title, source, source_ref, task_id) VALUES ('k', 't', 's', 'r', ?)`,
	} {
		for _, id := range []int64{a.ID, b.ID} {
			if _, err := s.DB.Exec(q, id); err != nil {
				t.Fatal(err)
			}
		}
	}
	s.DB.Exec(`INSERT INTO task_dependency (task_id, depends_on_task_id) VALUES (?, ?)`, a.ID, b.ID)
	s.DB.Exec(`UPDATE task SET pastebin = 'p', claude_session_id = 'sb-1-a', judge_enabled = 0 WHERE id = ?`, a.ID)
	if err := s.Reset(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	count := func(q string, args ...any) (n int) { s.DB.QueryRow(q, args...).Scan(&n); return }
	for _, tbl := range []string{"agent_run", "task_document", "subagent", "action_item"} {
		if n := count(`SELECT COUNT(*) FROM `+tbl+` WHERE task_id = ?`, a.ID); n != 0 {
			t.Errorf("%s kept %d rows", tbl, n)
		}
		if n := count(`SELECT COUNT(*) FROM `+tbl+` WHERE task_id = ?`, b.ID); n != 1 {
			t.Errorf("%s: the other task lost its row", tbl)
		}
	}
	if n := count(`SELECT COUNT(*) FROM action_item WHERE task_id IS NULL`); n != 1 {
		t.Errorf("the action item is detached, not deleted: %d", n)
	}
	if n := count(`SELECT COUNT(*) FROM task_dependency WHERE task_id = ?`, a.ID); n != 1 {
		t.Error("the dependency is the card's, not its work's")
	}
	got, _ := s.Get(ctx, a.ID)
	if got.JiraKey != a.JiraKey || got.Description != "keep me" || got.JudgeEnabled != 0 ||
		got.Pastebin != nil || got.ClaudeSessionID != nil {
		t.Errorf("reset task: %+v", got)
	}
}

func TestQueueIsASet(t *testing.T) {
	s := testService(t, "{}")
	s.Bus = bus.New()
	ctx := context.Background()
	s.Create(ctx, CreateInput{Title: "q"})
	emits := 0
	s.Bus.On(bus.TaskQueueChanged, func(any) { emits++ })
	steps := []struct {
		do   func() ([]string, error)
		want []string
	}{
		{func() ([]string, error) { return s.Enqueue(ctx, 1, " a ") }, []string{"a"}},
		{func() ([]string, error) { return s.Enqueue(ctx, 1, "b") }, []string{"a", "b"}},
		{func() ([]string, error) { return s.Enqueue(ctx, 1, "a") }, []string{"b", "a"}},
		{func() ([]string, error) { return s.Enqueue(ctx, 1, "   ") }, []string{"b", "a"}},
		{func() ([]string, error) { return s.PrependQueued(ctx, 1, []string{"a", "c"}) }, []string{"a", "c", "b"}},
		{func() ([]string, error) { return s.RemoveQueued(ctx, 1, 7) }, []string{"a", "c", "b"}},
		{func() ([]string, error) { return s.RemoveQueued(ctx, 1, 1) }, []string{"a", "b"}},
		{func() ([]string, error) { return s.ClearQueued(ctx, 1) }, []string{}},
	}
	for i, st := range steps {
		got, err := st.do()
		if err != nil || !reflect.DeepEqual(got, st.want) {
			t.Fatalf("step %d: %q %v, want %q", i, got, err, st.want)
		}
	}
	var raw *string
	s.DB.QueryRow(`SELECT queued_messages FROM task WHERE id = 1`).Scan(&raw)
	if raw != nil {
		t.Errorf("an empty queue is NULL, got %q", *raw)
	}
	if emits != 6 { // the blank enqueue and the out-of-range remove write nothing
		t.Errorf("%d queue_changed emits, want 6", emits)
	}
}

func TestAttachPRPromotesAndPRReviewNeverOwns(t *testing.T) {
	s := testService(t, "{}")
	ctx := context.Background()
	s.Create(ctx, CreateInput{Title: "p"})
	const raw = "http://github.com/o/r/pull/7/files"
	const url = "https://github.com/o/r/pull/7"
	review := "pr_review"
	if added, _ := s.AttachPR(ctx, 1, raw, "owned", &review); !added {
		t.Fatal("a pr_review attach adds a TRACKING row")
	}
	count := func(table string) (n int) {
		s.DB.QueryRow(`SELECT COUNT(*) FROM `+table+` WHERE url = ?`, url).Scan(&n)
		return
	}
	if count("task_pr") != 0 || count("task_tracking_pr") != 1 {
		t.Fatal("pr_review must never own")
	}
	if added, _ := s.AttachPR(ctx, 1, raw, "owned", nil); !added || count("task_pr") != 1 || count("task_tracking_pr") != 0 {
		t.Fatal("an owned attach records the PR and drops the tracking row")
	}
	if added, _ := s.AttachPR(ctx, 1, raw, "tracked", nil); added || count("task_tracking_pr") != 0 {
		t.Fatal("tracking a PR the task owns adds nothing")
	}
	if open, _ := s.HasOpenTrackedPR(ctx, 1); !open {
		t.Error("an owned PR with no snapshot counts as open")
	}
	s.DB.Exec(`INSERT INTO pr_snapshot (url, state, checked_at) VALUES (?, 'MERGED', 0)`, url)
	if open, _ := s.HasOpenTrackedPR(ctx, 1); open {
		t.Error("a merged PR is not open")
	}
}

func TestRecordUserPromptClaimsInjections(t *testing.T) {
	s := testService(t, "{}")
	ctx := context.Background()
	s.Create(ctx, CreateInput{Title: "u"})
	str := func(v string) *string { return &v }
	s.RecordInjectedPrompt(ctx, 1, "auto", str("check the task"))
	cases := []struct {
		text        string
		displayOnly bool
		counted     bool
	}{
		{"<task-notification>done</task-notification>", false, false},
		{"check the task", false, false}, // claims the injection
		{"check the task", false, true},  // nothing left to claim
		{"kickoff", true, false},
		{"  real  ", false, true},
	}
	for _, c := range cases {
		got, err := s.RecordUserPrompt(ctx, 1, str(c.text), c.displayOnly)
		if err != nil || got != c.counted {
			t.Errorf("RecordUserPrompt(%q, %v) = %v %v, want %v", c.text, c.displayOnly, got, err, c.counted)
		}
	}
	var last string
	var n int
	s.DB.QueryRow(`SELECT last_user_prompt FROM task WHERE id = 1`).Scan(&last)
	s.DB.QueryRow(`SELECT COUNT(*) FROM user_prompt`).Scan(&n)
	if last != "real" || n != 2 {
		t.Errorf("last %q, %d rows", last, n)
	}
}

func TestWithTxRollsBack(t *testing.T) {
	s := testService(t, "{}")
	ctx := context.Background()
	boom := errors.New("boom")
	err := db.WithTx(ctx, s.DB, func(q db.Querier) error {
		q.ExecContext(ctx, `INSERT INTO folder (name, color) VALUES ('x', 'y')`)
		return boom
	})
	var n int
	s.DB.QueryRow(`SELECT COUNT(*) FROM folder`).Scan(&n)
	if !errors.Is(err, boom) || n != 0 {
		t.Errorf("err %v, %d rows", err, n)
	}
	// the connection went back to the pool out of its transaction
	if err := db.WithTx(ctx, s.DB, func(db.Querier) error { return nil }); err != nil {
		t.Error(err)
	}
}

func TestJSNumberParsing(t *testing.T) {
	for raw, want := range map[string]bool{"12": true, " 12 ": true, "1e3": true, "0x10": true, "1.5": false, "abc": false, "": true, "Infinity": false} {
		if _, ok := jsInt(raw); ok != want {
			t.Errorf("jsInt(%q) ok=%v, want %v", raw, ok, want)
		}
	}
	if _, ok := PathID("0"); ok {
		t.Error("PathID(0) must be refused (positive)")
	}
}

// The card already holding a Jira key is absorbed by AdoptJiraKey only when it is the mirror's own
// shell; a card somebody worked is refused. Two cards cannot hold one key (jira_key is UNIQUE), so
// absorbing has to DELETE the shell before the adopting task takes the key.
func TestAbsorbableIsOnlyTheMirrorsShell(t *testing.T) {
	s := testService(t, "{}")
	ctx := context.Background()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.DB.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO task (id, title, jira_key, orchestrator) VALUES (1, 'shell', 'ABC-1480', NULL), (2, 'ran', 'ABC-2', NULL),
		(3, 'owns', 'ABC-3', NULL), (4, 'tracks', 'ABC-4', NULL), (5, 'project', 'ABC-5', '{"kind":"project"}'), (6, 'worked', 'SB-152', NULL)`)
	exec(`INSERT INTO agent_run (task_id, status) VALUES (2, 'exited')`)
	exec(`INSERT INTO task_pr (task_id, url) VALUES (3, 'https://github.com/acme/app/pull/3')`)
	exec(`INSERT INTO task_tracking_pr (task_id, url) VALUES (4, 'https://github.com/acme/app/pull/4')`)
	project := `{"kind":"project"}`
	for _, c := range []struct {
		id   int64
		orch *string
		want bool
	}{{1, nil, true}, {2, nil, false}, {3, nil, false}, {4, nil, false}, {5, &project, false}} {
		if got, err := s.absorbable(ctx, c.id, c.orch); err != nil || got != c.want {
			t.Errorf("task %d: absorbable %v (%v), want %v", c.id, got, err, c.want)
		}
	}
	if _, err := s.DB.Exec(`UPDATE task SET jira_key = 'ABC-1480' WHERE id = 6`); err == nil {
		t.Fatal("two cards held one Jira key")
	}
	exec(`DELETE FROM task WHERE id = 1`)
	exec(`UPDATE task SET jira_key = 'ABC-1480' WHERE id = 6`)
}
