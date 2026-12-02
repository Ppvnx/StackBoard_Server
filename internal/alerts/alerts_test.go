package alerts

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/actionitems"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/grafana"
	"github.com/Ppvnx/StackBoard_Server/internal/notify"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

const started = "2026-11-30T10:00:00Z"

const brief = "[critical] HighCPU — CPU over 90% for 5m\n" +
	"Source: Grafana · firing since 2026-11-30T10:00:00.000Z\n" +
	"Labels: instance=api-1\n" +
	"runbook_url: https://runbooks.invalid/cpu\n" +
	"Link: https://grafana.invalid/alerting/grafana/u1/view"

const firing = `[
 {"fingerprint":"f1","labels":{"alertname":"HighCPU","severity":"critical","instance":"api-1","__alert_rule_uid__":"u1"},
  "annotations":{"summary":"CPU over 90% for 5m","runbook_url":"https://runbooks.invalid/cpu","__orgId__":"1"},
  "startsAt":"` + started + `","generatorURL":"https://grafana.invalid/alerting/grafana/u1/view"},
 {"labels":{"alertname":"no fingerprint"}},
 {"fingerprint":"hb","labels":{"alertname":"Watchdog","heartbeat":"true"},"startsAt":"` + started + `"}]`

// Mirrors test/api-v2/alerts.test.mjs against a fake Grafana behind a fake SSO gate.
func TestAlertsGrafanaHistoryWatch(t *testing.T) {
	ctx := context.Background()
	served, token, cookie := firing, "glsa_good", "gate_sso=signed"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() != "/api/alertmanager/grafana/api/v2/alerts?active=true&silenced=false&inhibited=false" {
			t.Errorf("path %s", r.URL.RequestURI())
		}
		if r.Header.Get("cookie") != "gate_sso=signed" {
			http.Redirect(w, r, "https://sso.invalid/start", http.StatusFound)
			return
		}
		if r.Header.Get("authorization") != "Bearer glsa_good" {
			w.WriteHeader(401)
			return
		}
		_, _ = w.Write([]byte(served))
	}))
	defer srv.Close()

	dir := t.TempDir()
	d, err := db.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	sp := filepath.Join(dir, "settings.json")
	write := func() {
		cfg := map[string]any{"extensions": map[string]any{"config": map[string]any{"grafana": map[string]any{
			"url": srv.URL + "/", "token": token, "cookie": cookie, "ignore": "heartbeat=true"}}}}
		b, _ := json.Marshal(cfg)
		_ = os.WriteFile(sp, b, 0o600)
		time.Sleep(10 * time.Millisecond) // the settings cache keys on mtime
	}
	write()
	st, _ := settings.Open(sp, settings.Options{})
	b := bus.New()
	hub := &notify.Service{DB: d, Bus: b, Settings: st.Get}
	notify.Use(hub)
	defer notify.Use(nil)
	items := &actionitems.Service{DB: d, Settings: st.Get, Tasks: &tasks.Service{DB: d, Bus: b, Settings: st}, Notify: hub}
	s := &Service{DB: d, Settings: st.Get, Grafana: &grafana.Client{Settings: st.Get}, Items: items}

	l, err := s.List(ctx)
	if err != nil || len(l.Sources) != 1 || l.Sources[0].Error != nil || len(l.Items) != 1 {
		t.Fatalf("%+v %v", l, err)
	}
	a := l.Items[0]
	got, _ := json.Marshal(a)
	want := `{"source":"grafana","id":"f1","title":"HighCPU","severity":"critical","summary":"CPU over 90% for 5m",` +
		`"labels":{"alertname":"HighCPU","severity":"critical","instance":"api-1"},` +
		`"annotations":{"summary":"CPU over 90% for 5m","runbook_url":"https://runbooks.invalid/cpu"},` +
		`"started_at":1796032800000,"url":"https://grafana.invalid/alerting/grafana/u1/view","brief":` + mustJSON(brief) + `}`
	if string(got) != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}

	lapsedRows := func() int {
		var n int
		_ = d.QueryRow(`SELECT COUNT(*) FROM notification WHERE read_at IS NULL AND title LIKE 'Grafana''s sign-in has lapsed%'`).Scan(&n)
		return n
	}
	cookie = "gate_sso=expired"
	write()
	for range 2 {
		l, _ = s.List(ctx)
		if l.Sources[0].Error == nil || !strings.Contains(*l.Sources[0].Error, "sign-in page — press Sign in on the Grafana card again") {
			t.Fatalf("%+v", l.Sources)
		}
	}
	if lapsedRows() != 1 {
		t.Fatalf("one standing row, got %d", lapsedRows())
	}
	if len(l.History) != 0 {
		t.Fatal("a failed read ends nothing")
	}
	cookie, token = "gate_sso=signed", "glsa_bad"
	write()
	if l, _ = s.List(ctx); !strings.Contains(*l.Sources[0].Error, "answered 401 — press Sign in") {
		t.Fatal(*l.Sources[0].Error)
	}
	token = "glsa_good"
	write()
	_, _ = s.List(ctx)
	if lapsedRows() != 0 {
		t.Fatal("a good read clears the standing fault")
	}
	served = "[]"
	if l, _ = s.List(ctx); len(l.History) != 1 || l.History[0].Alert.Brief != brief {
		t.Fatalf("ended on the first good read it is gone from: %+v", l.History)
	}
	served = firing
	if l, _ = s.List(ctx); len(l.History) != 0 {
		t.Fatal("listed again = firing again")
	}

	var logs []string
	for range 2 {
		if err := s.Watch(ctx, func(m string) { logs = append(logs, m) }); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	_ = d.QueryRow(`SELECT COUNT(*) FROM action_item WHERE source = 'extension' AND source_ref = 'grafana:alert:f1:1796032800000' AND kind = 'task'`).Scan(&n)
	if n != 1 {
		t.Fatalf("one item per episode, got %d", n)
	}
	_ = d.QueryRow(`SELECT COUNT(*) FROM notification WHERE title = 'Alert firing: HighCPU — CPU over 90% for 5m'`).Scan(&n)
	if n != 1 {
		t.Fatalf("one notification per episode, got %d", n)
	}
	if logs[len(logs)-1] != "1 firing across 1 source(s); 0 new" {
		t.Fatal(logs)
	}
}

func TestCoerce(t *testing.T) {
	v, _ := settings.Parse([]byte(`[{"id":42,"labels":{"a":"x","n":1},"started_at":1.6},{"title":"no id"},"junk"]`))
	src := Source{ID: "ext", Name: "Ext"}
	var out []*Alert
	for _, r := range v.([]any) {
		if a := coerce(r, src); a != nil {
			out = append(out, a)
		}
	}
	if len(out) != 1 || out[0].ID != "42" || out[0].Title != "Alert" || *out[0].StartedAt != 2 || out[0].Labels.Len() != 1 {
		t.Fatalf("%+v", out)
	}
}

func mustJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
