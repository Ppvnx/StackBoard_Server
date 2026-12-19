package usage

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// CursorBase serves the dashboard's usage summary (a var for tests).
var CursorBase = "https://cursor.com"

// ── Cursor (cursor-agent) plan usage ─────────────────────────────────────

// cursorSeats is the Cursor login's spend against its plan this billing cycle, while the cursor
// harness is on. Cursor has no public usage API: cursor.com/api/usage-summary is what its dashboard
// reads, and it takes the CLI's own login token as the dashboard's session cookie.
func (s *Service) cursorSeats(ctx context.Context, st settings.Settings) []Seat {
	if !st.ExtensionEnabled("cursor") {
		return []Seat{}
	}
	c := &s.vendors
	var out []Seat
	c.once("cursor", func() bool {
		if c.cursor != nil && c.cursor.expires > now() {
			out = c.cursor.v
			return true
		}
		return false
	}, func() {
		seat, ttl := s.readCursor(ctx), int64(vendorCacheMs)
		if !seat.Available {
			ttl = vendorFailMs
		}
		out = []Seat{seat}
		c.mu.Lock()
		c.cursor = &cached[[]Seat]{out, now() + ttl}
		c.mu.Unlock()
	})
	return out
}

func (s *Service) readCursor(ctx context.Context) Seat {
	fail := func(reason string) Seat {
		return Seat{ID: "cursor:default", Label: "Cursor", Buckets: []Bucket{}, Reason: &reason}
	}
	token := readCursorToken(ctx)
	sub := jwtSub(token)
	if sub == "" {
		return fail("Cursor is not signed in — run `cursor-agent login`")
	}
	// The cookie is "<user id>::<token>", the user id being the token's own subject after its provider.
	_, id, _ := strings.Cut(sub, "|")
	res, done, err := s.get(ctx, CursorBase+"/api/usage-summary", map[string]string{
		"cookie": "WorkosCursorSessionToken=" + id + "%3A%3A" + token, "accept": "application/json"})
	if err != nil {
		return fail(err.Error())
	}
	defer done()
	if res.StatusCode == 401 || res.StatusCode == 403 {
		return fail("Cursor rejected the login — run `cursor-agent login`")
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return fail(fmt.Sprintf("HTTP %d", res.StatusCode))
	}
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return fail(err.Error())
	}
	return NormalizeCursor(b)
}

// readCursorToken is cursor-agent's login token from the macOS login keychain; "" when there is none.
// ponytail: macOS only — the hosts that run cursor-agent are Macs; read its Linux auth file if one isn't.
func readCursorToken(ctx context.Context) string {
	if runtime.GOOS != "darwin" {
		return ""
	}
	c, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(c, "security", "find-generic-password", "-a", "cursor-user", "-s", "cursor-access-token", "-w").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// jwtSub is a JWT's unverified `sub` claim; "" when it is not one.
func jwtSub(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return ""
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims struct {
		Sub string `json:"sub"`
	}
	_ = json.Unmarshal(b, &claims)
	return claims.Sub
}

type cursorPool struct {
	Enabled          bool     `json:"enabled"`
	Used             float64  `json:"used"`
	Limit            *float64 `json:"limit"`
	TotalPercentUsed *float64 `json:"totalPercentUsed"`
}

// NormalizeCursor turns the usage summary into one seat: the included pool (`plan` on an individual
// plan, `overall` on a team or enterprise one) and the user's own on-demand allowance, each against its
// limit, both resetting with the billing cycle. Amounts are cents; only the share reaches the wire.
func NormalizeCursor(body []byte) Seat {
	var sum struct {
		BillingCycleEnd string `json:"billingCycleEnd"`
		MembershipType  string `json:"membershipType"`
		IsUnlimited     bool   `json:"isUnlimited"`
		IndividualUsage struct {
			Plan     *cursorPool `json:"plan"`
			Overall  *cursorPool `json:"overall"`
			OnDemand *cursorPool `json:"onDemand"`
		} `json:"individualUsage"`
	}
	seat := Seat{ID: "cursor:default", Label: "Cursor", Buckets: []Bucket{}}
	if err := json.Unmarshal(body, &sum); err != nil {
		r := "unreadable Cursor usage: " + err.Error()
		seat.Reason = &r
		return seat
	}
	if sum.MembershipType != "" {
		seat.Tier = &sum.MembershipType
	}
	resets := isoMs(sum.BillingCycleEnd)
	add := func(id, label string, p *cursorPool) {
		if p == nil || !p.Enabled || p.Limit == nil || *p.Limit <= 0 {
			return
		}
		pct := p.Used / *p.Limit * 100
		if p.TotalPercentUsed != nil {
			pct = *p.TotalPercentUsed
		}
		seat.Buckets = append(seat.Buckets, Bucket{ID: id, Label: label, Utilization: clampPct(pct), ResetsAt: resets})
	}
	included := sum.IndividualUsage.Plan
	if included == nil {
		included = sum.IndividualUsage.Overall
	}
	if !sum.IsUnlimited {
		add("monthly", "Monthly", included)
	}
	add("on_demand", "On-demand", sum.IndividualUsage.OnDemand)
	seat.Available = len(seat.Buckets) > 0
	if !seat.Available {
		r := "Cursor reports no usage limit for this plan"
		seat.Reason = &r
	}
	return seat
}
