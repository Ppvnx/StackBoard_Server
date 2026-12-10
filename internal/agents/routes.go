package agents

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
)

// Deps is what the routes need from the rest of the host.
type Deps struct {
	// Settings answers the normalised settings document (the body GET /api/v2/settings returns).
	Settings func() ([]byte, error)
	// Patch merges a partial settings document the way PATCH /api/v2/settings does (`agents` and
	// `launchers` replace wholesale, `default_launcher` is a scalar). nil leaves the write routes
	// unregistered, so the strangler keeps forwarding them to the TypeScript host while it is still the
	// one settings.json writer.
	Patch func(patch json.RawMessage) error
	// OwnedEnabled is lib/extensions ownedEnabled(kind, name): false hides an agent a switched-off bundled
	// extension owns. nil hides nothing.
	OwnedEnabled func(kind, name string) bool
}

// Register serves /api/v2/agents and /api/v2/launchers. POST /api/v2/launchers/setup-token is not here
// (it drives a PTY; core-data owns it) and keeps being forwarded.
func Register(mux *http.ServeMux, d Deps) {
	h := handlers{d}
	mux.HandleFunc("GET /api/v2/agents", api.Handle(h.listAgents))
	mux.HandleFunc("GET /api/v2/agents/{id}", api.Handle(h.getAgent))
	mux.HandleFunc("GET /api/v2/launchers", api.Handle(h.listLaunchers))
	mux.HandleFunc("GET /api/v2/launchers/{name}", api.Handle(h.getLauncher))
	if d.Patch == nil {
		return
	}
	mux.HandleFunc("POST /api/v2/agents", api.Handle(h.createAgent))
	mux.HandleFunc("PATCH /api/v2/agents/{id}", api.Handle(h.updateAgent))
	mux.HandleFunc("DELETE /api/v2/agents/{id}", api.Handle(h.deleteAgent))
	mux.HandleFunc("POST /api/v2/launchers", api.Handle(h.createLauncher))
	mux.HandleFunc("PATCH /api/v2/launchers/{name}", api.Handle(h.updateLauncher))
	mux.HandleFunc("DELETE /api/v2/launchers/{name}", api.Handle(h.deleteLauncher))
}

type handlers struct{ d Deps }

var deleted = map[string]bool{"deleted": true}

func (h handlers) settings() (*Settings, error) {
	doc, err := h.d.Settings()
	if err != nil {
		return nil, err
	}
	return ParseSettings(doc)
}

func (h handlers) patch(p map[string]any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(p); err != nil {
		return err
	}
	return h.d.Patch(bytes.TrimSpace(buf.Bytes()))
}

func (h handlers) owned(id string) bool {
	return h.d.OwnedEnabled == nil || h.d.OwnedEnabled("agents", id)
}

