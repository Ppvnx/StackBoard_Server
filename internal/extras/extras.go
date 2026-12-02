// Package extras is the Skills/Plugins side of the host: the curated starter catalog
// (GET /api/v2/extras), the one-click clone of a Skill/Plugin repo (POST /api/v2/extras/installs) and
// the read-only view of what the user already has installed outside StackBoard
// (GET /api/v2/installed-tools). lib/extraCatalog.ts, lib/extras_install.ts, lib/installed_tools.ts.
package extras

import (
	"context"
	"database/sql"
	"net/http"
	"os"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
)

// Entry is one curated catalog suggestion: its repo is handed to the install flow.
type Entry struct {
	Repo        string   `json:"repo"`
	Label       string   `json:"label"`
	Description string   `json:"description"`
	Tags        []string `json:"tags,omitempty"`
}

// Catalog is EXTRA_CATALOG, by group. Suggestions only: any owner/repo or git URL installs.
var Catalog = struct {
	Skills  []Entry `json:"skills"`
	Plugins []Entry `json:"plugins"`
}{
	Skills: []Entry{
		{
			Repo:        "greensock/gsap-skills",
			Label:       "GSAP Animation",
			Description: "Official GreenSock skills — ScrollTrigger, timelines, React, performance patterns.",
			Tags:        []string{"animation", "gsap", "frontend", "web", "motion"},
		},
		{
			Repo:        "anthropics/skills",
			Label:       "Anthropic Agent Skills",
			Description: "Anthropic's official examples + document skills (PDF, DOCX, PPTX, XLSX).",
			Tags:        []string{"official", "documents", "pdf", "docx", "office", "examples"},
		},
	},
	Plugins: []Entry{
		{
			Repo:        "obra/superpowers",
			Label:       "Superpowers",
			Description: "Agentic dev methodology — enforced planning, TDD, and debugging discipline.",
			Tags:        []string{"workflow", "tdd", "planning", "methodology"},
		},
	},
}

// Register mounts the three routes. db is the board's database (installed-tools reads the repo
// registry).
func Register(mux *http.ServeMux, db *sql.DB) {
	mux.HandleFunc("GET /api/v2/extras", api.Handle(func(*http.Request) (any, error) { return Catalog, nil }))
	mux.HandleFunc("POST /api/v2/extras/installs", api.Handle(func(r *http.Request) (any, error) {
		var b struct{ Group, URL string }
		if err := api.ReadJSON(r, &b); err != nil {
			return nil, err
		}
		// A git failure is a 400: the caller named a repo that could not be cloned.
		res, err := Install(r.Context(), b.Group, api.JSTrim(b.URL))
		if err != nil {
			return nil, api.Invalid(err.Error(), nil)
		}
		return res, nil
	}))
	mux.HandleFunc("GET /api/v2/installed-tools", api.Handle(func(r *http.Request) (any, error) {
		repos, err := listRepos(r.Context(), db)
		if err != nil {
			return nil, err
		}
		return List(paths.Home(), repos), nil
	}))
}

// Repo is the slice of a registered repo installed-tools needs.
type Repo struct{ Name, Path string }

// listRepos is lib/repos.ts listRepos' order (name ASC) without its per-repo git spawn.
func listRepos(ctx context.Context, db *sql.DB) ([]Repo, error) {
	rows, err := db.QueryContext(ctx, "SELECT name, path FROM repo ORDER BY name ASC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Repo
	for rows.Next() {
		var r Repo
		if err := rows.Scan(&r.Name, &r.Path); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// sliceTail is JavaScript's s.slice(-n) (UTF-16 units; close enough for git's ASCII stderr).
func sliceTail(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[len(r)-n:])
}

// collapse is .trim().replace(/\s+/g, " ").
func collapse(s string) string { return strings.Join(strings.Fields(s), " ") }
