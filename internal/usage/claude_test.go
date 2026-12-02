package usage

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

func TestParseClaudeUsage(t *testing.T) {
	body := `{"five_hour":null,"seven_day":{"utilization":40,"resets_at":"2026-12-05T10:00:00.5+00:00"},
	 "seven_day_opus":{"utilization":0,"resets_at":null},"seven_day_sonnet":{"utilization":3,"resets_at":null},
	 "seven_day_fable_x":{"utilization":55,"resets_at":null},"seven_day_low":{"utilization":10},
	 "limits":[{"kind":"weekly_scoped","percent":12,"resets_at":"2026-12-05T10:00:00Z","scope":{"model":{"display_name":"Fable 5"}}},
	           {"kind":"weekly_scoped","percent":0,"scope":{"model":{"display_name":"Idle"}}}]}`
	bs, err := ParseClaudeUsage([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, b := range bs {
		ids = append(ids, b.ID+"="+b.Label)
	}
	want := "session=Current session|weekly=Weekly · all models|weekly_sonnet=Weekly · Sonnet|weekly_fable_x=Weekly · Fable X|weekly_fable_5=Weekly · Fable 5"
	if got := strings.Join(ids, "|"); got != want {
		t.Fatalf("\n got %s\nwant %s", got, want)
	}
	if bs[1].ResetsAt == nil || *bs[1].ResetsAt != time.Date(2026, 12, 5, 10, 0, 0, 500e6, time.UTC).UnixMilli() {
		t.Fatal("resets_at → epoch ms")
	}
}

// Mirrors test/usage-rate-limit.test.mjs: retry-after honoured, a throttled token not called again
// until it is up, the last good buckets served rather than a blank seat.
func TestSeatBackoffAndStaleGood(t *testing.T) {
	var calls atomic.Int32
	status := 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/oauth/profile" {
			_, _ = w.Write([]byte(`{"account":{"email":"seat@example.invalid","has_claude_max":true}}`))
			return
		}
		calls.Add(1)
		if r.Header.Get("User-Agent") != "claude-code/2.1.259" || r.Header.Get("anthropic-beta") != "oauth-2025-04-20" {
			t.Errorf("headers %v", r.Header)
		}
		if status != 200 {
			w.Header().Set("retry-after", "3260")
			w.WriteHeader(status)
			return
		}
		_, _ = w.Write([]byte(`{"five_hour":{"utilization":97,"resets_at":"2026-12-05T10:00:00Z"},"seven_day":{"utilization":20,"resets_at":"2026-12-09T10:00:00Z"}}`))
	}))
	defer srv.Close()
	AnthropicBase = srv.URL
	s := &Service{}
	ctx := context.Background()
	if r := s.usage(ctx, "tok"); !r.available || r.buckets[0].Utilization != 97 {
		t.Fatal(r)
	}
	// A fresh entry is cached: no second call.
	s.usage(ctx, "tok")
	if calls.Load() != 1 {
		t.Fatal(calls.Load())
	}
	// Expire it, throttle the endpoint: the last good buckets stand in, and the retry-after is honoured.
	status = 429
	s.seats.mu.Lock()
	e := s.seats.usage["tok"]
	e.expires = 0
	s.seats.usage["tok"] = e
	s.seats.mu.Unlock()
	if r := s.usage(ctx, "tok"); !r.available || r.buckets[0].Utilization != 97 {
		t.Fatal("stale-but-good, not blank", r)
	}
	s.seats.mu.Lock()
	ttl := s.seats.usage["tok"].expires - now()
	s.seats.mu.Unlock()
	if ttl < 3200_000 || ttl > 3260_000 {
		t.Fatalf("the full retry-after: %d ms", ttl)
	}
	s.usage(ctx, "tok")
	if calls.Load() != 2 {
		t.Fatal("a throttled token is not called again until retry-after is up")
	}
	// A token with no good history surfaces the failure (and is dropped from the final seats).
	if r := s.usage(ctx, "other"); r.available || r.reason != "HTTP 429" {
		t.Fatal(r)
	}
}