// quote is JSON.stringify of a string (or "undefined" for an absent value), for error messages.
func quote(v any) string {
	if v == nil {
		return "undefined"
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return strings.TrimSpace(buf.String())
}

// pathSlug: the mux already percent-decodes a wildcard; trim, and an empty one is a 400.
func pathSlug(r *http.Request, key, what string) (string, error) {
	v := strings.TrimSpace(r.PathValue(key))
	if v == "" {
		return "", api.Invalid("missing "+what, nil)
	}
	return v, nil
}

// generic round-trips a value to encoding/json's generic form.
func generic(v any) any {
	b, _ := json.Marshal(v)
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

// upsertByID writes one entry into an override array by id, preserving order (only that entry changes,
// so every other builtin keeps tracking its code definition).
func upsertByID(list []any, entry map[string]any) []any {
	for i, e := range list {
		if m, ok := e.(map[string]any); ok && m["id"] == entry["id"] {
			out := append([]any{}, list...)
			out[i] = entry
			return out
		}
	}
	return append(append([]any{}, list...), entry)
}

func listOf(v any) []any {
	l, _ := v.([]any)
	return l
}

// ── agents ──────────────────────────────────────────────────────────────────

func (h handlers) listAgents(*http.Request) (any, error) {
	s, err := h.settings()
	if err != nil {
		return nil, err
	}
	items := []Agent{}
	for _, a := range ResolveAgents(s) {
		if h.owned(a.ID) {
			items = append(items, a)
		}
	}
	return map[string]any{"items": items}, nil
}

func (h handlers) resolved(id string) (*Agent, *Settings, error) {
	s, err := h.settings()
	if err != nil {
		return nil, nil, err
	}
	for _, a := range ResolveAgents(s) {
		if a.ID == id && h.owned(id) {
			return &a, s, nil
		}
	}
	return nil, nil, api.NotFound("agent " + quote(id))
}

func (h handlers) getAgent(r *http.Request) (any, error) {
	id, err := pathSlug(r, "id", "agent id")
	if err != nil {
		return nil, err
	}
	a, _, err := h.resolved(id)
	return a, err
}

// createAgent defines a user agent. The id must be free across the RESOLVED set: reusing a builtin's id
// would silently become an override of it. Unset fields take NormalizeAgents' defaults.
func (h handlers) createAgent(r *http.Request) (any, error) {
	body, err := decodeBody(r, createAgentBody)
	if err != nil {
		return nil, err
	}
	s, err := h.settings()
	if err != nil {
		return nil, err
	}
	for _, a := range ResolveAgents(s) {
		if a.ID == body["id"] {
			return nil, api.Conflict("an agent with id " + quote(body["id"]) + " already exists")
		}
	}
	if err := h.patch(map[string]any{"agents": NormalizeAgents(upsertByID(listOf(generic(s.Agents)), body))}); err != nil {
		return nil, err
	}
	if s, err = h.settings(); err != nil {
		return nil, err
	}
	for _, a := range ResolveAgents(s) {
		if a.ID == body["id"] {
			return a, nil
		}
	}
	return nil, api.Conflict("the agent did not survive normalisation")
}

// updateAgent merges the patch over the RESOLVED agent and stores the result as that agent's full
// override (only this entry is written). A locked field is accepted and then re-asserted on read;
// clearing a builtin's system_prompt restores the code default.
func (h handlers) updateAgent(r *http.Request) (any, error) {
	body, err := decodeBody(r, updateAgentBody)
	if err != nil {
		return nil, err
	}
	id, err := pathSlug(r, "id", "agent id")
	if err != nil {
		return nil, err
	}
	a, s, err := h.resolved(id)
	if err != nil {
		return nil, err
	}
	next := generic(a).(map[string]any)
	for k, v := range body {
		next[k] = v
	}
	// A builtin's prompt still equal to the code's is stored EMPTY, so it keeps tracking the code — else
	// pinning a launcher froze that day's prompt over every later change to it.
	if a.Builtin != "" && next["system_prompt"] == agentByID(a.Builtin).SystemPrompt {
		next["system_prompt"] = ""
	}
	if err := h.patch(map[string]any{"agents": NormalizeAgents(upsertByID(listOf(generic(s.Agents)), next))}); err != nil {
		return nil, err
	}
	a, _, err = h.resolved(id)
	return a, err
}

// deleteAgent drops a user agent; a builtin is a 409 (removing its override would only reset it).
func (h handlers) deleteAgent(r *http.Request) (any, error) {
	id, err := pathSlug(r, "id", "agent id")
	if err != nil {
		return nil, err
	}
	a, s, err := h.resolved(id)
	if err != nil {
		return nil, err
	}
	if a.Builtin != "" {
		return nil, api.Conflict("builtin agents are seeded from code and cannot be deleted")
	}
	keep := []Agent{}
	for _, e := range s.Agents {
		if e.ID != id {
			keep = append(keep, e)
		}
	}
	if err := h.patch(map[string]any{"agents": keep}); err != nil {
		return nil, err
	}
	return deleted, nil
}

// ── launchers ───────────────────────────────────────────────────────────────

// listLaunchers answers the launchers as STORED, the default, and which ones a switched-off extension
// withdraws (name → that extension; a waterfall is named after its first member's).
func (h handlers) listLaunchers(*http.Request) (any, error) {
	s, err := h.settings()
	if err != nil {
		return nil, err
	}
	off := map[string]string{}
	for _, l := range s.Launchers {
		if s.LauncherEnabled(l) {
			continue
		}
		target := l
		if len(l.Waterfall) > 0 {
			if m := s.launcher(l.Waterfall[0]); m != nil {
				target = *m
			}
		}
		off[l.Name] = ProviderExtension(s.ResolveProvider(target.Provider))
	}
	items := s.Launchers
	if items == nil {
		items = []Launcher{}
	}
	return map[string]any{"items": items, "default_launcher": s.DefaultLauncher, "off": off}, nil
}

func (h handlers) findLauncher(r *http.Request) (*Launcher, *Settings, error) {
	name, err := pathSlug(r, "name", "launcher name")
	if err != nil {
		return nil, nil, err
	}
	s, err := h.settings()
	if err != nil {
		return nil, nil, err
	}
	if l := s.launcher(name); l != nil {
		return l, s, nil
	}
	return nil, nil, api.NotFound("launcher " + quote(name))
}

func (h handlers) getLauncher(r *http.Request) (any, error) {
	l, _, err := h.findLauncher(r)
	return l, err
}

func hasProvider(s *Settings, id any) bool {
	for _, p := range s.Providers {
		if id == p.ID {
			return true
		}
	}
	return false
}

// createLauncher appends one. A duplicate name is a 409; the provider must exist — unless the launcher
// is a waterfall alias, which carries none (any sent is dropped).
func (h handlers) createLauncher(r *http.Request) (any, error) {
	body, err := decodeBody(r, createLauncherBody)
	if err != nil {
		return nil, err
	}
	s, err := h.settings()
	if err != nil {
		return nil, err
	}
	if s.launcher(body["name"].(string)) != nil {
		return nil, api.Conflict("a launcher named " + quote(body["name"]) + " already exists")
	}
	if len(listOf(body["waterfall"])) > 0 {
		delete(body, "provider")
	} else if !hasProvider(s, body["provider"]) {
		return nil, api.Invalid("unknown provider "+quote(body["provider"]), nil)
	}
	if err := h.patch(map[string]any{"launchers": append(listOf(generic(s.Launchers)), body)}); err != nil {
		return nil, err
	}
	return body, nil
}

// updateLauncher merges a partial launcher. A rename onto an existing name is a 409, and moves
// default_launcher along; turning a launcher into a waterfall drops its provider. The answer is the
// merged row (the next read shows it normalised).
func (h handlers) updateLauncher(r *http.Request) (any, error) {
	body, err := decodeBody(r, updateLauncherBody)
	if err != nil {
		return nil, err
	}
	found, s, err := h.findLauncher(r)
	if err != nil {
		return nil, err
	}
	name := found.Name
	if n, _ := body["name"].(string); n != "" && n != name && s.launcher(n) != nil {
		return nil, api.Conflict("a launcher named " + quote(n) + " already exists")
	}
	if p, ok := body["provider"]; ok && !hasProvider(s, p) {
		return nil, api.Invalid("unknown provider "+quote(p), nil)
	}
	next := generic(found).(map[string]any)
	for k, v := range body {
		next[k] = v
	}
	if len(listOf(next["waterfall"])) > 0 {
		delete(next, "provider")
	}
	list := listOf(generic(s.Launchers))
	for i, l := range list {
		if l.(map[string]any)["name"] == name {
			list[i] = next
		}
	}
	p := map[string]any{"launchers": list}
	if s.DefaultLauncher == name && next["name"] != name {
		p["default_launcher"] = next["name"]
	}
	if err := h.patch(p); err != nil {
		return nil, err
	}
	return next, nil
}

// deleteLauncher removes one; the default launcher is a 409 (every unpinned task falls back to it).
func (h handlers) deleteLauncher(r *http.Request) (any, error) {
	found, s, err := h.findLauncher(r)
	if err != nil {
		return nil, err
	}
	if s.DefaultLauncher == found.Name {
		return nil, api.Conflict("this is the default launcher; point default_launcher elsewhere first")
	}
	keep := []Launcher{}
	for _, l := range s.Launchers {
		if l.Name != found.Name {
			keep = append(keep, l)
		}
	}
	if err := h.patch(map[string]any{"launchers": keep}); err != nil {
		return nil, err
	}
	return deleted, nil
}
