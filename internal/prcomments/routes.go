package prcomments

import (
	"context"
	"fmt"
	"net/http"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
)

// Register mounts /api/v2/pr-comments/{queue,sent}, the single approve/cancel and the per-PR group
// approve/cancel. The deprecated enqueue alias lives with the `pr` tool (internal/pract), whose door
// it is.
func Register(mux *http.ServeMux, q *Queue) {
	mux.HandleFunc("GET /api/v2/pr-comments/queue", api.Handle(func(*http.Request) (any, error) {
		return api.Items(present(q.Pending())), nil
	}))
	mux.HandleFunc("GET /api/v2/pr-comments/sent", api.Handle(func(*http.Request) (any, error) {
		return api.Items(present(q.Sent(50))), nil
	}))
	mux.HandleFunc("POST /api/v2/pr-comments/queue/{id}/approve", api.Handle(func(r *http.Request) (any, error) {
		row, err := q.decidable(r)
		if err != nil {
			return nil, err
		}
		if q.Approve(r.Context(), row.ID) {
			q.tick(r.Context())
		}
		return q.reread(*row), nil
	}))
	mux.HandleFunc("POST /api/v2/pr-comments/queue/{id}/cancel", api.Handle(func(r *http.Request) (any, error) {
		row, err := q.decidable(r)
		if err != nil {
			return nil, err
		}
		q.Cancel(row.ID)
		return q.reread(*row), nil
	}))
	mux.HandleFunc("POST /api/v2/pr-comments/queue/approve", api.Handle(func(r *http.Request) (any, error) {
		var body struct {
			PRURL string `json:"pr_url"`
		}
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		applied, failed := q.ApprovePR(r.Context(), body.PRURL)
		if applied > 0 {
			q.tick(r.Context())
		}
		return bulk{applied, failed, 0, present(q.ForPR(body.PRURL))}, nil
	}))
	mux.HandleFunc("POST /api/v2/pr-comments/queue/cancel", api.Handle(func(r *http.Request) (any, error) {
		var body struct {
			PRURL string `json:"pr_url"`
		}
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		n := q.CancelPR(body.PRURL)
		return bulk{0, 0, n, present(q.ForPR(body.PRURL))}, nil
	}))
}

type bulk struct {
	Applied   int    `json:"applied"`
	Failed    int    `json:"failed"`
	Cancelled int    `json:"cancelled"`
	Items     []Wire `json:"items"`
}

func present(rows []Row) []Wire {
	out := make([]Wire, len(rows))
	for i, r := range rows {
		out[i] = r.Present()
	}
	return out
}

// decidable resolves {id} to a row the user can still decide: 404 unknown, 409 already resolved.
func (q *Queue) decidable(r *http.Request) (*Row, error) {
	id, err := api.PathID(r, "id", "queued comment")
	if err != nil {
		return nil, err
	}
	row, err := q.Get(id)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, api.NotFound(fmt.Sprintf("queued comment %d", id))
	}
	if row.Status != "pending" && row.Status != "failed" {
		return nil, api.Conflict(fmt.Sprintf("queued comment %d is already %s", id, row.Status))
	}
	return row, nil
}

func (q *Queue) reread(old Row) Wire {
	if r, err := q.Get(old.ID); err == nil && r != nil {
		return r.Present()
	}
	return old.Present()
}

// tick is the best-effort re-poll after something posted (a GitHub hiccup must not fail an action
// that already landed).
func (q *Queue) tick(ctx context.Context) {
	if q.Hooks.TickPRs != nil {
		q.Hooks.TickPRs(ctx)
	}
}
