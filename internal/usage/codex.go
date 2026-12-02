package usage

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/platform"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// The Codex block: the ChatGPT-login account usage (chatgpt.com backend) and the local cost tracking
// read off ~/.codex/sessions rollouts, priced at OpenAI standard rates (or the user's custom ones).

// CodexBaseURL is the ChatGPT backend (a var for tests).
var CodexBaseURL = "https://chatgpt.com/backend-api"

type CodexSummary struct {
	LifetimeTokens       float64 `json:"lifetime_tokens"`
	PeakDailyTokens      float64 `json:"peak_daily_tokens"`
	LongestRunningTurnMs float64 `json:"longest_running_turn_ms"`
	CurrentStreakDays    float64 `json:"current_streak_days"`
	LongestStreakDays    float64 `json:"longest_streak_days"`
}

type CodexDay struct {
	Start  int64   `json:"start"`
	Tokens float64 `json:"tokens"`
}

type CodexTotals struct {
	InputTokens           float64 `json:"input_tokens"`
	CachedInputTokens     float64 `json:"cached_input_tokens"`
	OutputTokens          float64 `json:"output_tokens"`
	ReasoningOutputTokens float64 `json:"reasoning_output_tokens"`
	TotalTokens           float64 `json:"total_tokens"`
	UncategorizedTokens   float64 `json:"uncategorized_tokens"`
	Turns                 float64 `json:"turns"`
	CostUSD               float64 `json:"cost_usd"`
}

type CodexRates struct {
	Model               string  `json:"model"`
	Context             string  `json:"context"`
	InputUSDPer1M       float64 `json:"input_usd_per_1m"`
	CachedInputUSDPer1M float64 `json:"cached_input_usd_per_1m"`
	OutputUSDPer1M      float64 `json:"output_usd_per_1m"`
	Source              string  `json:"source"`
}

type CodexModel struct {
	CodexTotals
	Model string     `json:"model"`
	Rates CodexRates `json:"rates"`
}

type CodexWindow struct {
	ID     string        `json:"id"`
	Label  string        `json:"label"`
	Start  int64         `json:"start"`
	End    int64         `json:"end"`
	Totals CodexTotals   `json:"totals"`
	Models []*CodexModel `json:"models"`
}

type CodexCost struct {
	Currency     string        `json:"currency"`
	Basis        string        `json:"basis"`
	Pricing      string        `json:"pricing"`
	ScannedFiles int           `json:"scanned_files"`
	Windows      []CodexWindow `json:"windows"`
}

type CodexRateWindow struct {
	UsedPercent        float64  `json:"used_percent"`
	WindowDurationMins *float64 `json:"window_duration_mins"`
	ResetsAt           *int64   `json:"resets_at"`
}

type CodexCredits struct {
	HasCredits bool     `json:"has_credits"`
	Unlimited  bool     `json:"unlimited"`
	Balance    *float64 `json:"balance"`
}

type CodexSpendLimit struct {
	Limit            *float64 `json:"limit"`
	Used             *float64 `json:"used"`
	RemainingPercent *float64 `json:"remaining_percent"`
	ResetsAt         *int64   `json:"resets_at"`
}

type CodexRateLimit struct {
	ID                   string           `json:"id"`
	Label                string           `json:"label"`
	Primary              *CodexRateWindow `json:"primary"`
	Secondary            *CodexRateWindow `json:"secondary"`
	Credits              *CodexCredits    `json:"credits"`
	IndividualLimit      *CodexSpendLimit `json:"individual_limit"`
	PlanType             *string          `json:"plan_type"`
	RateLimitReachedType *string          `json:"rate_limit_reached_type"`
}

// Codex is codexUsageSchema.
type Codex struct {
	Available    bool             `json:"available"`
	Label        *string          `json:"label"`
	PlanType     *string          `json:"plan_type"`
	Summary      *CodexSummary    `json:"summary"`
	DailyBuckets []CodexDay       `json:"daily_buckets"`
	CostTracking *CodexCost       `json:"cost_tracking"`
	RateLimits   []CodexRateLimit `json:"rate_limits"`
	FetchedAt    *int64           `json:"fetched_at"`
	Reason       *string          `json:"reason"`
}

