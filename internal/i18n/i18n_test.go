package i18n

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/extensions"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

func service(t *testing.T, lang string) *Service {
	t.Helper()
	sp := filepath.Join(t.TempDir(), "settings.json")
	doc, _ := json.Marshal(map[string]any{"extensions": map[string]any{"config": map[string]any{"language": map[string]any{"language": lang}}}})
	if err := os.WriteFile(sp, doc, 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := settings.Open(sp, settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return &Service{Settings: st.Get}
}

func TestEnglishIsEmptyAndArabicIsRTL(t *testing.T) {
	en, err := service(t, "English").Read()
	if err != nil || en.Locale != "en" || en.RTL || len(en.Strings) != 0 {
		t.Fatalf("English = %+v, %v; want an empty catalog", en, err)
	}
	ar, err := service(t, "العربية").Read()
	if err != nil || ar.Locale != "ar" || !ar.RTL || ar.Strings["Board"] == "" {
		t.Fatalf("Arabic = locale %q rtl %v %d strings, %v; want ar, rtl, Board translated", ar.Locale, ar.RTL, len(ar.Strings), err)
	}
}

// Every shipped file parses, and no translation lost or invented a {placeholder} — the client would
// print the wrong value, or a raw {name}.
func TestEveryLocaleKeepsItsPlaceholders(t *testing.T) {
	ph := regexp.MustCompile(`\{\w+\}`)
	set := func(s string) []string { m := ph.FindAllString(s, -1); slices.Sort(m); return slices.Compact(m) }
	for name, l := range languages {
		if l.code == "en" {
			continue
		}
		b, err := extensions.Locales.ReadFile("language/locales/" + l.code + ".json")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var m map[string]string
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatalf("%s: %v", l.code, err)
		}
		for en, tr := range m {
			if !slices.Equal(set(en), set(tr)) {
				t.Errorf("%s: %q → %q changes the placeholders", l.code, en, tr)
			}
		}
	}
}
