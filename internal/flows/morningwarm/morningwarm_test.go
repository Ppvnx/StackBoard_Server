package morningwarm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

func TestCronRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		at string
		wd bool
	}{{"07:00", true}, {"12:05", false}, {"23:59", true}} {
		c, err := cronFromLocal(tc.at, tc.wd)
		if err != nil {
			t.Fatal(err)
		}
		got, wd, ok := localFromCron(c)
		if !ok || got != tc.at || wd != tc.wd {
			t.Fatalf("%s → %s → %s %v", tc.at, c, got, wd)
		}
	}
	if _, err := cronFromLocal("25:00", true); err == nil {
		t.Fatal("bad time")
	}
	if _, _, ok := localFromCron("*/5 * * * *"); ok {
		t.Fatal("a fancier cron is not a daily time")
	}
}

func TestFetchErrorsBecomeRows(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/code/triggers/good" {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "good", "name": "Morning Warm", "enabled": true, "cron_expression": "0 7 * * 1-5",
				"job_config": map[string]any{"ccr": map[string]any{"events": []any{map[string]any{"data": map[string]any{"message": map[string]any{"content": "hi"}}}}}}})
			return
		}
		w.WriteHeader(404)
		_, _ = w.Write([]byte("gone"))
	}))
	defer srv.Close()
	dir := t.TempDir()
	sp := filepath.Join(dir, "settings.json")
	_ = os.WriteFile(sp, []byte(`{"morning_warm":{"trigger_ids":["good"," bad "]}}`), 0o600)
	st, _ := settings.Open(sp, settings.Options{})
	s := &Service{Settings: st.Get, BaseURL: srv.URL, Credentials: func(context.Context) (string, string) { return "t", "o" }}
	rows := s.Routines(context.Background())
	if len(rows) != 2 || rows[0].Prompt != "hi" || !rows[0].Enabled || rows[1].Error != "trigger API 404: gone" || rows[1].TriggerID != "bad" {
		t.Fatalf("%+v", rows)
	}
	s.Credentials = func(context.Context) (string, string) { return "", "" }
	if rows := s.Routines(context.Background()); rows[0].Error == "" {
		t.Fatal("no login is a row error")
	}
}