type codexTurn struct {
	ts            int64
	usage         codexTokens
	model         string
	contextWindow *float64
}

type codexCaches struct {
	mu      sync.Mutex
	usage   map[string]cached[*Codex]
	pending map[string]chan struct{}
	memo    map[string]struct {
		mtime, size int64
		turns       []codexTurn
	}
}

func codexHome() string {
	if v := strings.TrimSpace(os.Getenv("CODEX_HOME")); v != "" {
		return v
	}
	return filepath.Join(paths.Home(), ".codex")
}

// ── JSON helpers (JS semantics over settings.Parse values) ──────────────────

func rec(v any) *settings.Obj { o, _ := v.(*settings.Obj); return o }

func arr(v any) []any { a, _ := v.([]any); return a }

func numv(v any) *float64 {
	if f, ok := v.(float64); ok && !math.IsNaN(f) && !math.IsInf(f, 0) {
		return &f
	}
	return nil
}

func strv(v any) *string {
	if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
		t := strings.TrimSpace(s)
		return &t
	}
	return nil
}

func pick(o *settings.Obj, keys ...string) any {
	if o == nil {
		return nil
	}
	for _, k := range keys {
		if o.Has(k) {
			return o.Get(k)
		}
	}
	return nil
}

func or0(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

// epochMs is epochToIso → ms: a unix epoch in seconds (ms tolerated).
func epochMs(v any) *int64 {
	n := numv(v)
	if n == nil || *n <= 0 {
		return nil
	}
	ms := *n
	if ms <= 1e12 {
		ms *= 1000
	}
	r := int64(ms)
	return &r
}

func codexWindow(raw any) *CodexRateWindow {
	o := rec(raw)
	if o == nil {
		return nil
	}
	used := numv(pick(o, "usedPercent", "used_percent"))
	if used == nil {
		return nil
	}
	w := &CodexRateWindow{UsedPercent: *used, WindowDurationMins: numv(pick(o, "windowDurationMins", "window_duration_mins", "windowMinutes", "window_minutes"))}
	if w.WindowDurationMins == nil {
		if secs := numv(pick(o, "limitWindowSeconds", "limit_window_seconds", "windowSeconds", "window_seconds")); secs != nil {
			m := math.Floor(*secs/60 + 0.5)
			w.WindowDurationMins = &m
		}
	}
	if s := strv(pick(o, "resetsAt", "resets_at")); s != nil {
		w.ResetsAt = isoMs(*s)
	} else {
		w.ResetsAt = epochMs(pick(o, "resetAt", "reset_at"))
	}
	return w
}

func codexCredits(raw any) *CodexCredits {
	o := rec(raw)
	if o == nil {
		return nil
	}
	c := &CodexCredits{Balance: numv(o.Get("balance"))}
	c.HasCredits, _ = pick(o, "hasCredits", "has_credits").(bool)
	c.Unlimited, _ = o.Get("unlimited").(bool)
	return c
}

func codexSpend(raw any) *CodexSpendLimit {
	o := rec(raw)
	if o == nil {
		return nil
	}
	l := &CodexSpendLimit{Limit: numv(o.Get("limit")), Used: numv(o.Get("used")), RemainingPercent: numv(pick(o, "remainingPercent", "remaining_percent"))}
	reset := strv(pick(o, "resetsAt", "resets_at"))
	if l.Limit == nil && l.Used == nil && l.RemainingPercent == nil && reset == nil {
		return nil
	}
	if reset != nil {
		l.ResetsAt = isoMs(*reset)
	}
	return l
}

var (
	codexPrefix = regexp.MustCompile(`(?i)^codex[-_:]`)
	dashes      = regexp.MustCompile(`[-_]+`)
)

func codexRateLimit(id string, raw any) *CodexRateLimit {
	o := rec(raw)
	if o == nil {
		return nil
	}
	limitID := id
	if s := strv(pick(o, "limitId", "limit_id")); s != nil {
		limitID = *s
	}
	label := wordStart.ReplaceAllStringFunc(dashes.ReplaceAllString(codexPrefix.ReplaceAllString(limitID, ""), " "), strings.ToUpper)
	if s := strv(pick(o, "limitName", "limit_name", "name", "label")); s != nil {
		label = *s
	}
	windows := rec(pick(o, "rateLimit", "rate_limit"))
	if windows == nil {
		windows = o
	}
	r := &CodexRateLimit{ID: limitID, Label: label,
		Primary:              codexWindow(pick(windows, "primary", "primaryWindow", "primary_window")),
		Secondary:            codexWindow(pick(windows, "secondary", "secondaryWindow", "secondary_window")),
		Credits:              codexCredits(o.Get("credits")),
		IndividualLimit:      codexSpend(pick(o, "individualLimit", "individual_limit", "spendControlLimit", "spend_control_limit")),
		PlanType:             strv(pick(o, "planType", "plan_type")),
		RateLimitReachedType: strv(pick(o, "rateLimitReachedType", "rate_limit_reached_type"))}
	if r.Primary == nil && r.Secondary == nil && r.Credits == nil && r.IndividualLimit == nil {
		return nil
	}
	return r
}

// CodexRateLimits is normalizeCodexRateLimits: rateLimits[], rateLimitsByLimitId, the /wham/usage
// root limits, the code-review limit and additional limits — first of each id wins.
func CodexRateLimits(j *settings.Obj) []CodexRateLimit {
	type cand struct {
		id   string
		item any
	}
	var cands []cand
	for _, item := range arr(pick(j, "rateLimits", "rate_limits")) {
		id := fmt.Sprintf("limit:%d", len(cands))
		if s := strv(pick(rec(item), "limitId", "limit_id", "id")); s != nil {
			id = *s
		}
		cands = append(cands, cand{id, item})
	}
	if by := rec(pick(j, "rateLimitsByLimitId", "rate_limits_by_limit_id")); by != nil {
		for _, k := range by.Keys() {
			cands = append(cands, cand{k, by.Get(k)})
		}
	}
	if truthy(j.Get("rate_limit")) || truthy(j.Get("credits")) || truthy(j.Get("spend_control")) || truthy(j.Get("rate_limit_reached_type")) {
		var individual any = nil
		if sc := rec(j.Get("spend_control")); sc != nil {
			individual = sc.Get("individual_limit")
		}
		cands = append(cands, cand{"codex", settings.NewObj("limitId", "codex", "limitName", "Codex", "rate_limit", j.Get("rate_limit"),
			"credits", j.Get("credits"), "individualLimit", individual, "planType", j.Get("plan_type"), "rateLimitReachedType", j.Get("rate_limit_reached_type"))})
	}
	if truthy(j.Get("code_review_rate_limit")) {
		cands = append(cands, cand{"codex-code-review", settings.NewObj("limitId", "codex-code-review", "limitName", "Code review",
			"rate_limit", j.Get("code_review_rate_limit"), "planType", j.Get("plan_type"), "rateLimitReachedType", j.Get("rate_limit_reached_type"))})
	}
	additional := pick(j, "additionalRateLimits", "additional_rate_limits")
	for i, item := range arr(additional) {
		id := fmt.Sprintf("additional:%d", i)
		if s := strv(pick(rec(item), "limitId", "limit_id", "id")); s != nil {
			id = *s
		}
		cands = append(cands, cand{id, item})
	}
	if ao := rec(additional); ao != nil {
		for _, k := range ao.Keys() {
			cands = append(cands, cand{k, ao.Get(k)})
		}
	}
	seen := map[string]bool{}
	out := []CodexRateLimit{}
	for _, c := range cands {
		r := codexRateLimit(c.id, c.item)
		if r == nil || seen[r.ID] {
			continue
		}
		seen[r.ID] = true
		out = append(out, *r)
	}
	return out
}

func codexSummary(raw any) *CodexSummary {
	o := rec(raw)
	if o == nil {
		return nil
	}
	l, p := numv(pick(o, "lifetimeTokens", "lifetime_tokens")), numv(pick(o, "peakDailyTokens", "peak_daily_tokens"))
	t := numv(pick(o, "longestRunningTurnSec", "longest_running_turn_sec"))
	c, g := numv(pick(o, "currentStreakDays", "current_streak_days")), numv(pick(o, "longestStreakDays", "longest_streak_days"))
	if l == nil && p == nil && t == nil && c == nil && g == nil {
		return nil
	}
	return &CodexSummary{or0(l), or0(p), or0(t) * 1000, or0(c), or0(g)}
}

func codexDays(raw any) []CodexDay {
	out := []CodexDay{}
	for _, item := range arr(raw) {
		o := rec(item)
		start, tokens := strv(pick(o, "startDate", "start_date")), numv(pick(o, "tokens"))
		if start == nil || tokens == nil {
			continue
		}
		t, err := time.ParseInLocation("2006-01-02T15:04:05", *start+"T00:00:00", time.Local)
		if err != nil {
			continue // not a day key: no finite start
		}
		out = append(out, CodexDay{t.UnixMilli(), *tokens})
	}
	return out
}

// ── local cost tracking ─────────────────────────────────────────────────

type price struct{ in, cached, out float64 }

var codexPrices = map[string]struct{ short, long *price }{
	"gpt-5.5":        {&price{5, 0.5, 30}, &price{10, 1, 45}},
	"gpt-5.5-pro":    {&price{30, 30, 180}, &price{60, 60, 270}},
	"gpt-5.4":        {&price{2.5, 0.25, 15}, &price{5, 0.5, 22.5}},
	"gpt-5.4-mini":   {&price{0.75, 0.075, 4.5}, nil},
	"gpt-5.4-nano":   {&price{0.2, 0.02, 1.25}, nil},
	"gpt-5.4-pro":    {&price{30, 30, 180}, &price{60, 60, 270}},
	"gpt-5.3-codex":  {&price{1.75, 0.175, 14}, nil},
	"chatgpt-latest": {&price{5, 0.5, 30}, nil},
}

// codexPriceOrder is the JS object's key order (the prefix scan's tie order).
var codexPriceOrder = []string{"gpt-5.5", "gpt-5.5-pro", "gpt-5.4", "gpt-5.4-mini", "gpt-5.4-nano", "gpt-5.4-pro", "gpt-5.3-codex", "chatgpt-latest"}

const (
	longContextTokens = 200_000
	maxCodexCostFiles = 1000
)

func modelKey(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	if _, ok := codexPrices[m]; ok {
		return m
	}
	for _, k := range codexPriceOrder {
		if m == k || strings.HasPrefix(m, k+"-") {
			return k
		}
	}
	if m == "" {
		return "unknown"
	}
	return m
}

type costSettings struct {
	Enabled             *bool   `json:"enabled"`
	CustomRates         bool    `json:"custom_rates"`
	InputUSDPer1M       float64 `json:"input_usd_per_1m"`
	CachedInputUSDPer1M float64 `json:"cached_input_usd_per_1m"`
	OutputUSDPer1M      float64 `json:"output_usd_per_1m"`
}

func ratesFor(model string, contextWindow *float64, c costSettings) CodexRates {
	fb := CodexRates{Model: model, Context: "fallback", InputUSDPer1M: c.InputUSDPer1M, CachedInputUSDPer1M: c.CachedInputUSDPer1M,
		OutputUSDPer1M: c.OutputUSDPer1M, Source: "fallback"}
	if c.CustomRates {
		fb.Context, fb.Source = "custom", "custom"
		return fb
	}
	key := modelKey(model)
	e, ok := codexPrices[key]
	if !ok {
		return fb
	}
	sel, ctx := e.short, "short"
	if e.long != nil && contextWindow != nil && *contextWindow >= longContextTokens {
		sel, ctx = e.long, "long"
	}
	return CodexRates{Model: key, Context: ctx, InputUSDPer1M: sel.in, CachedInputUSDPer1M: sel.cached, OutputUSDPer1M: sel.out, Source: "built-in"}
}

type codexTokens struct{ input, cached, output, reasoning, total, uncategorized float64 }

func costFor(u codexTokens, r CodexRates) float64 {
	cached := math.Min(u.cached, u.input)
	return (math.Max(0, u.input-cached)*r.InputUSDPer1M + cached*r.CachedInputUSDPer1M + u.output*r.OutputUSDPer1M +
		u.uncategorized*r.InputUSDPer1M) / 1_000_000
}

func (t *CodexTotals) add(u codexTokens, cost float64) {
	t.InputTokens += u.input
	t.CachedInputTokens += u.cached
	t.OutputTokens += u.output
	t.ReasoningOutputTokens += u.reasoning
	t.TotalTokens += u.total
	t.UncategorizedTokens += u.uncategorized
	t.Turns++
	t.CostUSD += cost
}

func parseTokens(raw any) *codexTokens {
	o := rec(raw)
	if o == nil {
		return nil
	}
	input := or0(numv(pick(o, "input_tokens", "inputTokens")))
	cached := or0(numv(pick(o, "cached_input_tokens", "cachedInputTokens")))
	output := or0(numv(pick(o, "output_tokens", "outputTokens")))
	reasoning := or0(numv(pick(o, "reasoning_output_tokens", "reasoningOutputTokens")))
	total := input + output
	if t := numv(pick(o, "total_tokens", "totalTokens")); t != nil {
		total = *t
	}
	uncategorized := 0.0
	if input == 0 && output == 0 && total > 0 {
		input, uncategorized = total, total
	}
	if total <= 0 && input <= 0 && output <= 0 {
		return nil
	}
	if total <= 0 {
		total = input + output
	}
	return &codexTokens{input, math.Max(0, math.Min(cached, input)), output, reasoning, total, uncategorized}
}

type rollout struct {
	path        string
	mtime, size int64
}

func listRollouts(dir string, minMtime int64) []rollout {
	var out []rollout
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		n := d.Name()
		if !d.Type().IsRegular() || !strings.HasPrefix(n, "rollout-") || !strings.HasSuffix(n, ".jsonl") {
			return nil
		}
		if st, err := os.Stat(p); err == nil && st.ModTime().UnixMilli() >= minMtime {
			out = append(out, rollout{p, st.ModTime().UnixMilli(), st.Size()})
		}
		return nil
	})
	sort.SliceStable(out, func(i, j int) bool { return out[i].mtime > out[j].mtime })
	if len(out) > maxCodexCostFiles {
		out = out[:maxCodexCostFiles]
	}
	return out
}

