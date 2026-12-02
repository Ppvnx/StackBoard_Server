package jira

import (
	"context"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
)

func TestParseBodies(t *testing.T) {
	if s, d := ParseCreateBody("  Fix it \n\nThe scope.\n"); s != "Fix it" || d != "The scope." {
		t.Error(s, d)
	}
	if d, r := ParseBulkBody("Closed 30+ days — 55 tickets\n nobody reviews it "); d != 30 || r != "nobody reviews it" {
		t.Error(d, r)
	}
	if d, _ := ParseBulkBody("Everything old\nwhy"); !math.IsNaN(d) {
		t.Error(d)
	}
}

func TestQueueRules(t *testing.T) {
	r := newRig(t, `{"jira":{"update_on_timeout":"hold"}}`)
	ctx := context.Background()
	epic := r.task(t, "ABC-100", "backlog")
	_, _ = r.db.Exec(`UPDATE task SET jira_issue_type = 'Epic', archived = 1 WHERE id = ?`, epic)
	asker := r.task(t, "ABC-1", "in_progress")
	worked := r.task(t, "ABC-7", "in_review")
	events := 0
	r.bus.On(bus.JiraUpdateQueueChanged, func(any) { events++ })

	refuse := func(kind, key, body, want string) {
		t.Helper()
		if _, _, err := r.s.Queue(ctx, asker, key, kind, body); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s %s %q: %v, want %q", kind, key, body, err, want)
		}
	}
	refuse("comment", "ABC-1", "   ", "the body is empty")
	refuse("parent", "ABC-1", "ABC-999", "ABC-999 is not an epic on this board")
	refuse("create", "ABC-999", "Title", "a new issue must name an existing epic")
	refuse("status", "ABC-7", "Done", "ABC-7 is being worked on in StackBoard (its card is in In Review)")
	refuse("bulk_approve", "task-1", "Everything old\nwhy", "day window")
	refuse("bulk_approve", "task-1", "Closed 30+ days", "needs a reason")
	if events != 0 {
		t.Error("a refusal queues nothing")
	}

	row, dup, err := r.s.Queue(ctx, asker, "ABC-1", "parent", " ABC-100 ")
	if err != nil || dup || row.Body != "ABC-100" || row.FireAt != nil || row.Status != "pending" {
		t.Fatalf("an ARCHIVED epic is still a known one, and hold means no countdown: %+v %v %v", row, dup, err)
	}
	again, dup, _ := r.s.Queue(ctx, asker, "ABC-1", "parent", "ABC-100")
	if !dup || again.ID != row.ID {
		t.Error("a retried call finds its own row")
	}
	if _, _, err := r.s.Queue(ctx, asker, "ABC-515", "status", "Done"); err != nil {
		t.Error("a ticket no card tracks may move:", err)
	}
	for _, c := range []string{"backlog", "obsolete", "done"} {
		_, _ = r.db.Exec(`UPDATE task SET column_id = ? WHERE id = ?`, c, worked)
		if _, _, err := r.s.Queue(ctx, asker, "ABC-7", "status", "To "+c); err != nil {
			t.Error(c, err)
		}
	}
	if events != 5 {
		t.Errorf("each new row emits once: %d", events)
	}
	if got := r.s.KnownEpics(ctx); !reflect.DeepEqual(got, []Epic{{"ABC-100", "t ABC-100"}}) {
		t.Error(got)
	}
}

func TestFireAtHonoursTheTimeoutPolicy(t *testing.T) {
	r := newRig(t, `{"jira":{"update_on_timeout":"post","update_delay_minutes":0}}`)
	if at := r.s.fireAt(r.s.view()); at == nil {
		t.Fatal("post gives a countdown")
	} else if d := *at - nowUnix(); d < -1 || d > 1 {
		t.Error("a legit 0 is kept:", d)
	}
	r = newRig(t, `{"jira":{"update_on_timeout":"reject","update_delay_minutes":"x"}}`)
	if d := *r.s.fireAt(r.s.view()) - nowUnix(); d < 599 || d > 601 {
		t.Error("a non-number is the default 10 minutes:", d)
	}
}

