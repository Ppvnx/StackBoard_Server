package priority

import (
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

func sp(s string) *string { return &s }

func pick(sg signals, scores map[string]any) Rule {
	var rule Rule
	first := true
	for _, r := range taskRules {
		if ruleLive(settings.Settings{}, r) && r.when(sg) && (first || scoreOf(scores, r) > scoreOf(scores, rule)) {
			rule, first = r, false
		}
	}
	return rule
}

func TestRuleTable(t *testing.T) {
	open := func(decision, merge string, failed, pending int64) *pr {
		return &pr{url: "u", state: sp("OPEN"), reviewDecision: sp(decision), mergeStateStatus: sp(merge), checksFailed: failed, checksPending: pending}
	}
	// Approved, two checks pending, `apply` of them a Terrateam/Atlantis apply.
	applyGated := func(apply int64) *pr {
		p := open("APPROVED", "BLOCKED", 0, 2)
		p.checksPendingApply = apply
		return p
	}
	yes, no := true, false
	asked := int64(1000)
	cases := []struct {
		sg   signals
		want string
	}{
		{signals{column: "awaiting_feedback"}, "awaiting_feedback"},
		{signals{column: "in_review", pr: open("APPROVED", "CLEAN", 0, 0), selfLGTM: &yes}, "pr_approved"},
		{signals{column: "in_review", pr: applyGated(2), selfLGTM: &yes}, "merge_checks"},
		{signals{column: "in_review", pr: applyGated(1), selfLGTM: &yes}, "in_review"},                     // CI still running beside the apply: wait
		{signals{column: "in_review", pr: open("APPROVED", "BLOCKED", 0, 2), selfLGTM: &yes}, "in_review"}, // only CI running: nothing to do
		{signals{column: "in_review", pr: open("APPROVED", "BLOCKED", 0, 0), selfLGTM: &yes}, "in_review"}, // no catch-all "will not merge" row
		{signals{column: "in_review", pr: open("APPROVED", "UNKNOWN", 0, 0)}, "pr_approved"},               // UNKNOWN is not blocked
		{signals{column: "in_review", pr: open("REVIEW_REQUIRED", "CLEAN", 0, 0), selfLGTM: &no}, "needs_lgtm"},
		{signals{column: "in_review", pr: open("REVIEW_REQUIRED", "CLEAN", 0, 0)}, "ask_review"}, // cannot tell ⇒ neither LGTM rule
		{signals{column: "in_review", pr: open("REVIEW_REQUIRED", "CLEAN", 0, 0), askedAt: &asked, now: 2000, staleAfterHours: 24}, "peer_review"},
		{signals{column: "in_review", pr: open("", "CLEAN", 0, 0), askedAt: &asked, now: 1000 + 25*3600, staleAfterHours: 24}, "review_stale"},
		{signals{column: "in_review", mergedPR: 1}, "prs_merged"},
		{signals{column: "backlog", mergedPR: 1}, "backlog"}, // the move to Backlog overrules "move it to Done"
		{signals{column: "pending_done", idle: true}, "idle"},
		{signals{column: "blocked"}, "recheck_blocked"},
		{signals{column: "in_progress", sessionIdle: func() *int64 { n := int64(3600); return &n }()}, "session_forgotten"},
		// A conflict outranks the approval it blocks; review feedback outranks asking for a review.
		{signals{column: "in_review", pr: open("APPROVED", "DIRTY", 0, 0), conflicts: true, selfLGTM: &yes}, "branch_conflicts"},
		{signals{column: "in_review", pr: open("REVIEW_REQUIRED", "CLEAN", 0, 0), review: true}, "pr_review"},
		{signals{column: "in_review", ci: true, conflicts: true, review: true}, "ci_failure"},
	}
	for _, c := range cases {
		if got := pick(c.sg, nil); got.ID != c.want {
			t.Errorf("%+v: got %s want %s", c.sg, got.ID, c.want)
		}
	}
	// The number IS the precedence.
	if got := pick(signals{column: "in_review", mergedPR: 1}, map[string]any{"in_review": 99.0}); got.ID != "in_review" {
		t.Fatalf("user score: %s", got.ID)
	}
}

func TestActionablePRAndHelpers(t *testing.T) {
	a := &pr{url: "a", state: sp("OPEN"), reviewDecision: sp("APPROVED"), mergeStateStatus: sp("BLOCKED")}
	b := &pr{url: "b", state: sp("OPEN")}
	c := &pr{url: "c", state: sp("MERGED")}
	lg := func(u string) *bool { v := u != "b"; return &v }
	if p := actionablePR([]*pr{a, b, c}, lg); p.url != "b" {
		t.Fatalf("own LGTM pending beats a blocked approval: %s", p.url)
	}
	if p := actionablePR([]*pr{c}, lg); p.url != "c" {
		t.Fatal("nothing open: the newest")
	}
	known := map[string]bool{"task:1": true, "task:2": true}
	got := parseOrder("sure: {\"order\":[{\"ref\":\"task:2\",\"why\":\" w \"},{\"ref\":\"task:9\"},{\"ref\":\"task:2\"},{\"ref\":\"task:1\"}]}", known)
	if len(got) != 2 || got[0].ref != "task:2" || got[0].why != "w" {
		t.Fatalf("%+v", got)
	}
	if RefOf("extension", sp("x"), 3) != "extension:x:3" || RefOf("slack", nil, 3) != "slack:3" {
		t.Fatal("refOf")
	}
	if urgentMatcher(nil) != nil || !urgentMatcher([]string{"firedrill"}).MatchString("This is a FIREDRILL.") || urgentMatcher([]string{"a(b"}) == nil {
		t.Fatal("urgent words")
	}
	rows := foldOutbound([]OutboundRow{
		{Kind: "slack", ID: 1, Target: "eng-reviews", Action: "post", CreatedAt: 5},
		{Kind: "pr_comment", ID: 1, Target: "https://github.com/acme/web/pull/42", Action: "approve", CreatedAt: 6},
		{Kind: "jira_update", ID: 7, Target: "ABC-1", Action: "title", CreatedAt: 9, GroupKey: sp("jira:ABC-1")},
		{Kind: "jira_update", ID: 8, Target: "ABC-1", Action: "comment", CreatedAt: 8, GroupKey: sp("jira:ABC-1")},
	}, 85)
	if len(rows) != 3 || rows[0].Title != "Slack post → #eng-reviews" || rows[1].Title != "PR approve → acme/web#42" ||
		rows[2].RefID != 8 || rows[2].Grouped != 2 || rows[2].Title != "Jira ABC-1" {
		t.Fatalf("%+v", rows)
	}
}
