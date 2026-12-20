package claim

import (
	"net/http"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
)

// Routes serves a card's claim. BBot's alone, so they stay out of schema/v2 (like /api/v2/triage/rows).
func Routes(mux *http.ServeMux, s *Service) {
	mux.HandleFunc("GET /api/v2/claims", api.Handle(func(r *http.Request) (any, error) {
		return map[string]any{"items": s.List(r.Context())}, nil
	}))
	mux.HandleFunc("POST /api/v2/tasks/{id}/claim", api.Handle(func(r *http.Request) (any, error) {
		id, err := api.PathID(r, "id", "task")
		if err != nil {
			return nil, err
		}
		var b struct {
			Chat int64 `json:"chat"`
		}
		if err := api.ReadJSON(r, &b); err != nil {
			return nil, err
		}
		c, err := s.Claim(r.Context(), id, b.Chat)
		if err != nil {
			return nil, api.Invalid(err.Error(), nil)
		}
		return c, nil
	}))
	mux.HandleFunc("DELETE /api/v2/tasks/{id}/claim", api.Handle(func(r *http.Request) (any, error) {
		id, err := api.PathID(r, "id", "task")
		if err != nil {
			return nil, err
		}
		released, err := s.Release(r.Context(), id)
		if err != nil {
			return nil, err
		}
		return map[string]any{"released": released}, nil
	}))
}
