package ext

import (
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
)

// Register mounts /api/v2/extensions (19 method-routes). The static segments (installs, cards, tools,
// slots) win over {id}, as Next's static-before-dynamic does.
func Register(mux *http.ServeMux, h *Host) {
	mux.HandleFunc("GET /api/v2/extensions", api.Handle(func(*http.Request) (any, error) {
		return map[string]any{"items": h.List()}, nil
	}))
	mux.HandleFunc("POST /api/v2/extensions/installs", api.Handle(func(r *http.Request) (any, error) {
		var b struct {
			URL string `json:"url"`
		}
		if err := api.ReadJSON(r, &b); err != nil {
			return nil, err
		}
		return h.Install(r.Context(), strings.TrimSpace(b.URL))
	}))
	mux.HandleFunc("GET /api/v2/extensions/cards", api.Handle(func(r *http.Request) (any, error) {
		var ids []int64
		for _, s := range strings.Split(r.URL.Query().Get("tasks"), ",") {
			if s = strings.TrimSpace(s); digits.MatchString(s) {
				if n, err := strconv.ParseInt(s, 10, 64); err == nil {
					ids = append(ids, n)
				}
			}
		}
		items := []Card{}
		if len(ids) > 0 {
			items = h.RenderCards(r.Context(), ids)
		}
		return map[string]any{"items": items}, nil
	}))
	mux.HandleFunc("GET /api/v2/extensions/tools", api.Handle(func(r *http.Request) (any, error) {
		off := map[string]bool{}
		if h.d.ToolsOff != nil {
			run := r.URL.Query().Get("run")
			if !digits.MatchString(run) {
				run = ""
			}
			for _, name := range h.d.ToolsOff(r.Context(), run) {
				off[name] = true
			}
		}
		items, disabled := h.Tools(off)
		return map[string]any{"items": items, "disabled": disabled}, nil
	}))
	mux.HandleFunc("GET /api/v2/extensions/slots/{slot}", api.Handle(func(r *http.Request) (any, error) {
		slot := r.PathValue("slot")
		if slot != "task" {
			return nil, invalid("unknown slot " + slot)
		}
		query := queryMap(r)
		var taskID *int64
		if n, err := strconv.ParseInt(query["task_id"], 10, 64); err == nil && digits.MatchString(query["task_id"]) {
			taskID = &n
		}
		return map[string]any{"items": h.RenderSlot(r.Context(), slot, taskID, query)}, nil
	}))

	mux.HandleFunc("GET /api/v2/extensions/{id}", api.Handle(func(r *http.Request) (any, error) {
		w, ok := h.Get(r.PathValue("id"))
		if !ok {
			return nil, api.NotFound("extension " + r.PathValue("id"))
		}
		return w, nil
	}))
	mux.HandleFunc("PATCH /api/v2/extensions/{id}", api.Handle(func(r *http.Request) (any, error) {
		id := r.PathValue("id")
		var b struct {
			Enabled *bool           `json:"enabled"`
			Config  json.RawMessage `json:"config"`
		}
		if err := api.ReadJSON(r, &b); err != nil {
			return nil, err
		}
		rec, ok := h.Get(id)
		if !ok {
			return nil, api.NotFound("extension " + id)
		}
		// The extension's own onConfig may refuse it (a 400) before anything is stored.
		if len(b.Config) > 0 && string(b.Config) != "null" {
			if err := h.SetConfig(r.Context(), id, b.Config); err != nil {
				return nil, err
			}
		}
		if b.Enabled != nil && *b.Enabled != rec.Enabled {
			w, err := h.SetEnabled(r.Context(), id, *b.Enabled)
			if err != nil {
				return nil, err
			}
			// A harness or AI Studio switch adds or withdraws a usage gauge. Not forced.
			if h.d.RefreshUsage != nil {
				go h.d.RefreshUsage()
			}
			return w, nil
		}
		w, _ := h.Get(id)
		return w, nil
	}))
	mux.HandleFunc("DELETE /api/v2/extensions/{id}", api.Handle(func(r *http.Request) (any, error) {
		if err := h.Remove(r.Context(), r.PathValue("id")); err != nil {
			return nil, err
		}
		return map[string]bool{"deleted": true}, nil
	}))
	mux.HandleFunc("POST /api/v2/extensions/{id}/update", api.Handle(func(r *http.Request) (any, error) {
		return h.Update(r.Context(), r.PathValue("id"))
	}))
	mux.HandleFunc("POST /api/v2/extensions/{id}/setup", api.Handle(func(r *http.Request) (any, error) {
		return h.CompleteSetup(r.Context(), r.PathValue("id"))
	}))
	mux.HandleFunc("GET /api/v2/extensions/{id}/pages/{page}", api.Handle(func(r *http.Request) (any, error) {
		bs, err := h.RenderPage(r.Context(), r.PathValue("id"), r.PathValue("page"), queryMap(r))
		if err != nil {
			return nil, err
		}
		return map[string]any{"blocks": bs}, nil
	}))
	mux.HandleFunc("POST /api/v2/extensions/{id}/tools/{name}", api.Handle(func(r *http.Request) (any, error) {
		var b struct {
			Input json.RawMessage `json:"input"`
			Cwd   *string         `json:"cwd"`
		}
		if err := api.ReadJSON(r, &b); err != nil {
			return nil, err
		}
		var runID *int64
		if run := r.URL.Query().Get("run"); digits.MatchString(run) {
			if n, err := strconv.ParseInt(run, 10, 64); err == nil {
				runID = &n
			}
		}
		return h.CallTool(r.Context(), r.PathValue("id"), r.PathValue("name"), b.Input, runID, b.Cwd)
	}))
	for _, decision := range []string{"approve", "cancel"} {
		mux.HandleFunc("POST /api/v2/extensions/{id}/outbound/{ref}/"+decision, api.Handle(func(r *http.Request) (any, error) {
			ref := r.PathValue("ref")
			if !digits.MatchString(ref) {
				return nil, invalid("ref must be the row's numeric id")
			}
			n, _ := strconv.ParseInt(ref, 10, 64)
			if err := h.DecideOutbound(r.Context(), r.PathValue("id"), n, decision); err != nil {
				return nil, err
			}
			return map[string]bool{"ok": true}, nil
		}))
	}
	for _, m := range []string{"GET", "POST", "PATCH", "DELETE"} {
		mux.HandleFunc(m+" /api/v2/extensions/{id}/routes/{path...}", h.serveRoute)
	}
	mux.HandleFunc("OPTIONS /api/v2/extensions/{id}/routes/{path...}", h.preflight)
}

