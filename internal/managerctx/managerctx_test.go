package managerctx

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

type fakeBuffers struct{ data string }

func (fakeBuffers) EnsureSeeded(int64) {}
func (f fakeBuffers) GetBufferState(int64) pty.BufferState {
	return pty.BufferState{Data: f.data, Cols: 40, Rows: 5}
}

func setup(t *testing.T) (Deps, *tasks.Service) {
	t.Helper()
	dir := t.TempDir()
	d, err := db.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	sp := filepath.Join(dir, "settings.json")
	_ = os.WriteFile(sp, []byte(`{}`), 0o644)
	st, err := settings.Open(sp, settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ts := &tasks.Service{DB: d, Settings: st}
	return Deps{Tasks: ts, Runs: &runs.Store{DB: d}, Settings: st.Get}, ts
}

func TestBuild(t *testing.T) {
	d, ts := setup(t)
	ctx := context.Background()
	caps := tasks.ContextCaps{TranscriptTailChars: 8, DescriptionMaxChars: 5, ScratchpadMaxChars: 100}

	if c, _ := Build(ctx, d, Notification{ID: 1}, caps); c != (Context{TaskSummary: "(no associated task)"}) {
		t.Fatalf("task-less: %+v", c)
	}
	missing := int64(404)
	if c, _ := Build(ctx, d, Notification{ID: 1, TaskID: &missing}, caps); c.TaskSummary != "(task #404 not found)" {
		t.Fatalf("missing task: %+v", c)
	}

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := ts.DB.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	mustExec(`INSERT INTO repo (id, name, path) VALUES (1, 'web', '/r/web'), (2, '', '/r/other')`)
	mustExec(`INSERT INTO task (id, title, column_id, jira_key, description, pastebin, jira_issue_type, jira_assignee_email, slack_permalink)
              VALUES (7, 'Fix login', 'awaiting_feedback', 'SB-7', '  héllo world  ', '  notes  ', 'Bug', 'a@example.invalid', 'https://slack.invalid/p1')`)
	mustExec(`INSERT INTO workspace (task_id, repo_id, worktree_path, branch_name, is_primary) VALUES (7, 1, '/wt/SB-7/web', 'sb/SB-7', 1), (7, 2, NULL, NULL, 0)`)
	id := int64(7)
	n := Notification{ID: 3, Type: "session_stopped", Title: "x", TaskID: &id}

	c, err := Build(ctx, d, n, caps)
	if err != nil {
		t.Fatal(err)
	}
	wantSummary := "Task #7 SB-7: Fix login\n  column: awaiting_feedback\n  issue type: Bug\n  assignee: a@example.invalid\n" +
		"  slack: https://slack.invalid/p1\n  repo: web sb/SB-7 /wt/SB-7/web (primary)\n  repo: repo  (repo root)"
	if c.TaskSummary != wantSummary {
		t.Fatalf("summary:\n%q\nwant\n%q", c.TaskSummary, wantSummary)
	}
	if c.Description != "Description:\nhéllo\n…(truncated)" || c.Scratchpad != "Shared scratchpad:\nnotes" {
		t.Fatalf("description/scratchpad: %q %q", c.Description, c.Scratchpad)
	}
	if c.Transcript != "Latest run: none yet" || c.PendingQuestion != "" || c.Decisions != "" {
		t.Fatalf("no run: %+v", c)
	}

	mustExec(`INSERT INTO agent_run (task_id, status, context_tokens, pending_question) VALUES (7, 'running', 41500, ?)`,
		`{"questions":[{"header":"Pick","question":"Which DB?","options":[{"label":"pg","description":"Postgres"},{"label":"lite"}]}]}`)
	mustExec(`INSERT INTO manager_decision (task_id, summary, created_at) VALUES (7, 'first', 0), (7, 'second', 0)`)
	c, _ = Build(ctx, d, n, caps)
	if c.Transcript != "Latest run: running · 42k ctx · last activity —\n  (no live transcript — session not currently in memory)" {
		t.Fatalf("no live transcript: %q", c.Transcript)
	}
	wantQ := ">>> PENDING QUESTION — the agent is blocked waiting for an answer:\n  [Pick]\n  Which DB?\n     1. pg — Postgres\n     2. lite\n" +
		"     3. Other (free-text)\n  Answer: `stackboard task answer 7 <N>` (or 3 for \"Other\" with `--text \"…\"`)."
	if c.PendingQuestion != wantQ {
		t.Fatalf("pending question:\n%s\nwant\n%s", c.PendingQuestion, wantQ)
	}
	if c.Decisions != "Earlier manager decisions on this task:\n  • —: first\n  • —: second" {
		t.Fatalf("decisions (oldest first): %q", c.Decisions)
	}

	d.Buffers = fakeBuffers{"line one\r\nthe last words   \r\n"}
	c, _ = Build(ctx, d, n, caps)
	if c.Transcript != "Latest run: running · 42k ctx · last activity —\nTranscript (tail):\n…(truncated)\nst words" {
		t.Fatalf("transcript tail: %q", c.Transcript)
	}
}

func TestPendingQuestionMulti(t *testing.T) {
	got := pendingQuestion(5, `{"questions":[{"question":"A?","multiSelect":true,"options":[{"label":"x"}]},{"header":"H","question":"B?"}]}`)
	want := ">>> PENDING QUESTION — the agent is blocked waiting for an answer (2 questions):\n  Q1 A?\n     1. x\n     2. Other (free-text)\n" +
		"     (multi-select — pick one or more)\n  Q2 [H]\n  Q2 B?\n     1. Other (free-text)\n" +
		"  Answer: `stackboard task answer 5 1,… 2` — one token per question; comma-list a multi-select. For an \"Other\" pick, use its slot number and add `--text \"Q=your text\"` (Q = the question number)."
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	if got := pendingQuestion(5, `{"questions":[{"multiSelect":true}]}`); !strings.HasSuffix(got,
		"  Answer: `stackboard task answer 5 <N[,N…]>` — multi-select; include 1 for \"Other\" and add `--text \"…\"`.") {
		t.Fatalf("single multi-select: %s", got)
	}
	for _, raw := range []string{"", "not json", `{"questions":[]}`, `{}`} {
		if pendingQuestion(5, raw) != "" {
			t.Fatalf("%q renders nothing", raw)
		}
	}
}

// Node 22's Date#toLocaleString for the same instant (UTC here), per host locale.
func TestLocaleString(t *testing.T) {
	at := time.Date(2025, 12, 2, 13, 26, 40, 0, time.UTC)
	for locale, want := range map[string]string{
		"en_CA.UTF-8": "2025-12-02, 1:26:40 p.m.",
		"en_US.UTF-8": "12/2/2025, 1:26:40 PM",
		"C":           "2025-12-02 1:26:40 PM",
	} {
		if got := localeString(at, locale); got != want {
			t.Errorf("%s: got %q want %q", locale, got, want)
		}
	}
	if got := localeString(time.Date(2025, 1, 5, 0, 3, 4, 0, time.UTC), "en_CA"); got != "2025-01-05, 12:03:04 a.m." {
		t.Errorf("midnight: %q", got)
	}
}
