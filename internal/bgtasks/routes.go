package bgtasks

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/terminal"
)

// RequireTask is the {id} task, or the v2 400 / 404 (app/api/v2/tasks/[id]/shared.ts requireTask).
func RequireTask(db *sql.DB, r *http.Request) (int64, error) {
	id, err := terminal.SessionID(r, "task")
	if err != nil {
		return 0, err
	}
	var one int
	if err := db.QueryRow(`SELECT 1 FROM task WHERE id = ?`, id).Scan(&one); errors.Is(err, sql.ErrNoRows) {
		return 0, api.NotFound(fmt.Sprintf("task %d", id))
	} else if err != nil {
		return 0, err
	}
	return id, nil
}

type wire struct {
	BgID        string  `json:"bg_id"`
	Type        *string `json:"type"`
	Status      string  `json:"status"`
	Command     *string `json:"command"`
	Description *string `json:"description"`
	HasLog      bool    `json:"has_log"`
	Finished    bool    `json:"finished"`
	CreatedAt   int64   `json:"created_at"`
	UpdatedAt   int64   `json:"updated_at"`
}

func toWire(t Task) wire {
	return wire{t.BgID, t.Type, t.Status, t.Command, t.Description, t.OutputPath != nil, IsFinished(t.Status),
		t.CreatedAt * 1000, t.UpdatedAt * 1000}
}

const maxLogBytes = 256 * 1024

// Register mounts /api/v2/tasks/{id}/background-tasks{,/log,/terminate}.
func (s *Store) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v2/tasks/{id}/background-tasks", api.Handle(func(r *http.Request) (any, error) {
		id, err := RequireTask(s.DB, r)
		if err != nil {
			return nil, err
		}
		ts, err := s.List(id)
		if err != nil {
			return nil, err
		}
		items := make([]wire, len(ts))
		for i, t := range ts {
			items[i] = toWire(t)
		}
		return map[string]any{"items": items}, nil
	}))
	mux.HandleFunc("GET /api/v2/tasks/{id}/background-tasks/log", api.Handle(func(r *http.Request) (any, error) {
		id, err := RequireTask(s.DB, r)
		if err != nil {
			return nil, err
		}
		bg := r.URL.Query().Get("bg")
		if bg == "" {
			return nil, api.Invalid("bg is required", nil)
		}
		row, err := s.Get(id, bg)
		if err != nil {
			return nil, err
		}
		if row == nil {
			return nil, api.NotFound(fmt.Sprintf("background task %s on task %d", bg, id))
		}
		if row.OutputPath == nil {
			return nil, api.NotFound("a log for background task " + bg)
		}
		t := ReadTail(*row.OutputPath, maxLogBytes)
		if t == nil {
			return nil, api.NotFound("the log file for background task " + bg)
		}
		return map[string]any{"bg_id": bg, "content": t.Content, "truncated": t.Truncated, "size": t.Size}, nil
	}))
	mux.HandleFunc("POST /api/v2/tasks/{id}/background-tasks/terminate", api.Handle(func(r *http.Request) (any, error) {
		var body struct {
			BgID string `json:"bg_id"`
		}
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		id, err := RequireTask(s.DB, r)
		if err != nil {
			return nil, err
		}
		outcome, row, err := s.Terminate(id, body.BgID)
		if err != nil {
			return nil, err
		}
		if row == nil {
			return nil, api.NotFound(fmt.Sprintf("background task %s on task %d", body.BgID, id))
		}
		if outcome == Unsupported {
			return nil, api.Invalid(fmt.Sprintf("background task %s cannot be terminated — it wrote no log file to find its process by", body.BgID), nil)
		}
		return map[string]any{"outcome": outcome, "task": toWire(*row)}, nil
	}))
}
