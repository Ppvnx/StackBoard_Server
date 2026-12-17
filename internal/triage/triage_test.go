package triage

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/Ppvnx/StackBoard_Server/internal/priority"
)

type fake struct {
	*Service
	rows  []priority.Row
	ran   [][]string
	fail  bool
	typed []string
	chat  bool
	start int
}

func row(kind string, id int64, signal string, since int64) priority.Row {
	return priority.Row{Candidate: priority.Candidate{Kind: kind, RefID: id, Signal: signal, Title: kind + " row", Since: since}}
}

func newFake(t *testing.T) *fake {
	t.Helper()
	// busy_timeout as the host's own connections carry it (internal/db): two writers wait, not fail.
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "t.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f := &fake{}
	f.Service = &Service{DB: db,
		Queue: func(context.Context) ([]priority.Row, error) { return f.rows, nil },
		Rules: func() []priority.RuleWire { return rules },
		Run: func(_ context.Context, argv []string) (string, error) {
			f.ran = append(f.ran, argv)
			if f.fail {
				return "error: nope", errors.New("exit status 1")
			}
			return "", nil
		},
		Chat: func() (int64, int64, bool) { return 7, 0, f.chat },
		Start: func() error {
			f.start++
			return nil
		},
		Submit: func(_ int64, text string) bool {
			f.typed = append(f.typed, text)
			return true
		},
		later: func(_ time.Duration, run func()) { run() },
	}
	// Every kind handed to BBot — what the one switch used to mean; a test about kinds takes them back.
	if err := f.SetKinds(context.Background(), all(true)); err != nil {
		t.Fatal(err)
	}
	return f
}

var rules = []priority.RuleWire{{ID: "awaiting_feedback", Reason: "the agent is waiting on your answer"},
	{ID: "ci_failure", Reason: "CI is failing on its PR"}, {ID: "needs_lgtm"}, {ID: "session_idle"}, {ID: "item_task"},
	{ID: "notification"}, {ID: "backlog", Reason: "waiting in the backlog"}, {ID: "unread_bonus"}}

func all(on bool) map[string]bool {
	out := map[string]bool{}
	for _, r := range rules {
		if !notRows[r.ID] {
			out[r.ID] = on
		}
	}
	return out
}

var inject = [][]string{{"task", "inject", "42", "rebase onto main"}}

func TestSupervisedWaitsForTheUser(t *testing.T) {
	ctx := context.Background()
	f := newFake(t)
	f.rows = []priority.Row{row("task", 42, "awaiting_feedback", 100)}

	p, err := f.Propose(ctx, ProposeInput{Ref: "task:42", Summary: "Tell it to rebase", Commands: inject})
	if err != nil || p.Status != "proposed" || len(f.ran) != 0 {
		t.Fatalf("supervised must wait: %+v %v ran=%v", p, err, f.ran)
	}
	if left, _ := f.Untriaged(ctx); len(left) != 0 {
		t.Fatalf("a row BBot spoke on is triaged, got %v", left)
	}
	if p, err = f.Approve(ctx, p.ID); err != nil || p.Status != "approved" || len(f.ran) != 1 || f.ran[0][1] != "inject" {
		t.Fatalf("approve runs the commands: %+v %v ran=%v", p, err, f.ran)
	}
	if _, err = f.Approve(ctx, p.ID); err == nil {
		t.Fatal("a settled proposal cannot be approved twice")
	}
}

func TestRejectRunsNothingAndTheNoteIsAStandingRule(t *testing.T) {
	ctx := context.Background()
	f := newFake(t)
	f.chat = true
	f.rows = []priority.Row{row("task", 42, "needs_lgtm", 100), row("task", 43, "needs_lgtm", 100)}
	p, _ := f.Propose(ctx, ProposeInput{Ref: "task:42", Summary: "Post LGTM", Commands: inject})
	p, err := f.Reject(ctx, p.ID, "never LGTM a PR over 500 lines")
	if err != nil || p.Status != "rejected" || len(f.ran) != 0 {
		t.Fatalf("reject: %+v %v ran=%v", p, err, f.ran)
	}
	if len(f.typed) != 0 {
		t.Fatalf("nothing is typed into a conversation that is on another row by now, got %q", f.typed)
	}
	// The next row's fresh conversation reads it in `triage show`.
	d := f.Show(ctx, "task:43", nil)
	if d == nil || len(d.Notes) != 1 || d.Notes[0].Result == nil || *d.Notes[0].Result != "never LGTM a PR over 500 lines" {
		t.Fatalf("every row shows the user's rejection notes, got %+v", d)
	}
}

