package jira

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/adf"
	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/notify"
	"github.com/Ppvnx/StackBoard_Server/internal/oneshot"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/suffix"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// The Jira update queue — the review buffer a third time (Slack, PR comments, Jira, mail): nothing an
// agent writes reaches a ticket without sitting in front of the user first. A row is TYPED by what it
// will do; it is approved (applied now) or cancelled, and leaves on its own only when
// settings.jira.update_on_timeout is post|reject (`hold`, the default, gives it no fire_at at all).

// Kinds is JIRA_UPDATE_KINDS, in order — the order is SEMANTIC: a ticket's rows are approved in it.
var Kinds = []string{"title", "description", "comment", "parent", "status", "create", "bulk_approve"}

// Update is one jira_update row; timestamps are unix seconds.
type Update struct {
	ID          int64
	TaskID      int64
	JiraKey     string
	Kind        string
	Body        string
	ContextHash string
	Status      string // pending | sent | cancelled | failed
	FireAt      *int64
	Error       *string
	CreatedAt   int64
}

// Wire is the row on /api/v2: the hash dropped, timestamps in ms.
type Wire struct {
	ID        int64   `json:"id"`
	TaskID    int64   `json:"task_id"`
	JiraKey   string  `json:"jira_key"`
	Kind      string  `json:"kind"`
	Body      string  `json:"body"`
	Status    string  `json:"status"`
	FireAt    *int64  `json:"fire_at"`
	Error     *string `json:"error"`
	CreatedAt int64   `json:"created_at"`
}

// Present is presentJiraUpdate.
func (u Update) Present() Wire {
	w := Wire{u.ID, u.TaskID, u.JiraKey, u.Kind, u.Body, u.Status, nil, u.Error, u.CreatedAt * 1000}
	if u.FireAt != nil {
		ms := *u.FireAt * 1000
		w.FireAt = &ms
	}
	return w
}

// PresentAll presents every row (never nil).
func PresentAll(rows []Update) []Wire {
	out := make([]Wire, len(rows))
	for i, r := range rows {
		out[i] = r.Present()
	}
	return out
}

const updateCols = `id, task_id, jira_key, kind, body, context_hash, status, fire_at, error, created_at`

func (s *Service) updates(ctx context.Context, where string, args ...any) []Update {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+updateCols+` FROM jira_update WHERE `+where, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := []Update{}
	for rows.Next() {
		var u Update
		if rows.Scan(&u.ID, &u.TaskID, &u.JiraKey, &u.Kind, &u.Body, &u.ContextHash, &u.Status, &u.FireAt, &u.Error, &u.CreatedAt) == nil {
			out = append(out, u)
		}
	}
	return out
}

// UpdateRow is getJiraUpdateRow (nil = no such row).
func (s *Service) UpdateRow(ctx context.Context, id int64) *Update {
	if rows := s.updates(ctx, `id = ?`, id); len(rows) > 0 {
		return &rows[0]
	}
	return nil
}

// TaskUpdates is listTaskJiraUpdates: the rows still behind the buffer, and the ones Jira refused (a
// failed row stays until retried or cancelled).
func (s *Service) TaskUpdates(ctx context.Context, taskID int64) []Update {
	return s.updates(ctx, `task_id = ? AND status IN ('pending', 'failed') ORDER BY id ASC`, taskID)
}

