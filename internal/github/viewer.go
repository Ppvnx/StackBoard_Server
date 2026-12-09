package github

import (
	"net/http"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
)

// RegisterViewer mounts GET /api/v2/github/viewer — who gh says you are: `login` is the ACTIVE account,
// `logins` every logged-in one (active first). The PRs page treats each of them as you, so a work
// account that isn't gh's active one still owns its PRs. A subprocess only on a cold cache.
func RegisterViewer(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v2/github/viewer", api.Handle(func(*http.Request) (any, error) {
		var login *string
		l := Logins()
		if len(l) > 0 {
			login = &l[0]
		}
		return map[string]any{"login": login, "logins": l}, nil
	}))
}