func TestUnsupervisedRunsAtOnceAndAFailureIsRecorded(t *testing.T) {
	ctx := context.Background()
	f := newFake(t)
	f.rows = []priority.Row{row("task", 42, "ci_failure", 100), row("task", 43, "ci_failure", 100)}
	if err := f.SetSupervised(ctx, false); err != nil {
		t.Fatal(err)
	}
	p, err := f.Propose(ctx, ProposeInput{Ref: "task:42", Summary: "Tell it CI is red", Commands: inject})
	if err != nil || p.Status != "auto" || len(f.ran) != 1 {
		t.Fatalf("unsupervised runs it: %+v %v", p, err)
	}
	f.fail = true
	two := append([][]string{}, inject[0], inject[0])
	p, _ = f.Propose(ctx, ProposeInput{Ref: "task:43", Summary: "Tell it CI is red", Commands: two})
	if p.Status != "failed" || p.Result == nil || len(f.ran) != 2 {
		t.Fatalf("stops at the first failure and says why: %+v ran=%d", p, len(f.ran))
	}
}

func TestPassEpisodeAndCap(t *testing.T) {
	ctx := context.Background()
	f := newFake(t)
	f.rows = []priority.Row{row("action_item", 5, "item_task", 100)}
	p, err := f.Propose(ctx, ProposeInput{Ref: "action_item:5", Summary: "a product call — yours"})
	if err != nil || p.Status != "passed" {
		t.Fatalf("no commands is a pass: %+v %v", p, err)
	}
	// The row moves on (a second question, an edit): a new episode, looked at again.
	f.rows[0].Since = time.Now().Unix() + 60
	if left, _ := f.Untriaged(ctx); len(left) != 1 {
		t.Fatal("a row whose `since` moved past the proposal is untriaged again")
	}
	for i := 0; i < 2; i++ { // the default limit is 3 in a row
		if _, err := f.Propose(ctx, ProposeInput{Ref: "action_item:5", Summary: "again"}); err != nil {
			t.Fatal(err)
		}
	}
	if left, _ := f.Untriaged(ctx); len(left) != 0 {
		t.Fatal("past the streak limit a row is the user's, whatever its `since`")
	}
	if _, err := f.Propose(ctx, ProposeInput{Ref: "action_item:5", Summary: "once more"}); err == nil {
		t.Fatal("the limit refuses another proposal")
	}
	if err := f.SetMaxStreak(ctx, 4); err != nil || f.MaxStreak(ctx) != 4 {
		t.Fatalf("the limit is the user's to set: %v", err)
	}
	if _, err := f.Propose(ctx, ProposeInput{Ref: "action_item:5", Summary: "a fourth"}); err != nil {
		t.Fatal("a higher limit lets BBot go on:", err)
	}
	for _, bad := range []int{0, streakMax + 1} {
		if f.SetMaxStreak(ctx, bad) == nil {
			t.Fatalf("a limit of %d is refused", bad)
		}
	}
	if _, err := f.Propose(ctx, ProposeInput{Ref: "task:999", Summary: "x"}); err == nil {
		t.Fatal("a ref that is not on the queue is refused")
	}
}

// The streak resets when the user steps in — an Approve or Reject, or a prompt of their own to the
// card's agent — and not when the prompt is one BBot's proposal injected.
func TestStreakResetsWhenTheUserStepsIn(t *testing.T) {
	ctx := context.Background()
	f := newFake(t)
	var prompts []string
	f.Prompts = func(_ context.Context, taskID, _ int64) []string {
		if taskID == 9 {
			return prompts
		}
		return nil
	}
	f.rows = []priority.Row{row("task", 9, "awaiting_feedback", 1)}
	if err := f.SetSupervised(ctx, false); err != nil {
		t.Fatal(err)
	}
	inject := [][]string{{"task", "inject", "9", "carry", "on"}}
	streak := func(n int) {
		t.Helper()
		for i := 0; i < n; i++ {
			if _, err := f.Propose(ctx, ProposeInput{Ref: "task:9", Summary: "carry on", Commands: inject}); err != nil {
				t.Fatal(err)
			}
		}
	}
	streak(3)
	prompts = []string{"carry on"} // BBot's own inject, echoed back through the prompt log
	if !f.Capped(ctx, f.rows[0]) {
		t.Fatal("three in a row with nothing from the user caps the card — BBot's own prompt is not the user's")
	}
	prompts = []string{"carry on", "use the other branch"}
	if f.Capped(ctx, f.rows[0]) {
		t.Fatal("a prompt of the user's own resets the streak")
	}

	// Supervised, on another card: a proposal still waiting counts, and a Reject resets.
	if err := f.SetSupervised(ctx, true); err != nil {
		t.Fatal(err)
	}
	f.rows = append(f.rows, row("task", 10, "awaiting_feedback", 1))
	var p *Proposal
	for i := 0; i < 3; i++ {
		p, _ = f.Propose(ctx, ProposeInput{Ref: "task:10", Summary: "carry on", Commands: inject})
	}
	if p == nil || !f.Capped(ctx, f.rows[1]) {
		t.Fatal("proposals nobody answered are a streak, the one still waiting included")
	}
	if _, err := f.Reject(ctx, p.ID, "not yet"); err != nil {
		t.Fatal(err)
	}
	if f.Capped(ctx, f.rows[1]) {
		t.Fatal("a Reject is the user stepping in")
	}
	if got := injected([]string{"api", "POST", "/api/v2/tasks/9/queue", `{"message":" hi "}`}); got != "hi" {
		t.Fatalf("the queue route's message is BBot's prompt too, got %q", got)
	}
}

