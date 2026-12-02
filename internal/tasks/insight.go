package tasks

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
)

// The insight group's task-side surfaces: stats, concurrency, the states catalogue, todos
// (scheduled_message) and the tool-call log.
func registerInsight(mux *http.ServeMux, s *Service) {
	h := func(fn func(*http.Request) (any, error)) http.HandlerFunc { return api.Handle(fn) }
	mux.HandleFunc("GET /api/v2/stats", h(func(r *http.Request) (any, error) {
		return s.GetStats(r.Context(), s.view().Jira.Email)
	}))
	mux.HandleFunc("GET /api/v2/stats/concurrency", h(s.concurrencyRoute))
	mux.HandleFunc("GET /api/v2/states", h(func(*http.Request) (any, error) { return items[TransitionRule]{s.States()}, nil }))
	mux.HandleFunc("GET /api/v2/todos", h(func(r *http.Request) (any, error) {
		ts, err := s.ListTodos(r.Context())
		return items[Todo]{ts}, err
	}))
	mux.HandleFunc("POST /api/v2/todos", h(s.createTodoRoute))
	mux.HandleFunc("DELETE /api/v2/todos/{id}", h(s.cancelTodoRoute))
	mux.HandleFunc("GET /api/v2/tool-calls", h(s.toolCallsRoute))
}

// ── concurrency route ─────────────────────────────────────────────────────

var concurrencyRanges = map[string][2]int64{
	"1h":  {60 * 60_000, 60_000},
	"6h":  {6 * 60 * 60_000, 5 * 60_000},
	"24h": {24 * 60 * 60_000, 15 * 60_000},
	"7d":  {7 * 24 * 60 * 60_000, 60 * 60_000},
	"30d": {30 * 24 * 60 * 60_000, 6 * 60 * 60_000},
}

func (s *Service) concurrencyRoute(r *http.Request) (any, error) {
	ctx := r.Context()
	if err := s.startSampler(ctx); err != nil {
		return nil, err
	}
	raw, ok := queryParam(r, "range")
	if !ok {
		raw = "24h"
	}
	rg, ok := concurrencyRanges[raw]
	if !ok {
		return nil, api.Invalid(fmt.Sprintf("unknown range %q", raw),
			map[string]any{"allowed": []string{"1h", "6h", "24h", "7d", "30d"}})
	}
	return s.ConcurrencyStats(ctx, rg[0], rg[1])
}

// ── states: the static catalogue of automatic transitions ─────────────────

// TransitionRule is transitionRuleSchema.
type TransitionRule struct {
	ID           string   `json:"id"`
	Source       string   `json:"source"`
	Trigger      string   `json:"trigger"`
	From         []string `json:"from"`
	To           *string  `json:"to"`
	Configurable bool     `json:"configurable"`
	Patterns     []string `json:"patterns"`
	Description  string   `json:"description"`
}

func col(c string) *string { return &c }

