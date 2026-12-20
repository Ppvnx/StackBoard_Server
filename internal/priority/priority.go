// Package priority is the priority queue — lib/priority.ts and /api/v2/priority: the ONE list
// answering "what should I do next", and the groomer (builtin:groom) that orders it.
//
// Two halves, kept apart: the CANDIDATES (deterministic SQL, free — the user's own parked cards,
// pending action items, queued sends, card-less notifications, each with the signal that put it there
// and a static score) and the GROOMER (a model call that decides the order, one line per row). The
// static score is the FLOOR, never decoration: an unranked row sorts by score, then age, and says
// `rank: null`. An unread notification FOLDS into its card's row (forcing it on the list, with the
// `unread` sentence rather than the lane's) or into the item it announces; one with neither is its
// own row. An approval is not permission to merge (mergeStateStatus decides); the lane is never the
// signal (prs_merged reads the PRs).
package priority

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/actionitems"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// OutboundRow is one pending send in a review buffer (lib/outbound_status OutboundRow), with its
// outboundGroupKey already computed (nil = decided alone).
type OutboundRow struct {
	Kind      string // slack | pr_comment | jira_update | gmail | extension
	Extension *string
	ID        int64
	TaskID    *int64
	Target    string
	Action    string
	Body      string
	CreatedAt int64
	GroupKey  *string
}

// Deps are the other subsystems' halves; each nil reads as "nothing to say".
type Deps struct {
	// LiveRunIDs is every run with a PTY up (nil: the task model's Sessions).
	LiveRunIDs func() []int64
	// PendingOutbound is listPendingOutbound (github-outbound).
	PendingOutbound func(ctx context.Context) []OutboundRow
	// GhLogins is ghAccountLoginsSync (github): empty = cannot tell whose LGTM is whose.
	GhLogins func() []string
	// SelfReviewedAt is lib/self_review selfReviewedAt over a pr_snapshot's stored reviews and
	// comments (github): when login last self-LGTM'd, epoch MS; nil = no standing self-review.
	SelfReviewedAt func(reviewsJSON, commentsJSON, lastCommitAt *string, login string) *int64
	// RunGroomer runs the `groom` flow off-bus (flows.RunBuiltin); "" = no answer.
	RunGroomer func(ctx context.Context, candidates string, count int) string
	// Claimed is the cards a BBot Chat has claimed (claim.Service.Claimed): their rows are BBot's too.
	Claimed func(ctx context.Context) map[int64]bool
}

// Service is the queue.
type Service struct {
	DB          *sql.DB
	Bus         *bus.Bus
	Settings    func() settings.Settings
	Tasks       *tasks.Service
	ActionItems *actionitems.Service
	Deps        Deps

	mu        sync.Mutex
	lastPlate string
}

// Candidate is one thing that might want the user. since is unix SECONDS.
type Candidate struct {
	Kind      string
	Extension *string
	RefID     int64
	Title     string
	TaskID    *int64
	PRURL     *string
	Reason    string
	Signal    string
	Score     float64
	Detail    string // for the groomer only; never on the wire
	Action    *string
	Since     int64
	Unread    int64
	Grouped   int64
	Urgent    bool // an action item whose words matched priority.urgent_words: a tag, never its own signal
}

// Row is a candidate plus wherever the groomer put it.
type Row struct {
	Candidate
	Rank        *int64
	GroomerNote *string
	RankedAt    *int64
	Deferred    bool
	Claimed     bool // its card is claimed by a BBot Chat, which is told the row too (the user's as well)
}

// Waiting is a row that wants someone now: not said Later to, not an idle card, not the backlog —
// the client's PENDING section, what the Action Items badge counts.
func Waiting(r Row) bool {
	return !r.Deferred && r.Signal != "idle" && r.Signal != "session_idle" && r.Signal != "backlog"
}

func (s *Service) bus() *bus.Bus {
	if s.Bus != nil {
		return s.Bus
	}
	return bus.Default
}

type view struct {
	Priority struct {
		Scores              map[string]any `json:"scores"`
		UrgentWords         []string       `json:"urgent_words"`
		ReviewStaleHours    float64        `json:"review_stale_hours"`
		BlockedRecheckHours float64        `json:"blocked_recheck_hours"`
	} `json:"priority"`
	Jira struct {
		Email string `json:"email"`
	} `json:"jira"`
}

