package usage

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/harness/agy"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

const (
	vendorCacheMs = 2 * 60_000
	vendorFailMs  = 30_000
)

type cached[T any] struct {
	v       T
	expires int64
}

// vendorCaches: gateway + MiniMax per (url, key), agy per provider, cursor one; each in-flight deduped.
type vendorCaches struct {
	mu      sync.Mutex
	gateway map[string]cached[gatewayResult]
	minimax map[string]cached[usageResult]
	agy     map[string]cached[agyRead]
	cursor  *cached[[]Seat]
	pending map[string]chan struct{}
}

// once runs fn for key unless a fresh cache entry or an in-flight call answers.
func (c *vendorCaches) once(key string, hit func() bool, fn func()) {
	for {
		c.mu.Lock()
		if hit() {
			c.mu.Unlock()
			return
		}
		if ch, ok := c.pending[key]; ok {
			c.mu.Unlock()
			<-ch
			continue
		}
		ch := make(chan struct{})
		if c.pending == nil {
			c.pending = map[string]chan struct{}{}
		}
		c.pending[key] = ch
		c.mu.Unlock()
		fn()
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
		close(ch)
		return
	}
}

// ── LLM gateway (Bifrost) virtual-key budgets ────────────────────────────

type gatewayResult struct {
	available, isActive bool
	label, reason       string
	budgets             []Budget
}

// gatewayQuotaURL is the governance endpoint at the gateway ROOT, whatever path the base URL has.
func gatewayQuotaURL(base string) string {
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	u.Path, u.RawPath, u.RawQuery, u.Fragment = "/api/governance/virtual-keys/quota", "", "", ""
	return u.String()
}

var bifrostRE = regexp.MustCompile(`(?i)bifrost`)

func (s *Service) gateways(ctx context.Context, v view) []Gateway {
	type target struct {
		id, url, vk string
		launchers   []string
	}
	var order []*target
	byKey := map[string]*target{}
	for _, p := range v.Providers {
		base, vk := p.Env["ANTHROPIC_BASE_URL"], p.Env["ANTHROPIC_API_KEY"]
		if base == "" || vk == "" || !bifrostRE.MatchString(base) {
			continue
		}
		u := gatewayQuotaURL(base)
		if u == "" {
			continue
		}
		key := u + "::" + vk
		if t, ok := byKey[key]; ok {
			t.launchers = append(t.launchers, p.Label)
			continue
		}
		t := &target{id: fmt.Sprintf("bifrost:%d", len(byKey)+1), url: u, vk: vk, launchers: []string{p.Label}}
		byKey[key] = t
		order = append(order, t)
	}
	out := make([]Gateway, len(order))
	var wg sync.WaitGroup
	for i, t := range order {
		wg.Add(1)
		go func(i int, t *target) {
			defer wg.Done()
			r := s.gatewayQuota(ctx, t.url, t.vk)
			g := Gateway{ID: t.id, Launchers: t.launchers, Budgets: []Budget{}}
			if !r.available {
				g.Label = "Bifrost"
				if len(t.launchers) > 0 {
					g.Label = t.launchers[0]
				}
				reason := r.reason
				g.Reason = &reason
			} else {
				g.Label, g.Available, g.IsActive, g.Budgets = r.label, true, r.isActive, r.budgets
			}
			out[i] = g
		}(i, t)
	}
	wg.Wait()
	return out
}

func (s *Service) gatewayQuota(ctx context.Context, u, vk string) gatewayResult {
	key := u + "::" + vk
	c := &s.vendors
	var out gatewayResult
	c.once("gw:"+key, func() bool {
		e, ok := c.gateway[key]
		if ok && e.expires > now() {
			out = e.v
		}
		return ok && e.expires > now()
	}, func() {
		r := s.fetchGateway(ctx, u, vk)
		ttl := int64(vendorCacheMs)
		if !r.available {
			ttl = vendorFailMs
		}
		c.mu.Lock()
		if c.gateway == nil {
			c.gateway = map[string]cached[gatewayResult]{}
		}
		c.gateway[key] = cached[gatewayResult]{r, now() + ttl}
		c.mu.Unlock()
		out = r
	})
	return out
}

func (s *Service) get(ctx context.Context, u string, headers map[string]string) (*http.Response, func(), error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := s.client().Do(req)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	return res, func() { res.Body.Close(); cancel() }, nil
}

