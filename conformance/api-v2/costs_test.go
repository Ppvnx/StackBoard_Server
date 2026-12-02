//go:build conformance

package apiv2

// The costs group: what the Costs page reads.
//
// The one thing worth pinning here is that `by_day` is the WHOLE window and not just the days that
// billed — a quiet weekend used to drop out of the series, so a seven-day window arrived as four bars
// and the chart stopped being a week. The transcript is written into the harness's own
// `STACKBOARD_CLAUDE_PROJECTS` tree, so this never reads the real board's history, and the duplicate
// `requestId` line is the dedupe guard riding along: one response, three content blocks, one bill.

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

const costsDay = 24 * time.Hour

func costsDayKey(t time.Time) string { return t.Local().Format("2006-01-02") }

func TestCosts(t *testing.T) {
	dir := filepath.Join(filepath.Dir(H.DBPath), "claude-projects", "-tmp-costs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-3 * costsDay)
	line := func(requestID string) string {
		return Of(J{
			"type": "assistant", "cwd": "/tmp/costs", "requestId": requestID,
			"timestamp": at.UTC().Format("2006-01-02T15:04:05.000Z"),
			"message": J{
				"model": "claude-sonnet-5",
				"usage": J{"input_tokens": 1000, "output_tokens": 500, "cache_read_input_tokens": 0},
			},
		}).String()
	}
	// Two lines, ONE requestId: the same response written again as its next content block, which
	// must not bill twice.
	transcript := line("req_a") + "\n" + line("req_a") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "11111111-2222-3333-4444-555555555555.jsonl"), []byte(transcript), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("GET /api/v2/costs", func(t *testing.T) {
		t.Run("serves every day in the window, billed or not", func(t *testing.T) {
			byDay := Get(t, "/api/v2/costs?window=7d&refresh=1").Get("by_day")
			Eq(t, byDay.Len(), 7, "a 7-day window is 7 columns")
			days, expected := []string{}, []string{}
			for i, d := range byDay.Arr() {
				days = append(days, costsDayKey(time.UnixMilli(d.Get("day").Int())))
				expected = append(expected, costsDayKey(time.Now().Add(-time.Duration(6-i)*costsDay)))
			}
			Eq(t, days, expected, "consecutive local days ending today")
			spent := byDay.Filter(func(d V) bool { return d.Get("cost_usd").Num() > 0 })
			Eq(t, len(spent), 1, "only the day the transcript ran billed")
			y, m, dd := time.Now().Add(-3 * costsDay).Date()
			Eq(t, spent[0].Get("day"), time.Date(y, m, dd, 0, 0, 0, 0, time.Local).UnixMilli())
			Eq(t, spent[0].Get("input_tokens"), 1000, "the repeated content block is not a second bill")
			Eq(t, spent[0].Get("output_tokens"), 500)
		})
	})
}