func (s *Service) view() (view, settings.Settings) {
	var v view
	st := settings.Settings{}
	if s.Settings != nil {
		st = s.Settings()
		_ = st.Decode(&v)
	}
	return v, st
}

func ruleLive(st settings.Settings, r Rule) bool {
	return r.extension == "" || st.Doc() == nil || st.ExtensionEnabled(r.extension)
}

// RuleWire is one rule of the table, as the Focus page's editor reads it.
type RuleWire struct {
	ID           string  `json:"id"`
	Reason       string  `json:"reason"`
	Score        float64 `json:"score"`
	DefaultScore float64 `json:"default_score"`
}

// Rules is priorityRules: every live rule, what it scores now and what it ships as.
func (s *Service) Rules() []RuleWire {
	v, st := s.view()
	out := []RuleWire{}
	for _, r := range allRules() {
		if ruleLive(st, r) {
			out = append(out, RuleWire{r.ID, r.Reason, scoreOf(v.Priority.Scores, r), r.Score})
		}
	}
	return out
}

// RefOf is `<kind>:<ref_id>` (an extension's rows `extension:<ext>:<id>`) — how a row is named to
// the groomer and keyed in storage.
func RefOf(kind string, ext *string, id int64) string {
	if kind == "extension" && ext != nil && *ext != "" {
		return fmt.Sprintf("extension:%s:%d", *ext, id)
	}
	return fmt.Sprintf("%s:%d", kind, id)
}

func (c Candidate) ref() string { return RefOf(c.Kind, c.Extension, c.RefID) }

type latestRun struct {
	id, at         int64
	bgWait, asking bool
}

func i64(n int64) *int64 { return &n }

