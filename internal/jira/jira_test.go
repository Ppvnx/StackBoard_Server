package jira

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// fakeJira is a Jira site: it answers from routes and records every call.
type fakeJira struct {
	mu     sync.Mutex
	calls  []string // "METHOD /path?query"
	bodies map[string]string
	routes map[string]any // "METHOD /path" → JSON answer (a string is sent raw); absent = 404
}

func (f *fakeJira) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	call := r.Method + " " + r.URL.Path
	f.mu.Lock()
	f.calls = append(f.calls, call+"?"+r.URL.RawQuery)
	f.bodies[call] = string(b)
	ans, ok := f.routes[call]
	f.mu.Unlock()
	if !ok {
		http.Error(w, `{"errorMessages":["nope"]}`, 404)
		return
	}
	if s, isStr := ans.(string); isStr {
		_, _ = io.WriteString(w, s)
		return
	}
	_ = json.NewEncoder(w).Encode(ans)
}

func (f *fakeJira) called(prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			out = append(out, c)
		}
	}
	return out
}

type rig struct {
	s    *Service
	db   *sql.DB
	jira *fakeJira
	bus  *bus.Bus
}

// newRig builds a Service over a temp DB and settings file; settingsJSON may use {HOST} for the fake.
func newRig(t *testing.T, settingsJSON string) *rig {
	t.Helper()
	f := &fakeJira{bodies: map[string]string{}, routes: map[string]any{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	d, err := db.Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	path := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(path, []byte(strings.ReplaceAll(settingsJSON, "{HOST}", srv.URL)), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := settings.Open(path, settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	b := bus.New()
	ts := &tasks.Service{DB: d, Bus: b, Settings: st}
	return &rig{s: &Service{DB: d, Bus: b, Settings: st, Tasks: ts}, db: d, jira: f, bus: b}
}

const configured = `{"jira":{"enabled":true,"host":"{HOST}","email":"me@example.com","api_token":"t","project_key":"ABC",
  "status_map":{"backlog":"To Do","in_progress":"In Progress","done":"Done","blocked":"Blocked"}}}`

func (r *rig) task(t *testing.T, key, column string) int64 {
	t.Helper()
	res, err := r.db.Exec(`INSERT INTO task (title, description, column_id, jira_key) VALUES (?, '', ?, ?)`, "t "+key, column, key)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

func (r *rig) col(t *testing.T, q string, args ...any) any {
	t.Helper()
	var v any
	if err := r.db.QueryRow(q, args...).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// ── the mirror's pure rules (test/jira-sync-candidates.test.mjs) ──────────

func TestProjectIssuesJQL(t *testing.T) {
	const scope = "((sprint in openSprints() AND sprint not in futureSprints()) OR assignee = currentUser() OR (issuetype = Epic AND statusCategory != Done))"
	if got := ProjectIssuesJQL("ING", 0); got != `project = "ING" AND `+scope+` ORDER BY updated DESC` {
		t.Error(got)
	}
	if got := ProjectIssuesJQL("ING", 15); got != `project = "ING" AND updated >= "-15m" ORDER BY updated DESC` {
		t.Error(got)
	}
	if got := ProjectIssuesJQL("ING", 0.5); !strings.Contains(got, `"-1m"`) { // whole minutes, rounded UP
		t.Error(got)
	}
}

func TestShouldFile(t *testing.T) {
	me := &Self{AccountID: "acc-me"}
	other, mine := "acc-other", "acc-me"
	for _, c := range []struct {
		since    float64
		inSprint bool
		assignee *string
		me       *Self
		want     bool
		typ      string
		cat      string
	}{
		{15, true, &other, me, true, "", ""},
		{15, false, &mine, me, true, "", ""},
		{15, false, &other, me, false, "", ""},
		{15, false, nil, me, false, "", ""},
		{15, false, nil, nil, false, "", ""},
		{15, true, nil, nil, true, "", ""},
		{15, false, nil, nil, true, "Epic", ""},
		{15, false, nil, nil, false, "Epic", "done"}, // a closed epic is not filed
		{0, false, &other, nil, true, "", ""},        // the full pass files whatever its scoped JQL returned
	} {
		if got := shouldFile(c.since, Issue{InSprint: c.inSprint, AssigneeAccountID: c.assignee, IssueType: c.typ, StatusCategory: c.cat}, c.me); got != c.want {
			t.Errorf("%+v: got %v", c, got)
		}
	}
}

func TestPulledColumn(t *testing.T) {
	m := map[string]string{"obsolete": "Blocked"}
	for _, c := range []string{"obsolete", "blocked", "in_review", "awaiting_user_action", "pending_done", "backlog"} {
		if got := pulledColumn(c, false, "Blocked", m); got != "" {
			t.Errorf("%s: an inbound sync never re-derives a column, got %q", c, got)
		}
	}
	for _, c := range []string{"obsolete", "in_progress", "in_review", "blocked", "backlog", "done"} {
		if got := pulledColumn(c, true, "Done", m); got != "done" {
			t.Errorf("%s: a closed ticket pulls to done, got %q", c, got)
		}
	}
	if got := pulledColumn("in_review", true, "Won't Do", map[string]string{"obsolete": "Won't Do"}); got != "obsolete" {
		t.Error(got)
	}
	if got := pulledColumn("in_review", true, "", map[string]string{}); got != "done" {
		t.Error("an unmapped obsolete is inert, even for a status-less ticket:", got)
	}
	if got := pulledColumn("done", false, "To Do", m); got != "backlog" {
		t.Error("a reopened ticket comes back:", got)
	}
}

func TestArchiveDecision(t *testing.T) {
	for _, c := range []struct {
		col                             string
		archived, jiraDone, board, live bool
		want                            string
	}{
		{"awaiting_user_action", false, true, false, true, "keep"},
		{"awaiting_user_action", true, false, false, true, "unarchive"},
		{"in_progress", false, true, false, false, "keep"},
		{"in_testing", false, true, false, false, "keep"},
		{"in_progress", true, false, false, false, "unarchive"},
		{"done", false, false, false, false, "archive"},
		{"in_review", false, true, false, false, "archive"},
		{"done", false, false, true, false, "keep"},
		{"in_review", true, false, true, false, "unarchive"},
		{"done", true, false, false, false, "keep"},
	} {
		if got := archiveDecision(c.col, c.archived, c.jiraDone, c.board, c.live); got != c.want {
			t.Errorf("%+v: got %s", c, got)
		}
	}
}

// ── nothing reaches the network unconfigured ──────────────────────────────

func TestUnconfiguredNeverCallsOut(t *testing.T) {
	r := newRig(t, `{"jira":{"host":"{HOST}","email":"","api_token":""}}`)
	ctx := context.Background()
	id := r.task(t, "ABC-1", "backlog")
	r.s.OnColumnChange(id, "in_progress", "")
	if _, err := r.s.FetchIssue(ctx, "ABC-1"); err == nil || err.Error() != "jira not configured" {
		t.Errorf("fetch: %v", err)
	}
	if ok, err := r.s.UpdateIssueSummary(ctx, "ABC-1", "x"); ok || err != nil {
		t.Error("an unconfigured write is false, never a silent success")
	}
	if cs, err := r.s.FetchComments(ctx, "ABC-1"); cs != nil || err != nil {
		t.Error(cs, err)
	}
	if _, err := r.s.SyncPass(ctx, 0); err != errIncomplete {
		t.Error(err)
	}
	// The extension switched off is unconfigured too, whatever the credentials say.
	off := newRig(t, `{"extensions":{"disabled":["jira"]},"jira":{"host":"{HOST}","email":"a","api_token":"b"}}`)
	if off.s.Configured() {
		t.Error("a disabled extension is not configured")
	}
	if len(r.jira.calls)+len(off.jira.calls) != 0 {
		t.Errorf("calls: %v %v", r.jira.calls, off.jira.calls)
	}
}

// ── the column seam ───────────────────────────────────────────────────────

func TestOnColumnChange(t *testing.T) {
	r := newRig(t, configured)
	r.jira.routes["GET /rest/api/3/issue/ABC-1"] = map[string]any{"fields": map[string]any{"status": map[string]any{"name": "To Do"}}}
	r.jira.routes["GET /rest/api/3/issue/ABC-1/transitions"] = map[string]any{"transitions": []any{
		map[string]any{"id": "11", "name": "In Progress"}, map[string]any{"id": "21", "name": "Blocked"}}}
	r.jira.routes["POST /rest/api/3/issue/ABC-1/transitions"] = map[string]any{}
	r.jira.routes["POST /rest/api/3/issue/ABC-1/comment"] = map[string]any{}
	r.jira.routes["GET /rest/agile/1.0/board"] = map[string]any{"values": []any{map[string]any{"id": 7}}}
	r.jira.routes["GET /rest/agile/1.0/board/7/sprint"] = map[string]any{"values": []any{map[string]any{"id": 99}}}
	r.jira.routes["POST /rest/agile/1.0/sprint/99/issue"] = map[string]any{}
	id := r.task(t, "ABC-1", "in_progress")
	changed := make(chan any, 4)
	r.bus.On(bus.TaskChanged, func(p any) { changed <- p })

	r.s.OnColumnChange(id, "in_progress", "")
	if got := r.jira.bodies["POST /rest/api/3/issue/ABC-1/transitions"]; got != `{"transition":{"id":"11"}}` {
		t.Errorf("transition body %s", got)
	}
	if got := r.jira.bodies["POST /rest/agile/1.0/sprint/99/issue"]; got != `{"issues":["ABC-1"]}` {
		t.Errorf("sprint body %s", got)
	}
	if r.col(t, `SELECT jira_in_sprint FROM task WHERE id = ?`, id) != int64(1) {
		t.Error("a move off backlog wears In Sprint")
	}
	if len(changed) != 1 {
		t.Error("the flag flip is announced once")
	}
	if len(r.jira.called("POST /rest/api/3/issue/ABC-1/comment")) != 0 {
		t.Error("only blocked comments")
	}

	// Already there: no transition (no "In Progress → In Progress" noise); blocked with a reason comments.
	r.jira.routes["GET /rest/api/3/issue/ABC-1"] = map[string]any{"fields": map[string]any{"status": map[string]any{"name": "blocked"}}}
	n := len(r.jira.called("POST /rest/api/3/issue/ABC-1/transitions"))
	r.s.OnColumnChange(id, "blocked", "  waiting on OPS-412 ")
	if len(r.jira.called("POST /rest/api/3/issue/ABC-1/transitions")) != n {
		t.Error("a move between columns of one status must not transition")
	}
	if got := r.jira.bodies["POST /rest/api/3/issue/ABC-1/comment"]; !strings.Contains(got,
		`"content":[{"content":[{"text":"Blocked due to: waiting on OPS-412","type":"text"}],"type":"paragraph"}]`) {
		t.Errorf("one comment, the template with the trimmed reason: %s", got)
	}
	if len(changed) != 1 {
		t.Error("an already-in-sprint card is not re-announced")
	}

	// A local key never round-trips.
	before := len(r.jira.calls)
	r.s.OnColumnChange(r.task(t, "SB-3", "backlog"), "in_progress", "")
	if len(r.jira.calls) != before {
		t.Error("SB- keys are local-only")
	}
}

func TestTitleAndParentHooks(t *testing.T) {
	r := newRig(t, configured)
	ctx := context.Background()
	id := r.task(t, "ABC-2", "backlog")
	r.jira.routes["PUT /rest/api/3/issue/ABC-2"] = map[string]any{}
	if err := r.s.OnTitleChange(ctx, id, "New name"); err != nil {
		t.Fatal(err)
	}
	if got := r.jira.bodies["PUT /rest/api/3/issue/ABC-2"]; got != `{"fields":{"summary":"New name"}}` {
		t.Error(got)
	}
	local := "SB-9"
	before := len(r.jira.calls)
	if err := r.s.OnParentChange(ctx, id, &local); err != nil || len(r.jira.calls) != before {
		t.Error("a local epic stays local")
	}
	if err := r.s.OnParentChange(ctx, id, nil); err != nil {
		t.Fatal(err)
	}
	if got := r.jira.bodies["PUT /rest/api/3/issue/ABC-2"]; got != `{"fields":{"parent":null}}` {
		t.Error(got)
	}
	delete(r.jira.routes, "PUT /rest/api/3/issue/ABC-2")
	if err := r.s.OnTitleChange(ctx, id, "x"); err == nil || !strings.HasPrefix(err.Error(), "jira 404: ") {
		t.Errorf("a Jira failure is surfaced: %v", err)
	}
}

// ── the mirror pass ───────────────────────────────────────────────────────

func issue(key, summary, status, category, assignee string, sprint bool) map[string]any {
	f := map[string]any{"summary": summary, "status": map[string]any{"name": status, "statusCategory": map[string]any{"key": category}},
		"issuetype": map[string]any{"name": "Task"},
		"description": map[string]any{"type": "doc", "content": []any{map[string]any{"type": "paragraph",
			"content": []any{map[string]any{"type": "text", "text": "about " + key}}}}}}
	if assignee != "" {
		f["assignee"] = map[string]any{"accountId": assignee, "displayName": "N " + assignee}
	}
	state := "closed"
	if sprint {
		state = "active"
	}
	f["customfield_7"] = []any{map[string]any{"state": state}}
	return map[string]any{"key": key, "fields": f}
}

func TestSyncPass(t *testing.T) {
	r := newRig(t, configured)
	ctx := context.Background()
	r.jira.routes["GET /rest/api/3/field"] = []any{map[string]any{"id": "customfield_7", "schema": map[string]any{"custom": "com.pyxis.greenhopper.jira:gh-sprint"}}}
	r.jira.routes["GET /rest/api/3/myself"] = map[string]any{"accountId": "acc-me", "displayName": "Me"}
	stale := r.task(t, "ABC-1", "in_review") // closed in Jira → pulled to done
	reopened := r.task(t, "ABC-2", "done")   // reopened → back to backlog
	sticky := r.task(t, "ABC-3", "obsolete") // a user's column stays
	gone := r.task(t, "ABC-9", "done")       // not on the board, done → archived on a FULL pass
	worked := r.task(t, "ABC-8", "in_progress")
	orch := r.task(t, "SB-1", "done")
	_, _ = r.db.Exec(`UPDATE task SET orchestrator = '{"kind":"child"}' WHERE id = ?`, orch)
	_, _ = r.db.Exec(`UPDATE task SET jira_in_sprint = 1 WHERE id = ?`, sticky)
	r.jira.routes["GET /rest/api/3/search/jql"] = map[string]any{"isLast": true, "issues": []any{
		issue("ABC-1", "One", "Done", "done", "", false),
		issue("ABC-2", "Two", "To Do", "new", "", true),
		issue("ABC-3", "Three", "Blocked", "indeterminate", "", false),
		issue("ABC-4", "Four (new, mine)", "To Do", "new", "acc-me", false),
		issue("ABC-5", "Five (new, not in scope)", "To Do", "new", "acc-x", false),
	}}
	r.jira.routes["GET /rest/agile/1.0/board"] = map[string]any{"values": []any{map[string]any{"id": 42}}}
	r.jira.routes["GET /rest/greenhopper/1.0/xboard/work/allData.json"] = map[string]any{"issuesData": map[string]any{
		"issues": []any{map[string]any{"key": "ABC-2"}}}}

	// Incremental: project-wide, files only sprint tickets and mine; never archives.
	res, err := r.s.SyncPass(ctx, 15)
	if err != nil {
		t.Fatal(err)
	}
	if res != (SyncResult{Total: 5, Created: 1, Updated: 3, Removed: 0}) {
		t.Errorf("incremental %+v", res)
	}
	if q := r.jira.called("GET /rest/api/3/search/jql")[0]; !strings.Contains(q, "updated+%3E%3D+%22-15m%22") || !strings.Contains(q, "customfield_7") {
		t.Errorf("incremental query %s", q)
	}
	if r.col(t, `SELECT COUNT(*) FROM task WHERE jira_key = 'ABC-5'`) != int64(0) {
		t.Error("an out-of-scope ticket is not filed by an incremental pass")
	}
	if r.col(t, `SELECT seen_at IS NULL AND column_id = 'backlog' AND description = 'about ABC-4' FROM task WHERE jira_key = 'ABC-4'`) != int64(1) {
		t.Error("a filed card starts NEW, in backlog, with its flattened description")
	}
	for id, want := range map[int64]string{stale: "done", reopened: "backlog", sticky: "obsolete", worked: "in_progress"} {
		if got := r.col(t, `SELECT column_id FROM task WHERE id = ?`, id); got != want {
			t.Errorf("task %d: %v, want %s", id, got, want)
		}
	}
	if r.col(t, `SELECT jira_in_sprint FROM task WHERE id = ?`, sticky) != int64(0) {
		t.Error("the fetched issue re-sets its sprint flag")
	}
	if len(r.jira.called("GET /rest/greenhopper")) != 0 {
		t.Error("the archive sweep runs on a full pass only")
	}

	// Full: the sweep archives what is done and off the board, never a worked card or an orchestrator row.
	res, err = r.s.SyncPass(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Removed != 2 { // ABC-9 (done locally) and ABC-1 (done in Jira); ABC-2 is on the board
		t.Errorf("full %+v", res)
	}
	for id, want := range map[int64]int64{gone: 1, stale: 1, reopened: 0, worked: 0, orch: 0} {
		if got := r.col(t, `SELECT archived FROM task WHERE id = ?`, id); got != want {
			t.Errorf("task %d archived=%v, want %d", id, got, want)
		}
	}
	if q := r.jira.called("GET /rest/api/3/search/jql")[1]; !strings.Contains(q, "openSprints") {
		t.Errorf("full query %s", q)
	}
	if r.s.view().boardID() != 42 {
		t.Error("a discovered board id is saved")
	}
}

func TestSyncCronCadence(t *testing.T) {
	r := newRig(t, strings.Replace(configured, `"enabled":true`, `"enabled":false`, 1))
	var lines []string
	logf := func(s string) { lines = append(lines, s) }
	if err := r.s.SyncCron(context.Background(), logf); err != nil || !reflect.DeepEqual(lines, []string{"jira not configured — skipped"}) {
		t.Fatal(err, lines)
	}
	r = newRig(t, configured)
	r.jira.routes["GET /rest/api/3/field"] = []any{}
	r.jira.routes["GET /rest/agile/1.0/board"] = map[string]any{"values": []any{}}
	lines = nil
	// The fetch fails: the run fails and the clock does not move, so the full pass retries.
	if err := r.s.SyncCron(context.Background(), logf); err == nil || !r.s.lastFullPass.IsZero() {
		t.Fatal("a failed full pass must not advance the clock", err)
	}
	r.jira.routes["GET /rest/api/3/search/jql"] = map[string]any{"isLast": true, "issues": []any{}}
	_ = r.s.SyncCron(context.Background(), logf)
	_ = r.s.SyncCron(context.Background(), logf)
	if !reflect.DeepEqual(lines, []string{"full seen=0 created=0 updated=0 archived=0",
		"incremental(15m) seen=0 created=0 updated=0 archived=0"}) {
		t.Error(lines)
	}
}

// ── the Confluence copy ───────────────────────────────────────────────────

func TestCopyConfluencePageLinksToTheCopy(t *testing.T) {
	// #4919: the copy was made and then attached as `/wiki/pages/resumedraft.action` — Confluence's own
	// draft LIST — so clicking it read as "the document was not duplicated". A draft's editui and webui
	// name the page only in a `?draftId=` query, and a document url is stored without its query.
	r := newRig(t, configured)
	r.jira.routes["GET /wiki/api/v2/pages/5609324546"] = map[string]any{
		"title": "Segment List Details TDD", "spaceId": "98",
		"body": map[string]any{"storage": map[string]any{"value": "<p>hi</p>"}},
	}
	r.jira.routes["POST /wiki/api/v2/pages"] = `{"id":"5639569410","_links":{"base":"https://acme.atlassian.net/wiki",
      "editui":"/pages/resumedraft.action?draftId=5639569410","webui":"/pages/resumedraft.action?draftId=5639569410",
      "tinyui":"/x/AgAlUAE"}}`
	got, err := r.s.CopyConfluencePage(context.Background(), "5609324546")
	if err != nil {
		t.Fatal(err)
	}
	if got != "https://acme.atlassian.net/wiki/x/AgAlUAE" {
		t.Fatalf("copy url = %q", got)
	}
	// The url the client is handed is the url that gets STORED, and it still names the new page.
	if c := tasks.CanonicalDocURL(got); c != got || tasks.ConfluenceContentID(c) != "5639569410" {
		t.Errorf("canonical %q names %q", c, tasks.ConfluenceContentID(c))
	}
	if b := r.jira.bodies["POST /wiki/api/v2/pages"]; !strings.Contains(b, `"status":"draft"`) ||
		!strings.Contains(b, `"title":"Copy of Segment List Details TDD"`) {
		t.Error(b)
	}
}