// readTurns reads one rollout's priced turns (token_count events, model from turn_context).
func readTurns(path string) []codexTurn {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	model := "gpt-5.5"
	var contextWindow *float64
	var turns []codexTurn
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadString('\n')
		line = strings.TrimRight(line, "\r\n")
		if line != "" {
			if v, perr := settings.Parse([]byte(line)); perr == nil && rec(v) != nil {
				o := rec(v)
				payload := rec(o.Get("payload"))
				switch {
				case o.Get("type") == "turn_context":
					if m := strv(payload.Get("model")); payload != nil && m != nil {
						model = *m
					}
				case o.Get("type") == "event_msg" && payload != nil && payload.Get("type") == "token_count":
					var ts *int64
					if s := strv(o.Get("timestamp")); s != nil {
						ts = isoMs(*s)
					}
					if ts == nil {
						break
					}
					info := rec(payload.Get("info"))
					if cw := numv(pick(info, "model_context_window", "modelContextWindow")); cw != nil {
						contextWindow = cw
					}
					raw := pick(info, "last_token_usage", "lastTokenUsage")
					if raw == nil {
						raw = pick(info, "total_token_usage", "totalTokenUsage")
					}
					if u := parseTokens(raw); u != nil {
						turns = append(turns, codexTurn{*ts, *u, model, contextWindow})
					}
				}
			}
		}
		if err == io.EOF || err != nil {
			break
		}
	}
	return turns
}