// Candidates is candidates(): every candidate with its static score, unsorted.
func (s *Service) Candidates(ctx context.Context) ([]Candidate, error) {
	v, st := s.view()
	now := time.Now().Unix()
	scores := v.Priority.Scores
	var out []Candidate

	// Every PR each task OWNS, oldest first.
	prs := map[int64][]*pr{}
	rows, err := s.DB.QueryContext(ctx, `SELECT tp.task_id, tp.url, s.state, s.review_decision, s.merged_at,
              s.merge_state_status, s.checks_failed, s.checks_pending, s.review_feedback_at, s.last_commit_at,
              s.checks_pending_apply
         FROM task_pr tp LEFT JOIN pr_snapshot s ON s.url = tp.url ORDER BY tp.id ASC`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var taskID int64
		var p pr
		var mergedAt *string
		var failed, pending, applying *int64
		if err := rows.Scan(&taskID, &p.url, &p.state, &p.reviewDecision, &mergedAt, &p.mergeStateStatus, &failed, &pending,
			&p.reviewFeedbackAt, &p.lastCommitAt, &applying); err != nil {
			rows.Close()
			return nil, err
		}
		if failed != nil {
			p.checksFailed = *failed
		}
		if pending != nil {
			p.checksPending = *pending
		}
		if applying != nil {
			p.checksPendingApply = *applying
		}
		p.merged = p.is("MERGED") || (mergedAt != nil && *mergedAt != "")
		prs[taskID] = append(prs[taskID], &p)
	}
	rows.Close()

	// Your own LGTM, read lazily off the stored snapshot (only for a card that is the user's move).
	var logins []string
	if s.Deps.GhLogins != nil {
		logins = s.Deps.GhLogins()
	}
	selfLGTM := map[string]bool{}
	lgtmOf := func(url string) *bool {
		if len(logins) == 0 || s.Deps.SelfReviewedAt == nil {
			return nil
		}
		if known, ok := selfLGTM[url]; ok {
			return &known
		}
		var reviews, comments, lastCommit *string
		_ = s.DB.QueryRowContext(ctx, `SELECT reviews_json, comments_json, last_commit_at FROM pr_snapshot WHERE url = ?`, url).
			Scan(&reviews, &comments, &lastCommit)
		var at *int64
		for _, l := range logins {
			if at = s.Deps.SelfReviewedAt(reviews, comments, lastCommit, l); at != nil {
				break
			}
		}
		selfLGTM[url] = at != nil
		b := at != nil
		return &b
	}

	asked := map[string]int64{}
	s.each(ctx, `SELECT url, asked_at FROM pr_ask_review`, func(sc func(...any) error) {
		var url string
		var at int64
		if sc(&url, &at) == nil {
			asked[url] = at
		}
	})
	unread := map[int64]int64{}
	s.each(ctx, `SELECT task_id, COUNT(*) FROM notification WHERE read_at IS NULL AND task_id IS NOT NULL GROUP BY task_id`, func(sc func(...any) error) {
		var id, n int64
		if sc(&id, &n) == nil {
			unread[id] = n
		}
	})
	itemUnread := map[int64]int64{}
	s.each(ctx, `SELECT action_item_id, COUNT(*) FROM notification WHERE read_at IS NULL AND action_item_id IS NOT NULL GROUP BY action_item_id`, func(sc func(...any) error) {
		var id, n int64
		if sc(&id, &n) == nil {
			itemUnread[id] = n
		}
	})
	cleared := map[int64]bool{}
	s.each(ctx, `SELECT r.task_id FROM agent_run r WHERE r.cleared_at IS NOT NULL
         AND r.id = (SELECT MAX(id) FROM agent_run WHERE task_id = r.task_id)`, func(sc func(...any) error) {
		var id int64
		if sc(&id) == nil {
			cleared[id] = true
		}
	})
	latest := map[int64]latestRun{}
	s.each(ctx, `SELECT r.task_id, r.id, MAX(r.started_at, COALESCE(r.last_activity_at, 0)),
              EXISTS (SELECT 1 FROM background_task b WHERE b.task_id = r.task_id
                        AND b.status NOT IN ('completed', 'killed', 'failed') AND COALESCE(b.type, '') != 'monitor'),
              r.pending_question IS NOT NULL
         FROM agent_run r WHERE r.id = (SELECT MAX(id) FROM agent_run WHERE task_id = r.task_id)`, func(sc func(...any) error) {
		var taskID int64
		var lr latestRun
		if sc(&taskID, &lr.id, &lr.at, &lr.bgWait, &lr.asking) == nil {
			latest[taskID] = lr
		}
	})
	workingSet := map[int64]bool{}
	liveSet := map[int64]bool{}
	awaiting := func(int64) bool { return false }
	if s.Tasks != nil {
		for _, id := range s.Tasks.WorkingRunIDs() {
			workingSet[id] = true
		}
		awaiting = s.Tasks.AwaitingPermission
	}
	liveIDs := s.Deps.LiveRunIDs
	if liveIDs == nil && s.Tasks != nil && s.Tasks.Sessions != nil {
		liveIDs = s.Tasks.Sessions.LiveRunIDs
	}
	if liveIDs != nil {
		for _, id := range liveIDs() {
			liveSet[id] = true
		}
	}
	midTurn := func(t *tasks.Task) bool {
		r, ok := latest[t.ID]
		return ok && liveSet[r.id] && workingSet[r.id] && !awaiting(r.id) && !r.asking
	}
	sessionIdle := func(t *tasks.Task) *int64 {
		if !working[t.ColumnID] || t.Orchestrator != nil {
			return nil
		}
		r, ok := latest[t.ID]
		if ok && liveSet[r.id] && ((workingSet[r.id] && !awaiting(r.id)) || r.bgWait) {
			return nil
		}
		quiet := now - t.UpdatedAt
		if ok {
			quiet = now - r.at
		}
		if quiet > sessionIdleGrace {
			return &quiet
		}
		return nil
	}

	urgent := urgentMatcher(v.Priority.UrgentWords)
	me := strings.ToLower(strings.TrimSpace(v.Jira.Email))
	all, err := s.Tasks.List(ctx)
	if err != nil {
		return nil, err
	}
	// A project not being driven (stopped, or done) is not the user's move — a FILTER, not a move.
	halted := map[string]bool{}
	for _, t := range all {
		if t.Orchestrator == nil {
			continue
		}
		var meta struct {
			Kind    string `json:"kind"`
			Status  string `json:"status"`
			Stopped bool   `json:"stopped"`
		}
		if json.Unmarshal([]byte(*t.Orchestrator), &meta) == nil && meta.Kind == "project" && (meta.Stopped || meta.Status == "done") {
			halted[t.JiraKey] = true
		}
	}
	notMyMove := func(t *tasks.Task) bool {
		if finished[t.ColumnID] {
			return true
		}
		if working[t.ColumnID] {
			return sessionIdle(t) == nil
		}
		if midTurn(t) {
			return true
		}
		if t.ColumnID == "blocked" {
			recheck := v.Priority.BlockedRecheckHours
			since := t.UpdatedAt
			if t.BlockedAt != nil {
				since = *t.BlockedAt
			}
			return recheck <= 0 || float64(now-since) <= recheck*3600
		}
		if halted[t.JiraKey] || (t.JiraParentKey != nil && halted[*t.JiraParentKey]) {
			return true
		}
		if t.JiraIssueType != nil && strings.ToLower(*t.JiraIssueType) == "epic" {
			return true
		}
		email := ""
		if t.JiraAssigneeEmail != nil {
			email = strings.ToLower(*t.JiraAssigneeEmail)
		}
		return me != "" && !strings.HasPrefix(t.JiraKey, "SB-") && email != me
	}

	for _, t := range all {
		unreadN := unread[t.ID]
		notMine := notMyMove(t)
		if notMine && unreadN == 0 {
			continue
		}
		taskPRs := prs[t.ID]
		p := actionablePR(taskPRs, lgtmOf)
		sg := signals{column: t.ColumnID, pr: p, now: now, staleAfterHours: v.Priority.ReviewStaleHours,
			idle: t.ColumnID == "pending_done" && cleared[t.ID], sessionIdle: sessionIdle(t), unread: unreadN}
		for _, x := range taskPRs {
			if x.is("OPEN") {
				sg.openPRs++
				if x.checksFailed > 0 {
					sg.ci = true
				}
				sg.conflicts = sg.conflicts || conflicted(x)
				sg.review = sg.review || s.unanswered(ctx, t.ID, x)
			}
			if x.merged {
				sg.mergedPR++
			}
		}
		if p != nil {
			if at, ok := asked[p.url]; ok {
				sg.askedAt = &at
			}
			sg.selfLGTM = lgtmOf(p.url)
		}
		parked := notMine
		if parked && unreadN == 0 {
			continue
		}
		rule := unreadTaskRule
		if !parked {
			first := true
			for _, r := range taskRules {
				if !ruleLive(st, r) || !r.when(sg) {
					continue
				}
				if first || scoreOf(scores, r) > scoreOf(scores, rule) {
					rule, first = r, false
				}
			}
		}
		// Waiting on a teammate (asked) or just sitting In Review is not waiting on you: off the queue
		// until a rule with a move — CI, an approval, LGTM, ask, review_stale — brings it back.
		if (rule.ID == "peer_review" || rule.ID == "in_review") && unreadN == 0 {
			continue
		}
		score := scoreOf(scores, rule)
		if unreadN > 0 {
			score += scoreOf(scores, unreadBonusRule)
		}
		since := t.UpdatedAt
		if sg.sessionIdle != nil {
			since = now - *sg.sessionIdle
		}
		c := Candidate{Kind: "task", RefID: t.ID, Title: t.Title, TaskID: i64(t.ID), Reason: rule.Reason, Signal: rule.ID,
			Score: score, Since: since, Unread: unreadN}
		if p != nil {
			u := p.url
			c.PRURL = &u
		}
		out = append(out, c)
	}

	if s.ActionItems != nil {
		items, err := s.ActionItems.List(ctx)
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			if it.Status != "pending" {
				continue
			}
			fromNotif := it.Source == "notification"
			rule := itemRule(it.Kind)
			if fromNotif {
				rule = notificationRule
			}
			isUrgent := urgent != nil && urgent.MatchString(it.Title+"\n"+it.Detail)
			c := Candidate{Kind: "action_item", RefID: it.ID, Title: it.Title, TaskID: it.TaskID, PRURL: it.PRURL,
				Detail: it.Detail, Reason: rule.Reason, Signal: rule.ID, Score: scoreOf(scores, rule), Since: it.CreatedAt,
				Unread: itemUnread[it.ID]}
			// Urgent is a TAG on the item's own row: the signal stays its kind, so BBot Triage and the
			// pill still say what the work is; only the score and the sentence rise.
			if isUrgent {
				c.Reason, c.Score, c.Urgent = rule.Reason+", and the ask says it is urgent", scoreOf(scores, urgentRule), true
			}
			if c.Unread > 0 && !fromNotif {
				c.Score += scoreOf(scores, unreadBonusRule)
			}
			out = append(out, c)
		}
	}

	if s.Deps.PendingOutbound != nil {
		out = append(out, foldOutbound(s.Deps.PendingOutbound(ctx), scoreOf(scores, approvalRule))...)
	}

	s.each(ctx, `SELECT id, title, created_at FROM notification
        WHERE read_at IS NULL AND task_id IS NULL
          AND (action_item_id IS NULL OR action_item_id NOT IN (SELECT id FROM action_item WHERE status = 'pending'))`,
		func(sc func(...any) error) {
			c := Candidate{Kind: "notification", Reason: notificationRule.Reason, Signal: notificationRule.ID,
				Score: scoreOf(scores, notificationRule), Unread: 1}
			if sc(&c.RefID, &c.Title, &c.Since) == nil {
				out = append(out, c)
			}
		})
	return out, nil
}

