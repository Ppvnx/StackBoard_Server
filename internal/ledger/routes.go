package ledger

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
)

// Deps is what the processes routes need from other subsystems. Every field is optional.
type Deps struct {
	// Dir is the ledger directory; empty resolves paths.Processes() on every call.
	Dir string
	// DaemonPID is the pid answering on the PTY daemon socket (0 for none). Nil uses DaemonPID().
	DaemonPID func() int
	// Local lists the PTYs this process holds itself (chats, shells, Managers) for the Activity
	// Monitor. Nil: none.
	Local func() []LocalSession
}

// Register mounts GET /api/v2/processes, GET /api/v2/processes/activity and
// DELETE /api/v2/processes/{kind}/{pid}.
func Register(mux *http.ServeMux, d Deps) {
	dir := func() string {
		if d.Dir != "" {
			return d.Dir
		}
		return paths.Processes()
	}
	daemon := d.DaemonPID
	if daemon == nil {
		daemon = DaemonPID
	}

	mux.HandleFunc("GET /api/v2/processes", api.Handle(func(*http.Request) (any, error) {
		return List(dir(), daemon()), nil
	}))

	// Polled: a rate has to be sampled to exist, so the client's cadence is the CPU window.
	mux.HandleFunc("GET /api/v2/processes/activity", api.Handle(func(*http.Request) (any, error) {
		var local []LocalSession
		if d.Local != nil {
			local = d.Local()
		}
		return ReadActivity(List(dir(), daemon()), local), nil
	}))

	mux.HandleFunc("DELETE /api/v2/processes/{kind}/{pid}", api.Handle(func(r *http.Request) (any, error) {
		kind := r.PathValue("kind")
		if kind != "host" && kind != "pty_daemon" {
			q, _ := json.Marshal(kind)
			return nil, api.NotFound("process kind " + string(q))
		}
		pid, ok := positiveInt(r.PathValue("pid"))
		if !ok {
			return nil, api.Invalid("pid must be a positive integer", nil)
		}
		signalled, err := Stop(dir(), kind, pid, daemon())
		switch {
		case errors.Is(err, ErrSelf):
			return nil, api.Conflict(fmt.Sprintf("%s %d is this host's own — stop it with `stackboard stop`", kind, pid))
		case err != nil:
			return nil, api.NotFound(fmt.Sprintf("%s %d", kind, pid))
		}
		return map[string]any{"kind": kind, "pid": pid, "signalled": signalled}, nil
	}))
}

// positiveInt is JS Number(s) restricted to a positive integer ("12", " 12 ", "12.0", "1e3").
func positiveInt(s string) (int, bool) {
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || f <= 0 || f != float64(int(f)) || strings.ContainsAny(s, "xXpP_") {
		return 0, false
	}
	return int(f), true
}