func (s *Service) costTracking(c costSettings, now time.Time) *CodexCost {
	if c.Enabled != nil && !*c.Enabled {
		return nil
	}
	nowMs := now.UnixMilli()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local).UnixMilli()
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.Local).UnixMilli()
	type win struct {
		CodexWindow
		order []string
		by    map[string]*CodexModel
	}
	wins := []*win{
		{CodexWindow: CodexWindow{ID: "today", Label: "Today", Start: day, End: nowMs}, by: map[string]*CodexModel{}},
		{CodexWindow: CodexWindow{ID: "seven_day", Label: "Last 7 days", Start: nowMs - 7*24*3600_000, End: nowMs}, by: map[string]*CodexModel{}},
		{CodexWindow: CodexWindow{ID: "month", Label: "Month to date", Start: month, End: nowMs}, by: map[string]*CodexModel{}},
	}
	minStart := min(wins[0].Start, wins[1].Start, wins[2].Start)
	files := listRollouts(filepath.Join(codexHome(), "sessions"), minStart)
	cc := &s.codex
	cc.mu.Lock()
	if cc.memo == nil {
		cc.memo = map[string]struct {
			mtime, size int64
			turns       []codexTurn
		}{}
	}
	listed := map[string]bool{}
	for _, f := range files {
		listed[f.path] = true
	}
	for p := range cc.memo {
		if !listed[p] {
			delete(cc.memo, p)
		}
	}
	cc.mu.Unlock()
	for _, f := range files {
		cc.mu.Lock()
		hit, ok := cc.memo[f.path]
		cc.mu.Unlock()
		turns := hit.turns
		if !ok || hit.mtime != f.mtime || hit.size != f.size {
			turns = readTurns(f.path)
			cc.mu.Lock()
			cc.memo[f.path] = struct {
				mtime, size int64
				turns       []codexTurn
			}{f.mtime, f.size, turns}
			cc.mu.Unlock()
		}
		for _, t := range turns {
			rates := ratesFor(t.model, t.contextWindow, c)
			cost := costFor(t.usage, rates)
			for _, w := range wins {
				if t.ts < w.Start || t.ts > w.End {
					continue
				}
				w.Totals.add(t.usage, cost)
				k := rates.Source + ":" + rates.Context + ":" + rates.Model
				m, ok := w.by[k]
				if !ok {
					m = &CodexModel{Model: rates.Model, Rates: rates}
					w.by[k] = m
					w.order = append(w.order, k)
				}
				m.add(t.usage, cost)
			}
		}
	}
	has := false
	out := &CodexCost{Currency: "USD", Basis: "local_codex_token_count", Pricing: "openai_standard_context_window", ScannedFiles: len(files)}
	for _, w := range wins {
		has = has || w.Totals.Turns > 0
		w.Models = []*CodexModel{}
		for _, k := range w.order {
			w.Models = append(w.Models, w.by[k])
		}
		sort.SliceStable(w.Models, func(i, j int) bool { return w.Models[i].CostUSD > w.Models[j].CostUSD })
		out.Windows = append(out.Windows, w.CodexWindow)
	}
	if !has {
		return nil
	}
	return out
}

