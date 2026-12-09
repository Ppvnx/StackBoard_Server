package prcomments

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/github"
	"github.com/Ppvnx/StackBoard_Server/internal/github/ghtest"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// noAccounts answers gh's account discovery with nothing, so every call is plain gh.
const noAccounts = `case "$1 $2" in "api user"|"auth status"|"api user/orgs") exit 1 ;; esac`

func newQueue(t *testing.T, settingsJSON string) (*Queue, *sql.DB) {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	path := filepath.Join(t.TempDir(), "settings.json")
	if settingsJSON != "" {
		if err := os.WriteFile(path, []byte(settingsJSON), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	st, err := settings.Open(path, settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return &Queue{DB: d, Settings: st.Get, Bus: bus.New()}, d
}

func fake(t *testing.T, script string) string {
	t.Helper()
	bin, log := ghtest.Fake(t, noAccounts+"\n"+script)
	old := github.Bin
	github.Bin = bin
	t.Cleanup(func() { github.Bin = old })
	return log
}

// ghCalls is the recorded argv of every non-discovery call.
func ghCalls(t *testing.T, log string) [][]string {
	var out [][]string
	for _, c := range ghtest.Calls(t, log) {
		argv := c[1:]
		if j := strings.Join(argv, " "); strings.HasPrefix(j, "api user") || strings.HasPrefix(j, "auth ") {
			continue
		}
		out = append(out, argv)
	}
	return out
}

func i64(n int64) *int64   { return &n }
func str(s string) *string { return &s }
func row(t *testing.T, q *Queue, id int64) Row {
	r, err := q.Get(id)
	if err != nil || r == nil {
		t.Fatalf("row %d: %v", id, err)
	}
	return *r
}

const pr = "https://github.com/acme/app/pull/7"

func TestEveryActionPostsItsArgv(t *testing.T) {
	q, _ := newQueue(t, `{"slack":{"pr_comment_suffix":"🤖 Reviewed by {me}"}}`)
	log := fake(t, `case "$1 $2" in
  "pr view") echo deadbeef ;;
  "pr comment") echo https://github.com/acme/app/pull/7#c1 ;;
  "api repos/acme/app/pulls/7/reviews") echo https://github.com/acme/app/pull/7#r1 ;;
  "api repos/acme/app/pulls/7/comments") echo https://github.com/acme/app/pull/7#d1 ;;
esac`)
	type want struct {
		in   EnqueueInput
		argv [][]string
		body string
	}
	edit := `{"title":" T ","body":"","add_reviewer":["a",""," b"],"junk":1}`
	cases := []want{
		{EnqueueInput{Action: "comment", Body: "nit"}, [][]string{{"pr", "comment", pr, "--body", "nit\n\n🤖 Reviewed"}}, "nit\n\n🤖 Reviewed"},
		{EnqueueInput{Action: "comment", Body: "accept terraform.destroy"}, [][]string{{"pr", "comment", pr, "--body", "accept terraform.destroy"}}, "accept terraform.destroy"},
		{EnqueueInput{Action: "approve", Body: ""}, [][]string{{"api", "repos/acme/app/pulls/7/reviews", "-f", "event=APPROVE", "-f", "body=🤖 Reviewed", "--jq", ".html_url"}}, "🤖 Reviewed"},
		{EnqueueInput{Action: "request_changes", Body: "fix"}, [][]string{{"api", "repos/acme/app/pulls/7/reviews", "-f", "event=REQUEST_CHANGES", "-f", "body=fix\n\n🤖 Reviewed", "--jq", ".html_url"}}, "fix\n\n🤖 Reviewed"},
		{EnqueueInput{Action: "reply", Body: "done", ThreadID: str("PRRT_1")}, [][]string{{"api", "graphql", "-f", "query=mutation($id:ID!,$body:String!){ addPullRequestReviewThreadReply(input:{pullRequestReviewThreadId:$id,body:$body}){ comment{ url } } }", "-f", "id=PRRT_1", "-f", "body=done\n\n🤖 Reviewed", "--jq", ".data.addPullRequestReviewThreadReply.comment.url"}}, "done\n\n🤖 Reviewed"},
		{EnqueueInput{Action: "resolve", Body: " PRRT_2 "}, [][]string{{"api", "graphql", "-f", "query=mutation($id:ID!){ resolveReviewThread(input:{threadId:$id}){ thread{ isResolved } } }", "-F", "id=PRRT_2"}}, " PRRT_2 "},
		{EnqueueInput{Action: "edit", Body: edit}, [][]string{{"pr", "edit", pr, "--title", "T", "--body", "", "--add-reviewer", "a, b"}}, edit},
		{EnqueueInput{Action: "ready"}, [][]string{{"pr", "ready", pr}}, ""},
		{EnqueueInput{Action: "draft"}, [][]string{{"pr", "ready", pr, "--undo"}}, ""},
		{EnqueueInput{Action: "reopen"}, [][]string{{"pr", "reopen", pr}}, ""},
		{EnqueueInput{Action: "close", Body: "superseded"}, [][]string{{"pr", "close", pr, "--comment", "superseded"}}, "superseded"},
		{EnqueueInput{Action: "close"}, [][]string{{"pr", "close", pr}}, ""},
		{EnqueueInput{Action: "merge", Body: "squash msg"}, [][]string{{"pr", "merge", pr, "--squash", "--body", "squash msg"}}, "squash msg"},
		{EnqueueInput{Action: "comment", Body: "inline", Path: str("a.go"), Line: i64(3)}, [][]string{
			{"pr", "view", pr, "--json", "headRefOid", "-q", ".headRefOid"},
			{"api", "repos/acme/app/pulls/7/comments", "-f", "body=inline\n\n🤖 Reviewed", "-f", "commit_id=deadbeef", "-f", "path=a.go", "-F", "line=3", "-f", "side=RIGHT", "--jq", ".html_url"},
		}, "inline\n\n🤖 Reviewed"},
	}
	for _, c := range cases {
		c.in.PRURL = pr
		id, fireAt, err := q.Enqueue(c.in)
		if err != nil || fireAt != nil {
			t.Fatalf("enqueue %s: %v %v (hold ⇒ no fire_at)", c.in.Action, err, fireAt)
		}
		before := len(ghCalls(t, log))
		if !q.Approve(context.Background(), id) {
			t.Fatalf("%s did not post: %+v", c.in.Action, row(t, q, id))
		}
		got := ghCalls(t, log)[before:]
		if !reflect.DeepEqual(got, c.argv) {
			t.Errorf("%s argv:\n got %q\nwant %q", c.in.Action, got, c.argv)
		}
		r := row(t, q, id)
		if r.Status != "sent" || r.Body != c.body {
			t.Errorf("%s stored %q (%s), want %q", c.in.Action, r.Body, r.Status, c.body)
		}
		if q.Approve(context.Background(), id) {
			t.Errorf("%s: a sent row cannot post twice", c.in.Action)
		}
	}
}

func TestInline422RelocatesTopLevel(t *testing.T) {
	q, _ := newQueue(t, `{"slack":{"pr_comment_suffix":""}}`)
	log := fake(t, `case "$1 $2" in
  "pr view") echo abc ;;
  "api repos/acme/app/pulls/7/comments") echo "gh: Validation Failed (HTTP 422)" >&2 ; exit 1 ;;
  "pr comment") echo https://github.com/acme/app/pull/7#top ;;
esac`)
	id, _, _ := q.Enqueue(EnqueueInput{PRURL: pr, Body: "moved code", Path: str("x.ts"), Line: i64(9)})
	if !q.Approve(context.Background(), id) {
		t.Fatal("a refused anchor still lands")
	}
	last := ghCalls(t, log)
	want := []string{"pr", "comment", pr, "--body", "On `x.ts:9` (not in this PR's diff):\n\nmoved code"}
	if !reflect.DeepEqual(last[len(last)-1], want) {
		t.Errorf("relocation: %q", last[len(last)-1])
	}
	r := row(t, q, id)
	if r.Body != want[4] || r.CommentURL == nil || *r.CommentURL != "https://github.com/acme/app/pull/7#top" {
		t.Errorf("stored: %q %v", r.Body, r.CommentURL)
	}
}

func TestFailureIsRetryableAndCancellable(t *testing.T) {
	q, _ := newQueue(t, "")
	fake(t, `echo "  HTTP 403: nope  " >&2; exit 1`)
	id, _, _ := q.Enqueue(EnqueueInput{PRURL: pr, Body: "x"})
	if q.Approve(context.Background(), id) {
		t.Fatal("gh failed")
	}
	r := row(t, q, id)
	if r.Status != "failed" || r.Error == nil || *r.Error != "HTTP 403: nope" {
		t.Fatalf("failed row: %s %v", r.Status, r.Error)
	}
	if !q.Cancel(id) || row(t, q, id).Status != "cancelled" || q.Cancel(id) {
		t.Error("a failed row is the user's to dismiss, once")
	}
}

func TestPostSideEffects(t *testing.T) {
	q, d := newQueue(t, "")
	if _, err := d.Exec(`INSERT INTO task (id, title, jira_key) VALUES (1, 't', 'SB-1')`); err != nil {
		t.Fatal(err)
	}
	fake(t, "")
	var parked, settled, merged []string
	q.Hooks = Hooks{
		ParkReviewer:   func(task int64, url string) { parked = append(parked, url) },
		SettleApproved: func(url string) { settled = append(settled, url) },
		NoteMergedHere: func(url string) { merged = append(merged, url) },
	}
	for _, in := range []EnqueueInput{{Action: "comment", Body: "c", TaskID: i64(1)}, {Action: "comment", Body: "no task"},
		{Action: "approve"}, {Action: "merge"}, {Action: "close"}} {
		in.PRURL = pr
		id, _, _ := q.Enqueue(in)
		q.Approve(context.Background(), id)
	}
	if len(parked) != 1 || len(settled) != 1 || len(merged) != 1 {
		t.Errorf("parked %v settled %v merged %v", parked, settled, merged)
	}
}

func TestGroupApproveOrderAndSweep(t *testing.T) {
	q, _ := newQueue(t, "")
	log := fake(t, "")
	other := "https://github.com/acme/app/pull/8"
	for _, a := range []string{"merge", "comment", "edit", "approve", "reopen"} {
		body := "b"
		if a == "edit" {
			body = `{"title":"t"}`
		}
		q.Enqueue(EnqueueInput{PRURL: pr, Action: a, Body: body})
	}
	q.Enqueue(EnqueueInput{PRURL: other, Body: "elsewhere"})
	applied, failed := q.ApprovePR(context.Background(), pr)
	if applied != 5 || failed != 0 {
		t.Fatalf("applied %d failed %d", applied, failed)
	}
	var verbs []string
	for _, c := range ghCalls(t, log) {
		verbs = append(verbs, c[0]+" "+c[1])
	}
	want := []string{"pr reopen", "pr edit", "pr comment", "api repos/acme/app/pulls/7/reviews", "pr merge"}
	if !reflect.DeepEqual(verbs, want) {
		t.Errorf("order: %v", verbs)
	}
	if n := len(q.ForPR(other)); n != 1 {
		t.Error("another PR's rows are untouched")
	}
	// hold: nothing leaves; reject: due rows are cancelled.
	if err := q.Sweep(context.Background(), nil); err != nil || len(q.ForPR(other)) != 1 {
		t.Error("hold sweeps nothing")
	}
}

func TestSweepPolicies(t *testing.T) {
	q, d := newQueue(t, `{"slack":{"pr_comment_on_timeout":"reject","pr_comment_delay_minutes":0}}`)
	fake(t, "")
	id, fireAt, _ := q.Enqueue(EnqueueInput{PRURL: pr, Body: "x"})
	if fireAt == nil {
		t.Fatal("reject gives the row a fire_at")
	}
	held, _, _ := q.Enqueue(EnqueueInput{PRURL: pr, Body: "later"})
	d.Exec(`UPDATE pr_comment SET fire_at = fire_at + 3600 WHERE id = ?`, held)
	var logs []string
	q.Sweep(context.Background(), func(s string) { logs = append(logs, s) })
	if row(t, q, id).Status != "cancelled" || row(t, q, held).Status != "pending" || logs[0] != "rejected 1" {
		t.Errorf("reject: %s %s %v", row(t, q, id).Status, row(t, q, held).Status, logs)
	}
}

func TestShapeAndEditFields(t *testing.T) {
	cases := map[string]string{
		"comment|":           "a comment needs a body",
		"reply| ":            "a reply needs a body",
		"resolve|":           "resolve needs the review thread's id",
		"approve|a.go|x":     "a approve applies to the whole PR — omit path/line",
		"request_changes||":  "request_changes needs a body saying what must change",
		"edit||{}":           "edit needs at least one of: title, body, base, add_label, add_reviewer",
		"edit||[]":           "edit needs at least one of: title, body, base, add_label, add_reviewer",
		`edit||{"body":""}`:  "",
		"approve||":          "",
		"merge||":            "",
		"comment|a.go|x":     "",
		"request_changes|a|": "a request changes applies to the whole PR — omit path/line",
	}
	for k, want := range cases {
		parts := strings.SplitN(k, "|", 3)
		for len(parts) < 3 {
			parts = append(parts, "")
		}
		var path *string
		if parts[1] != "" {
			path = &parts[1]
		}
		if got := ShapeError(parts[0], path, parts[2]); got != want {
			t.Errorf("ShapeError(%q) = %q, want %q", k, got, want)
		}
	}
}

func TestEmitsPendingCount(t *testing.T) {
	q, _ := newQueue(t, "")
	var got []int64
	q.Bus.On(bus.PRCommentQueueChanged, func(p any) { got = append(got, p.(bus.Pending).Pending) })
	id, _, _ := q.Enqueue(EnqueueInput{PRURL: pr, Body: "x"})
	q.Cancel(id)
	if !reflect.DeepEqual(got, []int64{1, 0}) {
		t.Errorf("emits: %v", got)
	}
}
