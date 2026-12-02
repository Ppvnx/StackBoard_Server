package meet

import (
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"

	meetassets "github.com/Ppvnx/StackBoard_Server/assets/meet"
	"github.com/Ppvnx/StackBoard_Server/internal/api"
)

// Origin is Meet's: the only origin the caption routes answer cross-origin. As a bookmarklet the
// script runs INSIDE meet.google.com, so its fetch to this host is cross-origin (and a public-site →
// loopback "private network" request, which needs the extra allow header).
const Origin = "https://meet.google.com"

// code is a room code: Meet's `abc-defg-hij` or any other caption source's — it names the transcript
// FILE, so it is pinned to a filename-safe shape.
var code = regexp.MustCompile(`^[a-z0-9]{1,24}(?:-[a-z0-9]{1,24}){0,5}$`)

var digits = regexp.MustCompile(`^\d+$`)

// cors echoes Meet's origin onto a response to Meet; anyone else gets no CORS header at all.
func cors(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("origin") == Origin {
			w.Header().Set("access-control-allow-origin", Origin)
			w.Header().Set("vary", "origin")
		}
		h(w, r)
	}
}

// preflight is the OPTIONS answer: Meet's, with Private Network Access; anyone else 403.
func preflight(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("origin") != Origin {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	h := w.Header()
	h.Set("access-control-allow-origin", Origin)
	h.Set("access-control-allow-methods", "GET, POST")
	h.Set("access-control-allow-headers", "content-type")
	h.Set("access-control-allow-private-network", "true")
	h.Set("access-control-max-age", "600")
	w.WriteHeader(http.StatusNoContent)
}

// hostOrigin is the origin baked into the script: Next normalised req.url's host to its configured
// hostname, so it is http://localhost:<port> whatever name the caller used — the loader's own.
func hostOrigin() string {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8442"
	}
	return "http://localhost:" + port
}

type ack struct {
	OK bool `json:"ok"`
}

// Register mounts /api/v2/meet.
func Register(mux *http.ServeMux, s *Service) {
	mux.HandleFunc("GET /api/v2/meet", api.Handle(func(*http.Request) (any, error) { return s.State(), nil }))
	mux.HandleFunc("POST /api/v2/meet/transcript", cors(api.Handle(func(r *http.Request) (any, error) {
		var body struct {
			Code    string     `json:"code"`
			Lines   []Incoming `json:"lines"`
			Title   *string    `json:"title"`
			Left    *bool      `json:"left"`
			Analyze *bool      `json:"analyze"`
		}
		if err := api.ReadJSON(r, &body); err != nil { // a pagehide beacon is text/plain: read regardless
			return nil, err
		}
		if !code.MatchString(body.Code) {
			return nil, api.Invalid("code must be a room code: lowercase letters, digits and dashes", nil)
		}
		pending := s.Ingest(body.Code, body.Lines, IngestOpts{Left: body.Left != nil && *body.Left,
			Analyze: body.Analyze != nil && *body.Analyze, Title: body.Title})
		return struct {
			OK      bool     `json:"ok"`
			Pending []string `json:"pending"`
		}{true, pending}, nil
	})))
	mux.HandleFunc("OPTIONS /api/v2/meet/transcript", preflight)
	mux.HandleFunc("POST /api/v2/meet/extension", cors(api.Handle(func(*http.Request) (any, error) {
		s.MarkExtensionSeen()
		return ack{true}, nil
	})))
	mux.HandleFunc("OPTIONS /api/v2/meet/extension", preflight)
	mux.HandleFunc("POST /api/v2/meet/autostart", api.Handle(func(r *http.Request) (any, error) {
		var body struct {
			OK   bool    `json:"ok"`
			Hint *string `json:"hint"`
		}
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		s.MarkAutoStart(body.OK, body.Hint)
		return ack{true}, nil
	}))
	mux.HandleFunc("GET /api/v2/meet/script", cors(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/javascript; charset=utf-8")
		w.Header().Set("cache-control", "no-store")
		_, _ = w.Write([]byte(strings.ReplaceAll(meetassets.Script, "__HOST__", hostOrigin())))
	}))
	mux.HandleFunc("OPTIONS /api/v2/meet/script", preflight)
	mux.HandleFunc("POST /api/v2/meet/suggestions", api.Handle(func(r *http.Request) (any, error) {
		var body struct {
			Questions []Suggestion `json:"questions"`
		}
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		run := r.URL.Query().Get("run")
		var taskID int64
		resolved := false
		if digits.MatchString(run) && s.Runs != nil {
			id, _ := strconv.ParseInt(run, 10, 64)
			if rr, err := s.Runs.Get(id); err == nil && rr != nil {
				taskID, resolved = rr.TaskID, true
			}
		}
		if !resolved {
			return nil, api.Invalid("couldn't resolve the calling session (?run=<id>)", nil)
		}
		if !s.SetSuggestions(taskID, body.Questions) {
			return nil, api.Invalid("this session is not the current call's meeting copilot", nil)
		}
		return ack{true}, nil
	}))
	mux.HandleFunc("GET /api/v2/meet/meetings", api.Handle(func(*http.Request) (any, error) {
		return api.Items(s.Meetings()), nil
	}))
	mux.HandleFunc("GET /api/v2/meet/meetings/{id}", api.Handle(func(r *http.Request) (any, error) {
		id := r.PathValue("id")
		m := s.Meeting(id)
		if m == nil {
			return nil, api.NotFound("meeting " + id)
		}
		return m, nil
	}))
}
