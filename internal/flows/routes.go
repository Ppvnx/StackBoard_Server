package flows

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// RouteDeps are the routes' writes and the extension filter.
type RouteDeps struct {
	// Patch is updateSettings over a partial document (the agents routes' Patch). nil leaves the
	// write routes unregistered (the TypeScript host stays the one settings writer).
	Patch func(patch json.RawMessage) error
	// OwnedEnabled is lib/extensions ownedEnabled(kind, name); nil hides nothing.
	OwnedEnabled func(kind, name string) bool
}

func (d RouteDeps) owned(kind, name string) bool {
	return d.OwnedEnabled == nil || d.OwnedEnabled(kind, name)
}

func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func marshal(v any) json.RawMessage {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return bytes.TrimSpace(b.Bytes())
}

// stored is settings.flows (the overrides and user flows) as generic JSON.
func stored(s settings.Settings) []any {
	var list []any
	_ = json.Unmarshal(settings.Stringify(s.Lookup("flows"), ""), &list)
	return list
}

func upsert(list []any, entry map[string]any) []any {
	for i, x := range list {
		if m, ok := x.(map[string]any); ok && m["id"] == entry["id"] {
			out := append([]any{}, list...)
			out[i] = entry
			return out
		}
	}
	return append(append([]any{}, list...), entry)
}

// Routes serves /api/v2/flows.
func Routes(mux *http.ServeMux, e *Engine, d RouteDeps) {
	visible := func(f agents.Flow) bool { return d.owned("flows", f.ID) && d.owned("flow_events", f.Event) }
	resolved := func(id string) (*agents.Flow, error) {
		for _, f := range e.Flows() {
			if f.ID == id && visible(f) {
				return &f, nil
			}
		}
		return nil, api.NotFound("flow " + quote(id))
	}
	pathID := func(r *http.Request) (string, error) { return api.PathSlug(r, "id", "flow id") }
	write := func(list []any) error { return d.Patch(marshal(map[string]any{"flows": list})) }

	mux.HandleFunc("GET /api/v2/flows", api.Handle(func(*http.Request) (any, error) {
		items := []agents.Flow{}
		for _, f := range e.Flows() {
			if visible(f) {
				items = append(items, f)
			}
		}
		events := []agents.FlowEventMeta{}
		for _, ev := range agents.FlowEvents {
			if d.owned("flow_events", ev.Event) {
				events = append(events, ev)
			}
		}
		return map[string]any{"items": items, "events": events, "actions": agents.BuiltinActions}, nil
	}))

	mux.HandleFunc("GET /api/v2/flows/{id}", api.Handle(func(r *http.Request) (any, error) {
		id, err := pathID(r)
		if err != nil {
			return nil, err
		}
		return resolved(id)
	}))

	mux.HandleFunc("POST /api/v2/flows/{id}/run", api.Handle(func(r *http.Request) (any, error) {
		id, err := pathID(r)
		if err != nil {
			return nil, err
		}
		f, err := resolved(id)
		if err != nil {
			return nil, err
		}
		if !f.Enabled {
			return map[string]any{"ran": false, "steps": map[string]Values{}}, nil
		}
		cadence := ""
		if f.Conditions != nil {
			cadence = f.Conditions.Cadence
		}
		_, steps := e.RunResolved(r.Context(), *f, 0, Values{"cadence": cadence, "fired_at": strconv.FormatInt(time.Now().Unix(), 10)})
		return map[string]any{"ran": true, "steps": steps}, nil
	}))

	if d.Patch == nil {
		return
	}

	mux.HandleFunc("POST /api/v2/flows", api.Handle(func(r *http.Request) (any, error) {
		body, err := readBody(r)
		if err != nil {
			return nil, err
		}
		id, _ := body["id"].(string)
		for _, f := range e.Flows() {
			if f.ID == id {
				return nil, api.Conflict("a flow with id " + quote(id) + " already exists")
			}
		}
		if err := write(upsert(stored(e.Settings()), body)); err != nil {
			return nil, err
		}
		for _, f := range e.Flows() {
			if f.ID == id {
				return f, nil
			}
		}
		return nil, api.Conflict("the flow did not survive normalisation")
	}))

	mux.HandleFunc("PATCH /api/v2/flows/{id}", api.Handle(func(r *http.Request) (any, error) {
		id, err := pathID(r)
		if err != nil {
			return nil, err
		}
		f, err := resolved(id)
		if err != nil {
			return nil, err
		}
		body, err := readBody(r)
		if err != nil {
			return nil, err
		}
		// Merged over the RESOLVED flow and stored whole: patching a builtin freezes its chain.
		var next map[string]any
		_ = json.Unmarshal(marshal(f), &next)
		for k, v := range body {
			next[k] = v
		}
		if err := write(upsert(stored(e.Settings()), next)); err != nil {
			return nil, err
		}
		return resolved(id)
	}))

	mux.HandleFunc("DELETE /api/v2/flows/{id}", api.Handle(func(r *http.Request) (any, error) {
		id, err := pathID(r)
		if err != nil {
			return nil, err
		}
		f, err := resolved(id)
		if err != nil {
			return nil, err
		}
		list := stored(e.Settings())
		kept := []any{}
		overridden := false
		for _, x := range list {
			if m, ok := x.(map[string]any); ok && m["id"] == id {
				overridden = true
				continue
			}
			kept = append(kept, x)
		}
		if f.Builtin != "" && !overridden {
			return nil, api.Conflict("builtin flows are seeded from code; disable it instead of deleting it")
		}
		if err := write(kept); err != nil {
			return nil, err
		}
		return map[string]bool{"deleted": true}, nil
	}))
}

// readBody is the (already contract-validated) body as a generic object, `name` trimmed (x-trim).
func readBody(r *http.Request) (map[string]any, error) {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, api.Invalid("request body could not be read", nil)
	}
	body := map[string]any{}
	if strings.TrimSpace(string(b)) != "" {
		if err := json.Unmarshal(b, &body); err != nil {
			return nil, api.Invalid("request body is not valid JSON", nil)
		}
	}
	if n, ok := body["name"].(string); ok {
		body["name"] = strings.TrimSpace(n)
	}
	return body, nil
}