func (s *Service) fetchGateway(ctx context.Context, u, vk string) gatewayResult {
	res, done, err := s.get(ctx, u, map[string]string{"x-bf-vk": vk})
	if err != nil {
		return gatewayResult{reason: err.Error()}
	}
	defer done()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		if res.StatusCode == 401 {
			return gatewayResult{reason: "Bifrost rejected the virtual key"}
		}
		return gatewayResult{reason: fmt.Sprintf("HTTP %d", res.StatusCode)}
	}
	var j struct {
		Name     *string `json:"virtual_key_name"`
		IsActive *bool   `json:"is_active"`
		Budgets  []*struct {
			ID           any      `json:"id"`
			MaxLimit     *float64 `json:"max_limit"`
			CurrentUsage *float64 `json:"current_usage"`
			Reset        *string  `json:"reset_duration"`
			LastReset    *string  `json:"last_reset"`
		} `json:"budgets"`
	}
	if err := json.NewDecoder(res.Body).Decode(&j); err != nil {
		return gatewayResult{reason: err.Error()}
	}
	r := gatewayResult{available: true, label: "Bifrost", isActive: j.IsActive == nil || *j.IsActive, budgets: []Budget{}}
	if j.Name != nil && strings.TrimSpace(*j.Name) != "" {
		r.label = strings.TrimSpace(*j.Name)
	}
	for _, b := range j.Budgets {
		if b == nil {
			continue
		}
		bud := Budget{ID: jsString(b.ID)}
		if b.MaxLimit != nil {
			bud.MaxLimit = *b.MaxLimit
		}
		if b.CurrentUsage != nil {
			bud.CurrentUsage = *b.CurrentUsage
		}
		if b.Reset != nil {
			bud.ResetWindow = *b.Reset
		}
		if b.LastReset != nil {
			bud.LastReset = isoMs(*b.LastReset)
		}
		r.budgets = append(r.budgets, bud)
	}
	return r
}

// jsString is String(v ?? "").
func jsString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		b, _ := json.Marshal(x)
		return string(b)
	case bool:
		if x {
			return "true"
		}
		return "false"
	}
	return fmt.Sprint(v)
}

// ── MiniMax official token plan ──────────────────────────────────────────

var minimaxHost = regexp.MustCompile(`(?i)(^|\.)minimaxi?\.(io|com)$`)

func minimaxRemainsURL(base string) string {
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	u.Path, u.RawPath, u.RawQuery, u.Fragment = "/v1/token_plan/remains", "", "", ""
	return u.String()
}

func (s *Service) minimax(ctx context.Context, v view) []Seat {
	type target struct{ id, url, key, label string }
	var order []target
	seen := map[string]bool{}
	for _, p := range v.Providers {
		base := p.Env["ANTHROPIC_BASE_URL"]
		if base == "" {
			base = p.Env["OPENAI_BASE_URL"]
		}
		key := p.Env["ANTHROPIC_API_KEY"]
		if key == "" {
			key = p.Env["OPENAI_API_KEY"]
		}
		if base == "" || key == "" {
			continue
		}
		u, err := url.Parse(base)
		if err != nil || u.Host == "" || !minimaxHost.MatchString(u.Host) {
			continue
		}
		ru := minimaxRemainsURL(base)
		if ru == "" || seen[ru+"::"+key] {
			continue
		}
		seen[ru+"::"+key] = true
		order = append(order, target{fmt.Sprintf("minimax:%d", len(order)+1), ru, key, p.Label})
	}
	out := make([]Seat, len(order))
	var wg sync.WaitGroup
	for i, t := range order {
		wg.Add(1)
		go func(i int, t target) {
			defer wg.Done()
			out[i] = seatOf(t.id, t.label, nil, s.minimaxUsage(ctx, t.url, t.key))
		}(i, t)
	}
	wg.Wait()
	return out
}

func (s *Service) minimaxUsage(ctx context.Context, u, key string) usageResult {
	ck := u + "::" + key
	c := &s.vendors
	var out usageResult
	c.once("mm:"+ck, func() bool {
		e, ok := c.minimax[ck]
		if ok && e.expires > now() {
			out = e.v
		}
		return ok && e.expires > now()
	}, func() {
		r := s.fetchMinimax(ctx, u, key)
		ttl := int64(vendorCacheMs)
		if !r.available {
			ttl = vendorFailMs
		}
		c.mu.Lock()
		if c.minimax == nil {
			c.minimax = map[string]cached[usageResult]{}
		}
		c.minimax[ck] = cached[usageResult]{r, now() + ttl}
		c.mu.Unlock()
		out = r
	})
	return out
}

