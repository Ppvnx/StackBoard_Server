package agy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/paths"
)

// UsageBucket is one quota window of an agy seat.
type UsageBucket struct {
	ID          string  `json:"id"`
	Label       string  `json:"label"`
	Utilization int     `json:"utilization"`
	ResetsAt    *string `json:"resetsAt"`
}

// SeatUsage is one model group's quota (always available: an unparseable line is skipped).
type SeatUsage struct {
	ID        string        `json:"id"`
	Label     string        `json:"label"`
	Tier      string        `json:"tier"`
	Available bool          `json:"available"`
	Buckets   []UsageBucket `json:"buckets"`
}

// ReadActiveAccount is the active Google account from <home>/.gemini/google_accounts.json, or "".
// home "" is the host's own home; a provider that runs agy under its own HOME passes that.
func ReadActiveAccount(home string) string {
	if home == "" {
		home = paths.Home()
	}
	b, err := os.ReadFile(filepath.Join(home, ".gemini", "google_accounts.json"))
	if err != nil {
		return ""
	}
	var v struct {
		Active any `json:"active"`
	}
	if json.Unmarshal(b, &v) != nil {
		return ""
	}
	s, _ := v.Active.(string)
	return strings.TrimSpace(s)
}

var (
	quotaHeader = regexp.MustCompile(`(?i)^quota:`)
	twoSpaces   = regexp.MustCompile(`\s{2,}`)
	percent     = regexp.MustCompile(`(\d+)%`)
	sessionWin  = regexp.MustCompile(`(?i)five|hour|session`)
	slugJunk    = regexp.MustCompile(`[^a-z0-9]+`)
)

// isoLayouts are the reset-time shapes `agy -p /usage` prints (JS `new Date` accepts all of them).
var isoLayouts = []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02"}

// ParseUsageOutput reads `agy -p "/usage"` (tab- or 2-space-separated: group, window, "N%"
// remaining, reset time) into one seat per model group, the 5-hour bucket first. email ("" = none)
// labels the seats.
func ParseUsageOutput(text, email string) []SeatUsage {
	var groups []string
	byGroup := map[string][]UsageBucket{}
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		if line == "" || quotaHeader.MatchString(strings.TrimSpace(line)) {
			continue
		}
		var parts []string
		if strings.Contains(line, "\t") {
			parts = strings.Split(line, "\t")
		} else {
			parts = twoSpaces.Split(line, -1)
		}
		if len(parts) < 3 {
			continue
		}
		group, window := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
		m := percent.FindStringSubmatch(strings.TrimSpace(parts[2]))
		if m == nil {
			continue
		}
		remaining, _ := strconv.Atoi(m[1])
		b := UsageBucket{ID: "weekly", Label: "Weekly limit", Utilization: min(100, max(0, 100-remaining))}
		if sessionWin.MatchString(window) {
			b.ID, b.Label = "session", "5-hour limit"
		}
		if len(parts) > 3 {
			raw := strings.TrimSpace(parts[3])
			for _, l := range isoLayouts {
				if t, err := time.Parse(l, raw); err == nil && raw != "" {
					iso := t.UTC().Format("2006-01-02T15:04:05.000Z")
					b.ResetsAt = &iso
					break
				}
			}
		}
		if _, ok := byGroup[group]; !ok {
			groups = append(groups, group)
		}
		byGroup[group] = append(byGroup[group], b)
	}
	seats := []SeatUsage{}
	for _, g := range groups {
		buckets := byGroup[g]
		// TS's comparator ((a) => a.id === "session" ? -1 : 1) puts a session bucket first.
		var sorted []UsageBucket
		for _, b := range buckets {
			if b.ID == "session" {
				sorted = append(sorted, b)
			}
		}
		for _, b := range buckets {
			if b.ID != "session" {
				sorted = append(sorted, b)
			}
		}
		label := g
		if email != "" {
			label = g + " (" + email + ")"
		}
		id := strings.Trim(slugJunk.ReplaceAllString(strings.ToLower(g), "-"), "-")
		seats = append(seats, SeatUsage{ID: "antigravity:" + id, Label: label, Tier: "Google AI", Available: true, Buckets: sorted})
	}
	return seats
}
