package pract

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/github"
	"github.com/Ppvnx/StackBoard_Server/internal/github/ghtest"
	"github.com/Ppvnx/StackBoard_Server/internal/prclassify"
	"github.com/Ppvnx/StackBoard_Server/internal/prcomments"
	"github.com/Ppvnx/StackBoard_Server/internal/repos"
	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

const noAccounts = `case "$1 $2" in "api user"|"auth status"|"api user/orgs") exit 1 ;; esac`

type fixture struct {
	s   *Service
	d   *sql.DB
	log string
}

func setup(t *testing.T, script string) fixture {
	t.Helper()
	dir := t.TempDir()
	d, err := db.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	sp := filepath.Join(dir, "settings.json")
	os.WriteFile(sp, []byte(`{"slack":{"pr_comment_suffix":""}}`), 0o600)
	st, err := settings.Open(sp, settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	b := bus.New()
	ts := &tasks.Service{DB: d, Bus: b, Settings: st}
	bin, log := ghtest.Fake(t, noAccounts+"\n"+script)
	old := github.Bin
	github.Bin = bin
	t.Cleanup(func() { github.Bin = old })
	s := &Service{Tasks: ts, Runs: &runs.Store{DB: d}, Repos: &repos.Store{DB: d}, Settings: st.Get,
		Queue: &prcomments.Queue{DB: d, Settings: st.Get, Bus: b}}
	return fixture{s, d, log}
}

func (f fixture) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := f.d.Exec(q, args...); err != nil {
		t.Fatal(err)
	}
}

func (f fixture) task(t *testing.T, id int64) *tasks.Task {
	t.Helper()
	tk, err := f.s.Tasks.Get(context.Background(), id)
	if err != nil || tk == nil {
		t.Fatalf("task %d: %v", id, err)
	}
	return tk
}

func (f fixture) ghCalls(t *testing.T) [][]string {
	var out [][]string
	for _, c := range ghtest.Calls(t, f.log) {
		if j := strings.Join(c[1:], " "); strings.HasPrefix(j, "api user") || strings.HasPrefix(j, "auth ") {
			continue
		}
		out = append(out, c[1:])
	}
	return out
}

func (f fixture) urls(t *testing.T, table string, task int64) []string {
	rows, err := f.d.Query(`SELECT url FROM `+table+` WHERE task_id = ? ORDER BY id`, task)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var u string
		rows.Scan(&u)
		out = append(out, u)
	}
	return out
}

func msg(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Msg
	}
	if err != nil {
		return "NOT A REFUSAL: " + err.Error()
	}
	return ""
}

func sp(s string) *string { return &s }

const pr = "https://github.com/acme/app/pull/61"

func TestQueueAttachesFirstAndDirectAttachesAfter(t *testing.T) {
	f := setup(t, "")
	f.exec(t, `INSERT INTO task (id, title, jira_key) VALUES (1, 't', 'SB-1')`)
	ctx := context.Background()
	res, err := f.s.Perform(ctx, f.task(t, 1), "", Input{Action: "comment", URL: pr + "/files", Body: sp("this breaks callers")})
	if err != nil || res.Mode != "queued" || res.ID == nil || res.URL != pr {
		t.Fatalf("queued comment: %+v %v", res, err)
	}
	if !strings.HasPrefix(res.Message, "Queued a PR comment (id ") {
		t.Errorf("message: %q", res.Message)
	}
	if got := f.urls(t, "task_tracking_pr", 1); !reflect.DeepEqual(got, []string{pr}) {
		t.Errorf("a comment TRACKS: %v", got)
	}
	if len(f.ghCalls(t)) != 0 {
		t.Error("a queued action makes no gh call")
	}
	// The user's own click: direct, and an owning action PROMOTES.
	res, err = f.s.Perform(ctx, f.task(t, 1), "user", Input{Action: "merge"})
	if err != nil || res.Message != "Done — merge on "+pr+"." {
		t.Fatalf("direct merge: %+v %v", res, err)
	}
	if got := f.ghCalls(t); !reflect.DeepEqual(got, [][]string{{"pr", "merge", pr, "--squash"}}) {
		t.Errorf("argv: %q", got)
	}
	if !reflect.DeepEqual(f.urls(t, "task_pr", 1), []string{pr}) || len(f.urls(t, "task_tracking_pr", 1)) != 0 {
		t.Error("owned promotes the tracked row")
	}
}

