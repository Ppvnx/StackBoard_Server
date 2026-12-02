// Package costs is what the fleet spent (lib/claude_cost.ts + lib/costs.ts): an incremental scan of
// Claude Code's own transcripts into session_cost (TOKENS only, deduped by requestId — one API
// response is written once PER CONTENT BLOCK, each repeating the same usage, so a naive sum nearly
// doubles the bill), and the Costs report, which attributes and prices them on read at list price.
package costs

import (
	"regexp"
	"strings"
)

// Rate is USD per 1M tokens, Anthropic list price. The cache rates are multiples of Input unless
// CacheRead states its own (USD per 1M).
type Rate struct {
	Input, Output float64
	CacheRead     *float64
}

func cr(v float64) *float64 { return &v }

// rates is RATES verbatim from lib/claude_cost.ts.
var rates = map[string]Rate{
	"claude-fable-5-1":  {10, 50, cr(0.25)},
	"claude-fable-5":    {10, 50, nil},
	"claude-mythos-5-1": {10, 50, nil},
	"claude-mythos-5":   {10, 50, nil},
	"claude-opus-5":     {5, 25, nil},
	"claude-opus-4-8":   {5, 25, nil},
	"claude-opus-4-7":   {5, 25, nil},
	"claude-opus-4-6":   {5, 25, nil},
	"claude-opus-4-5":   {5, 25, nil},
	"claude-opus-4-1":   {15, 75, nil},
	"claude-opus-4":     {15, 75, nil},
	"claude-sonnet-5":   {2, 10, nil},
	"claude-sonnet-4-6": {3, 15, nil},
	"claude-sonnet-4-5": {3, 15, nil},
	"claude-sonnet-4":   {3, 15, nil},
	"claude-3-7-sonnet": {3, 15, nil},
	"claude-haiku-4-5":  {1, 5, nil},
	"claude-3-5-haiku":  {0.8, 4, nil},
	// ponytail: no date dimension — 3.8 Flash carries its PROMO price through 2026-12-31 (as TS).
	"gemini-3.8-flash":      {0.75, 3.75, cr(0.075)},
	"gemini-3.6-flash":      {1.5, 7.5, nil},
	"gemini-3.5-flash-lite": {0.3, 2.5, cr(0.03)},
	"gemini-3.5-flash":      {1.5, 9, nil},
	"gemini-3.1-pro":        {2, 12, cr(0.2)},
	"gemini-3.1-flash-lite": {0.25, 1.5, cr(0.025)},
	"gemini-3-flash":        {0.5, 3, cr(0.05)},
	"gemini-2.5-pro":        {1.25, 10, cr(0.125)},
	"gemini-2.5-flash-lite": {0.1, 0.4, cr(0.01)},
	"gemini-2.5-flash":      {0.3, 2.5, cr(0.03)},
}

const (
	cacheRead    = 0.1
	cacheWrite5m = 1.25
	cacheWrite1h = 2
)

var (
	region  = regexp.MustCompile(`^(global|us|eu|apac)\.`)
	vSuffix = regexp.MustCompile(`-v\d+:\d+$`)
	colon   = regexp.MustCompile(`:\d+$`)
	dated   = regexp.MustCompile(`-\d{8}$`)
)

// RateKey reduces a billed model id to a rate key: provenance stripped (ARN path, region, anthropic.,
// Bedrock version, date), then an exact hit, else the LONGEST key k with m == k or m starting k+"-".
func RateKey(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return ""
	}
	if i := strings.LastIndex(m, "/"); i >= 0 {
		m = m[i+1:]
	}
	m = strings.TrimPrefix(region.ReplaceAllString(m, ""), "anthropic.")
	m = colon.ReplaceAllString(vSuffix.ReplaceAllString(m, ""), "")
	m = dated.ReplaceAllString(m, "")
	if _, ok := rates[m]; ok {
		return m
	}
	best := ""
	for k := range rates {
		if (m == k || strings.HasPrefix(m, k+"-")) && len(k) > len(best) {
			best = k
		}
	}
	if best != "" {
		return best
	}
	return m
}

// Tokens are one model's tokens, split the way they are billed. Field order is the stored JSON's.
type Tokens struct {
	Input        float64 `json:"input"`
	CacheWrite5m float64 `json:"cache_write_5m"`
	CacheWrite1h float64 `json:"cache_write_1h"`
	CacheRead    float64 `json:"cache_read"`
	Output       float64 `json:"output"`
	Turns        float64 `json:"turns"`
}

func (t *Tokens) add(o Tokens) {
	t.Input += o.Input
	t.CacheWrite5m += o.CacheWrite5m
	t.CacheWrite1h += o.CacheWrite1h
	t.CacheRead += o.CacheRead
	t.Output += o.Output
	t.Turns += o.Turns
}

// IsPriced: this model's rate is known.
func IsPriced(model string) bool { _, ok := rates[RateKey(model)]; return ok }

// CostOf is USD at model's list price; an unknown model costs 0 (and counts as unpriced).
func CostOf(model string, t Tokens) float64 {
	r, ok := rates[RateKey(model)]
	if !ok {
		return 0
	}
	read := r.Input * cacheRead
	if r.CacheRead != nil {
		read = *r.CacheRead
	}
	return (t.Input*r.Input +
		t.CacheWrite5m*r.Input*cacheWrite5m +
		t.CacheWrite1h*r.Input*cacheWrite1h +
		t.CacheRead*read +
		t.Output*r.Output) / 1_000_000
}

// Mix is CostMix: the same dollars split by which class of token earned them.
type Mix struct {
	Input      float64 `json:"input"`
	CacheWrite float64 `json:"cache_write"`
	CacheRead  float64 `json:"cache_read"`
	Output     float64 `json:"output"`
}

func costMix(model string, t Tokens) Mix {
	return Mix{
		Input:      CostOf(model, Tokens{Input: t.Input}),
		CacheWrite: CostOf(model, Tokens{CacheWrite5m: t.CacheWrite5m, CacheWrite1h: t.CacheWrite1h}),
		CacheRead:  CostOf(model, Tokens{CacheRead: t.CacheRead}),
		Output:     CostOf(model, Tokens{Output: t.Output}),
	}
}
