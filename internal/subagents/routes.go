package subagents

import (
	"fmt"
	"net/http"
	"os"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/bgtasks"
)

// Register mounts /api/v2/tasks/{id}/subagents{,/transcript}.
func (s *Store) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v2/tasks/{id}/subagents", api.Handle(func(r *http.Request) (any, error) {
		id, err := bgtasks.RequireTask(s.DB, r)
		if err != nil {
			return nil, err
		}
		as, err := s.List(id)
		if err != nil {
			return nil, err
		}
		items := make([]map[string]any, len(as))
		for i, a := range as {
			desc, model := Meta(a.TranscriptPath)
			has := false
			if a.TranscriptPath != nil {
				_, err := os.Stat(*a.TranscriptPath)
				has = err == nil
			}
			items[i] = map[string]any{"agent_id": a.AgentID, "agent_type": a.AgentType, "description": desc, "model": model,
				"status": a.Status, "finished": a.Status != "running", "has_transcript": has,
				"created_at": a.CreatedAt * 1000, "updated_at": a.UpdatedAt * 1000}
		}
		return map[string]any{"items": items}, nil
	}))
	mux.HandleFunc("GET /api/v2/tasks/{id}/subagents/transcript", api.Handle(func(r *http.Request) (any, error) {
		id, err := bgtasks.RequireTask(s.DB, r)
		if err != nil {
			return nil, err
		}
		agent := r.URL.Query().Get("agent")
		if agent == "" {
			return nil, api.Invalid("agent is required", nil)
		}
		row, err := s.Get(id, agent)
		if err != nil {
			return nil, err
		}
		if row == nil {
			return nil, api.NotFound(fmt.Sprintf("subagent %s on task %d", agent, id))
		}
		if row.TranscriptPath == nil {
			return nil, api.NotFound("the transcript for subagent " + agent)
		}
		entries, truncated, ok := ReadTranscript(*row.TranscriptPath)
		if !ok {
			return nil, api.NotFound("the transcript for subagent " + agent)
		}
		return map[string]any{"agent_id": agent, "entries": entries, "truncated": truncated}, nil
	}))
}
