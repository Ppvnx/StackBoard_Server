package github

import (
	"net/http"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
)

// RegisterViewer mounts GET /api/v2/github/viewer — who gh says you are: the ACTIVE login only, never
// the roster (the PRs page categorises against the active account; widening it is a product change).
// A subprocess only on a cold cache.
func RegisterViewer(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v2/github/viewer", api.Handle(func(*http.Request) (any, error) {
		var login *string
		if l := Logins(); len(l) > 0 {
			login = &l[0]
		}
		return map[string]any{"login": login}, nil
	}))
}
