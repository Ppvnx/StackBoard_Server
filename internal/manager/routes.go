package manager

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/terminal"
)

// Register mounts /api/v2/manager*, /api/v2/manager-runs* and the /api/manager-hooks sink.
func (p *Pool) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v2/manager", api.Handle(func(*http.Request) (any, error) {
		return p.PoolStatus(), nil
	}))
	mux.HandleFunc("DELETE /api/v2/manager", api.Handle(func(*http.Request) (any, error) {
		return map[string]int{"stopped": p.StopAll()}, nil
	}))
	mux.HandleFunc("GET /api/v2/manager/{id}", api.Handle(func(r *http.Request) (any, error) {
		id, err := terminal.SessionID(r, "manager")
		if err != nil {
			return nil, err
		}
		return p.member(id)
	}))
	mux.HandleFunc("DELETE /api/v2/manager/{id}", api.Handle(func(r *http.Request) (any, error) {
		id, err := terminal.SessionID(r, "manager")
		if err != nil {
			return nil, err
		}
		if _, err := p.member(id); err != nil {
			return nil, err
		}
		p.Stop(id)
		return map[string]bool{"deleted": true}, nil
	}))
	mux.HandleFunc("POST /api/v2/manager/{id}/messages", api.Handle(func(r *http.Request) (any, error) {
		var body struct {
			Text   string `json:"text"`
			Submit *bool  `json:"submit"`
		}
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		id, err := terminal.SessionID(r, "manager")
		if err != nil {
			return nil, err
		}
		// No echo gate: the text, then a separate Enter.
		if !p.Write(id, body.Text) {
			return nil, api.Conflict(fmt.Sprintf("manager %d is not active", id))
		}
		if body.Submit == nil || *body.Submit {
			p.Write(id, "\r")
		}
		return terminal.OK, nil
	}))
	mux.HandleFunc("POST /api/v2/manager/{id}/resize", api.Handle(func(r *http.Request) (any, error) {
		var body struct{ Cols, Rows int }
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		id, err := terminal.SessionID(r, "manager")
		if err != nil {
			return nil, err
		}
		if !p.ResizeTo(id, body.Cols, body.Rows) {
			return nil, api.Conflict(fmt.Sprintf("manager %d is not active", id))
		}
		return terminal.OK, nil
	}))

	mux.HandleFunc("GET /api/v2/manager-runs", api.Handle(func(*http.Request) (any, error) {
		items, err := LatestPerActiveTask(p.d.DB)
		return api.Items(items), err
	}))
	mux.HandleFunc("GET /api/v2/manager-runs/history", api.Handle(func(r *http.Request) (any, error) {
		limit := 200
		if raw, ok := r.URL.Query()["limit"]; ok {
			n := api.JSNumber(raw[0])
			if !terminal.IsInteger(n) || n < 1 || n > 500 {
				return nil, api.Invalid("limit must be an integer from 1 to 500", nil)
			}
			limit = int(n)
		}
		items, err := History(p.d.DB, limit)
		return api.Items(items), err
	}))
	mux.HandleFunc("GET /api/v2/manager-runs/{session}", api.Handle(func(r *http.Request) (any, error) {
		session := r.PathValue("session")
		run := ReadRun(session)
		if run == nil {
			return nil, api.NotFound("manager run " + session)
		}
		return run, nil
	}))

	mux.HandleFunc("POST /api/manager-hooks/{event}", p.hook)
}

func (p *Pool) member(id int64) (Member, error) {
	for _, m := range p.PoolStatus().Items {
		if m.ID == id {
			return m, nil
		}
	}
	return Member{}, api.NotFound(fmt.Sprintf("manager %d", id))
}

// hook is POST /api/manager-hooks/{event}?manager=<id>: per-Manager busy/idle and the session-id
// stamp. Always {ok:true} — a hook must never fail a turn.
func (p *Pool) hook(w http.ResponseWriter, r *http.Request) {
	defer api.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	m := r.URL.Query().Get("manager")
	if !digits.MatchString(m) {
		return
	}
	id, err := strconv.ParseInt(m, 10, 64)
	if err != nil {
		return
	}
	var payload struct {
		BackgroundTasks json.RawMessage `json:"background_tasks"`
		SessionID       any             `json:"session_id"`
		TranscriptPath  any             `json:"transcript_path"`
	}
	b, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(b, &payload) // empty / non-JSON: no background tasks
	sid, _ := payload.SessionID.(string)
	tp, _ := payload.TranscriptPath.(string)
	p.MarkRun(id, sid, tp)
	switch event := r.PathValue("event"); {
	case event == "Stop" && !liveBackgroundTask(payload.BackgroundTasks):
		p.MarkIdle(id)
	case event == "UserPromptSubmit":
		p.MarkBusy(id)
	default: // a tool hook, or a Stop while a background task is live: mid-turn
		p.MarkHook(id)
	}
}

// liveBackgroundTask: any entry not completed/killed/failed. Status-only — unlike agent-hooks there is
// no monitor exclusion here.
func liveBackgroundTask(raw json.RawMessage) bool {
	var bg []json.RawMessage
	if json.Unmarshal(raw, &bg) != nil {
		return false
	}
	for _, t := range bg {
		var e struct {
			Status any `json:"status"`
		}
		_ = json.Unmarshal(t, &e)
		switch e.Status {
		case "completed", "killed", "failed":
		default:
			return true
		}
	}
	return false
}