// each runs q and hands every row's Scan to fn.
func (s *Service) each(ctx context.Context, q string, fn func(scan func(...any) error)) {
	rows, err := s.DB.QueryContext(ctx, q)
	if err != nil {
		log.Printf("[priority] %v", err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		fn(rows.Scan)
	}
}

// unanswered: feedback the poller handed to the queue on p that neither a commit on the PR nor a prompt
// to the card's agent (the user's, BBot's or a wake's) has come after.
func (s *Service) unanswered(ctx context.Context, taskID int64, p *pr) bool {
	if p.reviewFeedbackAt == nil {
		return false
	}
	at := *p.reviewFeedbackAt
	if p.lastCommitAt != nil {
		if c, err := time.Parse(time.RFC3339, *p.lastCommitAt); err == nil && c.Unix() > at {
			return false
		}
	}
	var one int
	return s.DB.QueryRowContext(ctx, `SELECT 1 FROM user_prompt WHERE created_at > ? AND task_id = ? LIMIT 1`, at, taskID).Scan(&one) != nil
}

// actionablePR is the PR a card's row is about: an approved one GitHub will take, else one still
// waiting for your own LGTM, else an approved one, else the newest open, else the newest of any.
func actionablePR(list []*pr, lgtm func(string) *bool) *pr {
	var open, approvedList []*pr
	for _, p := range list {
		if p.is("OPEN") {
			open = append(open, p)
			if p.reviewDecision != nil && *p.reviewDecision == "APPROVED" {
				approvedList = append(approvedList, p)
			}
		}
	}
	for _, p := range approvedList {
		if !mergeBlocked(p) {
			return p
		}
	}
	for _, p := range open {
		if l := lgtm(p.url); l != nil && !*l {
			return p
		}
	}
	switch {
	case len(approvedList) > 0:
		return approvedList[0]
	case len(open) > 0:
		return open[len(open)-1]
	case len(list) > 0:
		return list[len(list)-1]
	}
	return nil
}

var outboundLabel = map[string]string{"slack": "Slack", "pr_comment": "PR", "jira_update": "Jira", "gmail": "Email", "session_message": "Session", "extension": "Extension"}

func outboundTarget(r OutboundRow) string {
	switch r.Kind {
	case "pr_comment":
		if m := prURLRe.FindStringSubmatch(r.Target); m != nil {
			return m[1] + "/" + m[2] + "#" + m[3]
		}
	case "slack":
		if !strings.HasPrefix(r.Target, "#") {
			return "#" + r.Target
		}
	}
	return r.Target
}

// foldOutbound lists the review buffers' pending sends, a group's rows folded into its oldest.
func foldOutbound(pending []OutboundRow, score float64) []Candidate {
	byGroup := map[string][]OutboundRow{}
	for _, r := range pending {
		if r.GroupKey != nil {
			byGroup[*r.GroupKey] = append(byGroup[*r.GroupKey], r)
		}
	}
	foldedAway := map[int64]bool{}
	for _, rows := range byGroup {
		if len(rows) < 2 {
			continue
		}
		sort.SliceStable(rows, func(i, j int) bool {
			if rows[i].CreatedAt != rows[j].CreatedAt {
				return rows[i].CreatedAt < rows[j].CreatedAt
			}
			return rows[i].ID < rows[j].ID
		})
		for _, r := range rows[1:] {
			foldedAway[r.ID] = true
		}
	}
	var out []Candidate
	for _, r := range pending {
		if r.GroupKey != nil && foldedAway[r.ID] {
			continue
		}
		siblings := int64(1)
		if r.GroupKey != nil {
			siblings = int64(len(byGroup[*r.GroupKey]))
		}
		label := outboundLabel[r.Kind]
		if r.Kind == "extension" && r.Extension != nil {
			label = *r.Extension
		}
		title := label + " " + strings.ReplaceAll(r.Action, "_", " ") + " → " + outboundTarget(r)
		if siblings > 1 {
			title = label + " " + outboundTarget(r)
		}
		c := Candidate{Kind: r.Kind, RefID: r.ID, Title: title, TaskID: r.TaskID, Detail: r.Body,
			Reason: approvalRule.Reason, Signal: approvalRule.ID, Score: score, Since: r.CreatedAt, Grouped: siblings}
		if r.Kind == "extension" {
			c.Extension = r.Extension
		}
		a := r.Action
		c.Action = &a
		if r.Kind == "pr_comment" {
			t := r.Target
			c.PRURL = &t
		}
		out = append(out, c)
	}
	return out
}

// List is listPriority: deferred rows last (in send-down order), dismissed rows hidden until their
// window passes, ranked rows in the groomer's order, the rest by score then oldest first.
func (s *Service) List(ctx context.Context) ([]Row, error) {
	cands, err := s.Candidates(ctx)
	if err != nil {
		return nil, err
	}
	type rank struct {
		rank, at int64
		reason   string
	}
	ranks := map[string]rank{}
	s.each(ctx, `SELECT ref, rank, reason, ranked_at FROM priority_rank`, func(sc func(...any) error) {
		var ref string
		var r rank
		if sc(&ref, &r.rank, &r.reason, &r.at) == nil {
			ranks[ref] = r
		}
	})
	deferOrder := map[string]int{}
	hidden := map[string]bool{}
	now := time.Now().Unix()
	// Only what is still in force: a dismissal until its window ends, a "later" for laterFor. Past
	// either, the row is back where its signal puts it.
	s.each(ctx, fmt.Sprintf(`SELECT ref, until FROM priority_defer WHERE until > %d OR (until IS NULL AND at > %d)
       ORDER BY at, rowid`, now, now-int64(laterFor/time.Second)), func(sc func(...any) error) {
		var ref string
		var until *int64
		if sc(&ref, &until) != nil {
			return
		}
		if until != nil {
			hidden[ref] = true
			return
		}
		deferOrder[ref] = len(deferOrder)
	})
	claimed := map[int64]bool{}
	if s.Deps.Claimed != nil {
		claimed = s.Deps.Claimed(ctx)
	}
	out := []Row{}
	for _, c := range cands {
		ref := c.ref()
		if hidden[ref] {
			continue
		}
		row := Row{Candidate: c}
		if r, ok := ranks[ref]; ok {
			row.Rank, row.RankedAt = i64(r.rank), i64(r.at)
			if r.reason != "" {
				note := r.reason
				row.GroomerNote = &note
			}
		}
		_, row.Deferred = deferOrder[ref]
		row.Claimed = c.TaskID != nil && claimed[*c.TaskID]
		out = append(out, row)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		da, aok := deferOrder[a.ref()]
		db, bok := deferOrder[b.ref()]
		if aok != bok {
			return !aok
		}
		if aok {
			return da < db
		}
		if a.Rank != nil && b.Rank != nil {
			return *a.Rank < *b.Rank
		}
		if (a.Rank != nil) != (b.Rank != nil) {
			return a.Rank != nil
		}
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		return a.Since < b.Since
	})
	return out, nil
}