func (s *Service) fetchMinimax(ctx context.Context, u, key string) usageResult {
	res, done, err := s.get(ctx, u, map[string]string{"authorization": "Bearer " + key, "accept": "application/json"})
	if err != nil {
		return usageResult{reason: err.Error()}
	}
	defer done()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		if res.StatusCode == 401 {
			return usageResult{reason: "MiniMax rejected the API key"}
		}
		return usageResult{reason: fmt.Sprintf("HTTP %d", res.StatusCode)}
	}
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return usageResult{reason: err.Error()}
	}
	return NormalizeMinimax(b, now())
}

type minimaxRemains struct {
	TotalCount        *float64 `json:"current_interval_total_count"`
	UsageCount        *float64 `json:"current_interval_usage_count"`
	RemainingPct      *float64 `json:"current_interval_remaining_percent"`
	RemainsTime       *float64 `json:"remains_time"`
	WeeklyTotal       *float64 `json:"current_weekly_total_count"`
	WeeklyUsage       *float64 `json:"current_weekly_usage_count"`
	WeeklyRemaining   *float64 `json:"current_weekly_remaining_percent"`
	WeeklyRemainsTime *float64 `json:"weekly_remains_time"`
}

func clampPct(n float64) float64 { return math.Max(0, math.Min(100, n)) }

func windowUtil(remaining, usage, total *float64) float64 {
	if remaining != nil {
		return clampPct(100 - *remaining)
	}
	if total != nil && *total > 0 && usage != nil {
		return clampPct(*usage / *total * 100)
	}
	return 0
}

func resetAt(ms *float64, nowMs int64) *int64 {
	if ms == nil || *ms <= 0 {
		return nil
	}
	at := nowMs + int64(*ms)
	return &at
}

