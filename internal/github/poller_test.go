package github

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/repos"
	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

func TestSnapshotJSONMatchesJSONStringify(t *testing.T) {
	b, err := os.ReadFile("testdata/golden_snapshot_json.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Kind  string          `json:"kind"`
		Value json.RawMessage `json:"value"`
		JSON  string          `json:"json"`
	}
	if err := json.Unmarshal(b, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		var got string
		switch c.Kind {
		case "reviews":
			var v []Review
			json.Unmarshal(c.Value, &v)
			got = reviewsJSON(v)
		case "comments":
			var v []Comment
			json.Unmarshal(c.Value, &v)
			got = commentsJSON(v)
		case "labels":
			var v []struct {
				Name  string
				Color *string
			}
			json.Unmarshal(c.Value, &v)
			ls := make([]ghLabel, len(v))
			for i, l := range v {
				ls[i] = ghLabel{l.Name, l.Color}
			}
			got = labelsJSON(ls)
		}
		if got != c.JSON {
			t.Errorf("%s:\n go %s\n js %s", c.Kind, got, c.JSON)
		}
	}
}

type pollFixture struct {
	p      *Poller
	d      *sql.DB
	resp   string
	events []string
	mu     sync.Mutex
}

// newPoller: a migrated DB, one owned task, a fake gh answering GraphQL from a file, a known login.
func newPoller(t *testing.T, settingsJSON string) *pollFixture {
	t.Helper()
	dir := t.TempDir()
	d, err := db.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	sp := filepath.Join(dir, "settings.json")
	os.WriteFile(sp, []byte(settingsJSON), 0o600)
	st, err := settings.Open(sp, settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	f := &pollFixture{d: d, resp: filepath.Join(dir, "resp.json")}
	b := bus.New()
	b.OnAny(func(name string, payload any) {
		j, _ := json.Marshal(payload)
		f.mu.Lock()
		f.events = append(f.events, name+" "+string(j))
		f.mu.Unlock()
	})
	ts := &tasks.Service{DB: d, Bus: b, Settings: st}
	f.p = &Poller{DB: d, Tasks: ts, Repos: &repos.Store{DB: d}, Settings: st.Get, Bus: b}
	f.p.Reviews = &ReviewTasks{DB: d, Tasks: ts, Runs: &runs.Store{DB: d}, Settings: st.Get}
	fakeGH(t, `case "$1 $2" in "api graphql") cat `+shq(f.resp)+` ;; esac`)
	setAccountsForTest(&accountCache{at: time.Now(), byOwner: map[string]account{}, logins: []string{"me"}})
	t.Cleanup(func() { setAccountsForTest(nil) })
	if _, err := d.Exec(`INSERT INTO task (id, title, jira_key, column_id) VALUES (1, 'Fix it', 'SB-1', 'in_progress')`); err != nil {
		t.Fatal(err)
	}
	return f
}

func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// answer writes the GraphQL response: pr0 → the given pullRequest JSON.
func (f *pollFixture) answer(t *testing.T, prs ...string) {
	t.Helper()
	var parts []string
	for i, p := range prs {
		parts = append(parts, `"pr`+string(rune('0'+i))+`":{"pullRequest":`+p+`}`)
	}
	if err := os.WriteFile(f.resp, []byte(`{"data":{`+strings.Join(parts, ",")+`}}`), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *pollFixture) take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	e := f.events
	f.events = nil
	return e
}

func (f *pollFixture) tick(t *testing.T) []string {
	t.Helper()
	if err := f.p.TickPRs(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	return f.take()
}

func has(events []string, prefix string) int {
	n := 0
	for _, e := range events {
		if strings.HasPrefix(e, prefix) {
			n++
		}
	}
	return n
}

const owned = "https://github.com/acme/app/pull/7"

func pr(state, mergeState string, checks string, extra string) string {
	return `{"number":7,"state":"` + state + `","title":"T","mergedAt":null,"closedAt":null,"reviewDecision":null,
	 "mergeable":"MERGEABLE","mergeStateStatus":"` + mergeState + `","isDraft":false,"author":{"login":"me"},
	 "labels":{"nodes":[{"name":"x","color":"ededed"},{"name":null}]},` + extra + `
	 "commits":{"nodes":[{"commit":{"committedDate":"2026-10-01T00:00:00Z","statusCheckRollup":{"contexts":{"nodes":[` + checks + `]}}}}]}}`
}

const red = `{"__typename":"CheckRun","name":"test","status":"COMPLETED","conclusion":"FAILURE"},{"__typename":"StatusContext","context":"lint","state":"SUCCESS"},{"__typename":"CheckRun","name":"slow","status":"IN_PROGRESS","conclusion":null}`
const green = `{"__typename":"CheckRun","name":"test","status":"COMPLETED","conclusion":"SUCCESS"}`

func TestTickWritesOnlyOnChangeAndArmsCIFailure(t *testing.T) {
	f := newPoller(t, "{}")
	f.d.Exec(`INSERT INTO task_pr (task_id, url) VALUES (1, ?)`, owned)
	f.answer(t, pr("OPEN", "CLEAN", red, ""))
	ev := f.tick(t)
	if has(ev, "ci.snapshot_changed") != 1 || has(ev, "ci.failed_on_pr") != 1 {
		t.Fatalf("first tick: %v", ev)
	}
	var passed, failed, pending int
	var labels, reviews string
	f.d.QueryRow(`SELECT checks_passed, checks_failed, checks_pending, labels_json, reviews_json FROM pr_snapshot WHERE url = ?`, owned).
		Scan(&passed, &failed, &pending, &labels, &reviews)
	if passed != 1 || failed != 1 || pending != 1 || labels != `[{"name":"x","color":"ededed"}]` || reviews != "[]" {
		t.Errorf("snapshot: %d %d %d %s %s", passed, failed, pending, labels, reviews)
	}
	// Same fetch again: pr_checked moves, pr_snapshot is NOT rewritten, the CI arm does not re-fire.
	f.d.Exec(`UPDATE pr_snapshot SET checked_at = 1 WHERE url = ?`, owned)
	ev = f.tick(t)
	var checked int64
	f.d.QueryRow(`SELECT checked_at FROM pr_snapshot WHERE url = ?`, owned).Scan(&checked)
	if checked != 1 || len(ev) != 0 {
		t.Errorf("quiet tick rewrote (%d) or emitted %v", checked, ev)
	}
	// Green re-arms; red again fires again.
	f.answer(t, pr("OPEN", "CLEAN", green, ""))
	f.tick(t)
	f.answer(t, pr("OPEN", "CLEAN", red, ""))
	if ev := f.tick(t); has(ev, "ci.failed_on_pr") != 1 {
		t.Errorf("re-armed: %v", ev)
	}
}

// ABC-1588: a session `edit`ed a scanner bot's PR titles, `edit` owns, and the bot's drafts then drove
// the task. An owned PR a bot opened is demoted to tracked BEFORE anything reads it: no snapshot, no
// diff, no Auto Start arm. The typename is the only bot signal GraphQL gives, so the full fragment asks.
// An LGTM typed on GitHub moves nothing but comments_json; it must still reach an open Focus queue.
func TestTickEmitsWhenOnlyCommentsChange(t *testing.T) {
	f := newPoller(t, "{}")
	f.d.Exec(`INSERT INTO task_pr (task_id, url) VALUES (1, ?)`, owned)
	f.answer(t, pr("OPEN", "CLEAN", green, ""))
	f.tick(t)
	f.answer(t, pr("OPEN", "CLEAN", green, `"comments":{"nodes":[{"author":{"__typename":"User","login":"me"},"body":"LGTM","createdAt":"2026-10-02T00:00:00Z"}]},`))
	if ev := f.tick(t); has(ev, "ci.snapshot_changed") != 1 {
		t.Errorf("a new comment emitted %v", ev)
	}
}

// Quick Post ▸ LGTM: GitHub can list the comment a beat after it posted, so the re-poll misses it and
// Focus kept the LGTM row. NoteComment folds it in once; the snapshot then reads as self-reviewed.
func TestNoteCommentFoldsAMissedCommentInOnce(t *testing.T) {
	f := newPoller(t, "{}")
	f.d.Exec(`INSERT INTO task_pr (task_id, url) VALUES (1, ?)`, owned)
	f.answer(t, pr("OPEN", "CLEAN", green, ""))
	f.tick(t)
	f.p.NoteComment(context.Background(), 1, owned, "LGTM")
	if ev := f.take(); has(ev, `ci.snapshot_changed {"taskId":1,"kind":"pr","url":"`+owned+`"}`) != 1 {
		t.Errorf("fold-in emitted %v", ev)
	}
	f.p.NoteComment(context.Background(), 1, owned, "LGTM") // the re-poll's copy, or a double click
	var comments, last string
	f.d.QueryRow(`SELECT comments_json, last_commit_at FROM pr_snapshot WHERE url = ?`, owned).Scan(&comments, &last)
	if n := strings.Count(comments, `"body":"LGTM"`); n != 1 {
		t.Fatalf("LGTM folded in %d times: %s", n, comments)
	}
	var cs []Comment
	json.Unmarshal([]byte(comments), &cs)
	if !IsSelfReviewed(SelfReviewable{Comments: cs, LastCommitAt: &last}, "me", SelfReviewRegex([]string{"lgtm"})) {
		t.Errorf("not self-reviewed after the fold-in: %s", comments)
	}
}

func TestBotAuthoredOwnedPRIsDemotedToTracked(t *testing.T) {
	if !strings.Contains(PRFieldsFull, "author { __typename login }") {
		t.Fatal("PRFieldsFull no longer asks the author's __typename")
	}
	f := newPoller(t, "{}")
	f.d.Exec(`INSERT INTO task_pr (task_id, url) VALUES (1, ?)`, owned)
	f.answer(t, strings.Replace(pr("OPEN", "DIRTY", red, ""), `"author":{"login":"me"}`, `"author":{"__typename":"Bot","login":"scanner"}`, 1))
	if ev := f.tick(t); has(ev, "ci.") != 0 || has(ev, "pr.") != 0 {
		t.Errorf("a bot PR drove the task: %v", ev)
	}
	var ownedN, trackedN, snaps int
	f.d.QueryRow(`SELECT COUNT(*) FROM task_pr WHERE url = ?`, owned).Scan(&ownedN)
	f.d.QueryRow(`SELECT COUNT(*) FROM task_tracking_pr WHERE task_id = 1 AND url = ?`, owned).Scan(&trackedN)
	f.d.QueryRow(`SELECT COUNT(*) FROM pr_snapshot WHERE url = ? AND state IS NOT NULL`, owned).Scan(&snaps)
	if ownedN != 0 || trackedN != 1 || snaps != 0 {
		t.Errorf("owned %d tracked %d snapshots %d, want 0 1 0", ownedN, trackedN, snaps)
	}
}

// wakes records every wake the poller hands the agent (it runs off the tick) and answers delivered.
func (f *pollFixture) wakes() chan string {
	ch := make(chan string, 8)
	f.p.Wake = func(_ context.Context, taskID int64, kind, prompt, _ string) bool {
		ch <- fmt.Sprintf("%d %s: %s", taskID, kind, prompt)
		return true
	}
	return ch
}

func waitWake(t *testing.T, ch chan string) string {
	t.Helper()
	select {
	case w := <-ch:
		return w
	case <-time.After(5 * time.Second):
		t.Fatal("no wake")
		return ""
	}
}

// CI failure is a queue row; the poller wakes the agent only when the user leaves the kind to it.
func TestCIFailureWakesUnlessLeftToTheUser(t *testing.T) {
	f := newPoller(t, "{}")
	ch := f.wakes()
	f.d.Exec(`INSERT INTO task_pr (task_id, url) VALUES (1, ?)`, owned)
	f.answer(t, pr("OPEN", "CLEAN", red, ""))
	if ev := f.tick(t); has(ev, "ci.failed_on_pr") != 1 {
		t.Fatalf("unset = wake: %v", ev)
	}
	if w := waitWake(t, ch); w != "1 ci_failure: CI failed on "+owned+" — please fix it." {
		t.Errorf("wake %q", w)
	}

	for _, who := range []string{"off", "bbot"} {
		t.Run(who, func(t *testing.T) {
			f := newPoller(t, `{"priority":{"auto_resolve":{"ci_failure":"off"}}}`)
			if who == "bbot" {
				f = newPoller(t, "{}")
				f.p.Triaged = func(_ context.Context, kind string) bool { return kind == "ci_failure" }
			}
			ch := f.wakes()
			f.d.Exec(`INSERT INTO task_pr (task_id, url) VALUES (1, ?)`, owned)
			f.answer(t, pr("OPEN", "CLEAN", red, ""))
			// Said once — the self-LGTM and busy gates are the wake's, not the row's — and marked.
			if ev := f.tick(t); has(ev, "ci.failed_on_pr") != 1 {
				t.Fatalf("%s: %v", who, ev)
			}
			if ev := f.tick(t); has(ev, "ci.failed_on_pr") != 0 {
				t.Errorf("%s re-fired: %v", who, ev)
			}
			select {
			case w := <-ch:
				t.Errorf("%s woke the agent: %s", who, w)
			case <-time.After(100 * time.Millisecond):
			}
		})
	}
}

func TestSelfReviewedPRDoesNotWake(t *testing.T) {
	f := newPoller(t, "{}")
	f.d.Exec(`INSERT INTO task_pr (task_id, url) VALUES (1, ?)`, owned)
	f.answer(t, pr("OPEN", "CLEAN", red, `"comments":{"nodes":[{"author":{"__typename":"User","login":"me"},"body":"LGTM","createdAt":"2026-10-02T00:00:00Z"}]},`))
	if ev := f.tick(t); has(ev, "ci.failed_on_pr") != 0 {
		t.Errorf("self-LGTM'd: %v", ev)
	}
}

func TestMergeBlockedArmsAndOutranksCI(t *testing.T) {
	f := newPoller(t, "{}")
	f.d.Exec(`INSERT INTO task_pr (task_id, url) VALUES (1, ?)`, owned)
	f.answer(t, pr("OPEN", "DIRTY", red, ""))
	ev := f.tick(t)
	if has(ev, `pr.merge_blocked {"taskId":1,"prUrl":"`+owned+`","prTitle":"Fix it","jiraKey":"SB-1","reason":"conflicts"}`) != 1 || has(ev, "ci.failed_on_pr") != 0 {
		t.Fatalf("merge-blocked claims the task: %v", ev)
	}
	// UNKNOWN never clears the mark (the recompute flap); CLEAN does.
	f.answer(t, pr("OPEN", "UNKNOWN", red, ""))
	ev = f.tick(t)
	if has(ev, "ci.failed_on_pr") != 1 {
		t.Errorf("CI fires once the higher rule is done: %v", ev)
	}
	f.answer(t, pr("OPEN", "DIRTY", red, ""))
	if ev := f.tick(t); has(ev, "pr.merge_blocked") != 0 {
		t.Errorf("UNKNOWN must not re-arm: %v", ev)
	}
	f.answer(t, pr("OPEN", "CLEAN", red, ""))
	f.tick(t)
	f.answer(t, pr("OPEN", "BEHIND", red, ""))
	if ev := f.tick(t); has(ev, "pr.merge_blocked") != 1 || !strings.Contains(strings.Join(ev, ""), `"reason":"behind"`) {
		t.Errorf("CLEAN re-arms: %v", ev)
	}
}

func TestReviewAlertFiltersAndMarks(t *testing.T) {
	f := newPoller(t, "{}")
	f.d.Exec(`INSERT INTO task_pr (task_id, url) VALUES (1, ?)`, owned)
	reviews := `"reviews":{"nodes":[
	  {"author":{"__typename":"User","login":"dana"},"state":"APPROVED","body":"","submittedAt":"2026-10-03T00:00:00Z"},
	  {"author":{"__typename":"User","login":"dana"},"state":"CHANGES_REQUESTED","body":"no","submittedAt":"2026-10-04T00:00:00Z"},
	  {"author":{"__typename":"Bot","login":"ci-bot"},"state":"COMMENTED","body":"coverage dropped","submittedAt":"2026-10-05T00:00:00Z"},
	  {"author":{"__typename":"Bot","login":"helper"},"state":"COMMENTED","body":"consider a helper","submittedAt":"2026-10-02T00:00:00Z"}]},
	 "comments":{"nodes":[{"author":{"__typename":"User","login":"me"},"body":"thanks!","createdAt":"2026-10-06T00:00:00Z"},
	  {"author":{"__typename":"User","login":"lee"},"body":"nit","createdAt":"2026-10-06T00:00:00Z"}]},
	 "reviewThreads":{"nodes":[{"comments":{"nodes":[{"author":{"__typename":"User","login":"lee"},"body":"rename this var","path":"a.go","createdAt":"2026-10-01T00:00:00Z"}]}}]},`
	f.answer(t, pr("OPEN", "CLEAN", green, reviews))
	ev := f.tick(t)
	var got *bus.PRReviewReceivedPayload
	for _, e := range ev {
		if strings.HasPrefix(e, "pr.review_received ") {
			json.Unmarshal([]byte(strings.TrimPrefix(e, "pr.review_received ")), &got)
		}
	}
	if got == nil {
		t.Fatalf("no review alert: %v", ev)
	}
	// A bot and a comment under 10 characters are noise; a change request is never too short.
	want := "@lee [comment on a.go]: rename this var\n\n@dana [changes requested]: no"
	if got.Feedback != want || got.Reviewers != "lee, dana" || got.HandledThrough != "2026-10-06T00:00:00.000Z" {
		t.Errorf("feedback %q reviewers %q through %q", got.Feedback, got.Reviewers, got.HandledThrough)
	}
	var mark sql.NullString
	f.d.QueryRow(`SELECT last_review_handled_at FROM pr_snapshot WHERE url = ?`, owned).Scan(&mark)
	if mark.Valid {
		t.Error("an emit does not advance the mark (a delivered wake does)")
	}
	// Once handled, only self/bot noise newer than the mark: the mark advances, no emit.
	f.p.MarkLastReviewHandled(owned, got.HandledThrough)
	f.answer(t, pr("OPEN", "CLEAN", green, `"comments":{"nodes":[{"author":{"__typename":"User","login":"me"},"body":"self note here","createdAt":"2026-10-07T00:00:00Z"}]},`))
	if ev := f.tick(t); has(ev, "pr.review_received") != 0 {
		t.Errorf("self comment woke: %v", ev)
	}
	f.d.QueryRow(`SELECT last_review_handled_at FROM pr_snapshot WHERE url = ?`, owned).Scan(&mark)
	if mark.String != "2026-10-07T00:00:00.000Z" {
		t.Errorf("mark: %q", mark.String)
	}
}

// Left to the user (or BBot), review feedback becomes the card's pr_review row: the mark moves now and
// the feedback's time is kept for the queue. Feedback the filter finds nothing in makes no row at all.
func TestReviewFeedbackLeftToTheUserIsARow(t *testing.T) {
	feedback := `"comments":{"nodes":[{"author":{"__typename":"User","login":"lee"},"body":"please rename this","createdAt":"2026-10-06T00:00:00Z"}]},`
	f := newPoller(t, `{"priority":{"auto_resolve":{"pr_review":"off"}}}`)
	ch := f.wakes()
	f.d.Exec(`INSERT INTO task_pr (task_id, url) VALUES (1, ?)`, owned)
	f.answer(t, pr("OPEN", "CLEAN", green, feedback))
	if ev := f.tick(t); has(ev, "pr.review_received") != 1 {
		t.Fatalf("no review alert: %v", ev)
	}
	var mark sql.NullString
	var at sql.NullInt64
	f.d.QueryRow(`SELECT last_review_handled_at, review_feedback_at FROM pr_snapshot WHERE url = ?`, owned).Scan(&mark, &at)
	if mark.String != "2026-10-06T00:00:00.000Z" || at.Int64 != 1791244800 {
		t.Errorf("mark %q feedback_at %d", mark.String, at.Int64)
	}
	select {
	case w := <-ch:
		t.Errorf("woke the agent: %s", w)
	case <-time.After(100 * time.Millisecond):
	}

	f = newPoller(t, "{}")
	ch = f.wakes()
	f.p.Actionable = func(context.Context, int64, string, string) bool { return false }
	f.d.Exec(`INSERT INTO task_pr (task_id, url) VALUES (1, ?)`, owned)
	f.answer(t, pr("OPEN", "CLEAN", green, feedback))
	if ev := f.tick(t); has(ev, "pr.review_received") != 0 {
		t.Errorf("filtered feedback alerted: %v", ev)
	}
	f.d.QueryRow(`SELECT last_review_handled_at, review_feedback_at FROM pr_snapshot WHERE url = ?`, owned).Scan(&mark, &at)
	if mark.String != "2026-10-06T00:00:00.000Z" || at.Valid {
		t.Errorf("filtered: mark %q feedback_at %v", mark.String, at)
	}
	select {
	case w := <-ch:
		t.Errorf("filtered feedback woke the agent: %s", w)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestMergedEmitsOnceAndStopsPolling(t *testing.T) {
	f := newPoller(t, "{}")
	f.d.Exec(`INSERT INTO task_pr (task_id, url) VALUES (1, ?)`, owned)
	f.answer(t, strings.Replace(pr("MERGED", "CLEAN", green, ""), `"mergedAt":null`, `"mergedAt":"2026-10-09T00:00:00Z"`, 1))
	if ev := f.tick(t); has(ev, `pr.merged {"url":"`+owned+`","taskId":1,"mergedAt":"2026-10-09T00:00:00Z","title":"T"}`) != 1 {
		t.Fatalf("merged: %v", ev)
	}
	os.Remove(f.resp) // a second fetch would fail; MERGED is never polled again
	if ev := f.tick(t); len(ev) != 0 {
		t.Errorf("merged is terminal: %v", ev)
	}
}

func TestTrackedSettleClosesOnlyAReviewer(t *testing.T) {
	f := newPoller(t, "{}")
	tracked := "https://github.com/acme/lib/pull/3"
	f.d.Exec(`INSERT INTO task (id, title, jira_key, column_id) VALUES (2, 'Review', 'SB-2', 'in_progress'), (3, 'Watch', 'SB-3', 'in_progress')`)
	f.d.Exec(`INSERT INTO agent_run (task_id, role, status) VALUES (2, 'pr_review', 'exited'), (3, 'worker', 'exited')`)
	f.d.Exec(`INSERT INTO task_tracking_pr (task_id, url) VALUES (2, ?), (3, ?)`, tracked, tracked)
	slim := `{"number":3,"state":"OPEN","title":"L","mergedAt":null,"closedAt":null,"reviewDecision":"APPROVED","isDraft":false,"author":{"login":"x"},"labels":{"nodes":[]},"commits":{"nodes":[{"commit":{"committedDate":"2026-10-01T00:00:00Z"}}]}}`
	f.answer(t, slim)
	f.tick(t)
	col := func(id int) string {
		var c string
		f.d.QueryRow(`SELECT column_id FROM task WHERE id = ?`, id).Scan(&c)
		return c
	}
	if col(2) != "in_progress" {
		t.Fatal("a FIRST poll is a baseline, never an approval")
	}
	f.answer(t, strings.Replace(slim, `"OPEN"`, `"MERGED"`, 1))
	ev := f.tick(t)
	if col(2) != "done" || col(3) != "in_progress" {
		t.Errorf("settle: reviewer %s watcher %s", col(2), col(3))
	}
	if has(ev, "ci.snapshot_changed") != 2 {
		t.Errorf("a state move fans out to every tracker: %v", ev)
	}
	// A reviewer started on the already-merged PR: no transition will ever come, so close it on state.
	f.d.Exec(`INSERT INTO task (id, title, jira_key, column_id) VALUES (4, 'Late review', 'SB-4', 'in_progress')`)
	f.d.Exec(`INSERT INTO agent_run (task_id, role, status) VALUES (4, 'pr_review', 'exited')`)
	f.d.Exec(`INSERT INTO task_tracking_pr (task_id, url) VALUES (4, ?)`, tracked)
	f.tick(t)
	if col(4) != "done" || col(3) != "in_progress" {
		t.Errorf("late reviewer on a merged PR: reviewer %s watcher %s", col(4), col(3))
	}
}

func TestTickRuns(t *testing.T) {
	f := newPoller(t, "{}")
	runURL := "https://github.com/acme/app/actions/runs/99"
	f.d.Exec(`INSERT INTO task_workflow_run (task_id, url) VALUES (1, ?)`, runURL)
	log := fakeGH(t, `case "$1 $2 $3" in "api -X GET") echo '[{"id":99,"status":"completed","conclusion":"failure","name":"CI","event":"push","created_at":"2026-10-01T00:00:00Z"},{"id":5}]' ;; esac`)
	if err := f.p.TickRuns(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if ev := f.take(); has(ev, `ci.snapshot_changed {"taskId":1,"kind":"run","url":"`+runURL+`"}`) != 1 {
		t.Errorf("run moved: %v", ev)
	}
	c := calls(t, log)
	if len(c) != 1 || c[0][4] != "/repos/acme/app/actions/runs" || !strings.HasPrefix(c[0][6], "created=>=") || c[0][8] != "per_page=100" {
		t.Errorf("argv: %q", c)
	}
	// Completed: never polled again.
	f.p.TickRuns(context.Background(), nil)
	if len(calls(t, log)) != 1 {
		t.Error("a terminal run is not re-fetched")
	}
}

func TestRollupCountsPendingApplies(t *testing.T) {
	_, _, pending, applying := rollup([]ghCheck{
		{Context: strp("terrateam apply"), State: strp("PENDING")},
		{Context: strp("terrateam apply: terraform/x default"), State: strp("PENDING")},
		{Context: strp("atlantis/apply"), State: strp("PENDING")},
		{Name: strp("terrateam-apply-approval / terrateam-apply-approval"), Status: strp("IN_PROGRESS")}, // a workflow, not the apply
		{Name: strp("build"), Status: strp("IN_PROGRESS")},
		{Context: strp("terrateam apply"), State: strp("SUCCESS")}, // done: not pending at all
	})
	if pending != 5 || applying != 3 {
		t.Fatalf("pending=%d applying=%d, want 5 and 3", pending, applying)
	}
}