// ── the account usage ───────────────────────────────────────────────────

func decodeJWT(tok string) *settings.Obj {
	parts := strings.Split(tok, ".")
	if len(parts) < 2 || parts[1] == "" {
		return nil
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return nil
	}
	v, err := settings.Parse(b)
	if err != nil {
		return nil
	}
	return rec(v)
}

func stringField(o *settings.Obj, keys ...string) *string {
	for _, k := range keys {
		if s := strv(get(o, k)); s != nil {
			return s
		}
	}
	return nil
}

func get(o *settings.Obj, k string) any {
	if o == nil {
		return nil
	}
	return o.Get(k)
}

func codexLabel(idToken, accessToken string, accountID *string) string {
	for _, tok := range []string{idToken, accessToken} {
		if s := stringField(decodeJWT(tok), "email", "name", "https://api.openai.com/auth/email"); s != nil {
			return *s
		}
	}
	if accountID != nil {
		id := *accountID
		if len(id) > 8 {
			id = id[:8]
		}
		return "ChatGPT account " + id
	}
	return "ChatGPT account"
}

func local(label string, cost *CodexCost) *Codex {
	at := now()
	return &Codex{Available: true, Label: &label, DailyBuckets: []CodexDay{}, CostTracking: cost, RateLimits: []CodexRateLimit{}, FetchedAt: &at}
}

