package auth

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"unicode"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
)

// Register mounts the auth routes that stand alone: GET /api/v2/auth/hello (public — the client's
// LAN scan asks every address for it) and the token routes `stackboard token` drives.
func Register(mux *http.ServeMux, tokens *Tokens) {
	mux.HandleFunc("GET /api/v2/auth/hello", api.Handle(func(*http.Request) (any, error) {
		name, _ := os.Hostname()
		return map[string]string{"app": "stackboard", "name": strings.TrimSuffix(name, ".local")}, nil
	}))

	mux.HandleFunc("GET /api/v2/auth/tokens", api.Handle(func(*http.Request) (any, error) {
		return map[string]any{"tokens": tokens.List()}, nil
	}))

	mux.HandleFunc("POST /api/v2/auth/tokens", api.Handle(func(r *http.Request) (any, error) {
		body, err := readObject(r)
		if err != nil {
			return nil, err
		}
		name, issue := stringField(body, "name", 1, 120)
		if err := failed(issue); err != nil {
			return nil, err
		}
		return tokens.Mint(name)
	}))

	mux.HandleFunc("DELETE /api/v2/auth/tokens/{id}", api.Handle(func(r *http.Request) (any, error) {
		id := r.PathValue("id")
		ok, err := tokens.Revoke(id)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, api.NotFound("token " + id)
		}
		return map[string]bool{"ok": true}, nil
	}))
}

// RegisterSignIn mounts the sign-in request routes. Clients learn of a new request ONLY through
// GET /api/v2/events (resource sign_in_request), so wire these where that stream hears the bus they
// emit on — never while the TypeScript host still owns the stream, or approval cards never appear.
func RegisterSignIn(mux *http.ServeMux, s *SignIns) {
	// Pending only. NOT public: the gate refuses it to another machine.
	mux.HandleFunc("GET /api/v2/auth/requests", api.Handle(func(*http.Request) (any, error) {
		return map[string]any{"requests": s.Pending()}, nil
	}))

	// PUBLIC: a device asks to be let in. The address is the one the gate resolved.
	mux.HandleFunc("POST /api/v2/auth/requests", api.Handle(func(r *http.Request) (any, error) {
		body, err := readObject(r)
		if err != nil {
			return nil, err
		}
		name, issue := stringField(body, "name", 1, 80)
		if err := failed(issue); err != nil {
			return nil, err
		}
		addr := r.Header.Get(ClientHeader)
		if addr == "" {
			addr = "unknown"
		}
		return s.Create(name, addr), nil
	}))

	// PUBLIC: the requesting device's poll; 404 covers unknown, expired, collected and wrong secret alike.
	mux.HandleFunc("GET /api/v2/auth/requests/{id}", api.Handle(func(r *http.Request) (any, error) {
		p := s.Poll(r.PathValue("id"), r.URL.Query().Get("secret"))
		if p == nil {
			return nil, api.NotFound("sign-in request")
		}
		return p, nil
	}))

	mux.HandleFunc("POST /api/v2/auth/requests/{id}", api.Handle(func(r *http.Request) (any, error) {
		body, err := readObject(r)
		if err != nil {
			return nil, err
		}
		d, _ := body["decision"].(string)
		if d != "approve" && d != "deny" {
			return nil, failed(&issue{"decision", `Invalid option: expected one of "approve"|"deny"`})
		}
		ok, err := s.Decide(r.PathValue("id"), d == "approve")
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, api.Conflict("that sign-in request is no longer pending")
		}
		return map[string]bool{"ok": true}, nil
	}))
}

// ── request validation, as the TS kit's zod parse reports it ──────────────────────────────────────

type issue struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

func failed(i *issue) error {
	if i == nil {
		return nil
	}
	return api.Invalid("request body failed validation", []issue{*i})
}

// typeName is zod's name for a decoded JSON value's type.
func typeName(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case float64:
		return "number"
	case bool:
		return "boolean"
	case []any:
		return "array"
	}
	return "object"
}

// readObject decodes the body (absent = {}) and requires a JSON object.
func readObject(r *http.Request) (map[string]any, error) {
	var v any
	if err := api.ReadJSON(r, &v); err != nil {
		return nil, err
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, failed(&issue{"", "Invalid input: expected object, received " + typeName(v)})
	}
	return obj, nil
}

// jsTrim is String.prototype.trim (zod's .trim()).
func jsTrim(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return (unicode.IsSpace(r) && r != 0x85) || r == 0xFEFF })
}

// stringField is z.string().trim().min(lo).max(hi): the trimmed value, or the issue.
func stringField(obj map[string]any, key string, lo, hi int) (string, *issue) {
	v, present := obj[key]
	s, ok := v.(string)
	if !ok {
		got := "undefined"
		if present {
			got = typeName(v)
		}
		return "", &issue{key, "Invalid input: expected string, received " + got}
	}
	s = jsTrim(s)
	switch n := len16(s); {
	case n < lo:
		return "", &issue{key, fmt.Sprintf("Too small: expected string to have >=%d characters", lo)}
	case n > hi:
		return "", &issue{key, fmt.Sprintf("Too big: expected string to have <=%d characters", hi)}
	}
	return s, nil
}
