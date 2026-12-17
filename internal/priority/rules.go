package priority

import (
	"regexp"
	"strings"
)

// pr is one PR a task OWNS (task_pr ⋈ pr_snapshot), as the queue reads it.
type pr struct {
	url                                     string
	state, reviewDecision, mergeStateStatus *string
	checksFailed, checksPending             int64
	merged                                  bool
	reviewFeedbackAt                        *int64 // feedback the poller handed to the queue (unix s)
	lastCommitAt                            *string
}

// conflicted: GitHub says the branch has conflicts or is behind its base — a rebase, not a check.
func conflicted(p *pr) bool {
	s := upper(p.mergeStateStatus)
	return p.is("OPEN") && (s == "DIRTY" || s == "BEHIND")
}

func (p *pr) is(state string) bool { return p != nil && p.state != nil && *p.state == state }

func upper(s *string) string {
	if s == nil {
		return ""
	}
	return strings.ToUpper(*s)
}

// mergeBlocked: GitHub will not take this merge now. UNKNOWN and null are NOT blocked.
func mergeBlocked(p *pr) bool {
	switch upper(p.mergeStateStatusOrNil()) {
	case "DIRTY", "BEHIND", "BLOCKED", "UNSTABLE":
		return true
	}
	return false
}

func (p *pr) mergeStateStatusOrNil() *string {
	if p == nil {
		return nil
	}
	return p.mergeStateStatus
}

// waitingOnChecks: blocked only by a CHECK — nothing red, something pending, the branch itself
// mergeable (DIRTY/BEHIND want a rebase no check will produce).
func waitingOnChecks(p *pr) bool {
	if p == nil || !mergeBlocked(p) {
		return false
	}
	if s := upper(p.mergeStateStatus); s == "DIRTY" || s == "BEHIND" {
		return false
	}
	return p.checksFailed == 0 && p.checksPending > 0
}

func approved(p *pr) bool {
	return p.is("OPEN") && p.reviewDecision != nil && *p.reviewDecision == "APPROVED"
}

// undecided: an open PR nobody has decided on — REVIEW_REQUIRED (a protected repo) counts.
func undecided(p *pr) bool {
	return p.is("OPEN") && (p.reviewDecision == nil || *p.reviewDecision == "" || *p.reviewDecision == "REVIEW_REQUIRED")
}

// signals are what one card's rules read.
type signals struct {
	column            string
	ci                bool
	conflicts         bool // an open PR is DIRTY/BEHIND
	review            bool // review feedback nothing has answered yet (no commit, no prompt since)
	pr                *pr
	openPRs, mergedPR int
	askedAt           *int64
	staleAfterHours   float64
	now               int64
	selfLGTM          *bool // nil = cannot tell (no gh login)
	selfLGTMAt        *int64
	idle              bool
	sessionIdle       *int64
	unread            int64
}

func (s signals) lgtm(v bool) bool { return s.selfLGTM != nil && *s.selfLGTM == v }

// inReviewWait: signed off, nobody asked, the clock has not run out — nothing to do yet.
func inReviewWait(s signals) bool {
	if !undecided(s.pr) || s.askedAt != nil || !s.lgtm(true) {
		return false
	}
	if s.staleAfterHours <= 0 {
		return true
	}
	return s.selfLGTMAt != nil && float64(s.now-*s.selfLGTMAt) <= s.staleAfterHours*3600
}

var working = map[string]bool{"in_progress": true, "in_testing": true}
var finished = map[string]bool{"done": true, "obsolete": true}

const (
	sessionIdleGrace = 120
	sessionForgotten = 30 * 60
)

// Rule is one row of the table: its id (the settings key and the `signal` a client binds to), its
// sentence (never a number) and its default score.
type Rule struct {
	ID        string
	Reason    string
	Score     float64
	extension string
	when      func(signals) bool
}