func TestDirectFormsForTheUser(t *testing.T) {
	f := setup(t, "")
	f.exec(t, `INSERT INTO task (id, title, jira_key) VALUES (1, 't', 'SB-1')`)
	f.exec(t, `INSERT INTO task_pr (task_id, url) VALUES (1, ?)`, pr)
	ctx := context.Background()
	tk := f.task(t, 1)
	cases := []struct {
		in   Input
		argv []string
	}{
		{Input{Action: "comment", Body: sp(" LGTM ")}, []string{"pr", "comment", pr, "--body", "LGTM"}},
		{Input{Action: "approve"}, []string{"pr", "review", pr, "--approve"}},
		{Input{Action: "request_changes", Body: sp("fix")}, []string{"pr", "review", pr, "--request-changes", "--body", "fix"}},
		{Input{Action: "edit", Title: " T ", Body: sp(""), AddReviewer: []string{"@a", " ", "org/team"}}, []string{"pr", "edit", pr, "--title", "T", "--body", "", "--add-reviewer", "a,org/team"}},
		{Input{Action: "ready"}, []string{"pr", "ready", pr}},
		{Input{Action: "draft"}, []string{"pr", "ready", pr, "--undo"}},
		{Input{Action: "reopen"}, []string{"pr", "reopen", pr}},
		{Input{Action: "merge", Method: "rebase"}, []string{"pr", "merge", pr, "--rebase"}},
		{Input{Action: "close"}, []string{"pr", "close", pr}},
	}
	for _, c := range cases {
		before := len(f.ghCalls(t))
		if _, err := f.s.Perform(ctx, tk, "user", c.in); err != nil {
			t.Fatalf("%s: %v", c.in.Action, err)
		}
		if got := f.ghCalls(t)[before:]; !reflect.DeepEqual(got, [][]string{c.argv}) {
			t.Errorf("%s argv: %q", c.in.Action, got)
		}
	}
	for _, c := range []struct {
		in   Input
		want string
	}{
		{Input{Action: "comment"}, "a comment needs a body"},
		{Input{Action: "comment", Body: sp("x"), Path: "a.go"}, "an inline comment (path + line) goes through the review queue, not a direct post"},
		{Input{Action: "request_changes"}, "requesting changes needs a body saying what to change"},
		{Input{Action: "edit"}, "edit needs at least one of: title, body, base, add_label, add_reviewer"},
	} {
		if _, err := f.s.Perform(ctx, tk, "user", c.in); msg(err) != c.want {
			t.Errorf("%s: %q", c.in.Action, msg(err))
		}
	}
}

// Every action a role may run directly has a direct form (the gap that answered the user's first LGTM
// with `"comment" has no direct form`).
func TestEveryDirectActionHasAForm(t *testing.T) {
	for _, a := range prclassify.Actions {
		switch a {
		case "create", "track", "threads", "resolve", "reply":
			continue
		}
		for _, role := range []string{"", "worker", "pr_review", "pr_reviewer", "user"} {
			if prclassify.Policy(a, role) != "direct" {
				continue
			}
			_, err := directArgs(a, pr, Input{Action: a, Body: sp("x"), Title: "t"})
			if strings.Contains(msg(err), "has no direct form") {
				t.Errorf("%s is direct for %q but has no form", a, role)
			}
		}
	}
}

