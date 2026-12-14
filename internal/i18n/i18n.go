// Package i18n is the bundled `language` extension: the client's UI strings in the language its card
// picks, keyed by their English text. The translations SHIP with the extension — one file per language
// in extensions/language/locales/, filled from Google Translate by the client repo's
// `flutter_client/tool/translate_ui.dart` — so serving one is a file read: no model, no network.
package i18n

import (
	"database/sql"
	"encoding/json"
	"net/http"

	"github.com/Ppvnx/StackBoard_Server/extensions"
	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

type language struct {
	code string // the locale file, and what the client keys on
	rtl  bool
}

// languages maps the card's option (stored as written, in its own script) to the language.
var languages = map[string]language{
	"English":  {"en", false},
	"中文（简体）":   {"zh", false},
	"हिन्दी":   {"hi", false},
	"Español":  {"es", false},
	"العربية":  {"ar", true},
	"Français": {"fr", false},
}

// Catalog is i18nCatalog on the wire.
type Catalog struct {
	Locale  string            `json:"locale"`
	RTL     bool              `json:"rtl"`
	Strings map[string]string `json:"strings"`
}

type Service struct {
	Settings func() settings.Settings
	Enabled  func() bool // the route gate; nil = always on
}

func (s *Service) lang() language {
	if s.Settings != nil {
		if v, ok := s.Settings().Lookup("extensions", "config", "language", "language").(string); ok {
			if l, ok := languages[v]; ok {
				return l
			}
		}
	}
	return languages["English"]
}

// Read is the card's language's whole catalog — empty for English.
func (s *Service) Read() (Catalog, error) {
	l := s.lang()
	c := Catalog{Locale: l.code, RTL: l.rtl, Strings: map[string]string{}}
	if l.code == "en" {
		return c, nil
	}
	// ponytail: parsed per request — a client asks once per language change.
	b, err := extensions.Locales.ReadFile("language/locales/" + l.code + ".json")
	if err != nil {
		return c, err
	}
	return c, json.Unmarshal(b, &c.Strings)
}

// Register mounts GET /api/v2/i18n. db drops the model-translated cache an earlier build kept.
func Register(mux *http.ServeMux, db *sql.DB, s *Service) error {
	if _, err := db.Exec(`DROP TABLE IF EXISTS i18n_string`); err != nil {
		return err
	}
	mux.HandleFunc("GET /api/v2/i18n", api.Handle(func(r *http.Request) (any, error) {
		if s.Enabled != nil && !s.Enabled() {
			return nil, api.NotFound(r.URL.Path)
		}
		return s.Read()
	}))
	return nil
}
