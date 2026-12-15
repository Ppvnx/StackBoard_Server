package actionitems

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/notify"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

func newService(t *testing.T, settingsJSON string) *Service {
	t.Helper()
	dir := t.TempDir()
	d, err := db.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	sp := filepath.Join(dir, "settings.json")
	if settingsJSON != "" {
		_ = os.WriteFile(sp, []byte(settingsJSON), 0o600)
	}
	st, _ := settings.Open(sp, settings.Options{})
	b := bus.New()
	ts := &tasks.Service{DB: d, Bus: b, Settings: st}
	return &Service{DB: d, Settings: st.Get, Tasks: ts, Notify: &notify.Service{DB: d, Bus: b, Settings: st.Get}}
}

func sp(s string) *string { return &s }

func TestProposeDedupFoldReAsk(t *testing.T) {
	ctx := context.Background()
	s := newService(t, "")
	url := "https://github.com/acme/app/pull/9"
	rows, err := s.Propose(ctx, ProposeInput{Source: "session", SourceRef: "1", Items: []Proposal{
		{Kind: "task", Title: "Add retry", Repo: sp("no-such-repo")},
		{Kind: "review_pr", Title: "Look at the retry PR"},
		{Kind: "review_pr", Title: "Look at #9", PRURL: &url},
		{Kind: "task", Title: "add RETRY"}, // same title, case-insensitive: skipped
	}})
	if err != nil || len(rows) != 3 || rows[1].Kind != "other" || rows[0].RepoID != nil {
		t.Fatalf("%v %+v", err, rows)
	}
	// Same PR, owner case differing, another source: folded and LINKED, no row.
	upper := "https://github.com/ACME/app/pull/9"
	rows, _ = s.Propose(ctx, ProposeInput{Source: "slack", SourceRef: "77:1.0", Items: []Proposal{{Kind: "review_pr", Title: "Approve 9", PRURL: &upper}}})
	if len(rows) != 0 {
		t.Fatal("a PR is proposed over once across sources")
	}
	if it := s.Get(ctx, 3); len(it.Links) != 1 || it.Links[0].SourceRef != "77:1.0" {
		t.Fatalf("links %+v", it.Links)
	}
	// Accepted an hour ago: a NEWER ask is a new row carrying the old task; an OLDER one folds.
	if _, err := s.DB.Exec(`INSERT INTO task (id, title, jira_key, column_id) VALUES (42, 'x', 'SB-42', 'backlog')`); err != nil {
		t.Fatal(err)
	}
	_, _ = s.DB.Exec(`UPDATE action_item SET status = 'accepted', resolved_at = ?, task_id = 42 WHERE id = 3`, time.Now().Unix()-3600)
	rows, _ = s.Propose(ctx, ProposeInput{Source: "slack", SourceRef: "78", AskedAt: time.Now().Unix() - 7200, Items: []Proposal{{Kind: "review_pr", Title: "Old ask", PRURL: &url}}})
	if len(rows) != 0 {
		t.Fatal("an ask predating the resolution folds")
	}
	rows, _ = s.Propose(ctx, ProposeInput{Source: "slack", SourceRef: "79", Items: []Proposal{{Kind: "review_pr", Title: "Re-review", PRURL: &url}}})
	if len(rows) != 1 || rows[0].TaskID == nil || *rows[0].TaskID != 42 {
		t.Fatalf("re-ask %+v", rows)
	}
	// A dismissed-only PR does not suppress.
	u2 := "https://github.com/acme/app/pull/10"
	first, _ := s.Propose(ctx, ProposeInput{Source: "slack", SourceRef: "80", Items: []Proposal{{Kind: "review_pr", Title: "Team ask", PRURL: &u2}}})
	s.Resolve(ctx, first[0].ID, "dismissed")
	if again, _ := s.Propose(ctx, ProposeInput{Source: "slack", SourceRef: "81", Items: []Proposal{{Kind: "review_pr", Title: "DM ask", PRURL: &u2}}}); len(again) != 1 {
		t.Fatal("dismissed never suppresses")
	}
}

