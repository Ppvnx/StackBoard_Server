package presets

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

type presetItem struct {
	ID          string      `json:"id"`
	Label       string      `json:"label"`
	Description string      `json:"description"`
	Hints       Hints       `json:"hints"`
	Applied     bool        `json:"applied"`
	Checks      []string    `json:"checks"`
	Extensions  []string    `json:"extensions"`
	Repos       []RepoState `json:"repos"`
}

// Register mounts the setup assistant's routes: GET /api/v2/setup/presets, POST …/{id}/apply and
// POST …/{id}/repos.
func Register(mux *http.ServeMux, s *Service) {
	mux.HandleFunc("GET /api/v2/setup/presets", api.Handle(func(*http.Request) (any, error) {
		cur, err := s.Store.Current()
		if err != nil {
			return nil, err
		}
		active, _ := cur.Lookup("setup", "preset").(string)
		items := []presetItem{}
		for _, p := range s.List() {
			repos, err := s.RepoStates(p)
			if err != nil {
				return nil, err
			}
			items = append(items, presetItem{
				ID: p.ID, Label: p.Label, Description: p.Description, Hints: p.Hints, Applied: active != "" && p.ID == active,
				Checks: orEmpty(p.Checks), Extensions: orEmpty(p.Extensions), Repos: repos,
			})
		}
		var activeOut any
		if cur.Lookup("setup", "preset") != nil {
			if active == "" { // `active: slug.nullable()` — an empty stored id misses the schema
				return nil, &api.Error{Code: api.CodeInternal, Message: "response failed its declared schema",
					Details: []settings.Issue{{Path: "active", Message: "Too small: expected string to have >=1 characters"}}}
			}
			activeOut = active
		}
		return map[string]any{"items": items, "active": activeOut}, nil
	}))

	mux.HandleFunc("POST /api/v2/setup/presets/{id}/apply", api.Handle(func(r *http.Request) (any, error) {
		id, err := pathSlug(r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		if s.Get(id) == nil {
			return nil, api.NotFound("preset " + id)
		}
		next, err := s.Apply(id)
		if err != nil {
			return nil, err
		}
		return settings.Response(next)
	}))

	mux.HandleFunc("POST /api/v2/setup/presets/{id}/repos", api.Handle(func(r *http.Request) (any, error) {
		name, path, err := repoBody(r)
		if err != nil {
			return nil, err
		}
		id, err := pathSlug(r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		p := s.Get(id)
		if p == nil {
			return nil, api.NotFound("preset " + id)
		}
		repo, err := s.SetupRepo(*p, name, path)
		if err != nil {
			// A clone that failed (no SSH key, no network) and a path that is not a checkout are the
			// caller's situation, not a server fault: a message the row can print.
			return nil, api.Invalid(err.Error(), nil)
		}
		return repo, nil
	}))
}

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// pathSlug: a non-numeric path id, trimmed; blank is a 400.
func pathSlug(raw string) (string, error) {
	id := strings.TrimSpace(raw)
	if id == "" {
		return "", api.Invalid("missing preset id", nil)
	}
	return id, nil
}

// repoBody validates setupPresetRepoBody: {name: string (min 1), path?: string (min 1) | null}.
func repoBody(r *http.Request) (name, path string, err error) {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return "", "", api.Invalid("request body could not be read", nil)
	}
	var body map[string]any
	if strings.TrimSpace(string(b)) == "" {
		body = map[string]any{}
	} else if json.Unmarshal(b, &body) != nil {
		var any any
		if json.Unmarshal(b, &any) != nil {
			return "", "", api.Invalid("request body is not valid JSON", nil)
		}
		return "", "", invalid(settings.Issue{Path: "", Message: "Invalid input: expected object, received " + kind(any)})
	}
	var issues []settings.Issue
	check := func(k string, v any, present, optional bool) string {
		switch x := v.(type) {
		case string:
			if x == "" {
				issues = append(issues, settings.Issue{Path: k, Message: "Too small: expected string to have >=1 characters"})
			}
			return x
		case nil:
			if optional && present { // nullish
				return ""
			}
		}
		if !present && optional {
			return ""
		}
		got := kind(v)
		if !present {
			got = "undefined"
		}
		issues = append(issues, settings.Issue{Path: k, Message: "Invalid input: expected string, received " + got})
		return ""
	}
	nv, hasName := body["name"]
	pv, hasPath := body["path"]
	name = check("name", nv, hasName, false)
	path = check("path", pv, hasPath, true)
	if issues != nil {
		return "", "", invalid(issues...)
	}
	return name, path, nil
}

func invalid(issues ...settings.Issue) error {
	return api.Invalid("request body failed validation", issues)
}

func kind(v any) string {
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