// States is GET /api/v2/states: only the two command rules carry live settings.detect patterns.
// The descriptions are the TypeScript host's, verbatim.
func (s *Service) States() []TransitionRule {
	d := s.view().Detect
	review, testing := d.ReviewCommandPatterns, d.TestingCommandPatterns
	if review == nil {
		review = []string{}
	}
	if testing == nil {
		testing = []string{}
	}
	none := []string{}
	return []TransitionRule{
		{"review_command", "hook", "PreToolUse:Bash", none, col("in_review"), true, review,
			"The agent ran a command matching one of these patterns. Fires before the command finishes, so the lane reflects intent even when `gh` blocks on browser auth."},
		{"testing_command", "hook", "PreToolUse:Bash", none, col("in_testing"), true, testing,
			"The agent ran a CI or test command matching one of these patterns. The task returns to In Progress when the command finishes — unless the agent pinned the lane with mark_in_testing."},
		{"user_prompt", "hook", "UserPromptSubmit", none, col("in_progress"), false, nil,
			"The user typed a new prompt, so the lane follows them back to In Progress from wherever it sat."},
		{"ask_user_question", "hook", "PreToolUse:AskUserQuestion", []string{"in_progress"}, col("awaiting_feedback"), false, nil,
			"The agent asked the user a question. Only from In Progress, so a deliberate Awaiting User Action / In Review lane is not overridden."},
		{"ask_user_question_answered", "hook", "PostToolUse:AskUserQuestion", none, col("in_progress"), false, nil,
			"The user answered, so the lane follows them back to In Progress from wherever it sat — the same move a typed prompt makes, because the agent is running again either way. Fires on submit rather than on Stop, which would hold the lane for the whole post-answer turn."},
		{"agent_self_declared", "agent", "mcp:mark_*", none, nil, false, nil,
			"The agent called one of the StackBoard MCP tools — mark_awaiting_user_action, mark_awaiting_feedback, mark_blocked, mark_in_review, mark_in_testing, mark_pending_done — to declare its own column, with a reason. A mark_blocked reason is also commented on the Jira ticket. mark_pending_done is overridden to In Review while a tracked PR is still open."},
		{"judge_verdict", "judge", "Stop", []string{"in_progress"}, nil, false, nil,
			"The agent stopped with the judge enabled. The judge classifies the last exchange into Awaiting Answers, In Review, In Testing, Awaiting User Action or Pending Done — never In Progress, and never Done."},
		{"judge_failed", "judge", "Stop", []string{"in_progress"}, col("awaiting_user_action"), false, nil,
			"The judge subprocess failed or returned no verdict, so the card asks for a human instead of looking mid-turn forever."},
		{"prs_resolved", "external", "pr.merged", none, col("pending_done"), false, nil,
			"Every PR tracked under the task reached a terminal state and at least one merged. Multi-PR tasks wait for the last one; a PR closed without merging does not block it. Done, Pending Done and Backlog are left alone."},
		{"capture_urls", "side-effect", "PostToolUse:Bash", none, nil, false, nil,
			"PR URLs from mutating `gh pr` subcommands and Actions run URLs are attached to the task. No lane change — this is what makes the PRs tab and the CI panel work."},
	}
}

// ── todos (scheduled_message) ─────────────────────────────────────────────

// Todo is todoSchema (times already epoch ms).
type Todo struct {
	ID        int64   `json:"id"`
	TaskID    int64   `json:"task_id"`
	Message   string  `json:"message"`
	FireAt    int64   `json:"fire_at"`
	Status    string  `json:"status"`
	CreatedAt int64   `json:"created_at"`
	SentAt    *int64  `json:"sent_at"`
	Error     *string `json:"error"`
	TaskTitle string  `json:"task_title"`
	SessionID *string `json:"session_id"`
}

// canScheduleFor: not closed, not an epic, and assigned to `me` when Jira names one. "" = allowed,
// else the 409 reason.
func (s *Service) scheduleRefusal(t *Task) string {
	if terminal(t.ColumnID) {
		return "task is closed"
	}
	if t.JiraIssueType != nil && strings.ToLower(*t.JiraIssueType) == "epic" {
		return "epics can't be scheduled"
	}
	me := strings.ToLower(jsTrim(s.view().Jira.Email))
	if me == "" {
		return ""
	}
	if t.JiraAssigneeEmail == nil || strings.ToLower(*t.JiraAssigneeEmail) != me {
		return "task is not assigned to you"
	}
	return ""
}

