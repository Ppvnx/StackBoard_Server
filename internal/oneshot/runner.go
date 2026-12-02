// Package oneshot is every single-turn LLM call the host makes (lib/llm.ts, lib/llm_backends.ts,
// lib/oneshot_agent.ts, lib/oneshot_log.ts): the Judge and every other one-shot agent, by ROLE through
// settings.launcher_roles, over one of three backends, each call leaving a oneshot_run row.
//
// The rules every caller relies on:
//   - Nothing reaches a model except through the runners here (the backends are unexported), and every
//     call names its agent — that is what puts it on the Runs tab.
//   - The launcher resolves through ResolveOneshotLauncher: the first API-typed launcher, never
//     default_launcher (a CLI fallback under an OAuth seat with --bare failed every call).
//   - Every consumer fails SAFE and retries on its next pass; FailureStreak is the shared down-signal.
package oneshot

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"hash/fnv"
	"math"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// Deps are what a Runner reads and writes.
type Deps struct {
	DB       *sql.DB
	Bus      *bus.Bus
	Settings func() settings.Settings
	// LangfuseEnv is langfuseClaudeEnv() for the CLI path's --settings env (google-monitoring-extensions);
	// nil = none.
	LangfuseEnv func() map[string]string
	// Trace sends one Langfuse generation per non-cached call (sendLangfuseTrace); nil = off.
	Trace func(TraceEntry)
}

// Runner runs one-shot calls. Construct it once (Init) — it owns the agent runner's prompt cache.
type Runner struct {
	Deps
	mu    sync.Mutex
	cache []cacheEntry // LRU, most recent last
}

type cacheEntry struct {
	key     string
	outputs map[string]string
}

var std atomic.Pointer[Runner]

// Init builds THE runner the package-level functions (Call, RunText, RunAgent, StreamAgent) use.
func Init(d Deps) *Runner {
	r := &Runner{Deps: d}
	std.Store(r)
	return r
}

// Default is the runner Init built (nil before).
func Default() *Runner { return std.Load() }

var (
	errNotReady = errors.New("one-shot runner not initialised")
	// errUnnamed: TS makes agentId a compile-time requirement; Go refuses the call instead.
	errUnnamed = errors.New("a one-shot call must name its agent (AgentID)")
)

func (r *Runner) settings() (settings.Settings, *agents.Settings) {
	s := r.Settings()
	as, err := agents.ParseSettings(settings.Stringify(s.Doc(), ""))
	if err != nil {
		as = &agents.Settings{}
	}
	return s, as
}

// ── free-text calls (lib/llm.ts) ────────────────────────────────────────────

// Opts are a free-text one-shot's knobs (runOneShot).
type Opts struct {
	// AgentID names the agent the call is logged as — REQUIRED: an anonymous call is invisible on the
	// Runs tab and unattributable to anything the user can edit or switch off.
	AgentID string
	TaskID  int64 // 0 = none
	System  string
	// MaxTokens defaults to 1024; Timeout to 30s.
	MaxTokens int
	Timeout   time.Duration
	// Launcher names the launcher outright; "" = the role's (Call) or the Judge's.
	Launcher string
}

// Call is the shared contract every Wave-3 caller codes against: one free-text call by ROLE. role is a
// settings.launcher_roles key ("oneshot_easy", "oneshot_medium"); "" means the Judge's launcher, as
// runOneShot defaults. opts.Launcher, when set, wins over the role. prompt is the user turn.
func Call(ctx context.Context, role, prompt string, opts Opts) (string, error) {
	r := Default()
	if r == nil {
		return "", errNotReady
	}
	if opts.Launcher == "" && role != "" {
		_, as := r.settings()
		opts.Launcher = as.LauncherRoles[role]
	}
	return r.RunText(ctx, prompt, opts)
}

// RunText is runOneShot: system prompt + one user turn → text, logged as opts.AgentID. API providers
// POST directly (classifier mode: every call through here is a short structured output, so reasoning
// is off); anything else cold-boots `claude -p --bare`.
func (r *Runner) RunText(ctx context.Context, user string, opts Opts) (string, error) {
	if opts.AgentID == "" {
		return "", errUnnamed
	}
	s, as := r.settings()
	name := opts.Launcher
	if name == "" {
		name = agents.JudgeLauncherName(as)
	}
	l := as.ResolveOneshotLauncher(name)
	maxTokens := opts.MaxTokens
	if maxTokens == 0 {
		maxTokens = 1024
	}
	timeout := opts.Timeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	started := time.Now()
	env := pty.LauncherEnv(l, s)
	var text string
	var usage *Usage
	var err error
	switch l.Type {
	case "anthropic-api", "openai-api":
		text, usage, err = callByAPI(ctx, l, env, opts.System, user, timeout, maxTokens)
	default:
		text, usage, err = r.textCLI(ctx, as, l, env, opts.System, user, timeout)
	}
	e := entry{AgentID: opts.AgentID, TaskID: opts.TaskID, StartedAt: started.Unix(),
		DurationMs: time.Since(started).Milliseconds(), Launcher: l.Name, Model: l.Model, OK: err == nil,
		System: opts.System, User: user}
	if err != nil {
		e.Reason = err.Error()
	} else {
		e.Usage, e.Text = usage, &text
	}
	r.record(e)
	return text, err
}

