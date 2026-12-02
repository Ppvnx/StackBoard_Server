package outbound

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/prcomments"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

func newService(t *testing.T, settingsJSON string) (*Service, *sql.DB) {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	path := filepath.Join(t.TempDir(), "settings.json")
	if settingsJSON != "" {
		os.WriteFile(path, []byte(settingsJSON), 0o600)
	}
	st, err := settings.Open(path, settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	b := bus.New()
	if _, err := d.Exec(`INSERT INTO task (id, title, jira_key) VALUES (1, 'a', 'SB-1'), (2, 'b', 'SB-2')`); err != nil {
		t.Fatal(err)
	}
	return &Service{DB: d, Settings: st.Get, Bus: b,
		PRComments: &prcomments.Queue{DB: d, Settings: st.Get, Bus: b},
		Gmail:      &Gmail{DB: d, Settings: st.Get, Bus: b}}, d
}

func mustExec(t *testing.T, d *sql.DB, q string, args ...any) int64 {
	t.Helper()
	res, err := d.Exec(q, args...)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

func find(rows []Row, kind string, id int64) *Row {
	for _, r := range rows {
		if r.Kind == kind && r.ID == id {
			return &r
		}
	}
	return nil
}

func TestUnionRendersEachBuffer(t *testing.T) {
	s, d := newService(t, "")
	pr := "https://github.com/acme/app/pull/3"
	resolve := mustExec(t, d, `INSERT INTO pr_comment (task_id, pr_url, body, action, status, path, line, quote, created_at)
	   VALUES (1, ?, 'PRRT_1', 'resolve', 'pending', 'lib/a.ts', 42, '@dana: extract it', 100)`, pr)
	bare := mustExec(t, d, `INSERT INTO pr_comment (task_id, pr_url, body, action, status, created_at) VALUES (1, ?, 'PRRT_2', 'resolve', 'pending', 101)`, pr)
	reply := mustExec(t, d, `INSERT INTO pr_comment (task_id, pr_url, body, action, status, quote, created_at) VALUES (1, ?, 'Fixed.', 'reply', 'pending', '@dana: leak', 102)`, pr)
	edit := mustExec(t, d, `INSERT INTO pr_comment (task_id, pr_url, body, action, status, created_at) VALUES (1, ?, ?, 'edit', 'pending', 103)`,
		pr, `{"title":"New","body":"desc","base":"main","add_label":"x","add_reviewer":["a","b"]}`)
	slack := mustExec(t, d, `INSERT INTO slack_sent (task_id, channel, channel_name, text, status, created_at) VALUES (1, 'C1', NULL, 'hi', 'pending', 104)`)
	jira := mustExec(t, d, `INSERT INTO jira_update (task_id, jira_key, kind, body, context_hash, status, created_at) VALUES (2, 'ABC-1', 'create', 'b', 'h', 'pending', 105)`)
	gmail := mustExec(t, d, `INSERT INTO gmail_sent (task_id, thread_id, to_addr, subject, text, status, created_at) VALUES (2, 't', 'x@example.com', 's', 'mail', 'sent', 106)`)

	rows := s.Pending()
	checks := []struct {
		kind      string
		id        int64
		body, act string
		target    string
		groupKey  string
	}{
		{"pr_comment", resolve, "lib/a.ts:42\n@dana: extract it", "resolve", pr, "pr:" + pr},
		{"pr_comment", bare, "PRRT_2", "resolve", pr, "pr:" + pr},
		{"pr_comment", reply, "Replying to the PR — @dana: leak\n\nFixed.", "reply", pr, "pr:" + pr},
		{"pr_comment", edit, "Title: New\n\ndesc\n\nBase: main\n\nLabel: x\n\nReviewers: a, b", "edit", pr, "pr:" + pr},
		{"slack", slack, "hi", "post", "C1", ""},
		{"jira_update", jira, "b", "create", "ABC-1", "task:2"},
	}
	for _, c := range checks {
		r := find(rows, c.kind, c.id)
		if r == nil {
			t.Fatalf("%s %d missing", c.kind, c.id)
		}
		w := r.Present()
		gk := ""
		if w.GroupKey != nil {
			gk = *w.GroupKey
		}
		if r.Body != c.body || r.Action != c.act || r.Target != c.target || gk != c.groupKey {
			t.Errorf("%s %d: body %q action %q target %q group %q", c.kind, c.id, r.Body, r.Action, r.Target, gk)
		}
	}
	if find(rows, "gmail", gmail) != nil || find(s.History(), "gmail", gmail) == nil {
		t.Error("a sent mail is history, not pending")
	}
	if rows[0].CreatedAt != 105 {
		t.Errorf("newest first: %+v", rows[0])
	}
	if got := len(s.ForTask(1)); got != 5 {
		t.Errorf("task 1 rows: %d", got)
	}
	if w := rows[0].Present(); w.CreatedAt != 105000 || w.Extension != nil {
		t.Errorf("present: %+v", w)
	}
}

func TestOffExtensionHidesItsBuffer(t *testing.T) {
	s, d := newService(t, `{"extensions":{"disabled":["slack"]}}`)
	id := mustExec(t, d, `INSERT INTO slack_sent (task_id, channel, text, status) VALUES (1, 'C1', 'hi', 'pending')`)
	if find(s.Pending(), "slack", id) != nil {
		t.Error("slack off: its rows are not listed")
	}
}

type fakeExt struct {
	rows    []Row
	decided []int64
}

func (f *fakeExt) OutboundRows() []Row { return f.rows }
func (f *fakeExt) DecideOutbound(_ context.Context, _ string, id int64, _ string) error {
	f.decided = append(f.decided, id)
	return nil
}

func TestWithdraw(t *testing.T) {
	s, d := newService(t, "")
	ext := "acme"
	task := int64(1)
	fx := &fakeExt{rows: []Row{{Kind: "extension", Extension: &ext, ID: 9, TaskID: &task, Status: "pending", CreatedAt: 1 << 40}}}
	s.Extensions = fx
	slack := mustExec(t, d, `INSERT INTO slack_sent (task_id, channel, text, status) VALUES (1, 'C1', 'hi', 'pending')`)
	sent := mustExec(t, d, `INSERT INTO slack_sent (task_id, channel, text, status) VALUES (1, 'C1', 'gone', 'sent')`)
	jira := mustExec(t, d, `INSERT INTO jira_update (task_id, jira_key, kind, body, context_hash, status) VALUES (1, 'A-1', 'comment', 'b', 'h', 'pending')`)
	gm := mustExec(t, d, `INSERT INTO gmail_sent (task_id, thread_id, to_addr, subject, text, status) VALUES (1, 't', 'x', 's', 'm', 'pending')`)
	for _, c := range []struct {
		kind string
		id   int64
	}{{"slack", slack}, {"jira_update", jira}, {"gmail", gm}, {"extension", 9}} {
		w, err := s.Withdraw(context.Background(), 1, c.kind, c.id)
		if err != nil || w.Status != "cancelled" {
			t.Errorf("%s: %v %+v", c.kind, err, w)
		}
	}
	if len(fx.decided) != 1 {
		t.Error("an extension row goes through its own door")
	}
	if _, err := s.Withdraw(context.Background(), 1, "slack", sent); err == nil || err.Error() != "that slack row is already sent" {
		t.Errorf("decided row: %v", err)
	}
	if _, err := s.Withdraw(context.Background(), 2, "slack", slack); err == nil || err.Error() != fmt.Sprintf("slack row %d on this task not found", slack) {
		t.Errorf("another task's row: %v", err)
	}
}

func TestGmailQueue(t *testing.T) {
	s, d := newService(t, `{"gmail":{"agent_reply_suffix":"— sent by {me}"},"google":{"account":"me@example.com"}}`)
	g := s.Gmail
	tid := int64(1)
	id, fireAt, err := g.Enqueue(GmailInput{TaskID: &tid, ThreadID: "t", ToAddr: "a@example.com", Subject: "s", Text: "hello"})
	if err != nil || fireAt != nil {
		t.Fatalf("enqueue: %v %v", err, fireAt)
	}
	if g.Approve(context.Background(), id) {
		t.Fatal("no Send wired: nothing is claimed")
	}
	var sentText string
	finished := 0
	g.Send = func(_ context.Context, r GmailRow, text string) (string, error) { sentText = text; return "msg-1", nil }
	g.FinishTask = func(*int64) { finished++ }
	if !g.Approve(context.Background(), id) || sentText != "hello\n\n— sent by me@example.com" || finished != 1 {
		t.Fatalf("send: %q %d", sentText, finished)
	}
	r, _ := g.Get(id)
	if r.Status != "sent" || r.Text != sentText || *r.SentMessageID != "msg-1" {
		t.Errorf("row: %+v", r)
	}
	// Failure: the row is failed with the reason and cannot be re-approved (pending-only claim).
	id2, _, _ := g.Enqueue(GmailInput{ThreadID: "t", ToAddr: "a", Subject: "s", Text: "mine"})
	g.Send = func(_ context.Context, r GmailRow, text string) (string, error) {
		sentText = text
		return "", errors.New("quota")
	}
	if g.Approve(context.Background(), id2) || sentText != "mine" {
		t.Errorf("a task-less row is never badged: %q", sentText)
	}
	r2, _ := g.Get(id2)
	if r2.Status != "failed" || *r2.Error != "quota" || g.Approve(context.Background(), id2) || g.Cancel(id2) {
		t.Errorf("failed row: %+v", r2)
	}
	// Pending list: NULL fire_at last.
	a, _, _ := g.Enqueue(GmailInput{ThreadID: "t", ToAddr: "a", Subject: "s", Text: "held"})
	b, _, _ := g.Enqueue(GmailInput{ThreadID: "t", ToAddr: "a", Subject: "s", Text: "timed"})
	mustExec(t, d, `UPDATE gmail_sent SET fire_at = 5 WHERE id = ?`, b)
	p, _ := g.Pending()
	if len(p) != 2 || p[0].ID != b || p[1].ID != a {
		t.Errorf("pending order: %+v", p)
	}
}
