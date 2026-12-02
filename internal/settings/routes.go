package settings

import (
	"io"
	"net/http"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
)

// RouteOptions are what the settings routes need from subsystems ported elsewhere.
type RouteOptions struct {
	// OnPatched runs after a PATCH wrote: the TS route nudges every live run whose spawn-time settings
	// changed (spawnSettingsChanged → nudgeRunMeta) and, when the body named `notifications` or `away`,
	// re-syncs the nag loop (syncNag). prev/next are the settings before and the merged result; body is
	// the validated patch.
	OnPatched func(prev Settings, next, body *Obj)
}

// Register mounts GET and PATCH /api/v2/settings.
func Register(mux *http.ServeMux, s *Store, o RouteOptions) {
	mux.HandleFunc("GET /api/v2/settings", api.Handle(func(r *http.Request) (any, error) {
		if r.URL.Query().Has("defaults") {
			return Response(s.Defaults())
		}
		cur, err := s.Current()
		if err != nil {
			return nil, err
		}
		return Response(cur.doc)
	}))
	mux.HandleFunc("PATCH /api/v2/settings", api.Handle(func(r *http.Request) (any, error) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, api.Invalid("request body could not be read", nil)
		}
		// Validated before anything reads the file, as the TS kit does before its handler runs.
		patch, err := ParsePatch(body)
		if err != nil {
			return nil, err
		}
		prev, err := s.Current()
		if err != nil {
			return nil, err
		}
		next, err := s.Update(patch)
		if err != nil {
			return nil, err
		}
		if o.OnPatched != nil {
			o.OnPatched(prev, next, patch)
		}
		return Response(next)
	}))
}

// Response is how every route answering with the settings model replies (GET/PATCH here, a preset
// apply): the document shaped for the wire — or, the route kit's response check, a 500 carrying the
// issues when it misses the declared schema, never a payload shipped anyway.
func Response(doc *Obj) (any, error) {
	out, issues := Wire(doc)
	if issues != nil {
		return nil, &api.Error{Code: api.CodeInternal, Message: "response failed its declared schema", Details: issues}
	}
	return out, nil
}