// Processed is one row that has LEFT the queue (processed_at in ms).
type Processed struct {
	Kind        string  `json:"kind"`
	Extension   *string `json:"extension"`
	RefID       int64   `json:"ref_id"`
	Title       string  `json:"title"`
	Signal      string  `json:"signal"`
	Action      *string `json:"action"`
	TaskID      *int64  `json:"task_id"`
	PRURL       *string `json:"pr_url"`
	ProcessedAt int64   `json:"processed_at"`
}

const processedKept = 3

// NoteProcessed diffs the rows being served against what the last read served (priority_seen) and
// answers the newest three that LEFT. gone_at is MILLISECONDS. A returning row leaves `recent`.
func (s *Service) NoteProcessed(ctx context.Context, rows []Row) []Processed {
	type seen struct {
		row  string
		gone *int64
	}
	prev := map[string]seen{}
	s.each(ctx, `SELECT ref, row, gone_at FROM priority_seen`, func(sc func(...any) error) {
		var ref string
		var sn seen
		if sc(&ref, &sn.row, &sn.gone) == nil {
			prev[ref] = sn
		}
	})
	live := map[string]string{}
	var liveOrder []string
	for _, r := range rows {
		var b strings.Builder
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false) // JSON.stringify leaves <, > and & alone
		_ = enc.Encode(Processed{Kind: r.Kind, Extension: r.Extension, RefID: r.RefID, Title: r.Title,
			Signal: r.Signal, Action: r.Action, TaskID: r.TaskID, PRURL: r.PRURL})
		row := strings.Replace(strings.TrimSpace(b.String()), `,"processed_at":0`, "", 1)
		if _, dup := live[r.ref()]; !dup {
			liveOrder = append(liveOrder, r.ref())
		}
		live[r.ref()] = row
	}
	var gone, changed []string
	for ref, sn := range prev {
		if _, ok := live[ref]; !ok && sn.gone == nil {
			gone = append(gone, ref)
		}
	}
	for _, ref := range liveOrder {
		if sn, ok := prev[ref]; !ok || sn.row != live[ref] || sn.gone != nil {
			changed = append(changed, ref)
		}
	}
	if len(gone)+len(changed) > 0 {
		now := time.Now().UnixMilli()
		tx, err := s.DB.BeginTx(ctx, nil)
		if err == nil {
			for _, ref := range gone {
				_, _ = tx.ExecContext(ctx, `UPDATE priority_seen SET gone_at = ? WHERE ref = ?`, now, ref)
			}
			for _, ref := range changed {
				_, _ = tx.ExecContext(ctx, `INSERT OR REPLACE INTO priority_seen (ref, row, gone_at) VALUES (?, ?, NULL)`, ref, live[ref])
			}
			_, _ = tx.ExecContext(ctx, `DELETE FROM priority_seen WHERE gone_at IS NOT NULL AND ref NOT IN
           (SELECT ref FROM priority_seen WHERE gone_at IS NOT NULL ORDER BY gone_at DESC, rowid DESC LIMIT ?)`, processedKept)
			_ = tx.Commit()
		}
	}
	out := []Processed{}
	s.each(ctx, fmt.Sprintf(`SELECT row, gone_at FROM priority_seen WHERE gone_at IS NOT NULL
       ORDER BY gone_at DESC, rowid DESC LIMIT %d`, processedKept), func(sc func(...any) error) {
		var raw string
		var at int64
		if sc(&raw, &at) != nil {
			return
		}
		var p Processed
		if json.Unmarshal([]byte(raw), &p) == nil {
			p.ProcessedAt = at
			out = append(out, p)
		}
	})
	return out
}