var digits = regexp.MustCompile(`^\d+$`)

// queryMap is Object.fromEntries(searchParams): the last value of a repeated key wins.
func queryMap(r *http.Request) map[string]string {
	out := map[string]string{}
	for k, vs := range r.URL.Query() {
		out[k] = vs[len(vs)-1]
	}
	return out
}

// allowedOrigin is the request's Origin when the manifest's cors_origins names it exactly.
func (h *Host) allowedOrigin(r *http.Request, id string) string {
	origin := r.Header.Get("Origin")
	if origin != "" && slices.Contains(h.CorsOrigins(id), origin) {
		return origin
	}
	return ""
}

// preflight answers a browser on a listed origin (204 with the methods and Private Network Access),
// and refuses every other (403).
func (h *Host) preflight(w http.ResponseWriter, r *http.Request) {
	origin := h.allowedOrigin(r, r.PathValue("id"))
	if origin == "" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	hd := w.Header()
	hd.Set("Access-Control-Allow-Origin", origin)
	hd.Set("Access-Control-Allow-Methods", "GET, POST, PATCH, DELETE")
	hd.Set("Access-Control-Allow-Headers", "content-type")
	hd.Set("Access-Control-Allow-Private-Network", "true")
	hd.Set("Access-Control-Max-Age", "600")
	w.WriteHeader(http.StatusNoContent)
}

// serveRoute is an extension's OWN API — the one v2 route with no schema: the extension shapes the
// answer, errors still come back in the v2 error shape, CORS per the manifest.
func (h *Host) serveRoute(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if origin := h.allowedOrigin(r, id); origin != "" {
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Set("Vary", "origin")
	}
	res, err := func() (json.RawMessage, error) {
		text, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		var body json.RawMessage
		if strings.TrimSpace(string(text)) != "" {
			if !json.Valid(text) {
				return nil, api.Invalid("request body is not valid JSON", nil)
			}
			body = text
		}
		return h.CallRoute(r.Context(), id, r.Method, r.PathValue("path"), queryMap(r), body)
	}()
	if err != nil {
		api.WriteError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(res)
}