// codexUsage is fetchCodexUsage: nil unless the codex harness is on; local transcripts alone still make
// a block; a ChatGPT login adds the account's limits (2-min cache, 30 s after a failure).
func (s *Service) codexUsage(ctx context.Context, st settings.Settings, _ view) *Codex {
	if !st.ExtensionEnabled("codex") {
		return nil
	}
	var cs costSettings
	if c, ok := st.Lookup("codex", "cost").(*settings.Obj); ok {
		_ = jsonInto(c, &cs)
	}
	cost := s.costTracking(cs, time.Now())
	auth := readCodexAuth()
	if auth == nil || auth.Get("auth_mode") != "chatgpt" {
		if cost == nil {
			return nil
		}
		return local("Local Codex transcripts", cost)
	}
	tokens := rec(auth.Get("tokens"))
	access, _ := get(tokens, "access_token").(string)
	if access == "" {
		r := "Codex ChatGPT login has no access token"
		return &Codex{DailyBuckets: []CodexDay{}, RateLimits: []CodexRateLimit{}, Reason: &r}
	}
	idTok, _ := get(tokens, "id_token").(string)
	var accountID *string
	if a, ok := get(tokens, "account_id").(string); ok {
		accountID = &a
	} else if b, err := os.ReadFile(filepath.Join(codexHome(), "cloud-config-bundle-cache.json")); err == nil {
		if v, err := settings.Parse(b); err == nil {
			if a, ok := get(rec(get(rec(v), "signed_payload")), "account_id").(string); ok {
				accountID = &a
			}
		}
	}
	key := "default::" + access
	if accountID != nil {
		key = *accountID + "::" + access
	}
	cc := &s.codex
	var out *Codex
	for {
		cc.mu.Lock()
		if e, ok := cc.usage[key]; ok && e.expires > now() {
			cc.mu.Unlock()
			return e.v
		}
		if ch, ok := cc.pending[key]; ok {
			cc.mu.Unlock()
			<-ch
			continue
		}
		ch := make(chan struct{})
		if cc.pending == nil {
			cc.pending = map[string]chan struct{}{}
		}
		cc.pending[key] = ch
		cc.mu.Unlock()
		label := codexLabel(idTok, access, accountID)
		j, ferr := s.fetchCodex(ctx, access, accountID)
		if errors.Is(ferr, errCodexExpired) && CodexRefresh(ctx) == nil {
			if fresh, _ := get(rec(get(readCodexAuth(), "tokens")), "access_token").(string); fresh != "" && fresh != access {
				j, ferr = s.fetchCodex(ctx, fresh, accountID)
			}
		}
		switch {
		case ferr == nil:
			out = NormalizeCodex(label, j, cost)
		case cost != nil:
			out = local(label, cost)
		default:
			r := ferr.Error()
			out = &Codex{DailyBuckets: []CodexDay{}, RateLimits: []CodexRateLimit{}, Reason: &r}
		}
		ttl := int64(vendorCacheMs)
		if !out.Available {
			ttl = vendorFailMs
		}
		cc.mu.Lock()
		if cc.usage == nil {
			cc.usage = map[string]cached[*Codex]{}
		}
		cc.usage[key] = cached[*Codex]{out, now() + ttl}
		delete(cc.pending, key)
		cc.mu.Unlock()
		close(ch)
		return out
	}
}

