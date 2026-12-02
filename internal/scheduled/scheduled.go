// Package scheduled is /api/v2/scheduled — lib/scheduled.ts's HTTP surface: stage a (task, message)
// to deliver at fire_at, list, cancel. The table, the list query and the delivery sweep
// (builtin:scheduled-sweep: rows flipped to `sent` BEFORE the wake, a task's due messages joined
// into one prompt, failures marked `failed`) are the task model's already (tasks.ListTodos,
// tasks.SweepScheduled — the same rows, under the todos routes); this package is the v2 group.
package scheduled

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// refusal is canScheduleFor as the 409's message: "" = may schedule. Only the user's own, still
// open, non-epic tasks; no Jira identity configured ⇒ only the first two guards apply.
func refusal(t *tasks.Task, me string) string {
	if t.ColumnID == "done" || t.ColumnID == "obsolete" {
		return "task is closed"
	}
	if t.JiraIssueType != nil && strings.ToLower(*t.JiraIssueType) == "epic" {
		return "epics cannot be scheduled"
	}
	me = strings.ToLower(strings.TrimSpace(me))
	if me == "" {
		return ""
	}
	if t.JiraAssigneeEmail == nil || strings.ToLower(*t.JiraAssigneeEmail) != me {
		return "task is not assigned to you"
	}
	return ""
}

// Register serves GET/POST /api/v2/scheduled and DELETE /api/v2/scheduled/{id}.
func Register(mux *http.ServeMux, ts *tasks.Service) {
	emit := func() {
		b := ts.Bus
		if b == nil {
			b = bus.Default
		}
		b.Emit(bus.ScheduledChanged, bus.Empty{})
	}

	mux.HandleFunc("GET /api/v2/scheduled", api.Handle(func(r *http.Request) (any, error) {
		rows, err := ts.ListTodos(r.Context())
		if err != nil {
			return nil, err
		}
		return api.Items(rows), nil
	}))

	mux.HandleFunc("POST /api/v2/scheduled", api.Handle(func(r *http.Request) (any, error) {
		ctx := r.Context()
		var b struct {
			TaskID  int64   `json:"task_id"`
			Message string  `json:"message"`
			FireAt  float64 `json:"fire_at"`
		}
		if err := api.ReadJSON(r, &b); err != nil {
			return nil, err
		}
		t, err := ts.Get(ctx, b.TaskID)
		if err != nil || t == nil {
			return nil, api.NotFound(fmt.Sprintf("task %d", b.TaskID))
		}
		me, _ := ts.Settings.Get().Lookup("jira", "email").(string)
		if why := refusal(t, me); why != "" {
			return nil, api.Conflict(why)
		}
		var row tasks.Todo
		// fire_at arrives in ms and is stored in seconds (floored twice, as TS does).
		if err := ts.DB.QueryRowContext(ctx, `INSERT INTO scheduled_message (task_id, message, fire_at) VALUES (?, ?, ?)
        RETURNING id, task_id, message, fire_at, status, created_at, sent_at, error`,
			b.TaskID, strings.TrimSpace(b.Message), int64(b.FireAt/1000)).
			Scan(&row.ID, &row.TaskID, &row.Message, &row.FireAt, &row.Status, &row.CreatedAt, &row.SentAt, &row.Error); err != nil {
			return nil, err
		}
		emit()
		row.TaskTitle, row.SessionID = t.Title, t.ClaudeSessionID
		row.FireAt, row.CreatedAt, row.SentAt = api.Ms(row.FireAt), api.Ms(row.CreatedAt), api.MsOrNull(row.SentAt)
		return row, nil
	}))

	mux.HandleFunc("DELETE /api/v2/scheduled/{id}", api.Handle(func(r *http.Request) (any, error) {
		id, err := api.PathID(r, "id", "scheduled message")
		if err != nil {
			return nil, err
		}
		res, err := ts.DB.ExecContext(r.Context(), `UPDATE scheduled_message SET status = 'cancelled' WHERE id = ? AND status = 'pending'`, id)
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil, api.NotFound(fmt.Sprintf("pending scheduled message %d", id))
		}
		emit()
		return map[string]bool{"deleted": true}, nil
	}))
}