func TestTargetResolution(t *testing.T) {
	f := setup(t, "")
	f.exec(t, `INSERT INTO task (id, title, jira_key) VALUES (1, 't', 'SB-1'), (2, 'u', 'SB-2')`)
	ctx := context.Background()
	if _, err := f.s.Perform(ctx, f.task(t, 1), "", Input{Action: "comment", Body: sp("hi")}); !strings.Contains(msg(err), "tracks no PR — pass url") {
		t.Errorf("no PR: %q", msg(err))
	}
	if _, err := f.s.Perform(ctx, f.task(t, 1), "", Input{Action: "comment", Body: sp("hi"), URL: "https://github.com/acme/app/issues/9", URLFieldName: "pr_url"}); !strings.HasPrefix(msg(err), "pr_url isn't a GitHub PR url") {
		t.Errorf("junk url: %q", msg(err))
	}
	f.exec(t, `INSERT INTO task_tracking_pr (task_id, url) VALUES (1, ?)`, pr)
	if _, err := f.s.Perform(ctx, f.task(t, 1), "", Input{Action: "comment", Body: sp("hi"), URL: "https://github.com/acme/other/pull/9"}); !strings.Contains(msg(err), "can't target another PR") {
		t.Errorf("redirect: %q", msg(err))
	}
	// A task that only OWNS PRs may name an unrelated one.
	f.exec(t, `INSERT INTO task_pr (task_id, url) VALUES (2, ?)`, pr)
	if _, err := f.s.Perform(ctx, f.task(t, 2), "", Input{Action: "comment", Body: sp("hi"), URL: "https://github.com/acme/other/pull/9"}); err != nil {
		t.Errorf("owner may name another: %v", err)
	}
	// pr_review may not merge, and never owns.
	if _, err := f.s.Perform(ctx, f.task(t, 1), "pr_review", Input{Action: "merge"}); !strings.Contains(msg(err), "read-only PR reviewer") {
		t.Errorf("pr_review merge: %q", msg(err))
	}
	if _, err := f.s.Perform(ctx, f.task(t, 1), "", Input{Action: "rebase"}); !strings.HasPrefix(msg(err), `unknown action "rebase"`) {
		t.Errorf("unknown: %q", msg(err))
	}
	if _, err := f.s.Perform(ctx, f.task(t, 1), "", Input{Action: "comment", Body: sp("x"), Path: "a.ts"}); !strings.Contains(msg(err), "both path and line") {
		t.Errorf("partial anchor: %q", msg(err))
	}
	res, err := f.s.Perform(ctx, f.task(t, 1), "", Input{Action: "edit", Title: "<b>&", AddLabel: "x"})
	if err != nil {
		t.Fatal(err)
	}
	r, _ := f.s.Queue.Get(*res.ID)
	if r.Body != `{"title":"<b>&","add_label":"x"}` {
		t.Errorf("edit payload: %s", r.Body)
	}
}

func TestCreatePicksRepoAndAttaches(t *testing.T) {
	f := setup(t, `case "$1 $2" in "pr create") echo "Creating…"; echo "https://github.com/acme/infra/pull/12" ;; esac`)
	f.exec(t, `INSERT INTO repo (id, name, path, remote_url) VALUES (1, 'app', '/r/app', 'git@github.com:acme/app.git'), (2, 'Infra', '/r/infra', 'https://github.com/acme/infra.git')`)
	f.exec(t, `INSERT INTO task (id, title, jira_key) VALUES (1, 't', 'SB-1')`)
	wApp, wInfra := t.TempDir(), t.TempDir()
	f.exec(t, `INSERT INTO workspace (task_id, repo_id, use_worktree, worktree_path, is_primary) VALUES (1, 1, 1, ?, 1), (1, 2, 1, ?, 0)`, wApp, wInfra)
	ctx := context.Background()
	launched := 0
	f.s.Hooks.LaunchReviewer = func(int64) { launched++ }
	tk := f.task(t, 1)
	if _, err := f.s.Perform(ctx, tk, "", Input{Action: "create", Title: "t", Repo: "nope", Cwd: wApp}); msg(err) != `"nope" isn't one of this task's repos — app, Infra` {
		t.Errorf("unknown repo: %q", msg(err))
	}
	if _, err := f.s.Perform(ctx, tk, "", Input{Action: "create", Repo: "infra"}); msg(err) != "create needs a `title`" {
		t.Errorf("untitled: %q", msg(err))
	}
	if _, err := f.s.Perform(ctx, tk, "", Input{Action: "create", Title: "t"}); !strings.HasPrefix(msg(err), "create needs `cwd`") {
		t.Errorf("no cwd: %q", msg(err))
	}
	res, err := f.s.Perform(ctx, tk, "", Input{Action: "create", Title: " Fix ", Repo: "INFRA", Base: "main", Draft: true})
	if err != nil || res.URL != "https://github.com/acme/infra/pull/12" {
		t.Fatalf("create: %+v %v", res, err)
	}
	if got := f.ghCalls(t); !reflect.DeepEqual(got, [][]string{{"pr", "create", "--title", "Fix", "--body", "", "--base", "main", "--draft"}}) {
		t.Errorf("argv: %q", got)
	}
	if !reflect.DeepEqual(f.urls(t, "task_pr", 1), []string{res.URL}) || launched != 1 {
		t.Error("create owns the PR and triggers the reviewer once")
	}
	if _, err := f.s.Perform(ctx, tk, "", Input{Action: "create", Title: "again", Repo: "infra"}); err != nil || launched != 1 {
		t.Errorf("a create of an attached PR is not new: %v %d", err, launched)
	}
	if _, err := f.s.Perform(ctx, tk, "pr_reviewer", Input{Action: "create", Title: "t", Repo: "infra"}); !strings.Contains(msg(err), "does not open one") {
		t.Errorf("pr_reviewer create: %q", msg(err))
	}
}