// callByAPI picks the API backend for an API-typed launcher, or the missing-credential failure.
func callByAPI(ctx context.Context, l agents.EffectiveLauncher, env *pty.Env, system, user string, timeout time.Duration, maxTokens int) (string, *Usage, error) {
	get := func(k string) string { v, _ := env.Get(k); return jsTrim(v) }
	if l.Type == "anthropic-api" {
		base, key := get("ANTHROPIC_BASE_URL"), get("ANTHROPIC_API_KEY")
		if base == "" || key == "" || l.Model == "" {
			return "", nil, errors.New("anthropic-api launcher missing ANTHROPIC_BASE_URL / ANTHROPIC_API_KEY / model")
		}
		return callAPI(ctx, base, key, l.Model, system, user, timeout, maxTokens)
	}
	base, key := get("OPENAI_BASE_URL"), get("OPENAI_API_KEY")
	if base == "" {
		base = "https://api.openai.com/v1"
	}
	if key == "" || l.Model == "" {
		return "", nil, errors.New("openai-api launcher missing OPENAI_API_KEY / model")
	}
	return callOpenAI(ctx, base, key, l.Model, system, user, timeout, maxTokens, true)
}

// ── agents with declared outputs (lib/oneshot_agent.ts) ─────────────────────

const (
	defaultAgentTimeout   = 10 * time.Second
	defaultAgentMaxTokens = 256
	cacheMax              = 64
)

// AgentOpts are runOneshotAgent's options.
type AgentOpts struct {
	Cwd    string // the CLI fallback's working dir ("" = the host's)
	TaskID int64  // 0 = none
	FlowID string // "" = none
}

// Outcome is a one-shot agent's result: its declared outputs, or why it failed.
type Outcome struct {
	OK      bool
	Outputs map[string]string
	Reason  string
}

// RunAgent is runOneshotAgent: cache-check, resolve the launcher, call the matching backend, parse the
// declared outputs, log the call (a cache hit as cached=1; a failed parse still records its usage — the
// model answered and billed). inputs are the agent's mapped inputs IN ORDER (see RenderTemplate).
func (r *Runner) RunAgent(ctx context.Context, a agents.Agent, inputs [][2]string, o AgentOpts) Outcome {
	started := time.Now()
	s, as := r.settings()
	l := as.ResolveOneshotLauncher(a.LauncherName)
	system, user := BuildPrompts(a, inputs)
	maxTokens := a.MaxTokens
	if maxTokens == 0 {
		maxTokens = defaultAgentMaxTokens
	}
	e := entry{AgentID: a.ID, FlowID: o.FlowID, TaskID: o.TaskID, StartedAt: started.Unix(),
		Launcher: l.Name, Model: l.Model, System: system, User: user}
	key := a.ID + ":" + fnvHex(system) + ":" + fnvHex(user) + ":" + strconv.Itoa(maxTokens)
	out := func(oc Outcome) Outcome {
		e.DurationMs = time.Since(started).Milliseconds()
		e.OK, e.Outputs, e.Reason = oc.OK, oc.Outputs, oc.Reason
		r.record(e)
		return oc
	}
	if cached := r.cacheGet(key); cached != nil {
		e.Cached = true
		return out(Outcome{OK: true, Outputs: cached})
	}
	timeout := defaultAgentTimeout
	if a.TimeoutSec > 0 {
		timeout = time.Duration(a.TimeoutSec) * time.Second
	}
	env := pty.LauncherEnv(l, s)
	var raw string
	var err error
	switch l.Type {
	case "anthropic-api", "openai-api":
		raw, e.Usage, err = callByAPI(ctx, l, env, system, user, timeout, maxTokens)
	default:
		cwd := o.Cwd
		if cwd == "" {
			cwd, _ = os.Getwd()
		}
		raw, e.Usage, err = r.callCLI(ctx, as, l, env, system, user, timeout, cwd)
	}
	if err != nil {
		return out(Outcome{Reason: err.Error()})
	}
	e.Raw = raw
	parsed := ParseOutputs(a.Outputs, raw)
	if parsed.OK {
		r.cacheSet(key, parsed.Outputs)
	}
	return out(parsed)
}

func fnvHex(s string) string {
	h := fnv.New32a()
	h.Write([]byte(s))
	return strconv.FormatUint(uint64(h.Sum32()), 16)
}

// ponytail: a 64-entry slice LRU with a linear scan; a map index if the cap ever grows.
func (r *Runner) cacheGet(key string) map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, c := range r.cache {
		if c.key == key {
			r.cache = append(slices.Delete(r.cache, i, i+1), c)
			return c.outputs
		}
	}
	return nil
}

func (r *Runner) cacheSet(key string, v map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cache = slices.DeleteFunc(r.cache, func(c cacheEntry) bool { return c.key == key })
	r.cache = append(r.cache, cacheEntry{key, v})
	if len(r.cache) > cacheMax {
		r.cache = r.cache[len(r.cache)-cacheMax:]
	}
}

