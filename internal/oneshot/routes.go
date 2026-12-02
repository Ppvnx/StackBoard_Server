package oneshot

import (
	"database/sql"
	"net/http"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
)

// Register mounts GET /api/v2/oneshot-runs: every logged one-shot call, newest first. Not paged — the
// host keeps a bounded window (2000 rows) and `limit` reads the newest of it.
func Register(mux *http.ServeMux, db *sql.DB) {
	mux.HandleFunc("GET /api/v2/oneshot-runs", api.Handle(func(r *http.Request) (any, error) {
		q := api.NewQuery(r)
		var o ListOpts
		if agent, ok := q.String("agent", 0); ok {
			o.AgentID = &agent
		}
		if id, ok := q.Int("task_id", api.IntRule{Positive: true}); ok {
			o.TaskID = &id
		}
		limit, _ := q.Int("limit", api.IntRule{Min: api.I(1), Max: api.I(500), Default: api.I(200)})
		if err := q.Err(); err != nil {
			return nil, err
		}
		o.Limit = int(limit)
		items, err := List(r.Context(), db, o)
		if err != nil {
			return nil, err
		}
		return api.Items(items), nil
	}))
}