func (s *Service) ranked(ctx context.Context) int64 {
	var n int64
	_ = s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM priority_rank`).Scan(&n)
	return n
}

// laterFor is how long a "later" holds a row at the bottom before it comes back on its own.
const laterFor = time.Hour

// Defer is setPriorityDeferred: send a row to the bottom ("later" for laterFor; re-deferring walks it
// under the others and restarts its hour) or, with dismissHours > 0, off the list until the window
// passes; false brings it back.
func (s *Service) Defer(ctx context.Context, kind string, refID int64, deferred bool, dismissHours int64) error {
	ref := RefOf(kind, nil, refID)
	var err error
	if deferred {
		var until *int64
		if dismissHours > 0 {
			until = i64(time.Now().Unix() + dismissHours*3600)
		}
		_, err = s.DB.ExecContext(ctx, `INSERT OR REPLACE INTO priority_defer (ref, at, until) VALUES (?, unixepoch(), ?)`, ref, until)
	} else {
		_, err = s.DB.ExecContext(ctx, `DELETE FROM priority_defer WHERE ref = ?`, ref)
	}
	if err != nil {
		return err
	}
	s.bus().Emit(bus.PriorityChanged, bus.PriorityChangedPayload{Ranked: s.ranked(ctx)})
	return nil
}

// NoteTurnEdge is noteTurnEdge: a card's session started or ended a turn (the hooks route, on the
// working edge) — the rows reading the working set changed, and no task frame says so.
func (s *Service) NoteTurnEdge(ctx context.Context, column string, orchestrator *string) {
	if finished[column] || (orchestrator != nil && working[column]) {
		return
	}
	s.bus().Emit(bus.PriorityChanged, bus.PriorityChangedPayload{Ranked: s.ranked(ctx)})
}