func jsonInto(o *settings.Obj, dst any) error { return json.Unmarshal(settings.Stringify(o, ""), dst) }

// NormalizeCodex is normalizeCodexUsage.
func NormalizeCodex(label string, j *settings.Obj, cost *CodexCost) *Codex {
	root := rec(j.Get("usage"))
	if root == nil {
		root = rec(j.Get("tokenUsage"))
	}
	if root == nil {
		root = rec(j.Get("token_usage"))
	}
	if root == nil {
		root = j
	}
	if e := strv(j.Get("email")); e != nil {
		label = *e
	}
	at := now()
	return &Codex{Available: true, Label: &label, PlanType: strv(j.Get("plan_type")), Summary: codexSummary(pick(root, "summary")),
		DailyBuckets: codexDays(pick(root, "dailyUsageBuckets", "daily_usage_buckets")), CostTracking: cost,
		RateLimits: CodexRateLimits(j), FetchedAt: &at}
}

func (s *Service) fetchCodex(ctx context.Context, access string, accountID *string) (*settings.Obj, error) {
	headers := map[string]string{"authorization": "Bearer " + access, "accept": "application/json"}
	if accountID != nil && *accountID != "" {
		headers["ChatGPT-Account-Id"] = *accountID
	}
	last := errors.New("Codex usage endpoint unavailable")
	for _, p := range []string{"/api/codex/usage", "/wham/usage"} {
		res, done, err := s.get(ctx, CodexBaseURL+p, headers)
		if err != nil {
			last = err
			continue
		}
		if res.StatusCode < 200 || res.StatusCode > 299 {
			last = fmt.Errorf("HTTP %d", res.StatusCode)
			if res.StatusCode == 401 {
				last = errCodexExpired
			}
			done()
			continue
		}
		b, err := io.ReadAll(res.Body)
		done()
		if err != nil {
			last = err
			continue
		}
		v, err := settings.Parse(b)
		if err != nil {
			last = err
			continue
		}
		if o := rec(v); o != nil {
			return o, nil
		}
		return settings.NewObj(), nil
	}
	return nil, last
}

