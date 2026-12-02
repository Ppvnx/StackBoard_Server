package ssh

import (
	"net/http"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
)

// Register mounts /api/v2/ssh-hosts: probe a host, install this machine's key on it, install its
// missing tools. {host} is a user@host pair or a ~/.ssh/config alias. An unreachable host, a refused
// password and a failed install are all 200s carrying ok:false — the answer the caller asked for.
func Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v2/ssh-hosts/{host}", api.Handle(func(r *http.Request) (any, error) {
		host, err := api.PathSlug(r, "host", "ssh host")
		if err != nil {
			return nil, err
		}
		return RunPreflight(host).Wire(), nil
	}))
	mux.HandleFunc("POST /api/v2/ssh-hosts/{host}/key", api.Handle(func(r *http.Request) (any, error) {
		host, err := api.PathSlug(r, "host", "ssh host")
		if err != nil {
			return nil, err
		}
		var body struct {
			Password string `json:"password"`
		}
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		if body.Password == "" { // the contract checks it first; this keeps the handler safe without it
			return nil, api.Invalid("password is required", nil)
		}
		return InstallKey(host, body.Password), nil // never stored
	}))
	mux.HandleFunc("POST /api/v2/ssh-hosts/{host}/tools", api.Handle(func(r *http.Request) (any, error) {
		host, err := api.PathSlug(r, "host", "ssh host")
		if err != nil {
			return nil, err
		}
		return InstallTools(host), nil
	}))
}