// taskRules is the static floor for a card, in table order: the highest-scoring MATCHING rule decides
// score and sentence; ties keep table order.
var taskRules = []Rule{
	{ID: "awaiting_feedback", Score: 100, Reason: "the agent is waiting on your answer", when: func(s signals) bool { return s.column == "awaiting_feedback" }},
	{ID: "awaiting_user_action", Score: 95, Reason: "StackBoard parked this and needs you", when: func(s signals) bool { return s.column == "awaiting_user_action" }},
	{ID: "ci_failure", Score: 90, Reason: "CI is failing on its PR", when: func(s signals) bool { return s.ci }},
	{ID: "branch_conflicts", Score: 88, Reason: "its PR has conflicts or is behind its base", when: func(s signals) bool { return s.conflicts }},
	{ID: "pr_review", Score: 85, Reason: "a reviewer left feedback on its PR", when: func(s signals) bool { return s.review }},
	{ID: "pr_approved", Score: 80, Reason: "its PR is approved and ready to merge", when: func(s signals) bool { return approved(s.pr) && !mergeBlocked(s.pr) }},
	{ID: "merge_checks", Score: 78, Reason: "approved — a required check is still pending", when: func(s signals) bool { return approved(s.pr) && waitingOnChecks(s.pr) }},
	{ID: "merge_blocked", Score: 65, Reason: "approved, but GitHub will not merge it yet",
		when: func(s signals) bool { return approved(s.pr) && mergeBlocked(s.pr) && !waitingOnChecks(s.pr) }},
	{ID: "needs_lgtm", Score: 75, Reason: "its PR is open and you have not LGTM'd it yourself", when: func(s signals) bool { return s.pr.is("OPEN") && s.lgtm(false) }},
	{ID: "pending_done", Score: 70, Reason: "finished — it needs your sign-off", when: func(s signals) bool { return s.column == "pending_done" && !s.idle }},
	{ID: "idle", Score: 20, Reason: "its session was cleared — idle in Pending Done", when: func(s signals) bool { return s.idle }},
	{ID: "session_idle", Score: 20, Reason: "nothing is running on it — its session is waiting on you", when: func(s signals) bool { return s.sessionIdle != nil }},
	{ID: "session_forgotten", Score: 60, Reason: "nothing has run on it for over 30 minutes — it is waiting on you",
		when: func(s signals) bool { return s.sessionIdle != nil && *s.sessionIdle >= sessionForgotten }},
	{ID: "prs_merged", Score: 70, Reason: "its pull requests have all landed — move it to Done",
		when: func(s signals) bool {
			return s.openPRs == 0 && s.mergedPR > 0 && !s.idle && s.column != "backlog" && !working[s.column]
		}},
	{ID: "ask_review", extension: "slack", Score: 70, Reason: "nobody has been asked to review it yet", when: func(s signals) bool { return undecided(s.pr) && s.askedAt == nil }},
	{ID: "review_stale", extension: "slack", Score: 68, Reason: "review was asked for and nobody has looked since",
		when: func(s signals) bool {
			return undecided(s.pr) && s.askedAt != nil && s.staleAfterHours > 0 && float64(s.now-*s.askedAt) > s.staleAfterHours*3600
		}},
	{ID: "recheck_blocked", Score: 60, Reason: "blocked for a while — check whether it still is", when: func(s signals) bool { return s.column == "blocked" }},
	{ID: "in_review", Score: 50, Reason: "waiting in review", when: func(s signals) bool { return s.column == "in_review" && !(undecided(s.pr) && s.askedAt != nil) }},
	{ID: "peer_review", Score: 15, Reason: "review was asked for — waiting on a teammate", when: func(s signals) bool { return undecided(s.pr) && s.askedAt != nil }},
	{ID: "unread", Score: 40, Reason: "it has unread notifications", when: func(s signals) bool { return s.unread > 0 }},
	{ID: "backlog", Score: 10, Reason: "waiting in the backlog", when: func(signals) bool { return true }},
}

// itemRules is the floor for a pending action item, by kind.
var itemRules = []struct {
	Rule
	kind string
}{
	{Rule{ID: "item_reply", Score: 65, Reason: "someone is waiting on your reply"}, "reply"},
	{Rule{ID: "item_task", Score: 45, Reason: "proposed work you have not started"}, "task"},
	{Rule{ID: "item_other", Score: 35, Reason: "only you can do this one"}, "other"},
	{Rule{ID: "item_review_pr", Score: 30, Reason: "a PR you were asked to review"}, "review_pr"},
}

var (
	urgentRule       = Rule{ID: "urgent", Score: 100, Reason: "the ask says it is urgent"}
	approvalRule     = Rule{ID: "approval", Score: 85, Reason: "a queued send is waiting for your approval"}
	unreadBonusRule  = Rule{ID: "unread_bonus", Score: 5, Reason: "unread notifications (added, not instead)"}
	notificationRule = Rule{ID: "notification", Score: 20, Reason: "an unread notification with no card behind it"}
	unreadTaskRule   = findTaskRule("unread")
)

func findTaskRule(id string) Rule {
	for _, r := range taskRules {
		if r.ID == id {
			return r
		}
	}
	panic("priority: no task rule " + id)
}

// allRules is every rule in evaluation order — the whole vocabulary of the table.
func allRules() []Rule {
	out := append([]Rule{}, taskRules...)
	for _, r := range itemRules {
		out = append(out, r.Rule)
	}
	return append(out, approvalRule, notificationRule, urgentRule, unreadBonusRule)
}

func itemRule(kind string) Rule {
	for _, r := range itemRules {
		if r.kind == kind {
			return r.Rule
		}
	}
	return itemRules[2].Rule // other
}

// scoreOf is the user's number for id when they set one, else the default.
func scoreOf(scores map[string]any, r Rule) float64 {
	if v, ok := scores[r.ID].(float64); ok {
		return v
	}
	return r.Score
}

// urgentMatcher: the user's urgent words as one whole-word, case-insensitive matcher; nil when the
// list is empty (which turns the escalation OFF, not on for everything).
func urgentMatcher(words []string) *regexp.Regexp {
	var alts []string
	for _, w := range words {
		if w = strings.TrimSpace(w); w != "" {
			alts = append(alts, regexp.QuoteMeta(w))
		}
	}
	if len(alts) == 0 {
		return nil
	}
	return regexp.MustCompile(`(?i)\b(?:` + strings.Join(alts, "|") + `)\b`)
}

var prURLRe = regexp.MustCompile(`(?i)github\.com[:/]([^/]+)/([^/]+)/pull/(\d+)`)
