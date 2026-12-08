package slack

import (
	"math"
	"net/url"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
)

// The pacing math behind slackFetch (lib/slack_rate.mjs). Its failure mode is SILENT: nothing used to
// pace or retry, Slack answered 429 around call 270 of the DM step, and a bare `continue` read each
// one as "this DM is idle".

// RatePerMin are the documented per-method limits in calls/min. Anything else paces at the
// conservative Tier-2 rate, so a new call site is slow rather than throttled.
var RatePerMin = map[string]float64{
	"auth.test":             100, // Tier 4
	"chat.getPermalink":     50,  // Tier 3
	"chat.postMessage":      60,  // special: ~1/sec
	"conversations.history": 50,  // Tier 3
	"conversations.open":    50,  // Tier 3
	"conversations.replies": 50,  // Tier 3
	"emoji.list":            20,  // Tier 2
	"reactions.add":         50,  // Tier 3
	"search.messages":       20,  // Tier 2
	"usergroups.list":       20,  // Tier 2
	"users.info":            100, // Tier 4
	"users.list":            20,  // Tier 2
}

// DefaultRatePerMin paces a method the table does not list.
const DefaultRatePerMin = 20

// Retry429 is how many retries a 429 gets before the response is handed back to the caller.
const Retry429 = 4

// MethodOf is `https://slack.com/api/conversations.history?…` → `conversations.history` (a URL that
// is not under /api/ keeps its whole path, as the TS regex does).
func MethodOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	return strings.TrimPrefix(u.EscapedPath(), "/api/")
}

// ClaimSlot claims method's next call slot against state (method → epoch ms of the slot most recently
// claimed) and answers how long to wait, in ms, before issuing the call. The slot is claimed BEFORE
// the caller waits, which is what makes two concurrent callers take DISTINCT slots; no idle credit is
// banked.
func ClaimSlot(state map[string]float64, method string, now float64) float64 {
	perMin, ok := RatePerMin[method]
	if !ok {
		perMin = DefaultRatePerMin
	}
	earliest := state[method] + 60_000/perMin
	state[method] = max(now, earliest)
	return max(0, earliest-now)
}

// Backoff handles a 429: the METHOD's whole queue is pushed past retry-after — so requests already
// queued behind this one wait it out too — and the answer is the ms to sleep (Slack's figure plus a
// margin; a missing or garbage header is 1 s).
func Backoff(state map[string]float64, method, retryAfter string, now float64) float64 {
	secs := api.JSNumber(retryAfter)                          // Number(header) || 1
	if secs == 0 || math.IsNaN(secs) || math.IsInf(secs, 0) { // ponytail: an "Infinity" header waits 1 s, not forever
		secs = 1
	}
	retryMs := secs * 1000
	state[method] = now + retryMs
	return retryMs + 250
}