// RenderTemplate is renderTemplate (lib/auto_start.ts): sequential replaceAll of `{key}` in the values'
// ORDER — a value holding `{other}` can be substituted by a later key, and unknown placeholders stay
// verbatim. Go maps are unordered, hence the ordered pairs.
func RenderTemplate(tpl string, values [][2]string) string {
	for _, kv := range values {
		tpl = strings.ReplaceAll(tpl, "{"+kv[0]+"}", kv[1])
	}
	return tpl
}

// BuildPrompts renders an agent's system and user prompts from its mapped inputs.
func BuildPrompts(a agents.Agent, inputs [][2]string) (system, user string) {
	return RenderTemplate(a.SystemPrompt, inputs), RenderTemplate(a.UserTemplate, inputs)
}

var (
	reThink    = regexp.MustCompile(`(?i)^<think>[\s\S]*?</think>\s*`)
	reFenceIn  = regexp.MustCompile("(?i)^```(?:json)?\\s*")
	reFenceOut = regexp.MustCompile("(?i)\\s*```$")
)

// ParseOutputs is parseOneshotOutputs: no declared outputs means free-form text ({text: trimmed});
// otherwise strip a leading <think>…</think> and a ```json fence, parse JSON, then per key: missing →
// default, else dropped when optional, else a failure; boolean → "true"/"false" (v === true); enum →
// must be listed; string → clipped to maxLen, then the default when empty.
func ParseOutputs(outputs []agents.OutputKey, raw string) Outcome {
	if len(outputs) == 0 {
		return Outcome{OK: true, Outputs: map[string]string{"text": jsTrim(raw)}}
	}
	stripped := reThink.ReplaceAllString(jsTrim(raw), "")
	stripped = reFenceOut.ReplaceAllString(reFenceIn.ReplaceAllString(stripped, ""), "")
	var v any
	if json.Unmarshal([]byte(stripped), &v) != nil {
		return Outcome{Reason: "unparseable output JSON: " + head16(stripped, 120)}
	}
	parsed, _ := v.(map[string]any) // ponytail: a non-object answer reads as "every key missing"
	out := map[string]string{}
	for _, o := range outputs {
		val, ok := parsed[o.Key]
		if !ok || val == nil {
			if o.Default != nil {
				out[o.Key] = *o.Default
				continue
			}
			if o.Optional != nil && *o.Optional {
				continue
			}
			return Outcome{Reason: "output missing " + o.Key}
		}
		switch o.Type {
		case "boolean":
			out[o.Key] = strconv.FormatBool(val == true)
		case "enum":
			s := jsString(val)
			if o.Enum != nil && !slices.Contains(o.Enum, s) {
				return Outcome{Reason: "output " + o.Key + " not allowed: " + s}
			}
			out[o.Key] = s
		default:
			s := jsString(val)
			if o.MaxLen > 0 {
				s = head16(s, o.MaxLen)
			}
			if s == "" && o.Default != nil {
				s = *o.Default
			}
			out[o.Key] = s
		}
	}
	return Outcome{OK: true, Outputs: out}
}

// jsString is String(v) for a JSON value.
func jsString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case bool:
		return strconv.FormatBool(t)
	case float64:
		if math.Abs(t) >= 1e21 { // ponytail: JS's exponent forms for tiny numbers are not reproduced
			return strconv.FormatFloat(t, 'g', -1, 64)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case []any:
		parts := make([]string, len(t))
		for i, e := range t {
			if e != nil {
				parts[i] = jsString(e)
			}
		}
		return strings.Join(parts, ",")
	case map[string]any:
		return "[object Object]"
	}
	return "null"
}

// ── helpers ─────────────────────────────────────────────────────────────────

// marshal is JSON with no HTML escaping (prompts hold <, > and &).
func marshal(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSpace(b.Bytes()), nil
}

// jsTrim is String.prototype.trim.
func jsTrim(s string) string { return strings.TrimFunc(s, jsSpace) }

func jsSpace(r rune) bool { return unicode.IsSpace(r) || r == 0xFEFF }

var reWS = regexp.MustCompile(`\s+`)

func collapseWS(s string) string { return reWS.ReplaceAllString(s, " ") }

// head16 is s.slice(0, n) in UTF-16 units (a surrogate pair is never split: Go drops the whole rune).
func head16(s string, n int) string {
	units := 0
	for i, r := range s {
		w := 1
		if r >= 0x10000 {
			w = 2
		}
		if units+w > n {
			return s[:i]
		}
		units += w
	}
	return s
}

// tail16 is s.slice(-n) in UTF-16 units.
func tail16(s string, n int) string {
	units := 0
	for i := len(s); i > 0; {
		r, size := utf8.DecodeLastRuneInString(s[:i])
		w := 1
		if r >= 0x10000 {
			w = 2
		}
		if units+w > n {
			return s[i:]
		}
		units += w
		i -= size
	}
	return s
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
