// Package claudeplatform is the bundled `claude-platform` extension (lib/claude_platform.ts +
// claude_platform_cost.mjs): this UTC month's Claude Platform spend from the Admin-key cost API, for
// the usage rail and the `claude-platform` probe. It is spend before credits — no API reports the
// credit balance, so there is no "left" to draw.
package claudeplatform

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// CostURL is the analytics cost endpoint (a var for tests).
var CostURL = "https://api.anthropic.com/v1/organizations/analytics/cost"

// MonthSpendUSD is monthSpendUsd: this UTC month's spend, summed over the rows /cost returns. Throws
// the API's own error message. Zero, unasked, in the month's first hour (both ends round down to it).
func MonthSpendUSD(ctx context.Context, key string, now time.Time, client *http.Client) (float64, error) {
	now = now.UTC()
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	if now.Sub(start) < time.Hour {
		return 0, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, CostURL+"?starting_at="+start.Format("2006-01-02T15:04:05.000Z"), nil)
	req.Header.Set("x-api-key", key)
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("anthropic-beta", "analytics-usage-cost-2026-08-24")
	if client == nil {
		client = http.DefaultClient
	}
	res, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	var body struct {
		Error *struct {
			Message *string `json:"message"`
		} `json:"error"`
		Data []struct {
			Cost *struct {
				Amount any `json:"amount"`
			} `json:"cost"`
		} `json:"data"`
	}
	_ = json.NewDecoder(res.Body).Decode(&body)
	if res.StatusCode < 200 || res.StatusCode > 299 {
		if body.Error != nil && body.Error.Message != nil {
			return 0, fmt.Errorf("%s", *body.Error.Message)
		}
		return 0, fmt.Errorf("Anthropic answered HTTP %d", res.StatusCode)
	}
	usd := 0.0
	for _, row := range body.Data { // `amount` is a decimal string in CENTS
		if row.Cost == nil {
			continue
		}
		switch a := row.Cost.Amount.(type) {
		case string:
			usd += api.JSNumber(a) / 100
		case float64:
			usd += a / 100
		}
	}
	return usd, nil
}

func adminKey(s settings.Settings) string {
	v, _ := s.Lookup("extensions", "config", "claude-platform", "admin_key").(string)
	return strings.TrimSpace(v)
}

// Spend is the usage rail's figure.
type Spend struct {
	USD float64
	At  int64 // ms
}

// MonthSpend is claudePlatformSpend: nil while the extension is off, without a key, or on a failed read.
func MonthSpend(ctx context.Context, s settings.Settings) *Spend {
	key := adminKey(s)
	if !s.ExtensionEnabled("claude-platform") || key == "" {
		return nil
	}
	usd, err := MonthSpendUSD(ctx, key, time.Now(), nil)
	if err != nil {
		log.Printf("[claude-platform] spend read: %v", err)
		return nil
	}
	return &Spend{USD: usd, At: time.Now().UnixMilli()}
}

const hint = "Paste an Admin API key (sk-ant-admin…) or an organization-scoped key on the Claude Platform card — a workspace key is refused; an individual account sets up an organization first."

// Probe is checkClaudePlatform.
func Probe(ctx context.Context, s settings.Settings) (ok bool, detail, hintText string) {
	key := adminKey(s)
	if key == "" {
		return false, "no Admin API key", hint
	}
	usd, err := MonthSpendUSD(ctx, key, time.Now(), nil)
	if err != nil {
		return false, err.Error(), hint
	}
	return true, fmt.Sprintf("$%.2f spent this month", usd), ""
}
