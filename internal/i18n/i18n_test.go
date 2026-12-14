package i18n

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

func service(t *testing.T, lang string, translate func(ctx context.Context, system, user string) (string, error)) *Service {
	t.Helper()
	dir := t.TempDir()
	d, err := db.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	sp := filepath.Join(dir, "settings.json")
	doc, _ := json.Marshal(map[string]any{"extensions": map[string]any{"config": map[string]any{"language": map[string]any{"language": lang}}}})
	if err := os.WriteFile(sp, doc, 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := settings.Open(sp, settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{DB: d, Settings: st.Get, Translate: translate}
	if err := Register(http.NewServeMux(), s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestFillTranslatesOnceAndKeeps(t *testing.T) {
	calls := 0
	s := service(t, "Français", func(_ context.Context, system, user string) (string, error) {
		calls++
		if !strings.Contains(system, "French") {
			t.Errorf("system prompt names no French: %q", system)
		}
		var in map[string]string
		_ = json.Unmarshal([]byte(user), &in)
		out := map[string]string{}
		for k, v := range in {
			switch v {
			case "Board":
				out[k] = "Tableau"
			case "Delete {n} tasks?":
				out[k] = "Supprimer {n} tâches ?"
			case "Open {name}":
				out[k] = "Ouvrir {nom}" // a mangled placeholder: must stay English
			}
		}
		b, _ := json.Marshal(out)
		return "Here you go:\n" + string(b), nil
	})
	ctx := context.Background()
	got, err := s.Fill(ctx, []string{"Board", "Delete {n} tasks?", "Open {name}", "Board", " "})
	if err != nil {
		t.Fatal(err)
	}
	if got.Locale != "fr" || got.RTL {
		t.Fatalf("locale %q rtl %v", got.Locale, got.RTL)
	}
	want := map[string]string{"Board": "Tableau", "Delete {n} tasks?": "Supprimer {n} tâches ?"}
	if len(got.Strings) != len(want) || got.Strings["Board"] != want["Board"] || got.Strings["Delete {n} tasks?"] != want["Delete {n} tasks?"] {
		t.Fatalf("got %v, want %v", got.Strings, want)
	}
	// Cached: a second ask for the same strings makes no call, and Read has them all.
	if _, err := s.Fill(ctx, []string{"Board", "Delete {n} tasks?"}); err != nil || calls != 1 {
		t.Fatalf("calls %d err %v", calls, err)
	}
	all, _ := s.Read(ctx)
	if len(all.Strings) != 2 {
		t.Fatalf("read %v", all.Strings)
	}
}

func TestEnglishAndRTL(t *testing.T) {
	s := service(t, "English", func(context.Context, string, string) (string, error) {
		t.Fatal("English never calls the model")
		return "", nil
	})
	if got, _ := s.Fill(context.Background(), []string{"Board"}); got.Locale != "en" || len(got.Strings) != 0 {
		t.Fatalf("got %+v", got)
	}
	ar := service(t, "العربية", func(context.Context, string, string) (string, error) { return "not json", nil })
	got, err := ar.Fill(context.Background(), []string{"Board"})
	if err != nil || got.Locale != "ar" || !got.RTL || len(got.Strings) != 0 {
		t.Fatalf("a model answer that is not JSON keeps English: %+v %v", got, err)
	}
}