func TestAutoResolveAndAccept(t *testing.T) {
	ctx := context.Background()
	s := newService(t, `{"priority":{"auto_resolve":{"review_pr":"dismiss"}}}`)
	url := "https://github.com/acme/app/pull/555"
	rows, _ := s.Propose(ctx, ProposeInput{Source: "session", SourceRef: "1", Items: []Proposal{
		{Kind: "review_pr", Title: "Auto PR", PRURL: &url}, {Kind: "task", Title: "Auto task", Detail: "429s go unretried"}}})
	if rows[0].Status != "dismissed" || rows[0].ResolvedAt == nil || rows[1].Status != "pending" {
		t.Fatalf("%+v %+v", rows[0], rows[1])
	}
	it, err := s.Accept(ctx, rows[1].ID, nil, false)
	if err != nil || it.Status != "accepted" || it.TaskID == nil {
		t.Fatalf("%v %+v", err, it)
	}
	task, _ := s.Tasks.Get(ctx, *it.TaskID)
	if task.ColumnID != "backlog" || task.Pastebin == nil || *task.Pastebin != "Auto task\n\n429s go unretried" {
		t.Fatalf("%+v", task)
	}
	if _, err := s.Accept(ctx, rows[1].ID, nil, false); err == nil {
		t.Fatal("a second accept is refused")
	}
	other, _ := s.Propose(ctx, ProposeInput{Source: "session", SourceRef: "2", Items: []Proposal{{Kind: "reply", Title: "Ghost"}}})
	if _, err := s.Accept(ctx, other[0].ID, nil, false); err == nil || s.Get(ctx, other[0].ID).Status != "pending" {
		t.Fatal("a reply with nowhere to go stays pending")
	}
}

func TestParseProposalsAndVerdict(t *testing.T) {
	got := ParseProposals("```json\n{\"items\":[{\"kind\":\"task\",\"title\":\"A\"},{\"kind\":\"bogus\",\"title\":\"B\"},{\"kind\":\"reply\",\"title\":\"C\",\"message\":2}]}\n```")
	if len(got) != 2 || got[1].Message == nil || *got[1].Message != 2 {
		t.Fatalf("%+v", got)
	}
	if ParseProposals("nothing here") != nil {
		t.Fatal("prose is nothing")
	}
	me := map[string]bool{"me": true}
	if PrItemVerdict("MERGED", []string{"me"}, me) != "done" || PrItemVerdict("CLOSED", nil, me) != "dismissed" || PrItemVerdict("OPEN", []string{"x"}, me) != "" {
		t.Fatal("verdict")
	}
	if id := parseLinkedTaskID(`{"task": 12}`); id == nil || *id != 12 {
		t.Fatal("link id")
	}
	if parseLinkedTaskID(`task = null`) != nil {
		t.Fatal("null")
	}
}

// The github seams' three consequences: your own PR is no review_pr, the row carries the PR's title
// and author, and a PR you reviewed by hand resolves its pending item.
func TestPRSeams(t *testing.T) {
	ctx := context.Background()
	s := newService(t, "")
	s.Deps.PRMeta = func(_ context.Context, url string) PRMeta {
		if url == "https://github.com/acme/app/pull/1" {
			return PRMeta{Mine: true}
		}
		return PRMeta{Title: sp("Fix it"), Author: sp("them")}
	}
	own, theirs := "https://github.com/acme/app/pull/1", "https://github.com/acme/app/pull/2"
	rows, _ := s.Propose(ctx, ProposeInput{Source: "session", SourceRef: "1", Items: []Proposal{
		{Kind: "review_pr", Title: "Review mine", PRURL: &own}, {Kind: "review_pr", Title: "Review theirs", PRURL: &theirs}}})
	if len(rows) != 1 || rows[0].PRTitle == nil || *rows[0].PRTitle != "Fix it" || *rows[0].PRAuthor != "them" {
		t.Fatalf("%+v", rows)
	}
	s.Deps.GhLogins = func(context.Context) []string { return []string{"Me"} }
	s.Deps.PrVerdict = func(context.Context, string) (string, []string, bool) { return "OPEN", []string{"me"}, true }
	if s.SweepReviewedPrItems(ctx) != 1 || s.Get(ctx, rows[0].ID).Status != "done" {
		t.Fatal("reviewed by hand: done")
	}

	// A PR you already approved (or one already merged/closed) is never proposed at all: an
	// auto-accept would otherwise spawn a reviewer before the sweep runs.
	approved, merged, open := "https://github.com/acme/app/pull/3", "https://github.com/acme/app/pull/4", "https://github.com/acme/app/pull/5"
	s.Deps.PrVerdict = func(_ context.Context, url string) (string, []string, bool) {
		switch url {
		case approved:
			return "OPEN", []string{"me"}, true
		case merged:
			return "MERGED", []string{}, true
		}
		return "OPEN", []string{"someone"}, true
	}
	rows, _ = s.Propose(ctx, ProposeInput{Source: "slack", SourceRef: "2", Items: []Proposal{
		{Kind: "review_pr", Title: "Approved", PRURL: &approved}, {Kind: "review_pr", Title: "Merged", PRURL: &merged},
		{Kind: "review_pr", Title: "Still open", PRURL: &open}}})
	if len(rows) != 1 || *rows[0].PRURL != open {
		t.Fatalf("only the PR still wanting your review: %+v", rows)
	}
}

