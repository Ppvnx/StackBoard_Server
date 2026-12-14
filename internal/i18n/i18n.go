// Package i18n is the bundled `language` extension: the client's UI strings in the language its card
// picks, keyed by their English text. Nothing ships pre-translated — a string a client meets that is
// not cached yet is translated ONCE by the board's one-shot model and kept in i18n_string, so a new
// screen needs no table edit in any repo, and a language is one more option on the card.
package i18n

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/oneshot"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

type language struct {
	code, name string // the client keys on code; the model reads name
	rtl        bool
}

// languages maps the card's option (stored as written, in its own script) to the language.
var languages = map[string]language{
	"English":  {"en", "English", false},
	"中文（简体）":   {"zh", "Simplified Chinese (Mandarin)", false},
	"हिन्दी":   {"hi", "Hindi", false},
	"Español":  {"es", "Spanish", false},
	"العربية":  {"ar", "Modern Standard Arabic", true},
	"Français": {"fr", "French", false},
}

// Catalog is i18nCatalog on the wire.
type Catalog struct {
	Locale  string            `json:"locale"`
	RTL     bool              `json:"rtl"`
	Strings map[string]string `json:"strings"`
}

type Service struct {
	DB       *sql.DB
	Settings func() settings.Settings
	Enabled  func() bool // the route gate; nil = always on
	// Translate is the model call (system, user → text); nil = oneshot_easy, logged as ext:language:translate.
	Translate func(ctx context.Context, system, user string) (string, error)
}

const ddl = `CREATE TABLE IF NOT EXISTS i18n_string (
  locale TEXT NOT NULL,
  source TEXT NOT NULL,
  text TEXT NOT NULL,
  PRIMARY KEY (locale, source)
)`

func (s *Service) lang() language {
	name := "English"
	if s.Settings != nil {
		if v, ok := s.Settings().Lookup("extensions", "config", "language", "language").(string); ok && v != "" {
			name = v
		}
	}
	if l, ok := languages[name]; ok {
		return l
	}
	return languages["English"]
}

// Read is the whole cached catalog for the card's language — empty for English.
func (s *Service) Read(ctx context.Context) (Catalog, error) {
	l := s.lang()
	c := Catalog{Locale: l.code, RTL: l.rtl, Strings: map[string]string{}}
	if l.code == "en" {
		return c, nil
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT source, text FROM i18n_string WHERE locale = ?`, l.code)
	if err != nil {
		return c, err
	}
	defer rows.Close()
	for rows.Next() {
		var src, text string
		if err := rows.Scan(&src, &text); err != nil {
			return c, err
		}
		c.Strings[src] = text
	}
	return c, rows.Err()
}

// Fill answers sources in the card's language, translating (and keeping) the ones not cached. A
// failed model call answers what was cached: a miss stays English, never an error the client shows.
func (s *Service) Fill(ctx context.Context, sources []string) (Catalog, error) {
	all, err := s.Read(ctx)
	if err != nil || all.Locale == "en" {
		return all, err
	}
	out := Catalog{Locale: all.Locale, RTL: all.RTL, Strings: map[string]string{}}
	var miss []string
	for _, src := range sources {
		if t, ok := all.Strings[src]; ok {
			out.Strings[src] = t
		} else if strings.TrimSpace(src) != "" && !slices.Contains(miss, src) {
			miss = append(miss, src)
		}
	}
	if len(miss) == 0 {
		return out, nil
	}
	got := s.translate(ctx, s.lang(), miss)
	for src, t := range got {
		// ponytail: no lock — two windows asking for one string both translate it, the last write wins.
		if _, err := s.DB.ExecContext(ctx, `INSERT OR REPLACE INTO i18n_string (locale, source, text) VALUES (?, ?, ?)`,
			out.Locale, src, t); err != nil {
			return out, err
		}
		out.Strings[src] = t
	}
	return out, nil
}

var placeholder = regexp.MustCompile(`\{\w+\}`)

func (s *Service) translate(ctx context.Context, l language, miss []string) map[string]string {
	in := map[string]string{}
	for i, src := range miss {
		in[strconv.Itoa(i)] = src
	}
	user, _ := json.Marshal(in)
	system := "You translate the user-interface strings of StackBoard, a desktop Kanban board that runs a fleet of " +
		"AI coding agents (tasks, sessions, pull requests, repos, prompts). Translate every value of the JSON " +
		"object into " + l.name + ". Each one labels a button, menu item, tab, column, field or short message: " +
		"keep it as short as the English and use the usual software wording. Keep every {placeholder} exactly " +
		"as written, and leave product names (StackBoard, Claude, Codex, GitHub, Slack, Jira, Gmail, MCP), " +
		"keyboard shortcuts, file paths, code and Markdown syntax unchanged. Answer with ONLY the JSON object, " +
		"same keys, the translations as values."
	call := s.Translate
	if call == nil {
		call = func(ctx context.Context, system, user string) (string, error) {
			return oneshot.Call(ctx, "oneshot_easy", user, oneshot.Opts{AgentID: "ext:language:translate",
				System: system, MaxTokens: 8192, Timeout: 2 * time.Minute})
		}
	}
	text, err := call(ctx, system, string(user))
	if err != nil {
		return nil
	}
	var res map[string]string
	if i, j := strings.Index(text, "{"), strings.LastIndex(text, "}"); i < 0 || j < i ||
		json.Unmarshal([]byte(text[i:j+1]), &res) != nil {
		return nil
	}
	got := map[string]string{}
	for k, src := range in {
		t := strings.TrimSpace(res[k])
		// A translation that lost or invented a {placeholder} would print the wrong value: keep English.
		if t != "" && slices.Equal(sorted(placeholder.FindAllString(t, -1)), sorted(placeholder.FindAllString(src, -1))) {
			got[src] = t
		}
	}
	return got
}

func sorted(s []string) []string { slices.Sort(s); return s }

// Register creates the cache table and mounts GET/POST /api/v2/i18n.
func Register(mux *http.ServeMux, s *Service) error {
	if _, err := s.DB.Exec(ddl); err != nil {
		return err
	}
	gate := func(r *http.Request) error {
		if s.Enabled != nil && !s.Enabled() {
			return api.NotFound(r.URL.Path)
		}
		return nil
	}
	mux.HandleFunc("GET /api/v2/i18n", api.Handle(func(r *http.Request) (any, error) {
		if err := gate(r); err != nil {
			return nil, err
		}
		return s.Read(r.Context())
	}))
	mux.HandleFunc("POST /api/v2/i18n", api.Handle(func(r *http.Request) (any, error) {
		if err := gate(r); err != nil {
			return nil, err
		}
		var body struct {
			Strings []string `json:"strings"`
		}
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		return s.Fill(r.Context(), body.Strings)
	}))
	return nil
}