func TestRouteShapeAndSeatUsage(t *testing.T) {
	var failUsage atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/oauth/profile" {
			_, _ = w.Write([]byte(`{"account":{"email":"p@example.invalid"}}`))
			return
		}
		if failUsage.Load() {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"five_hour":{"utilization":96,"resets_at":"2099-12-05T10:00:00Z"}}`))
	}))
	defer srv.Close()
	AnthropicBase = srv.URL
	dir := t.TempDir()
	// Isolated from this machine: no credentials file, no keychain item, no agy/codex/gcloud binary.
	t.Setenv("HOME", dir)
	t.Setenv("USER", "sb-test-nobody")
	t.Setenv("PATH", dir)
	t.Setenv("CODEX_HOME", dir)
	t.Setenv("STACKBOARD_DB", filepath.Join(dir, "db.sqlite"))
	p := filepath.Join(dir, "settings.json")
	_ = os.WriteFile(p, []byte(`{"extensions":{"disabled":["claude"]},"providers":[{"id":"sub","label":"Sub","type":"claude-code","env":{"CLAUDE_CODE_OAUTH_TOKEN":"t1"}}]}`), 0o600)
	st, _ := settings.Open(p, settings.Options{})
	b := bus.New()
	var changed atomic.Int32
	b.On(bus.UsageChanged, func(any) { changed.Add(1) })
	s := &Service{Settings: st.Get, Bus: b}
	mux := http.NewServeMux()
	Register(mux, s)
	get := func(q string) map[string]any {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v2/status/usage"+q, nil))
		var m map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		return m
	}
	m := get("")
	keys := []string{}
	for k := range m {
		keys = append(keys, k)
	}
	if len(keys) != 10 || m["snapshot_at"] == nil || m["colab"] != nil || m["claude_platform"] != nil || m["codex"] != nil {
		t.Fatalf("%v", m)
	}
	if seats := m["seats"].([]any); len(seats) != 0 {
		t.Fatal("the claude harness off reads no seat", seats)
	}
	get("")
	if changed.Load() != 1 {
		t.Fatal("a plain read serves the snapshot")
	}
	// sub2 is the SAME account (one email) behind another token: collapsed into provider:sub's row.
	_ = os.WriteFile(p, []byte(`{"providers":[{"id":"sub","label":"Sub","type":"claude-code","env":{"CLAUDE_CODE_OAUTH_TOKEN":"t1"}},{"id":"sub2","label":"Sub2","type":"claude-code","env":{"CLAUDE_CODE_OAUTH_TOKEN":"t2"}}]}`), 0o600)
	time.Sleep(20 * time.Millisecond)
	m = get("?refresh=1")
	seats := m["seats"].([]any)
	if len(seats) != 1 || seats[0].(map[string]any)["id"] != "provider:sub" || seats[0].(map[string]any)["label"] != "Sub (p@example.invalid)" {
		t.Fatal(seats)
	}
	s.Install()
	defer agents.SetSeatUsage(nil)
	if u, ok := s.SeatUsage("provider:sub"); !ok || u["session"] != 96 {
		t.Fatal(u, ok)
	}
	if u, ok := s.SeatUsage("provider:sub2"); !ok || u["session"] != 96 {
		t.Fatal("a collapsed seat answers for the id folded into it — else the waterfall reads it as unknown", u, ok)
	}
	if _, ok := s.SeatUsage("default"); ok {
		t.Fatal("an unread seat is ignorance")
	}
	// A bounce (fresh Service, empty caches) whose first read 429s still knows the seat is full — else
	// every waterfall flips back onto it and each live terminal asks to switch.
	failUsage.Store(true)
	s2 := &Service{Settings: st.Get, Bus: b}
	s2.Refresh(context.Background(), true)
	if u, ok := s2.SeatUsage("provider:sub"); !ok || u["session"] != 96 {
		t.Fatal("a restart keeps the last good reading", u, ok)
	}
}

// Morning Warm's routines carry the login's organization (readOrganizationUuid): read from
// ~/.claude.json, "" when the file or the field is missing — never an error.
func TestReadOrganizationUUID(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if got := ReadOrganizationUUID(); got != "" {
		t.Fatalf("no file: got %q", got)
	}
	write := func(s string) {
		if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"oauthAccount":{"organizationUuid":"org-123","emailAddress":"x"}}`)
	if got := ReadOrganizationUUID(); got != "org-123" {
		t.Fatalf("got %q", got)
	}
	write(`{"numStartups":3}`)
	if got := ReadOrganizationUUID(); got != "" {
		t.Fatalf("no oauthAccount: got %q", got)
	}
	write(`not json`)
	if got := ReadOrganizationUUID(); got != "" {
		t.Fatalf("bad json: got %q", got)
	}
}