var errCodexExpired = errors.New("Codex ChatGPT token expired — run `codex login`")

func readCodexAuth() *settings.Obj {
	b, err := os.ReadFile(filepath.Join(codexHome(), "auth.json"))
	if err != nil {
		return nil
	}
	v, err := settings.Parse(b)
	if err != nil {
		return nil
	}
	return rec(v)
}

// CodexRefresh has Codex refresh its own ChatGPT login (a var for tests). The refresh token is
// single-use, so the host never spends it itself — a second spender logs the CLI out. `codex
// app-server`'s account/read {refreshToken:true} runs Codex's own refresh under its auth.json lock and
// writes the new tokens back, where every running codex reloads them. Called only on a 401, so a dead
// login costs one spawn per snapshot until `codex login`.
var CodexRefresh = func(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// The login shell: a host launched from the .app has launchd's PATH, without ~/.local/bin.
	name, args := platform.LoginShellRun(runtime.GOOS, "codex app-server", map[string]string{"SHELL": os.Getenv("SHELL")})
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = os.TempDir()
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	defer func() { _ = in.Close(); _ = cmd.Wait() }() // stdin EOF ends the app-server
	_, _ = io.WriteString(in, `{"id":0,"method":"initialize","params":{"clientInfo":{"name":"stackboard","title":"StackBoard","version":"1"}}}`+"\n"+
		`{"method":"initialized"}`+"\n"+`{"id":1,"method":"account/read","params":{"refreshToken":true}}`+"\n")
	sc := bufio.NewScanner(out)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var msg struct {
			ID    *int `json:"id"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(sc.Bytes(), &msg) != nil || msg.ID == nil || *msg.ID != 1 {
			continue
		}
		if msg.Error != nil {
			return errors.New(msg.Error.Message)
		}
		return nil
	}
	return errors.New("codex app-server exited without answering account/read")
}