func TestPendingIsTheBadge(t *testing.T) {
	ctx := context.Background()
	f := newFake(t)
	later := row("task", 3, "needs_lgtm", 1)
	later.Deferred = true
	f.rows = []priority.Row{row("task", 1, "backlog", 1), row("task", 2, "session_idle", 1), later, row("notification", 4, "notification", 1)}
	left, _ := f.Untriaged(ctx)
	if len(left) != 1 || RefOf(left[0]) != "notification:4" {
		t.Fatalf("only the pending section is triaged, got %v", left)
	}
}

func TestTickStartsNudgesAndExpires(t *testing.T) {
	ctx := context.Background()
	f := newFake(t)
	f.rows = []priority.Row{row("task", 42, "awaiting_feedback", 100)}
	now := time.Now()

	_ = f.SetKinds(ctx, all(false))
	f.Tick(ctx, now)
	if f.start != 0 || len(f.typed) != 0 {
		t.Fatal("with no kind handed to BBot, the tick does nothing")
	}
	_ = f.SetKinds(ctx, map[string]bool{"awaiting_feedback": true})
	f.Tick(ctx, now)
	f.Tick(ctx, now.Add(time.Minute))
	if f.start != 1 {
		t.Fatalf("no chat ⇒ start one, and not again inside the gap: %d", f.start)
	}
	f.chat = true
	f.Tick(ctx, now.Add(2*time.Minute))
	f.Tick(ctx, now.Add(3*time.Minute))
	if len(f.typed) != 2 || f.typed[0] != "/clear" || !strings.Contains(f.typed[1], "Triage task:42") {
		t.Fatalf("a fresh conversation, then the row — once, got %q", f.typed)
	}

	p, _ := f.Propose(ctx, ProposeInput{Ref: "task:42", Summary: "Answer 1", Commands: inject})
	f.rows = nil // the user answered it themselves
	f.Tick(ctx, now.Add(4*time.Minute))
	if got := f.Get(ctx, p.ID); got.Status != "expired" {
		t.Fatalf("a proposal whose row left the queue expires, got %s", got.Status)
	}
}

func TestTickHandsOverOneRowPerConversation(t *testing.T) {
	ctx := context.Background()
	f := newFake(t)
	f.chat = true
	f.rows = []priority.Row{row("task", 42, "awaiting_feedback", 100), row("task", 43, "awaiting_feedback", 100),
		row("task", 44, "awaiting_feedback", 100)}
	now := time.Now()
	handed := func() (out []string) {
		for _, t := range f.typed {
			if strings.HasPrefix(t, "Triage ") {
				out = append(out, strings.Fields(t)[1])
			}
		}
		return
	}

	f.Tick(ctx, now)
	f.Tick(ctx, now.Add(time.Minute))
	if got := handed(); len(got) != 1 || got[0] != "task:42" {
		t.Fatalf("one row, and nothing more until BBot speaks on it: %v", got)
	}

	if _, err := f.Propose(ctx, ProposeInput{Ref: "task:42", Summary: "a product call — yours"}); err != nil {
		t.Fatal(err)
	}
	f.Tick(ctx, now.Add(2*time.Minute))
	if got := handed(); len(got) != 2 || got[1] != "task:43" || f.typed[2] != "/clear" {
		t.Fatalf("spoken on ⇒ clear, then the next row: %q", f.typed)
	}

	// Silent on task:43 past the timeout: let it go, and hand over task:44 rather than stall.
	f.Tick(ctx, now.Add(2*time.Minute+rowTimeout))
	if got := handed(); len(got) != 3 || got[2] != "task:44" {
		t.Fatalf("a row BBot is stuck on is let go: %v", got)
	}
}

