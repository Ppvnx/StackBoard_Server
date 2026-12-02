package usage

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/costs"
	"github.com/Ppvnx/StackBoard_Server/internal/harness/agy"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/platform"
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

// vendorCaches: gateway + MiniMax per (url, key), agy one; each in-flight deduped.
type vendorCaches struct {
	mu      sync.Mutex
	gateway map[string]cached[gatewayResult]
	minimax map[string]cached[usageResult]
	agy     *cached[[]Seat]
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

func (s *Service) antigravity(ctx context.Context, st settings.Settings, v view) []Seat {
	has := false
	for _, p := range v.Providers {
		has = has || p.Type == "agy"
	}
	for _, l := range v.Launchers {
		has = has || l.Provider == "antigravity" || l.Name == "gemini-flash" || l.Name == "agy"
	}
	if !has || !st.ExtensionEnabled("agy") {
		return []Seat{}
	}
	c := &s.vendors
	var out []Seat
	c.once("agy", func() bool {
		if c.agy != nil && c.agy.expires > now() {
			out = c.agy.v
			return true
		}
		return false
	}, func() {
		seats, ttl := s.readAgy(ctx), int64(vendorCacheMs)
		if len(seats) == 1 && !seats[0].Available && seats[0].ID == "antigravity:default" {
			ttl = vendorFailMs
		}
		c.mu.Lock()
		c.agy = &cached[[]Seat]{seats, now() + ttl}
		c.mu.Unlock()
		out = seats
	})
	return out
}

// readAgy runs `agy -p /usage` from a neutral cwd with no session identity (in a checkout agy loads
// that workspace's hooks and MCP servers).
func (s *Service) readAgy(ctx context.Context) []Seat {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "agy", "-p", "/usage")
	cmd.Dir = os.TempDir()
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if k != "STACKBOARD_RUN_ID" && k != "STACKBOARD_PI_CONFIG" && k != "CLAUDECODE" {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	email := agy.ReadActiveAccount()
	if err != nil {
		label := "Antigravity"
		if email != "" {
			label = "Antigravity (" + email + ")"
		}
		reason := "could not read agy quota: " + err.Error()
		if stderr.Len() > 0 {
			reason = "could not read agy quota: Command failed: agy -p /usage\n" + stderr.String()
		}
		return []Seat{{ID: "antigravity:default", Label: label, Available: false, Buckets: []Bucket{}, Reason: &reason}}
	}
	parsed := agy.ParseUsageOutput(string(out), email)
	seats := make([]Seat, 0, len(parsed))
	for _, p := range parsed {
		st := Seat{ID: p.ID, Label: p.Label, Available: p.Available, Buckets: []Bucket{}}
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
	return seats
}

// ── Google AI Studio gauge ───────────────────────────────────────────────

// SpendReport is gemini-spend-report.json beside the database.
type SpendReport struct {
	Cost            float64 `json:"cost"`
	Budget          float64 `json:"budget"`
	Currency        string  `json:"currency"`
	IntervalStartMs float64 `json:"intervalStartMs"`
	At              float64 `json:"at"`
}

var (
	subscriptionRE = regexp.MustCompile(`^projects/[a-z][a-z0-9-]{4,29}/subscriptions/[A-Za-z][\w.~+%-]{2,254}$`)
	accountRE      = regexp.MustCompile(`^[\w.+-]+@[\w-]+(\.[\w-]+)+$`)
)

// PubSubBase is the Pub/Sub host (a var for tests).
var PubSubBase = "https://pubsub.googleapis.com"

func reportFile() string { return filepath.Join(filepath.Dir(paths.DB()), "gemini-spend-report.json") }

func readReport() *SpendReport {
	b, err := os.ReadFile(reportFile())
	if err != nil {
		return nil
	}
	var raw map[string]any
	if json.Unmarshal(b, &raw) != nil {
		return nil
	}
	_, c := raw["cost"].(float64)
	_, bu := raw["budget"].(float64)
	_, cu := raw["currency"].(string)
	_, at := raw["at"].(float64)
	if !c || !bu || !cu || !at { // an older shape (no budget) is no report
		return nil
	}
	var r SpendReport
	_ = json.Unmarshal(b, &r)
	if _, ok := raw["intervalStartMs"].(float64); !ok {
		r.IntervalStartMs = math.NaN()
	}
	return &r
}

// spendReport is geminiSpendReport: the newest report a budget published to the Pub/Sub subscription,
// pulled with the user's own gcloud login. The file is written BEFORE the ack — an acked report that
// never reached disk is a figure lost for good. Any failure falls back to the last report.
func (s *Service) spendReport(ctx context.Context, sub, account string) *SpendReport {
	last := readReport()
	sub, account = strings.TrimSpace(sub), strings.TrimSpace(account)
	if !subscriptionRE.MatchString(sub) || !accountRE.MatchString(account) {
		return last
	}
	fail := func(err error) *SpendReport {
		log.Printf("[gemini] spend report pull failed: %v", err)
		return last
	}
	env := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	name, args := platform.LoginShellRun(runtime.GOOS, "gcloud auth print-access-token --account="+account, env)
	c, cancel := context.WithTimeout(ctx, 15*time.Second)
	raw, err := exec.CommandContext(c, name, args...).Output()
	cancel()
	if err != nil {
		return fail(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	token := strings.TrimSpace(lines[len(lines)-1])
	if token == "" {
		return fail(fmt.Errorf("gcloud printed no token"))
	}
	call := func(verb string, body any) (*http.Response, func(), error) {
		b, _ := json.Marshal(body)
		c, cancel := context.WithTimeout(ctx, 15*time.Second)
		req, _ := http.NewRequestWithContext(c, http.MethodPost, PubSubBase+"/v1/"+sub+":"+verb, bytes.NewReader(b))
		req.Header.Set("authorization", "Bearer "+token)
		req.Header.Set("content-type", "application/json")
		res, err := s.client().Do(req)
		if err != nil {
			cancel()
			return nil, nil, err
		}
		return res, func() { res.Body.Close(); cancel() }, nil
	}
	res, done, err := call("pull", map[string]any{"maxMessages": 100, "returnImmediately": true})
	if err != nil {
		return fail(err)
	}
	body, _ := io.ReadAll(res.Body)
	done()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		t := string(body)
		if len(t) > 160 {
			t = t[:160]
		}
		return fail(fmt.Errorf("pull %d: %s", res.StatusCode, t))
	}
	var pulled struct {
		Received []struct {
			AckID   string `json:"ackId"`
			Message struct {
				Data        string `json:"data"`
				PublishTime string `json:"publishTime"`
			} `json:"message"`
		} `json:"receivedMessages"`
	}
	_ = json.Unmarshal(body, &pulled)
	if len(pulled.Received) == 0 {
		return last
	}
	for _, m := range pulled.Received {
		at := math.NaN()
		if t := isoMs(m.Message.PublishTime); t != nil {
			at = float64(*t)
		}
		data, err := base64.StdEncoding.DecodeString(m.Message.Data)
		if err != nil {
			continue
		}
		var d map[string]any
		if json.Unmarshal(data, &d) != nil {
			continue
		}
		cost, ok1 := d["costAmount"].(float64)
		budget, ok2 := d["budgetAmount"].(float64)
		cur, ok3 := d["currencyCode"].(string)
		if !ok1 || !ok2 || !ok3 {
			continue
		}
		if last != nil && last.At >= at { // delivery order is not publish order
			continue
		}
		start := math.NaN()
		if t := isoMs(jsString(d["costIntervalStart"])); t != nil {
			start = float64(*t)
		}
		last = &SpendReport{Cost: cost, Budget: budget, Currency: cur, IntervalStartMs: start, At: at}
	}
	if last != nil {
		b, _ := json.Marshal(reportJSON(last))
		if err := os.WriteFile(reportFile(), b, 0o644); err != nil {
			return fail(err)
		}
	}
	ids := make([]string, len(pulled.Received))
	for i, m := range pulled.Received {
		ids[i] = m.AckID
	}
	if _, done, err := call("acknowledge", map[string]any{"ackIds": ids}); err == nil {
		done()
	} else {
		return fail(err)
	}
	return last
}

// reportJSON writes NaN as null, as JSON.stringify does.
func reportJSON(r *SpendReport) map[string]any {
	m := map[string]any{"cost": r.Cost, "budget": r.Budget, "currency": r.Currency, "intervalStartMs": nil, "at": r.At}
	if !math.IsNaN(r.IntervalStartMs) {
		m["intervalStartMs"] = r.IntervalStartMs
	}
	return m
}

func (s *Service) geminiSeats(ctx context.Context, st settings.Settings, v view) []Seat {
	if strings.TrimSpace(v.Gemini.SpendReport) == "" || !st.ExtensionEnabled("google-ai-studio") {
		return []Seat{}
	}
	report := s.spendReport(ctx, v.Gemini.SpendReport, v.Gemini.GcloudAccount)
	t := time.Now()
	month := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.Local)
	next := time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, time.Local)
	return GeminiCreditSeat(true, report, func(from int64) float64 {
		if s.DB == nil {
			return 0
		}
		return costs.GeminiSpendSince(ctx, s.DB, from)
	}, t, month, next)
}
