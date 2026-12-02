// Package columns is the board's column model (lib/columns.ts): the ten statuses a task moves through,
// in workflow order, and which of them are live lanes. Labels and colours are the client's to choose;
// the React-era board-layout half of lib/columns.ts has no host caller and is not ported.
package columns

import (
	"net/http"
	"slices"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
)

// IDs are the columns in workflow order.
var IDs = []string{
	"backlog", "in_progress", "awaiting_feedback", "in_review", "pending_done",
	"awaiting_user_action", "blocked", "in_testing", "done", "obsolete",
}

// live: work is live or needs the user's eye here, so the lane's status dot pulses.
var live = []string{"in_progress", "in_testing", "awaiting_feedback", "awaiting_user_action"}

// Live reports whether id is a live lane.
func Live(id string) bool { return slices.Contains(live, id) }

// Valid reports whether id is a column.
func Valid(id string) bool { return slices.Contains(IDs, id) }

type column struct {
	ID   string `json:"id"`
	Live bool   `json:"live"`
}

// Register mounts GET /api/v2/columns.
func Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v2/columns", api.Handle(func(*http.Request) (any, error) {
		items := make([]column, len(IDs))
		for i, id := range IDs {
			items[i] = column{id, Live(id)}
		}
		return map[string]any{"items": items}, nil
	}))
}
