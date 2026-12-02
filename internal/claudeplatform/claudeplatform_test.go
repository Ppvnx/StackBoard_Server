package claudeplatform

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Mirrors test/claude-platform-cost.test.mjs.
func TestMonthSpendUSD(t *testing.T) {
	var last *http.Request
	status, body := 200, `{"data":[{"cost":{"amount":"41280.000000"}},{"cost":{"amount":"20.500000"}}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		last = r
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	CostURL = srv.URL + "/v1/organizations/analytics/cost"
	ctx := context.Background()
	at := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	usd, err := MonthSpendUSD(ctx, "sk-ant-admin-x", at, nil)
	if err != nil || math.Abs(usd-413.005) > 1e-9 {
		t.Fatal(usd, err)
	}
	if last.URL.RawQuery != "starting_at=2026-11-01T00:00:00.000Z" || last.Header.Get("x-api-key") != "sk-ant-admin-x" ||
		last.Header.Get("anthropic-beta") != "analytics-usage-cost-2026-08-24" {
		t.Fatal(last.URL, last.Header)
	}
	msg := "The Admin API requires an Admin API key or an organization-scoped API key."
	status, body = 401, `{"error":{"message":"`+msg+`"}}`
	if _, err := MonthSpendUSD(ctx, "k", at, nil); err == nil || err.Error() != msg {
		t.Fatal(err)
	}
	last = nil
	if usd, _ := MonthSpendUSD(ctx, "k", time.Date(2026, 12, 1, 0, 30, 0, 0, time.UTC), nil); usd != 0 || last != nil {
		t.Fatal("first hour is zero, unasked")
	}
	status, body = 200, `{"data":[],"data_refreshed_at":null}`
	if usd, _ := MonthSpendUSD(ctx, "k", time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC), nil); usd != 0 {
		t.Fatal(usd)
	}
}
