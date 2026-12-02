package usage

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// Pins what test/codex-usage.test.mjs reads off the TS source: the /wham/usage window fields
// (limit_window_seconds, an epoch reset_at), the nested rate_limit unwrapped from the root candidate,
// and the plan type carried up.
func TestNormalizeCodexWham(t *testing.T) {
	v, _ := settings.Parse([]byte(`{"plan_type":"plus","email":"codex@example.invalid",
	  "rate_limit":{"allowed":true,"primary_window":{"used_percent":12,"limit_window_seconds":18000,"reset_at":1796000000},
	                "secondary_window":{"used_percent":40,"limit_window_seconds":604800,"reset_at":1796500000000}},
	  "credits":{"has_credits":true,"unlimited":false,"balance":3.5},
	  "code_review_rate_limit":{"primary_window":{"used_percent":0,"limit_window_seconds":604800}},
	  "rate_limits_by_limit_id":{"codex_other":{"primary":{"used_percent":5,"window_minutes":60}}},
	  "usage":{"summary":{"lifetime_tokens":10,"longest_running_turn_sec":2},"daily_usage_buckets":[{"start_date":"2026-11-20","tokens":7},{"start_date":"bad","tokens":1}]}}`))
	c := NormalizeCodex("fallback", v.(*settings.Obj), nil)
	if *c.Label != "codex@example.invalid" || *c.PlanType != "plus" || c.Summary.LongestRunningTurnMs != 2000 || len(c.DailyBuckets) != 1 {
		t.Fatalf("%+v", c)
	}
	if len(c.RateLimits) != 3 {
		t.Fatalf("%+v", c.RateLimits)
	}
	other, codex, review := c.RateLimits[0], c.RateLimits[1], c.RateLimits[2]
	if other.ID != "codex_other" || other.Label != "Other" || *other.Primary.WindowDurationMins != 60 {
		t.Fatalf("%+v", other)
	}
	if codex.ID != "codex" || *codex.Primary.WindowDurationMins != 300 || *codex.Primary.ResetsAt != 1796000000000 ||
		*codex.Secondary.ResetsAt != 1796500000000 || *codex.Credits.Balance != 3.5 || *codex.PlanType != "plus" {
		t.Fatalf("%+v", codex)
	}
	if review.Label != "Code review" || review.Primary == nil {
		t.Fatalf("%+v", review)
	}
}

func TestCodexCostTracking(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	now := time.Now()
	ts := now.Add(-time.Minute).UTC().Format(time.RFC3339Nano)
	dir := filepath.Join(home, "sessions", "2026", "12")
	_ = os.MkdirAll(dir, 0o755)
	lines := []map[string]any{
		{"type": "turn_context", "payload": map[string]any{"model": "gpt-5.4-mini-2026"}},
		{"type": "event_msg", "timestamp": ts, "payload": map[string]any{"type": "token_count", "info": map[string]any{
			"model_context_window": 400000, "last_token_usage": map[string]any{"input_tokens": 1000, "cached_input_tokens": 400, "output_tokens": 100}}}},
		{"type": "turn_context", "payload": map[string]any{"model": "gpt-5.5"}},
		{"type": "event_msg", "timestamp": ts, "payload": map[string]any{"type": "token_count", "info": map[string]any{
			"total_token_usage": map[string]any{"total_tokens": 500}}}},
	}
	var body []byte
	for _, l := range lines {
		b, _ := json.Marshal(l)
		body = append(append(body, b...), '\n')
	}
	_ = os.WriteFile(filepath.Join(dir, "rollout-1.jsonl"), body, 0o644)
	s := &Service{}
	c := s.costTracking(costSettings{InputUSDPer1M: 5, CachedInputUSDPer1M: 0.5, OutputUSDPer1M: 30}, now)
	if c == nil || c.ScannedFiles != 1 || len(c.Windows) != 3 {
		t.Fatalf("%+v", c)
	}
	today := c.Windows[0]
	if today.Totals.Turns != 2 || len(today.Models) != 2 {
		t.Fatalf("%+v", today)
	}
	// gpt-5.5 at its long-context rate (the window carried over: 400k ≥ 200k); uncategorized tokens are
	// input AND uncategorized, both priced at input — as TS prices them.
	if m := today.Models[0]; m.Model != "gpt-5.5" || m.Rates.Context != "long" || m.CostUSD != 2*500*10/1e6 {
		t.Fatalf("%+v", m)
	}
	// "gpt-5.4-mini-2026" is no exact key: the FIRST key it extends wins (gpt-5.4), not the longest — as TS.
	if m := today.Models[1]; m.Model != "gpt-5.4" || m.CostUSD != (600*5+400*0.5+100*22.5)/1e6 {
		t.Fatalf("%+v", m)
	}
}

// A 401 has Codex refresh its own login (never the host: the refresh token is single-use), then the
// usage read retries once with the access token Codex wrote back.
func TestCodexRefreshesOnExpiredToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("authorization") != "Bearer fresh" {
			w.WriteHeader(401)
			return
		}
		_, _ = w.Write([]byte(`{"plan_type":"plus","rate_limit":{"primary_window":{"used_percent":7,"limit_window_seconds":18000}}}`))
	}))
	defer srv.Close()
	old := CodexBaseURL
	CodexBaseURL = srv.URL
	defer func() { CodexBaseURL = old }()
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	auth := filepath.Join(home, "auth.json")
	write := func(tok string) {
		_ = os.WriteFile(auth, []byte(`{"auth_mode":"chatgpt","tokens":{"access_token":"`+tok+`","account_id":"acct"}}`), 0o600)
	}
	write("stale")
	refreshes := 0
	prev := CodexRefresh
	CodexRefresh = func(context.Context) error { refreshes++; write("fresh"); return nil }
	defer func() { CodexRefresh = prev }()
	p := filepath.Join(home, "settings.json")
	_ = os.WriteFile(p, []byte(`{}`), 0o600)
	st, _ := settings.Open(p, settings.Options{})
	s := &Service{}
	c := s.codexUsage(context.Background(), st.Get(), view{})
	if c == nil || !c.Available || refreshes != 1 || len(c.RateLimits) != 1 || c.RateLimits[0].Primary.UsedPercent != 7 {
		t.Fatalf("refreshes=%d %+v", refreshes, c)
	}
	// A refresh that fails (a dead login) surfaces the 401's reason.
	write("stale")
	s = &Service{}
	CodexRefresh = func(context.Context) error { refreshes++; return errors.New("refresh token revoked") }
	c = s.codexUsage(context.Background(), st.Get(), view{})
	if c == nil || c.Available || c.Reason == nil || *c.Reason != errCodexExpired.Error() || refreshes != 2 {
		t.Fatalf("refreshes=%d %+v", refreshes, c)
	}
}