// ListTodos is listScheduledMessages: pending ones (soonest first), then the last day's resolved
// ones (newest first).
func (s *Service) ListTodos(ctx context.Context) ([]Todo, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT m.id, m.task_id, m.message, m.fire_at, m.status, m.created_at,
           m.sent_at, m.error, k.title, k.claude_session_id
         FROM scheduled_message m JOIN task k ON k.id = m.task_id
        WHERE m.status = 'pending' OR m.created_at > unixepoch() - 86400`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Todo{}
	for rows.Next() {
		var t Todo
		if err := rows.Scan(&t.ID, &t.TaskID, &t.Message, &t.FireAt, &t.Status, &t.CreatedAt, &t.SentAt, &t.Error,
			&t.TaskTitle, &t.SessionID); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	resolved := func(t Todo) int64 {
		if t.SentAt != nil {
			return *t.SentAt
		}
		return t.CreatedAt
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		ap, bp := a.Status == "pending", b.Status == "pending"
		if ap != bp {
			return ap
		}
		if ap {
			return a.FireAt < b.FireAt
		}
		return resolved(b) < resolved(a)
	})
	for i := range out {
		out[i].FireAt, out[i].CreatedAt, out[i].SentAt = ms(out[i].FireAt), ms(out[i].CreatedAt), msOrNil(out[i].SentAt)
	}
	return out, nil
}

func (s *Service) createTodoRoute(r *http.Request) (any, error) {
	ctx := r.Context()
	var b struct {
		TaskID  int64   `json:"task_id"`
		Message string  `json:"message"`
		FireAt  float64 `json:"fire_at"`
	}
	if err := api.ReadJSON(r, &b); err != nil {
		return nil, err
	}
	t, err := s.Get(ctx, b.TaskID)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return nil, api.NotFound(fmt.Sprintf("task %d", b.TaskID))
	}
	if why := s.scheduleRefusal(t); why != "" {
		return nil, api.Conflict(why)
	}
	var row Todo
	err = s.DB.QueryRowContext(ctx, `INSERT INTO scheduled_message (task_id, message, fire_at) VALUES (?, ?, ?)
        RETURNING id, task_id, message, fire_at, status, created_at, sent_at, error`,
		b.TaskID, jsTrim(b.Message), int64(b.FireAt/1000)).
		Scan(&row.ID, &row.TaskID, &row.Message, &row.FireAt, &row.Status, &row.CreatedAt, &row.SentAt, &row.Error)
	if err != nil {
		return nil, err
	}
	s.emit(bus.ScheduledChanged, bus.Empty{})
	row.TaskTitle, row.SessionID = t.Title, t.ClaudeSessionID
	row.FireAt, row.CreatedAt, row.SentAt = ms(row.FireAt), ms(row.CreatedAt), msOrNil(row.SentAt)
	return row, nil
}

func (s *Service) cancelTodoRoute(r *http.Request) (any, error) {
	raw := r.PathValue("id")
	id, ok := jsInt(raw)
	if !ok {
		return nil, api.Invalid(fmt.Sprintf("%q is not a todo id", raw), nil)
	}
	n, err := s.exec(r.Context(), `UPDATE scheduled_message SET status = 'cancelled' WHERE id = ? AND status = 'pending'`, id)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, api.NotFound(fmt.Sprintf("pending todo %d", id))
	}
	s.emit(bus.ScheduledChanged, bus.Empty{})
	return map[string]bool{"cancelled": true}, nil
}

// SweepScheduled is builtin:scheduled-sweep (every minute): due rows grouped by task, each marked
// sent BEFORE delivery, delivered as one prompt joined with blank lines; a failed delivery marks them
// failed with the reason.
func (s *Service) SweepScheduled(ctx context.Context, log func(string)) error {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, task_id, message FROM scheduled_message
        WHERE status = 'pending' AND fire_at <= ? ORDER BY fire_at ASC, id ASC`, time.Now().Unix())
	if err != nil {
		return err
	}
	type due struct {
		id      int64
		message string
	}
	byTask := map[int64][]due{}
	var order []int64
	for rows.Next() {
		var d due
		var task int64
		if err := rows.Scan(&d.id, &task, &d.message); err != nil {
			rows.Close()
			return err
		}
		if byTask[task] == nil {
			order = append(order, task)
		}
		byTask[task] = append(byTask[task], d)
	}
	rows.Close()
	if len(order) == 0 {
		log("nothing due")
		return nil
	}
	for _, task := range order {
		msgs := byTask[task]
		texts := make([]string, len(msgs))
		for i, m := range msgs {
			texts[i] = m.message
			if n, _ := s.exec(ctx, `UPDATE scheduled_message SET status = 'sent', sent_at = unixepoch() WHERE id = ? AND status = 'pending'`, m.id); n > 0 {
				s.emit(bus.ScheduledChanged, bus.Empty{})
			}
		}
		reason := "scheduled message"
		if len(msgs) > 1 {
			reason = strconv.Itoa(len(msgs)) + " scheduled messages"
		}
		ok, failure := false, "delivery failed — no live session or write error"
		if s.Hooks.WakeScheduled != nil {
			var err error
			if ok, err = s.Hooks.WakeScheduled(ctx, task, strings.Join(texts, "\n\n"), reason); err != nil {
				ok, failure = false, err.Error()
			}
		}
		if ok {
			log(fmt.Sprintf("task %d: queued %d message(s)", task, len(msgs)))
			continue
		}
		for _, m := range msgs {
			if _, err := s.exec(ctx, `UPDATE scheduled_message SET status = 'failed', sent_at = unixepoch(), error = ? WHERE id = ?`, failure, m.id); err == nil {
				s.emit(bus.ScheduledChanged, bus.Empty{})
			}
		}
		log(fmt.Sprintf("task %d: %s", task, failure))
	}
	return nil
}