func (s *Service) emitQueueChanged(ctx context.Context, taskID int64) {
	var n int64
	_ = s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM jira_update WHERE task_id = ? AND status = 'pending'`, taskID).Scan(&n)
	s.bus().Emit(bus.JiraUpdateQueueChanged, bus.JiraUpdateQueueChangedPayload{TaskID: taskID, Pending: n})
}

func sha(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// fireAt is the row's countdown: nil under `hold` (approval-only — what the sweep skips and the UI
// reads as "awaiting approval"), else now + update_delay_minutes (non-finite ⇒ 10; a legit 0 kept).
func (s *Service) fireAt(v jiraView) *int64 {
	if v.UpdateOnTimeout == "hold" {
		return nil
	}
	delay := 10.0
	if f, ok := v.UpdateDelayMinutes.(float64); ok && !math.IsInf(f, 0) && !math.IsNaN(f) {
		delay = f
	}
	at := time.Now().Unix() + int64(math.Max(0, math.Floor(delay*60+0.5)))
	return &at
}

func (s *Service) insert(ctx context.Context, taskID int64, key, kind, body, hash string, fireAt *int64) (int64, error) {
	res, err := s.DB.ExecContext(ctx, `INSERT INTO jira_update (task_id, jira_key, kind, body, context_hash, status, fire_at)
	   VALUES (?, ?, ?, ?, ?, 'pending', ?)`, taskID, key, kind, body, hash, fireAt)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ── the "Update Jira" proposal ────────────────────────────────────────────

// Proposal is proposeJiraUpdates' answer: `unchanged` ⇒ the context hashes to a row already
// queued/sent/failed and nothing was asked.
type Proposal struct {
	Items     []Update
	Unchanged bool
	Proposed  int
}

func (s *Service) agent(id string) agents.Agent {
	as, err := agents.ParseSettings(settings.Stringify(s.settings().Doc(), ""))
	if err != nil {
		as = &agents.Settings{}
	}
	for _, a := range agents.ResolveAgents(as) {
		if a.ID == id {
			return a
		}
	}
	return agents.Agent{ID: id}
}

var columnLabels = map[string]string{
	"backlog": "Backlog", "in_progress": "In Progress", "awaiting_feedback": "Awaiting Answers",
	"in_review": "In Review", "pending_done": "Pending Done", "awaiting_user_action": "Awaiting User Action",
	"blocked": "Blocked", "in_testing": "In Testing", "done": "Done", "obsolete": "Obsolete",
}

func columnLabel(id string) string {
	if l, ok := columnLabels[id]; ok {
		return l
	}
	return id
}

// Propose is proposeJiraUpdates: render the task's context through the jira_update agent's template
// (title, status, description, PRs, the linked Slack threads, the transcript), ask the agent what the
// ticket should now say, and park each non-empty answer as a pending row. Deduped on the context's
// hash: a second click on a session that has not moved asks nothing.
func (s *Service) Propose(ctx context.Context, t *tasks.Task) (Proposal, error) {
	a := s.agent("jira_update")
	slack := ""
	if s.SlackContext != nil {
		slack = s.SlackContext(ctx, t.JiraKey)
	}
	text := a.UserTemplate
	if s.TaskContext != nil {
		text = s.TaskContext(t, columnLabel(t.ColumnID), a.UserTemplate, slack)
	}
	hash := sha(text)
	var seen int
	if s.DB.QueryRowContext(ctx, `SELECT 1 FROM jira_update WHERE task_id = ? AND context_hash = ? AND status != 'cancelled' LIMIT 1`,
		t.ID, hash).Scan(&seen) == nil {
		return Proposal{Items: s.TaskUpdates(ctx, t.ID), Unchanged: true}, nil
	}
	run := oneshot.Default()
	if run == nil {
		return Proposal{}, errors.New("one-shot runner not initialised")
	}
	out, err := run.RunText(ctx, text, oneshot.Opts{AgentID: a.ID, TaskID: t.ID, System: a.SystemPrompt,
		MaxTokens: orInt(a.MaxTokens, 2000), Launcher: a.LauncherName, Timeout: time.Duration(orInt(a.TimeoutSec, 60)) * time.Second})
	if err != nil {
		return Proposal{}, err
	}
	parsed := oneshot.ParseOutputs(a.Outputs, out)
	if !parsed.OK {
		return Proposal{}, errors.New(parsed.Reason)
	}
	fireAt := s.fireAt(s.view())
	proposed := 0
	for _, kind := range Kinds {
		body := jsTrim(parsed.Outputs[kind])
		// A proposal that restates what the ticket already says is not an update.
		if body == "" || (kind == "title" && body == jsTrim(t.Title)) || (kind == "description" && body == jsTrim(t.Description)) {
			continue
		}
		if _, err := s.insert(ctx, t.ID, t.JiraKey, kind, body, hash, fireAt); err != nil {
			return Proposal{}, err
		}
		proposed++
	}
	if proposed > 0 {
		s.emitQueueChanged(ctx, t.ID)
	}
	return Proposal{Items: s.TaskUpdates(ctx, t.ID), Proposed: proposed}, nil
}

func orInt(v, def int) int {
	if v == 0 {
		return def
	}
	return v
}

// ── the agent's door ──────────────────────────────────────────────────────

// Epic is one epic a proposal may name.
type Epic struct {
	Key     string `json:"key"`
	Summary string `json:"summary"`
}

// KnownEpics is listKnownEpics: every epic the board knows, ARCHIVED INCLUDED (most of a project's
// epics are), local SB- keys excluded — the set a proposed parent is validated against.
func (s *Service) KnownEpics(ctx context.Context) []Epic {
	out := []Epic{}
	rows, err := s.DB.QueryContext(ctx, `SELECT jira_key, title FROM task
	   WHERE jira_issue_type = 'Epic' AND jira_key != '' AND jira_key NOT LIKE 'SB-%' ORDER BY jira_key`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var e Epic
		if rows.Scan(&e.Key, &e.Summary) == nil {
			out = append(out, e)
		}
	}
	return out
}

func (s *Service) isEpic(ctx context.Context, key string) bool {
	return slices.ContainsFunc(s.KnownEpics(ctx), func(e Epic) bool { return e.Key == key })
}

// statusDenyReason is statusChangeDenyReason: why a `status` row may not move key, or "". A ticket a
// card is WORKING has its status driven by the column (status_map), so the queue only moves one no
// card tracks, or whose cards sit in Backlog, Obsolete or Done — archived cards included.
func (s *Service) statusDenyReason(ctx context.Context, key string) string {
	var col string
	err := s.DB.QueryRowContext(ctx, `SELECT column_id FROM task
	   WHERE jira_key = ? AND column_id NOT IN ('backlog', 'obsolete', 'done') LIMIT 1`, key).Scan(&col)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%s is being worked on in StackBoard (its card is in %s) — its status "+
		"follows the board column, so it can only be changed from Backlog, Obsolete or Done", key, columnLabel(col))
}

// ParseCreateBody is parseCreateBody: a `create` row's summary (line 1) and Markdown description.
func ParseCreateBody(body string) (summary, description string) {
	first, rest, _ := strings.Cut(body, "\n")
	return jsTrim(first), jsTrim(rest)
}

var firstNumber = regexp.MustCompile(`(\d+)`)

// ParseBulkBody is parseBulkBody: a `bulk_approve` row's day window (the first number on line 1; NaN
// when there is none) and its reason (the lines under it).
func ParseBulkBody(body string) (days float64, reason string) {
	first, rest, _ := strings.Cut(body, "\n")
	days = math.NaN()
	if m := firstNumber.FindString(first); m != "" {
		days, _ = strconv.ParseFloat(m, 64)
	}
	return days, jsTrim(rest)
}

// Queue is queueJiraUpdate — the jira_propose tool's ONE door, and the only way a session touches a
// Jira issue. Refusals are errors the caller reports back to the agent: a parent or create naming no
// known epic, a status move on a worked ticket, a summary-less create, a bulk ask without its window
// or reason. Deduped on kind:key:body, so a retried call finds its own row (duplicate).
func (s *Service) Queue(ctx context.Context, taskID int64, jiraKey, kind, body string) (Update, bool, error) {
	body = jsTrim(body)
	if body == "" {
		return Update{}, false, errors.New("nothing to queue: the body is empty")
	}
	switch kind {
	case "parent":
		if !s.isEpic(ctx, body) {
			return Update{}, false, fmt.Errorf("%s is not an epic on this board — pick an existing epic key", body)
		}
	case "status":
		if why := s.statusDenyReason(ctx, jiraKey); why != "" {
			return Update{}, false, errors.New(why)
		}
	case "create":
		// The epic rides in jira_key, so every issue the fleet creates has a parent by construction.
		if !s.isEpic(ctx, jiraKey) {
			return Update{}, false, fmt.Errorf("%s is not an epic on this board — a new issue must name an existing epic as its parent", jiraKey)
		}
		if summary, _ := ParseCreateBody(body); summary == "" {
			return Update{}, false, errors.New("the new issue needs a summary on its first line")
		}
	case "bulk_approve":
		days, reason := ParseBulkBody(body)
		if math.IsNaN(days) || math.IsInf(days, 0) || days <= 0 {
			return Update{}, false, errors.New("a bulk approval needs its day window on the first line, e.g. 'Closed 30+ days'")
		}
		if reason == "" {
			return Update{}, false, errors.New("a bulk approval needs a reason under the first line — it is the only record behind it")
		}
	}
	hash := sha(kind + ":" + jiraKey + ":" + body)
	if seen := s.updates(ctx, `task_id = ? AND context_hash = ? AND status != 'cancelled' LIMIT 1`, taskID, hash); len(seen) > 0 {
		return seen[0], true, nil
	}
	id, err := s.insert(ctx, taskID, jiraKey, kind, body, hash, s.fireAt(s.view()))
	if err != nil {
		return Update{}, false, err
	}
	s.emitQueueChanged(ctx, taskID)
	return *s.UpdateRow(ctx, id), false, nil
}

// ── applying ──────────────────────────────────────────────────────────────

// apply carries out one row against Jira: "" on success, else why not. A false from the client is
// "Jira is not configured" — never a silent success. Title/description/parent mirror the local task
// only when the row's issue IS the asking task's own.
func (s *Service) apply(ctx context.Context, row Update) string {
	t, _ := s.Tasks.Get(ctx, row.TaskID)
	own := t != nil && t.JiraKey == row.JiraKey
	var ok bool
	var err error
	switch row.Kind {
	case "title":
		if ok, err = s.UpdateIssueSummary(ctx, row.JiraKey, row.Body); ok && own {
			_ = s.Tasks.SetTitle(ctx, row.TaskID, row.Body)
		}
	case "description":
		if ok, err = s.UpdateIssueDescription(ctx, row.JiraKey, adf.FromMarkdown(row.Body).Content); ok && own {
			_ = s.Tasks.SetDescription(ctx, row.TaskID, row.Body)
		}
	case "parent":
		// Re-validated here and not only at queue time: a row can sit pending for days.
		epic := jsTrim(row.Body)
		if !s.isEpic(ctx, epic) {
			return epic + " is not a known epic"
		}
		if ok, err = s.UpdateIssueParent(ctx, row.JiraKey, epic); ok && own {
			_ = s.Tasks.SetParentKey(ctx, row.TaskID, &epic)
		}
	case "status":
		// Re-checked for the same reason: the ticket's card may have been started meanwhile. No local
		// column is written — the next sync maps a done status back to Done.
		if why := s.statusDenyReason(ctx, row.JiraKey); why != "" {
			return why
		}
		ok, err = s.TransitionIssueToStatus(ctx, row.JiraKey, jsTrim(row.Body))
	case "create":
		summary, description := ParseCreateBody(row.Body)
		if summary == "" {
			return "the new issue has no summary"
		}
		// No local card: builtin:jira-sync files it, the one path stamping every mirrored field.
		if _, err = s.CreateIssue(ctx, CreateArgs{Summary: summary, Description: description, ParentKey: row.JiraKey}); err == nil {
			ok = true
		}
	case "bulk_approve":
		// Writes nothing to Jira itself: approving it approves every OTHER queued row on every ticket
		// closed that long, re-resolved NOW (the honest set is the one that exists when the user says yes).
		days, reason := ParseBulkBody(row.Body)
		_, applied, failed, err := s.ApproveClosed(ctx, days, reason)
		if err != nil {
			return clip500(err.Error())
		}
		if failed > 0 && applied == 0 {
			return fmt.Sprintf("every one of %d change(s) failed", failed)
		}
		return ""
	default: // comment
		// The badge goes on HERE, at apply time; {me} is the Jira account it posts as.
		sfx := s.view().AgentCommentSuffix
		me := ""
		if strings.Contains(sfx, "{me}") {
			if self := s.Myself(ctx); self != nil {
				me = self.DisplayName
			}
		}
		badged := suffix.With(row.Body, sfx, me)
		if ok, err = s.CommentAdfOnIssue(ctx, row.JiraKey, adf.FromMarkdown(badged).Content); ok {
			_, _ = s.DB.ExecContext(ctx, `UPDATE jira_update SET body = ? WHERE id = ?`, badged, row.ID)
		}
	}
	if err != nil {
		return clip500(err.Error())
	}
	if !ok {
		return "Jira is not configured"
	}
	if row.Kind != "comment" && row.Kind != "create" {
		s.bus().Emit(bus.TaskChanged, bus.TaskRef{TaskID: row.TaskID})
	}
	return ""
}

func clip500(s string) string { return head16(s, 500) }

// send is sendJiraUpdate: claim the row (pending|failed → sent) BEFORE writing, so an approve racing
// the sweep cannot double-apply; a failure flips it to failed with the reason (the retry path).
func (s *Service) send(ctx context.Context, row Update) bool {
	res, err := s.DB.ExecContext(ctx, `UPDATE jira_update SET status = 'sent', error = NULL, fire_at = NULL
	   WHERE id = ? AND status IN ('pending', 'failed')`, row.ID)
	if n, _ := rowsAffected(res, err); n == 0 {
		return false
	}
	why := s.apply(ctx, row)
	if why != "" {
		_, _ = s.DB.ExecContext(ctx, `UPDATE jira_update SET status = 'failed', error = ? WHERE id = ?`, why, row.ID)
	}
	s.emitQueueChanged(ctx, row.TaskID)
	return why == ""
}

// Approve is approveJiraUpdate: apply a pending or failed row now. False when it did not apply.
func (s *Service) Approve(ctx context.Context, id int64) bool {
	row := s.UpdateRow(ctx, id)
	if row == nil || (row.Status != "pending" && row.Status != "failed") {
		return false
	}
	return s.send(ctx, *row)
}

// Cancel is cancelJiraUpdate: a pending or failed row never applies (kept, as cancelled).
func (s *Service) Cancel(id int64) bool {
	ctx := context.Background()
	row := s.UpdateRow(ctx, id)
	if row == nil {
		return false
	}
	res, err := s.DB.ExecContext(ctx, `UPDATE jira_update SET status = 'cancelled', fire_at = NULL
	   WHERE id = ? AND status IN ('pending', 'failed')`, id)
	n, _ := rowsAffected(res, err)
	if n > 0 {
		s.emitQueueChanged(ctx, row.TaskID)
	}
	return n > 0
}

// ApproveTask is approveTaskJiraUpdates: every actionable row on one ticket, in Kinds order then id
// (parented and retitled before a comment narrates it, a create last). A failure stops nothing.
func (s *Service) ApproveTask(ctx context.Context, taskID int64) (applied, failed int, rows []Update) {
	todo := s.TaskUpdates(ctx, taskID)
	order := func(k string) int {
		if i := slices.Index(Kinds, k); i >= 0 {
			return i
		}
		return 99
	}
	slices.SortStableFunc(todo, func(a, b Update) int {
		if d := order(a.Kind) - order(b.Kind); d != 0 {
			return d
		}
		return int(a.ID - b.ID)
	})
	for _, r := range todo {
		if s.Approve(ctx, r.ID) {
			applied++
		} else {
			failed++
		}
	}
	return applied, failed, s.TaskUpdates(ctx, taskID)
}

// CancelTask is cancelTaskJiraUpdates: the per-ticket "no".
func (s *Service) CancelTask(ctx context.Context, taskID int64) int {
	n := 0
	for _, r := range s.TaskUpdates(ctx, taskID) {
		if s.Cancel(r.ID) {
			n++
		}
	}
	return n
}

// ClosedCandidates is closedJiraUpdateCandidates: the tasks closed (done|obsolete) at least days ago
// with changes still queued, and how many rows. Closed-ness is done_at, NEVER updated_at (the sync
// rewrites that every pass); a bulk ask is never its own candidate.
func (s *Service) ClosedCandidates(ctx context.Context, days float64) (taskIDs []int64, rows int) {
	cutoff := float64(time.Now().Unix()) - math.Max(0, days)*86400
	q, err := s.DB.QueryContext(ctx, `SELECT j.task_id, COUNT(*) FROM jira_update j JOIN task t ON t.id = j.task_id
	   WHERE j.status = 'pending' AND j.kind != 'bulk_approve'
	     AND t.column_id IN ('done', 'obsolete') AND t.done_at IS NOT NULL AND t.done_at <= ?
	   GROUP BY j.task_id ORDER BY j.task_id`, cutoff)
	if err != nil {
		return nil, 0
	}
	defer q.Close()
	for q.Next() {
		var id int64
		var n int
		if q.Scan(&id, &n) == nil {
			taskIDs = append(taskIDs, id)
			rows += n
		}
	}
	return taskIDs, rows
}

// ApproveClosed is approveClosedJiraUpdates — the bulk approval, the USER's click. The reason is
// REQUIRED: it is the only record behind ~90 writes nobody read, filed as a bulk_approved notification.
func (s *Service) ApproveClosed(ctx context.Context, days float64, reason string) (tickets, applied, failed int, err error) {
	reason = jsTrim(reason)
	if reason == "" {
		return 0, 0, 0, errors.New("a bulk approval needs a reason")
	}
	ids, _ := s.ClosedCandidates(ctx, days)
	for _, id := range ids {
		a, f, _ := s.ApproveTask(ctx, id)
		applied += a
		failed += f
	}
	if len(ids) > 0 {
		title := fmt.Sprintf("Bulk-approved %d Jira change%s on %d ticket%s closed %s+ days — %s",
			applied, plural(applied), len(ids), plural(len(ids)), jsNumber(days), reason)
		if failed > 0 {
			title += fmt.Sprintf(" (%d failed, still queued)", failed)
		}
		notify.Create(ctx, notify.Opts{Category: "bulk_approved", Title: title})
	}
	return len(ids), applied, failed, nil
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// jsNumber is String(n) for the day counts this file prints.
func jsNumber(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

// Sweep is sweepJiraUpdateQueue (builtin:jira-update-queue-sweep): resolve every pending row whose
// fire_at passed — applied under `post`, cancelled under `reject`. Under `hold` nothing reaches Jira
// unapproved, so it returns at once (parking rows queued before the setting flipped too).
func (s *Service) Sweep(ctx context.Context, logf func(string)) error {
	if s.view().UpdateOnTimeout == "hold" {
		logf("holding for approval")
		return nil
	}
	due := s.updates(ctx, `status = 'pending' AND fire_at <= ? ORDER BY fire_at ASC, id ASC`, time.Now().Unix())
	if len(due) == 0 {
		logf("nothing due")
		return nil
	}
	if s.view().UpdateOnTimeout == "reject" {
		n := 0
		for _, r := range due {
			if s.Cancel(r.ID) {
				n++
			}
		}
		logf(fmt.Sprintf("rejected %d", n))
		return nil
	}
	sent, failed := 0, 0
	for _, r := range due {
		if s.send(ctx, r) {
			sent++
		} else {
			failed++
		}
	}
	logf(fmt.Sprintf("applied %d, failed %d", sent, failed))
	return nil
}
