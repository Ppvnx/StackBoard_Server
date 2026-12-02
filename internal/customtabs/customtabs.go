// Package customtabs is /api/v2/custom-tabs: the user-added nav destinations, which are
// settings.custom_tabs and nothing else (app/api/v2/custom-tabs). One resource, not two copies: the
// rows GET /api/v2/settings carries are these rows.
package customtabs

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// Tab is the wire shape (config.customTabSchema). zod strips what it does not declare, so a stored
// tab's other keys never ship — they are kept on disk, though, as the TS PATCH spread keeps them.
type Tab struct {
	ID    string  `json:"id"`
	Label string  `json:"label"`
	URL   string  `json:"url"`
	Icon  *string `json:"icon,omitempty"`
}

// Register mounts the five routes over the settings store (the one settings.json writer).
func Register(mux *http.ServeMux, s *settings.Store) {
	h := handlers{s}
	mux.HandleFunc("GET /api/v2/custom-tabs", api.Handle(h.list))
	mux.HandleFunc("POST /api/v2/custom-tabs", api.Handle(h.create))
	mux.HandleFunc("GET /api/v2/custom-tabs/{id}", api.Handle(h.get))
	mux.HandleFunc("PATCH /api/v2/custom-tabs/{id}", api.Handle(h.update))
	mux.HandleFunc("DELETE /api/v2/custom-tabs/{id}", api.Handle(h.delete))
}

type handlers struct{ s *settings.Store }

// tabs is getSettings().custom_tabs: the normaliser kept only rows with a non-empty string id and
// string label and url.
func (h handlers) tabs() ([]*settings.Obj, error) {
	cur, err := h.s.Current()
	if err != nil {
		return nil, err
	}
	raw, _ := cur.Lookup("custom_tabs").([]any)
	out := make([]*settings.Obj, 0, len(raw))
	for _, t := range raw {
		if o, ok := t.(*settings.Obj); ok {
			out = append(out, o)
		}
	}
	return out, nil
}

func (h handlers) save(tabs []*settings.Obj) error {
	list := make([]any, len(tabs))
	for i, t := range tabs {
		list[i] = t
	}
	_, err := h.s.Update(settings.NewObj("custom_tabs", list))
	return err
}

// present shapes a stored tab for the wire. An icon that is not a string misses the declared schema,
// which TS answers with a 500 rather than shipping it.
func present(o *settings.Obj) (Tab, error) {
	t := Tab{}
	t.ID, _ = o.Get("id").(string)
	t.Label, _ = o.Get("label").(string)
	t.URL, _ = o.Get("url").(string)
	if o.Has("icon") {
		icon, ok := o.Get("icon").(string)
		if !ok {
			return Tab{}, &api.Error{Code: api.CodeInternal, Message: "response failed its declared schema",
				Details: []map[string]string{{"path": "icon", "message": "Invalid input: expected string"}}}
		}
		t.Icon = &icon
	}
	return t, nil
}

func (h handlers) list(*http.Request) (any, error) {
	tabs, err := h.tabs()
	if err != nil {
		return nil, err
	}
	out := make([]Tab, 0, len(tabs))
	for _, o := range tabs {
		t, err := present(o)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return api.Items(out), nil
}

// find is the tab named by {id} (pathSlug: decoded, trimmed, empty = 400), or a 404.
func (h handlers) find(r *http.Request) (string, []*settings.Obj, int, error) {
	id, err := api.PathSlug(r, "id", "custom tab id")
	if err != nil {
		return "", nil, 0, err
	}
	tabs, err := h.tabs()
	if err != nil {
		return "", nil, 0, err
	}
	for i, t := range tabs {
		if t.Get("id") == id {
			return id, tabs, i, nil
		}
	}
	return "", nil, 0, api.NotFound("custom tab " + quote(id))
}

func (h handlers) get(r *http.Request) (any, error) {
	_, tabs, i, err := h.find(r)
	if err != nil {
		return nil, err
	}
	return present(tabs[i])
}

// body is createCustomTabBody / updateCustomTabBody AFTER zod: label and url trimmed, and still at
// least one character once trimmed. The contract has already checked the types and raw lengths.
type body struct {
	ID    *string `json:"id"`
	Label *string `json:"label"`
	URL   *string `json:"url"`
	Icon  *string `json:"icon"`
}

func readBody(r *http.Request) (body, error) {
	var b body
	if err := api.ReadJSON(r, &b); err != nil {
		return b, err
	}
	var issues []map[string]string
	for _, f := range []struct {
		name string
		v    *string
	}{{"label", b.Label}, {"url", b.URL}} {
		if f.v == nil {
			continue
		}
		if *f.v = api.JSTrim(*f.v); *f.v == "" {
			issues = append(issues, map[string]string{"path": f.name, "message": "Too small: expected string to have >=1 characters"})
		}
	}
	if issues != nil {
		return b, api.Invalid("request body failed validation", issues)
	}
	return b, nil
}

// create mints the id (`tab_` + 8 hex) when the caller sends none — a client should not have to
// invent a stable key to add a bookmark — and keeps icon only when it is non-empty.
func (h handlers) create(r *http.Request) (any, error) {
	b, err := readBody(r)
	if err != nil {
		return nil, err
	}
	if b.Label == nil || b.URL == nil {
		return nil, api.Invalid("request body failed validation", nil) // the contract rejected it already
	}
	tabs, err := h.tabs()
	if err != nil {
		return nil, err
	}
	id := mintID()
	if b.ID != nil {
		id = *b.ID
	}
	for _, t := range tabs {
		if t.Get("id") == id {
			return nil, api.Conflict("a custom tab with id " + quote(id) + " already exists")
		}
	}
	tab := settings.NewObj("id", id, "label", *b.Label, "url", *b.URL)
	if b.Icon != nil && *b.Icon != "" {
		tab.Set("icon", *b.Icon)
	}
	if err := h.save(append(tabs, tab)); err != nil {
		return nil, err
	}
	return present(tab)
}

// update is partial: `{...found, ...body}` — only what is sent changes, the rest (other keys
// included) stays.
func (h handlers) update(r *http.Request) (any, error) {
	b, err := readBody(r)
	if err != nil {
		return nil, err
	}
	_, tabs, i, err := h.find(r)
	if err != nil {
		return nil, err
	}
	next := settings.Clone(tabs[i]).(*settings.Obj)
	for _, f := range []struct {
		k string
		v *string
	}{{"label", b.Label}, {"url", b.URL}, {"icon", b.Icon}} { // zod's output order
		if f.v != nil {
			next.Set(f.k, *f.v)
		}
	}
	tabs[i] = next
	if err := h.save(tabs); err != nil {
		return nil, err
	}
	return present(next)
}

// delete removes the row, which is the whole operation: a stale custom:{id} nav entry is ignored by
// the client.
func (h handlers) delete(r *http.Request) (any, error) {
	_, tabs, i, err := h.find(r)
	if err != nil {
		return nil, err
	}
	if err := h.save(append(tabs[:i:i], tabs[i+1:]...)); err != nil {
		return nil, err
	}
	return map[string]bool{"deleted": true}, nil
}

func mintID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return "tab_" + hex.EncodeToString(b)
}

// quote is JSON.stringify of a string, for messages.
func quote(s string) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimSuffix(b.String(), "\n")
}