func TestCreateWithNoURLIsAnError(t *testing.T) {
	f := setup(t, `echo "nothing useful"`)
	f.exec(t, `INSERT INTO task (id, title, jira_key) VALUES (1, 't', 'SB-1')`)
	_, err := f.s.Perform(context.Background(), f.task(t, 1), "", Input{Action: "create", Title: "t", Cwd: "/tmp"})
	if !strings.HasPrefix(msg(err), "gh pr create printed no PR url") || len(f.urls(t, "task_pr", 1)) != 0 {
		t.Errorf("no url: %q", msg(err))
	}
}

const threadsJSON = `{"data":{"repository":{"pullRequest":{"reviewThreads":{"nodes":[
 {"id":"T1","isResolved":false,"isOutdated":true,"path":"lib/a.ts","line":42,"comments":{"nodes":[{"author":{"login":"dana"},"body":"  extract this\nplease  "}]}},
 {"id":"T2","isResolved":true,"isOutdated":false,"path":null,"line":null,"comments":{"nodes":[{"author":null,"body":"done"}]}},
 {"id":"","isResolved":false}
]}}}}}`

func TestThreadsReplyResolve(t *testing.T) {
	f := setup(t, `case "$1 $2" in "api graphql") cat <<'EOF'
`+threadsJSON+`
EOF
;; esac`)
	f.exec(t, `INSERT INTO task (id, title, jira_key) VALUES (1, 't', 'SB-1')`)
	f.exec(t, `INSERT INTO task_tracking_pr (task_id, url) VALUES (1, ?)`, pr)
	ctx := context.Background()
	tk := f.task(t, 1)
	res, err := f.s.Perform(ctx, tk, "", Input{Action: "threads"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(res.Message, "1 unresolved review thread(s) on "+pr+" (1 already resolved):\n- T1 — lib/a.ts:42 (outdated) by dana\n  extract this\n  please\n\nFix what") {
		t.Errorf("threads: %q", res.Message)
	}
	call := f.ghCalls(t)[0]
	if call[0] != "api" || call[2] != "-f" || !strings.HasPrefix(call[3], "query=query($owner") || call[5] != "owner=acme" || call[9] != "number=61" {
		t.Errorf("threads argv: %q", call)
	}
	if _, err := f.s.Perform(ctx, tk, "", Input{Action: "reply", Body: sp("fixed")}); !strings.HasPrefix(msg(err), "reply needs `thread`") {
		t.Errorf("reply without thread: %q", msg(err))
	}
	if _, err := f.s.Perform(ctx, tk, "", Input{Action: "resolve", Thread: "T9"}); msg(err) != `T9 isn't a review thread on `+pr+`. Call pr(action: "threads") for the ids on this PR.` {
		t.Errorf("unknown thread: %q", msg(err))
	}
	if _, err := f.s.Perform(ctx, tk, "", Input{Action: "resolve", Thread: "T2"}); !strings.Contains(msg(err), "already resolved") {
		t.Errorf("resolved thread: %q", msg(err))
	}
	res, err = f.s.Perform(ctx, tk, "", Input{Action: "reply", Thread: "T2", Body: sp(" ok ")})
	if err != nil || !strings.HasPrefix(res.Message, "Queued a reply (id ") || !strings.Contains(res.Message, "in the thread at the top-level thread on") {
		t.Fatalf("reply to a resolved thread: %+v %v", res, err)
	}
	r, _ := f.s.Queue.Get(*res.ID)
	if r.Body != "ok" || *r.ThreadID != "T2" || r.Quote == nil || *r.Quote != "done" || r.Side != nil {
		t.Errorf("reply row: %+v", r)
	}
	res, err = f.s.Perform(ctx, tk, "", Input{Action: "resolve", Thread: "T1"})
	if err != nil || !strings.Contains(res.Message, "of lib/a.ts:42 on") {
		t.Fatalf("resolve: %+v %v", res, err)
	}
	r, _ = f.s.Queue.Get(*res.ID)
	if r.Body != "T1" || *r.Quote != "@dana: extract this\nplease" || *r.Side != "RIGHT" || *r.Line != 42 {
		t.Errorf("resolve row: %+v", r)
	}
}

func TestCodeowners(t *testing.T) {
	rules := ParseCodeowners("# owners\n* @acme/everyone\n/docs/ @dana # docs\n*.go @gopher x@example.com\nlib/**/b @deep\nREADME.md @readme\nnoowner\n")
	cases := map[string]string{
		"docs/a.md":         "@dana",
		"src/docs/a.md":     "@acme/everyone",
		"main.go":           "@gopher x@example.com",
		"cmd/x/main.go":     "@gopher x@example.com",
		"lib/b":             "@deep",
		"lib/x/y/b/c":       "@deep",
		"pkg/README.md":     "@readme",
		"pkg/README.mdx":    "@acme/everyone",
		"anything/else.txt": "@acme/everyone",
	}
	for path, want := range cases {
		var got []string
		for _, r := range rules {
			if CodeownerMatches(r.Pattern, path) {
				got = r.Owners
			}
		}
		if strings.Join(got, " ") != want {
			t.Errorf("%s: %v, want %s", path, got, want)
		}
	}
	tally := CodeownerTally(rules, []string{"main.go", "docs/a.md", "x.go"})
	if len(tally) != 2 || tally[0] != (CodeownerOwner{"gopher", "user", 2}) || tally[1].Login != "dana" {
		t.Errorf("tally: %+v", tally)
	}
}

// A workflow-posted ask stores no link; the PR list finds its thread in the feed, and keeps a stored one.
func TestListPRsWorkflowAskFallsBackToFeed(t *testing.T) {
	f := setup(t, "")
	f.exec(t, `INSERT INTO task (id, title, jira_key) VALUES (1, 't', 'SB-1')`)
	f.exec(t, `INSERT INTO task_pr (task_id, url) VALUES (1, 'https://github.com/a/b/pull/1'), (1, 'https://github.com/a/b/pull/2')`)
	f.exec(t, `INSERT INTO pr_ask_review (url, slack_url, channel, asked_at) VALUES
      ('https://github.com/a/b/pull/1', NULL, NULL, 1), ('https://github.com/a/b/pull/2', 'https://stored', '#c', 1)`)
	f.s.ReviewThread = func(_ context.Context, u string) (string, string, bool) {
		return "https://feed/" + u[len(u)-1:], "reviews", true
	}
	got, err := f.s.listPRs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	links := map[string]string{}
	for _, p := range got.(api.Collection[tasks.WirePR]).Items {
		links[p.URL] = *p.AskReview.SlackURL + " " + *p.AskReview.Channel
	}
	want := map[string]string{"https://github.com/a/b/pull/1": "https://feed/1 #reviews", "https://github.com/a/b/pull/2": "https://stored #c"}
	if !reflect.DeepEqual(links, want) {
		t.Fatalf("got %v", links)
	}
}