func TestApplyUnconfiguredFailsHonestly(t *testing.T) {
	r := newRig(t, `{"jira":{"update_on_timeout":"hold"}}`)
	ctx := context.Background()
	id := r.task(t, "ABC-1", "backlog")
	row, _, _ := r.s.Queue(ctx, id, "ABC-1", "title", "Renamed")
	if r.s.Approve(ctx, row.ID) {
		t.Fatal("nothing applied")
	}
	got := r.s.UpdateRow(ctx, row.ID)
	if got.Status != "failed" || got.Error == nil || *got.Error != "Jira is not configured" || got.FireAt != nil {
		t.Fatalf("%+v", got)
	}
	if !r.s.Cancel(row.ID) || r.s.Cancel(row.ID) || r.s.Approve(ctx, row.ID) {
		t.Error("a failed row cancels once; a cancelled one is final")
	}
	if r.col(t, `SELECT title FROM task WHERE id = ?`, id) != "t ABC-1" {
		t.Error("no local mirror without Jira")
	}
}

func TestApplyAgainstJira(t *testing.T) {
	r := newRig(t, strings.Replace(configured, `"project_key":"ABC",`, `"project_key":"ABC","update_on_timeout":"hold","agent_comment_suffix":"🤖 Reviewed by {me}",`, 1))
	ctx := context.Background()
	r.jira.routes["PUT /rest/api/3/issue/ABC-1"] = map[string]any{}
	r.jira.routes["PUT /rest/api/3/issue/ABC-2"] = map[string]any{}
	r.jira.routes["POST /rest/api/3/issue/ABC-1/comment"] = map[string]any{}
	r.jira.routes["GET /rest/api/3/myself"] = map[string]any{"accountId": "a1", "displayName": "Pat Lee"}
	r.jira.routes["GET /rest/api/3/issue/ABC-1"] = map[string]any{"fields": map[string]any{"status": map[string]any{"name": "To Do"}}}
	r.jira.routes["GET /rest/api/3/issue/ABC-1/transitions"] = map[string]any{"transitions": []any{
		map[string]any{"id": "5", "name": "Close", "to": map[string]any{"name": "Done"}}}}
	r.jira.routes["POST /rest/api/3/issue/ABC-1/transitions"] = map[string]any{}
	own := r.task(t, "ABC-1", "backlog")
	changed := 0
	r.bus.On(bus.TaskChanged, func(any) { changed++ })

	// Queued in an order the per-ticket approve must not follow.
	comment, _, _ := r.s.Queue(ctx, own, "ABC-1", "comment", "Shipped it.")
	status, _, _ := r.s.Queue(ctx, own, "ABC-1", "status", "done")
	title, _, _ := r.s.Queue(ctx, own, "ABC-1", "title", "Renamed")
	other, _, _ := r.s.Queue(ctx, own, "ABC-2", "title", "Not mine")
	applied, failed, rows := r.s.ApproveTask(ctx, own)
	if applied != 4 || failed != 0 || len(rows) != 0 {
		t.Fatalf("%d %d %+v", applied, failed, rows)
	}
	var order []string
	for _, c := range r.jira.calls {
		if !strings.HasPrefix(c, "GET ") {
			order = append(order, strings.SplitN(c, "?", 2)[0])
		}
	}
	if !reflect.DeepEqual(order, []string{"PUT /rest/api/3/issue/ABC-1", "PUT /rest/api/3/issue/ABC-2",
		"POST /rest/api/3/issue/ABC-1/comment", "POST /rest/api/3/issue/ABC-1/transitions"}) {
		t.Errorf("kind order, then id: %v", order)
	}
	if r.col(t, `SELECT title FROM task WHERE id = ?`, own) != "Renamed" {
		t.Error("the asking task's own issue mirrors its title")
	}
	if got := r.s.UpdateRow(ctx, comment.ID).Body; got != "Shipped it.\n\n🤖 Reviewed by Pat Lee" {
		t.Errorf("the badge goes on at APPLY time, named for the account it posts as: %q", got)
	}
	if !strings.Contains(r.jira.bodies["POST /rest/api/3/issue/ABC-1/comment"], "Reviewed by Pat Lee") {
		t.Error(r.jira.bodies["POST /rest/api/3/issue/ABC-1/comment"])
	}
	if got := r.jira.bodies["POST /rest/api/3/issue/ABC-1/transitions"]; got != `{"transition":{"id":"5"}}` {
		t.Error("a status is matched on where the transition LEADS:", got)
	}
	if changed != 3 { // title, title (other issue), status; never comment or create
		t.Errorf("task.changed %d", changed)
	}
	for _, id := range []int64{status.ID, title.ID, other.ID} {
		if r.s.UpdateRow(ctx, id).Status != "sent" {
			t.Error(id)
		}
	}

	// Re-checked at apply: the card was started while the row sat pending.
	worked := r.task(t, "ABC-3", "backlog")
	row, _, err := r.s.Queue(ctx, own, "ABC-3", "status", "Won't Do")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = r.db.Exec(`UPDATE task SET column_id = 'in_review' WHERE id = ?`, worked)
	r.s.Approve(ctx, row.ID)
	if got := r.s.UpdateRow(ctx, row.ID); got.Status != "failed" || !strings.Contains(*got.Error, "being worked on") {
		t.Errorf("%+v", got)
	}
}