func TestCommand(t *testing.T) {
	argv, err := Command([]any{"api", "POST", "/api/v2/tasks/42/pr-act", map[string]any{"action": "comment", "body": "LGTM"}})
	if err != nil || argv[3] != `{"action":"comment","body":"LGTM"}` {
		t.Fatalf("a JSON body is carried as its text: %v %v", argv, err)
	}
	for _, bad := range [][]any{
		{},
		{"restart"},
		{"api", "POST", "https://example.com/x"},
		{"api", "POST", "/api/v2/triage/3/approve"},
	} {
		if _, err := Command(bad); err == nil {
			t.Errorf("%v must be refused", bad)
		}
	}
}

// Two Approves landing together — the Triage log and the queue row both carry the button — run the
// commands ONCE: an LGTM posted twice is not something a retry takes back.
func TestApproveRunsOnce(t *testing.T) {
	ctx := context.Background()
	f := newFake(t)
	f.rows = []priority.Row{row("task", 42, "needs_lgtm", 100)}
	p, err := f.Propose(ctx, ProposeInput{Ref: "task:42", Summary: "LGTM it", Commands: inject})
	if err != nil {
		t.Fatal(err)
	}
	var ran atomic.Int32
	release := make(chan struct{})
	f.Run = func(context.Context, []string) (string, error) {
		ran.Add(1)
		<-release
		return "", nil
	}
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := f.Approve(ctx, p.ID)
			errs <- err
		}()
	}
	// The loser answers without waiting on the winner's command.
	if err := <-errs; err == nil {
		t.Fatal("the second Approve must be refused, not run the commands again")
	}
	close(release)
	if err := <-errs; err != nil {
		t.Fatalf("the first Approve: %v", err)
	}
	if n := ran.Load(); n != 1 {
		t.Fatalf("commands ran %d times, want 1", n)
	}
}

func TestOnlyTheKindsHandedToBBotAreTriaged(t *testing.T) {
	ctx := context.Background()
	f := newFake(t)
	f.rows = []priority.Row{row("task", 42, "awaiting_feedback", 100), row("task", 43, "ci_failure", 100)}
	_ = f.SetKinds(ctx, all(false))
	if on, supervised := f.Mode(ctx); on || !supervised {
		t.Fatalf("with nothing handed over Triage is off, and supervised: %v %v", on, supervised)
	}
	if left, _ := f.Untriaged(ctx); len(left) != 0 {
		t.Fatalf("no kind handed over ⇒ nothing to triage, got %v", left)
	}
	if err := f.SetKinds(ctx, map[string]bool{"ci_failure": true}); err != nil {
		t.Fatal(err)
	}
	left, _ := f.Untriaged(ctx)
	if on, _ := f.Mode(ctx); !on || len(left) != 1 || left[0].Signal != "ci_failure" {
		t.Fatalf("only the handed kind's rows, got %v", left)
	}
	// The kinds are the rules a pending row can carry, in table order — never backlog or the bonus.
	var ids, bbot []string
	for _, k := range f.Kinds(ctx) {
		ids = append(ids, k.ID)
		if k.BBot {
			bbot = append(bbot, k.ID)
		}
	}
	if strings.Join(ids, ",") != "awaiting_feedback,ci_failure,needs_lgtm,item_task,notification" || strings.Join(bbot, ",") != "ci_failure" {
		t.Fatalf("kinds %v, BBot's %v", ids, bbot)
	}
	if err := f.SetKinds(ctx, map[string]bool{"backlog": true}); err == nil {
		t.Fatal("a kind no pending row carries cannot be handed over")
	}
}

// v1.0.63's one switch: a host that had it on keeps every kind, and the column goes.
func TestTheOldSwitchBecomesEveryKind(t *testing.T) {
	ctx := context.Background()
	f := newFake(t)
	for _, q := range []string{`DROP TABLE bbot_triage_kind`, `DROP TABLE bbot_triage_mode`,
		`CREATE TABLE bbot_triage_mode (id INTEGER PRIMARY KEY CHECK (id = 1), enabled INTEGER NOT NULL DEFAULT 0, supervised INTEGER NOT NULL DEFAULT 1)`,
		`INSERT INTO bbot_triage_mode (id, enabled, supervised) VALUES (1, 1, 0)`} {
		if _, err := f.DB.ExecContext(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}
	f.Service = &Service{DB: f.DB, Rules: f.Rules}
	on, supervised := f.Mode(ctx)
	if !on || supervised || len(f.Handed(ctx)) != len(all(true)) {
		t.Fatalf("on=%v supervised=%v handed=%v", on, supervised, f.Handed(ctx))
	}
	if _, err := f.DB.ExecContext(ctx, `SELECT enabled FROM bbot_triage_mode`); err == nil {
		t.Fatal("the old column is still there")
	}
}
