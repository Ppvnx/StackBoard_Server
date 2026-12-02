package outbound

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strconv"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

var digits = regexp.MustCompile(`^\d+$`)

// ResolveCaller is how every agent-facing route finds the CALLING task: `?run=<digits>` → that run's
// task; else cwd (the caller passes body cwd ?? `?cwd=`) → getTaskByCwd. A run that exists pins its
// task with no cwd fallback. nil task: unresolvable. The run is nil when none was named or found.
func ResolveCaller(ctx context.Context, r *http.Request, ts *tasks.Service, rs *runs.Store, cwd string) (*tasks.Task, *runs.Run, error) {
	if p := r.URL.Query().Get("run"); digits.MatchString(p) {
		id, _ := strconv.ParseInt(p, 10, 64)
		run, err := rs.Get(id)
		if err != nil {
			return nil, nil, err
		}
		if run != nil {
			t, err := ts.Get(ctx, run.TaskID)
			return t, run, err
		}
	}
	if cwd == "" {
		return nil, nil, nil
	}
	t, err := ts.GetByCwd(ctx, cwd)
	return t, nil, err
}

// ErrNoCaller is the 400 every agent-facing route answers when the caller can't be pinned.
var ErrNoCaller = api.Invalid("couldn't resolve the calling task", nil)

// Register mounts /api/v2/outbound (check_outbound_status), /pending and /history (the user's reads),
// /cancel (cancel_outbound) and /api/v2/tasks/{id}/outbound (the task page's read of the same rows).
func Register(mux *http.ServeMux, s *Service, ts *tasks.Service, rs *runs.Store) {
	caller := func(r *http.Request) (*tasks.Task, error) {
		t, _, err := ResolveCaller(r.Context(), r, ts, rs, r.URL.Query().Get("cwd"))
		if err != nil {
			return nil, err
		}
		if t == nil {
			return nil, ErrNoCaller
		}
		return t, nil
	}
	items := func(rows []Row) any {
		out := make([]Wire, len(rows))
		for i, r := range rows {
			out[i] = r.Present()
		}
		return api.Items(out)
	}
	mux.HandleFunc("GET /api/v2/outbound", api.Handle(func(r *http.Request) (any, error) {
		t, err := caller(r)
		if err != nil {
			return nil, err
		}
		return items(s.ForTask(t.ID)), nil
	}))
	mux.HandleFunc("GET /api/v2/outbound/pending", api.Handle(func(*http.Request) (any, error) {
		return items(s.Pending()), nil
	}))
	mux.HandleFunc("GET /api/v2/outbound/history", api.Handle(func(*http.Request) (any, error) {
		return items(s.History()), nil
	}))
	mux.HandleFunc("GET /api/v2/tasks/{id}/outbound", api.Handle(func(r *http.Request) (any, error) {
		t, err := RequireTask(r, ts)
		if err != nil {
			return nil, err
		}
		return items(s.ForTask(t.ID)), nil
	}))
	mux.HandleFunc("POST /api/v2/outbound/cancel", api.Handle(func(r *http.Request) (any, error) {
		var body struct {
			Kind string `json:"kind"`
			ID   int64  `json:"id"`
		}
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		t, err := caller(r)
		if err != nil {
			return nil, err
		}
		return s.Withdraw(r.Context(), t.ID, body.Kind, body.ID)
	}))
}

// Withdraw cancels one of the calling task's PENDING rows (the uncapped read, so a waiting row is
// always found). A miss is a 409 when the task's history has the row decided, else a 404; a row the
// sweep or the user claimed in between is a 409.
func (s *Service) Withdraw(ctx context.Context, taskID int64, kind string, id int64) (Wire, error) {
	var hit *Row
	for _, r := range s.Pending() {
		if r.Kind == kind && r.ID == id && r.TaskID != nil && *r.TaskID == taskID {
			hit = &r
			break
		}
	}
	if hit == nil {
		for _, r := range s.ForTask(taskID) {
			if r.Kind == kind && r.ID == id {
				return Wire{}, api.Conflict(fmt.Sprintf("that %s row is already %s", kind, r.Status))
			}
		}
		return Wire{}, api.NotFound(fmt.Sprintf("%s row %d on this task", kind, id))
	}
	if !s.cancelRow(ctx, *hit) {
		return Wire{}, api.Conflict(fmt.Sprintf("that %s row is no longer pending", kind))
	}
	hit.Status = "cancelled"
	return hit.Present(), nil
}

// RequireTask is the task routes' requireTask: `{id}` → the task (400 non-integer, 404 unknown).
func RequireTask(r *http.Request, ts *tasks.Service) (*tasks.Task, error) {
	id, err := tasks.TaskIDFrom(r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	t, err := ts.Get(r.Context(), id)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return nil, api.NotFound(fmt.Sprintf("task %d", id))
	}
	return t, nil
}