func TestBulkApprove(t *testing.T) {
	r := newRig(t, `{"jira":{"update_on_timeout":"hold"}}`)
	ctx := context.Background()
	asker := r.task(t, "SB-999", "in_progress")
	old := r.task(t, "ABC-1", "backlog")
	fresh := r.task(t, "ABC-2", "backlog")
	oldRow, _, _ := r.s.Queue(ctx, old, "ABC-1", "comment", "what shipped")
	freshRow, _, _ := r.s.Queue(ctx, fresh, "ABC-2", "comment", "recent")
	_, _ = r.db.Exec(`UPDATE task SET column_id = 'done', done_at = unixepoch() - 90*86400, updated_at = unixepoch() WHERE id = ?`, old)
	_, _ = r.db.Exec(`UPDATE task SET column_id = 'done', done_at = unixepoch() - 86400 WHERE id = ?`, fresh)
	ask, _, err := r.s.Queue(ctx, asker, "SB-999", "bulk_approve", "Closed 30+ days — 1 ticket\nnobody reviews last spring")
	if err != nil {
		t.Fatal(err)
	}
	if ids, rows := r.s.ClosedCandidates(ctx, 30); !reflect.DeepEqual(ids, []int64{old}) || rows != 1 {
		t.Error("closed-ness is done_at; a bulk ask is never its own candidate", ids, rows)
	}
	r.s.Approve(ctx, ask.ID)
	if got := r.s.UpdateRow(ctx, ask.ID); got.Status != "failed" || *got.Error != "every one of 1 change(s) failed" {
		t.Errorf("an ask whose every change failed says so: %+v", got)
	}
	if r.s.UpdateRow(ctx, oldRow.ID).Status != "failed" || r.s.UpdateRow(ctx, freshRow.ID).Status != "pending" {
		t.Error("only the closed ticket was swept")
	}
	if _, _, _, err := r.s.ApproveClosed(ctx, 30, "  "); err == nil {
		t.Error("a bulk approval needs a reason")
	}
}

func TestSweep(t *testing.T) {
	for policy, want := range map[string]string{"hold": "pending", "reject": "cancelled", "post": "failed"} {
		r := newRig(t, `{"jira":{"update_on_timeout":"`+policy+`"}}`)
		ctx := context.Background()
		id := r.task(t, "ABC-1", "backlog")
		res, _ := r.db.Exec(`INSERT INTO jira_update (task_id, jira_key, kind, body, context_hash, status, fire_at)
		   VALUES (?, 'ABC-1', 'comment', 'x', 'h', 'pending', unixepoch() - 5)`, id)
		row, _ := res.LastInsertId()
		var lines []string
		_ = r.s.Sweep(ctx, func(s string) { lines = append(lines, s) })
		if got := r.s.UpdateRow(ctx, row).Status; got != want {
			t.Errorf("%s: %s (%v)", policy, got, lines)
		}
	}
}

func nowUnix() int64 { return time.Now().Unix() }