// Every firing of one alert is ONE item while it is open; settling it lets the next firing in; a
// reply is never folded; a legacy backlog collapses into its newest row.
func TestAlertFold(t *testing.T) {
	ctx := context.Background()
	s := newService(t, "")
	in := func(ref string, ps ...Proposal) []*Item {
		rows, err := s.Propose(ctx, ProposeInput{Source: "slack", SourceRef: ref, AlertKey: "cpu", Items: ps})
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	first := in("1:1.0", Proposal{Kind: "task", Title: "Investigate CPU"}, Proposal{Kind: "other", Title: "Capture a profile"})
	if len(first) != 1 {
		t.Fatalf("one firing's asks are one item: %+v", first)
	}
	if rows := in("2:2.0", Proposal{Kind: "other", Title: "Verify checkpoint"}, Proposal{Kind: "reply", Title: "Ack it"}); len(rows) != 1 || rows[0].Kind != "reply" {
		t.Fatalf("a re-fire folds, a reply does not: %+v", rows)
	}
	if it := s.Get(ctx, first[0].ID); len(it.Links) != 1 || it.Links[0].SourceRef != "2:2.0" {
		t.Fatalf("links %+v", it.Links)
	}
	s.Resolve(ctx, first[0].ID, "done")
	_, _ = s.DB.Exec(`UPDATE action_item SET resolved_at = resolved_at - 60 WHERE id = ?`, first[0].ID)
	if rows := in("3:3.0", Proposal{Kind: "task", Title: "Investigate CPU again"}); len(rows) != 1 {
		t.Fatal("a firing after the item was settled is new work")
	}

	// Legacy rows (alert_key NULL), keyed newest first: the older pending one folds into the newer.
	for _, ref := range []string{"10:1", "11:1"} {
		_, _ = s.DB.Exec(`INSERT INTO action_item (kind, title, source, source_ref) VALUES ('other', ?, 'slack', ?)`, "SQS "+ref, ref)
	}
	ids, refs := s.LegacyPending(ctx, "slack")
	if len(ids) != 2 || refs[0] != "11:1" {
		t.Fatalf("legacy %v %v", ids, refs)
	}
	for _, id := range ids {
		s.KeyAlert(ctx, id, "sqs")
	}
	if s.Get(ctx, ids[1]).Status != "dismissed" || s.Get(ctx, ids[0]).Status != "pending" || len(s.Get(ctx, ids[0]).Links) != 1 {
		t.Fatal("the backlog collapses into its newest item")
	}
	if ids, _ := s.LegacyPending(ctx, "slack"); len(ids) != 0 {
		t.Fatal("keyed rows are not legacy")
	}
}

// A review asked for in Slack links its reviewer to that message, as a Slack task does.
func TestAcceptReviewLinksSlackAsk(t *testing.T) {
	ctx := context.Background()
	s := newService(t, "")
	s.Deps.StartPrReview = func(ctx context.Context, url, _ string) (int64, error) {
		task, err := s.Tasks.Create(ctx, tasks.CreateInput{Title: "Review: " + url})
		return task.ID, err
	}
	url, link := "https://github.com/acme/app/pull/24190", "https://x.slack.com/archives/C1/p100"
	rows, _ := s.Propose(ctx, ProposeInput{Source: "slack", SourceRef: "5:1.0", SourceLink: &link,
		Items: []Proposal{{Kind: "review_pr", Title: "Review 24190", PRURL: &url}}})
	it, err := s.Accept(ctx, rows[0].ID, nil, false)
	if err != nil || it.TaskID == nil {
		t.Fatalf("%v %+v", err, it)
	}
	if task, _ := s.Tasks.Get(ctx, *it.TaskID); task.SlackPermalink == nil || *task.SlackPermalink != link {
		t.Fatalf("slack_permalink = %v", task.SlackPermalink)
	}
}