func deref(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

// NormalizeMinimax is normalizeMinimaxUsage: the entry with the largest 5-hour budget, its 5-hour
// window always, the weekly one unless the plan has no weekly cap.
func NormalizeMinimax(body []byte, nowMs int64) usageResult {
	var j struct {
		Models []*minimaxRemains `json:"model_remains"`
	}
	if err := json.Unmarshal(body, &j); err != nil {
		return usageResult{reason: err.Error()}
	}
	var models []*minimaxRemains
	for _, m := range j.Models {
		if m != nil {
			models = append(models, m)
		}
	}
	if len(models) == 0 {
		return usageResult{reason: "no coding-plan quota on this key"}
	}
	m := models[0]
	for _, cur := range models[1:] {
		if deref(cur.TotalCount) > deref(m.TotalCount) {
			m = cur
		}
	}
	buckets := []Bucket{{ID: "session", Label: "5-hour limit", Utilization: windowUtil(m.RemainingPct, m.UsageCount, m.TotalCount),
		ResetsAt: resetAt(m.RemainsTime, nowMs)}}
	if !(deref(m.WeeklyTotal) == 0 && m.WeeklyRemaining == nil) {
		buckets = append(buckets, Bucket{ID: "weekly", Label: "Weekly limit",
			Utilization: windowUtil(m.WeeklyRemaining, m.WeeklyUsage, m.WeeklyTotal), ResetsAt: resetAt(m.WeeklyRemainsTime, nowMs)})
	}
	return usageResult{available: true, buckets: buckets}
}

// ── Antigravity (agy) quota ──────────────────────────────────────────────

// antigravity reads every agy provider's quota under THAT provider's env (a second Google login runs
// agy under its own HOME), one seat per model group. Two providers on one account collapse onto the
// first; each provider's Gemini seat also answers `provider:<id>` and its Claude/GPT seat
// `provider:<id>:claude-gpt` — the seat a waterfall reads for a launcher on that model group.
func (s *Service) antigravity(ctx context.Context, st settings.Settings, v view) []Seat {
	out := []Seat{}
	if !st.ExtensionEnabled("agy") {
		return out
	}
	read := map[string][]int{} // account → indexes in out of its available seats
	for _, p := range v.Providers {
		if p.Type != "agy" {
			continue
		}
		r := s.agySeats(ctx, p.ID, p.Label, p.Env, p.name())
		if idx, dup := read[r.email]; dup && r.email != "" {
			for _, i := range idx {
				out[i].Aliases = append(out[i].Aliases, agySeatAlias(p.ID, out[i].ID))
			}
			continue
		}
		read[r.email] = []int{}
		for _, seat := range r.seats {
			if seat.Available {
				read[r.email] = append(read[r.email], len(out))
			}
			out = append(out, seat)
		}
	}
	return out
}

// agyThirdParty is agy's "Claude and GPT models" group, a quota apart from its Gemini one.
var agyThirdParty = regexp.MustCompile(`(?i)claude|gpt`)

// agySeatAlias is the id a waterfall reads provider id's seat by: `provider:<id>` for Gemini,
// `provider:<id>:claude-gpt` for the Claude/GPT group (agents.launcherSeatID).
func agySeatAlias(id, seatID string) string {
	if agyThirdParty.MatchString(seatID) {
		return "provider:" + id + ":claude-gpt"
	}
	return "provider:" + id
}

// agyRead is one provider's seats and the account it is signed in as ("" when unknown).
type agyRead struct {
	seats []Seat
	email string
}

// agySeats is one provider's read, cached and in-flight deduped per provider.
func (s *Service) agySeats(ctx context.Context, id, label string, env map[string]string, provider *string) agyRead {
	c := &s.vendors
	var out agyRead
	c.once("agy:"+id, func() bool {
		if e, ok := c.agy[id]; ok && e.expires > now() {
			out = e.v
			return true
		}
		return false
	}, func() {
		r, ttl := s.readAgy(ctx, id, label, env), int64(vendorCacheMs)
		for i := range r.seats {
			r.seats[i].Provider = provider
		}
		if len(r.seats) == 1 && !r.seats[0].Available {
			ttl = vendorFailMs
		}
		c.mu.Lock()
		if c.agy == nil {
			c.agy = map[string]cached[agyRead]{}
		}
		c.agy[id] = cached[agyRead]{r, now() + ttl}
		c.mu.Unlock()
		out = r
	})
	return out
}

// readAgy runs `agy -p /usage` from a neutral cwd with no session identity (in a checkout agy loads
// that workspace's hooks and MCP servers), under the provider's env. Seat ids are
// `antigravity:<provider>:<group>`; the Gemini group's also answers `provider:<provider>`.
func (s *Service) readAgy(ctx context.Context, id, label string, env map[string]string) agyRead {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	agyCmd := func(args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, "agy", args...)
		cmd.Dir = os.TempDir()
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			if k != "STACKBOARD_RUN_ID" && k != "STACKBOARD_PI_CONFIG" && k != "CLAUDECODE" {
				cmd.Env = append(cmd.Env, kv)
			}
		}
		for k, v := range env {
			cmd.Env = append(cmd.Env, k+"="+v) // exec keeps the LAST value of a duplicate key
		}
		return cmd
	}
	status, _ := agyCmd("login", "--status").CombinedOutput() // exits 1 signed out; the text says so
	email := agy.ParseSignedInAs(string(status))
	cmd := agyCmd("-p", "/usage")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	who := email
	if who == "" {
		who = label
	}
	if err != nil {
		reason := "could not read agy quota: " + err.Error()
		if stderr.Len() > 0 {
			reason = "could not read agy quota: Command failed: agy -p /usage\n" + stderr.String()
		}
		return agyRead{[]Seat{{ID: "antigravity:" + id, Label: "Antigravity (" + who + ")", Available: false, Buckets: []Bucket{}, Reason: &reason}}, email}
	}
	parsed := agy.ParseUsageOutput(string(out), who)
	seats := make([]Seat, 0, len(parsed))
	for _, p := range parsed {
		st := Seat{ID: "antigravity:" + id + ":" + strings.TrimPrefix(p.ID, "antigravity:"), Label: p.Label, Available: p.Available, Buckets: []Bucket{}}
		st.Aliases = []string{agySeatAlias(id, p.ID)}
		if p.Tier != "" {
			t := p.Tier
			st.Tier = &t
		}
		for _, b := range p.Buckets {
			var at *int64
			if b.ResetsAt != nil {
				at = isoMs(*b.ResetsAt)
			}
			st.Buckets = append(st.Buckets, Bucket{ID: b.ID, Label: b.Label, Utilization: float64(b.Utilization), ResetsAt: at})
		}
		seats = append(seats, st)
	}
	return agyRead{seats, email}
}

// ── Google AI Studio gauge ───────────────────────────────────────────────

func (s *Service) geminiSeats(ctx context.Context) []Seat {
	if s.GeminiCredits == nil {
		return []Seat{}
	}
	return GeminiCreditSeat(s.GeminiCredits(ctx))
}
