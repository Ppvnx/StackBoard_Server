// Package langfuse is Langfuse tracing for every session StackBoard spawns (lib/langfuse.ts, the
// bundled `langfuse` extension):
//
//   - Claude Code runs Langfuse's own transcript hook (assets/langfuse) on Stop + SessionEnd, added to
//     every session's --settings file (HookGroup). The keys ride the hook COMMAND, never the session
//     env: the session gets only STACKBOARD_TRACING=langfuse (ClaudeEnv). No hook on Windows.
//   - Codex, agy, pi and one-shot calls have no hook of their own: the host builds OTLP/JSON traces
//     (deterministic ids, so re-sending REPLACES) and POSTs them itself, fire-and-forget (Send).
//
// Off, or with any of url/public_key/secret_key blank, nothing is added and a spawn is unchanged.
package langfuse

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	asset "github.com/Ppvnx/StackBoard_Server/assets/langfuse"
	"github.com/Ppvnx/StackBoard_Server/internal/platform"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// Config is the extension's resolved config; nil when off or incomplete.
type Config struct {
	Host, PK, SK, Auth, UserID string
}

var trailingSlashes = regexp.MustCompile(`/+$`)

// Read is langfuse(): nil while the extension is off or any of the three fields is blank.
func Read(s settings.Settings) *Config {
	if !s.ExtensionEnabled("langfuse") {
		return nil
	}
	get := func(k string) string {
		v, _ := s.Lookup("extensions", "config", "langfuse", k).(string)
		return strings.TrimSpace(v)
	}
	c := &Config{Host: trailingSlashes.ReplaceAllString(get("url"), ""), PK: get("public_key"), SK: get("secret_key"), UserID: get("user_id")}
	if c.Host == "" || c.PK == "" || c.SK == "" {
		return nil
	}
	if c.UserID == "" {
		if u, err := user.Current(); err == nil {
			c.UserID = u.Username
		}
	}
	c.Auth = base64.StdEncoding.EncodeToString([]byte(c.PK + ":" + c.SK))
	return c
}

// ClaudeEnv is langfuseClaudeEnv: the statusline marker only, while tracing is on; nil when off.
func ClaudeEnv(s settings.Settings) *settings.Obj {
	if Read(s) == nil {
		return nil
	}
	return settings.NewObj("STACKBOARD_TRACING", "langfuse")
}

// EnvMap is ClaudeEnv as a plain map, for the seams that take one (oneshot's CLI env, pi's exports).
func EnvMap(s settings.Settings) map[string]string {
	if Read(s) == nil {
		return nil
	}
	return map[string]string{"STACKBOARD_TRACING": "langfuse"}
}

// shq is a POSIX single-quote: the values are typed by the user and land in `sh -c`.
func shq(v string) string { return "'" + strings.ReplaceAll(v, "'", `'\''`) + "'" }

// HookGroup is langfuseHookGroup: the group hooks appends to Stop and SessionEnd; nil when off.
// FLUSH_AT=10 keeps a batch under the 1 MB an edge proxy in front of Langfuse accepts.
func HookGroup(s settings.Settings) *settings.Obj {
	l := Read(s)
	if l == nil {
		return nil
	}
	command := "export LANGFUSE_BASE_URL=" + shq(l.Host) + " LANGFUSE_PUBLIC_KEY=" + shq(l.PK) + " LANGFUSE_SECRET_KEY=" + shq(l.SK) +
		" LANGFUSE_USER_ID=" + shq(l.UserID) + " LANGFUSE_FLUSH_AT=10; " +
		`S="$STACKBOARD_HOOKS_DIR/langfuse/langfuse_hook.py"; ` +
		`if command -v uv >/dev/null 2>&1; then exec uv run --quiet --script "$S"; else exec python3 "$S"; fi`
	return settings.NewObj("hooks", []any{settings.NewObj("type", "command", "command", command)})
}

// EnsureHook writes the embedded hook script to <hooksDir>/langfuse/langfuse_hook.py when it is
// missing or stale. A bundle stages it at build time instead (its hooks dir is read-only).
func EnsureHook(hooksDir string) error {
	p := filepath.Join(hooksDir, "langfuse", "langfuse_hook.py")
	if b, err := os.ReadFile(p); err == nil && string(b) == string(asset.Hook) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, asset.Hook, 0o755)
}

// hookRuntime asks the login shell sessions inherit their PATH from whether the hook can run at all.
func hookRuntime(ctx context.Context) string {
	env := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	name, args := platform.LoginShellRun(runtime.GOOS,
		`command -v uv >/dev/null 2>&1 && echo uv || (python3 -c "import langfuse" 2>/dev/null && echo python3)`, env)
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).Output()
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	return lines[len(lines)-1]
}

// Probe is checkLangfuse: the keys fail silently (a 401 per trace, in a hook nobody reads the log
// of), so it asks Langfuse whose they are — and whether the hook has a runtime at all.
func Probe(ctx context.Context, s settings.Settings) (ok bool, detail, hint string) {
	l := Read(s)
	if l == nil {
		return false, "not configured", "Set URL and keys on the Langfuse card (Extensions)."
	}
	rt := hookRuntime(ctx)
	if rt == "" {
		return false, "no runtime for the tracing hook — sessions send nothing", "Install uv (`brew install uv`); it fetches the Langfuse SDK itself."
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, l.Host+"/api/public/projects", nil)
	req.Header.Set("authorization", "Basic "+l.Auth)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, l.Host + " unreachable — " + err.Error(), ""
	}
	defer res.Body.Close()
	if res.StatusCode == 403 { // authenticated, but an ingestion-only key may not read projects
		return true, l.Host + " · keys accepted (ingestion-only key) · " + rt, ""
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		h := ""
		if res.StatusCode == 401 {
			h = "Check the public/secret key pair."
		}
		return false, fmt.Sprintf("%s answered %d", l.Host, res.StatusCode), h
	}
	var body struct {
		Data []struct {
			Name *string `json:"name"`
		} `json:"data"`
	}
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
		return false, l.Host + " unreachable — " + err.Error(), ""
	}
	name := "?"
	if len(body.Data) > 0 && body.Data[0].Name != nil {
		name = *body.Data[0].Name
	}
	return true, l.Host + " · project " + name + " · " + rt, ""
}

// ── host-side tracing ────────────────────────────────────────────────────

// undef is settings' "undefined" (what Obj.Get answers for an absent key): a value JSON.stringify skips.
var undef = settings.NewObj().Get("")

// absent: undefined or null — what attr() leaves out.
func absent(v any) bool { return v == nil || v == undef }

// KV is one ordered metadata entry; a nil/undefined value is skipped.
type KV struct {
	Key   string
	Value any
}

// Usage is an observation's token usage; nil fields are left out.
type Usage struct{ Input, Output, CacheRead, CacheWrite any }

// Obs is LfObservation. Times are epoch ms. Values (Input, Output, Model, …) are JSON values as
// settings.Parse produces them (string, float64, bool, []any, *settings.Obj); nil/undefined = absent.
type Obs struct {
	Key, ParentKey, Name, Type string
	Start, End                 float64
	Input, Output              any
	Model                      any // string, or absent
	Usage                      *Usage
	Level                      string // "" | ERROR | WARNING
	StatusMessage              any    // string, or absent
	Metadata                   []KV
}

// Trace is LfTrace.
type Trace struct {
	Key, Name, Service string
	SessionID, UserID  any // string, or absent
	Tags               []string
	Input, Output      any
	Observations       []*Obs
}

func hexID(seed string, bytes int) string {
	h := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(h[:])[:bytes*2]
}

const (
	maxFieldChars   = 20_000
	maxRequestBytes = 700_000
)

func utf16Len(s string) int { return len(utf16.Encode([]rune(s))) }

// asText is a string as-is, anything else JSON.stringify'd, clipped at 20 000 UTF-16 units.
func asText(v any) string {
	s, ok := v.(string)
	if !ok {
		s = string(settings.Stringify(v, ""))
	}
	n := utf16Len(s)
	if n <= maxFieldChars {
		return s
	}
	u := utf16.Encode([]rune(s))
	return string(utf16.Decode(u[:maxFieldChars])) + fmt.Sprintf("… [truncated %d chars]", n-maxFieldChars)
}

// jsString is String(n).
func jsString(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

func isInt(f float64) bool { return !math.IsInf(f, 0) && !math.IsNaN(f) && f == math.Trunc(f) }

func attr(key string, v any) *settings.Obj {
	if absent(v) {
		return nil
	}
	val := settings.NewObj()
	switch x := v.(type) {
	case bool:
		val.Set("boolValue", x)
	case float64:
		if isInt(x) {
			val.Set("intValue", jsString(x))
		} else {
			val.Set("stringValue", asText(x))
		}
	case int:
		val.Set("intValue", strconv.Itoa(x))
	case int64:
		val.Set("intValue", strconv.FormatInt(x, 10))
	default:
		val.Set("stringValue", asText(v))
	}
	return settings.NewObj("key", key, "value", val)
}

func num(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	}
	return 0, false
}

// jsRound is Math.round.
func jsRound(f float64) float64 { return math.Floor(f + 0.5) }

func nanos(ms float64) string { return jsString(jsRound(ms) * 1_000_000) }

// Body is otlpBody: the OTLP/JSON request for one trace, in the attribute names Langfuse maps.
func Body(t *Trace) *settings.Obj {
	traceID := hexID("trace:"+t.Key, 16)
	spanID := func(k string) string { return hexID("span:"+t.Key+":"+k, 8) }
	var root *Obs
	for _, o := range t.Observations {
		if o.ParentKey == "" {
			root = o
			break
		}
	}
	spans := make([]any, 0, len(t.Observations))
	for _, o := range t.Observations {
		var usage any
		if u := o.Usage; u != nil {
			m := settings.NewObj()
			for _, kv := range []KV{{"input", u.Input}, {"output", u.Output}, {"cache_read", u.CacheRead}, {"cache_write", u.CacheWrite}} {
				if n, ok := num(kv.Value); ok {
					m.Set(kv.Key, n)
				}
			}
			if m.Len() > 0 {
				usage = m
			}
		}
		var level, tags any
		if o.Level != "" {
			level = o.Level
		}
		if len(t.Tags) > 0 {
			ts := make([]any, len(t.Tags))
			for i, x := range t.Tags {
				ts[i] = x
			}
			tags = ts
		}
		list := []*settings.Obj{
			attr("langfuse.observation.type", o.Type),
			attr("langfuse.observation.input", o.Input),
			attr("langfuse.observation.output", o.Output),
			attr("langfuse.observation.model.name", o.Model),
			attr("gen_ai.request.model", o.Model),
			attr("langfuse.observation.usage_details", usage),
			attr("langfuse.observation.level", level),
			attr("langfuse.observation.status_message", o.StatusMessage),
		}
		for _, kv := range o.Metadata {
			list = append(list, attr("langfuse.observation.metadata."+kv.Key, kv.Value))
		}
		list = append(list,
			attr("langfuse.trace.name", t.Name),
			attr("langfuse.session.id", t.SessionID),
			attr("langfuse.user.id", t.UserID),
			attr("langfuse.trace.tags", tags))
		if o == root {
			list = append(list, attr("langfuse.trace.input", t.Input), attr("langfuse.trace.output", t.Output))
		}
		attrs := []any{}
		for _, a := range list {
			if a != nil {
				attrs = append(attrs, a)
			}
		}
		span := settings.NewObj("traceId", traceID, "spanId", spanID(o.Key))
		if o.ParentKey != "" {
			span.Set("parentSpanId", spanID(o.ParentKey))
		}
		span.Set("name", o.Name).Set("kind", 1.0).Set("startTimeUnixNano", nanos(o.Start)).
			Set("endTimeUnixNano", nanos(math.Max(o.End, o.Start))).Set("attributes", attrs)
		if o.Level == "ERROR" {
			msg := ""
			if s, ok := o.StatusMessage.(string); ok {
				msg = s
			}
			span.Set("status", settings.NewObj("code", 2.0, "message", msg))
		}
		spans = append(spans, span)
	}
	return settings.NewObj("resourceSpans", []any{settings.NewObj(
		"resource", settings.NewObj("attributes", []any{attr("service.name", t.Service)}),
		"scopeSpans", []any{settings.NewObj("scope", settings.NewObj("name", "stackboard"), "spans", spans)},
	)})
}

// Bodies is otlpBodies: the trace as request bodies, each with spans totalling ≤700 000 chars.
func Bodies(t *Trace) []string {
	whole := Body(t)
	rs := whole.Get("resourceSpans").([]any)[0].(*settings.Obj)
	ss := rs.Get("scopeSpans").([]any)[0].(*settings.Obj)
	spans := ss.Get("spans").([]any)
	wrap := func(part []any) string {
		ss.Set("spans", part)
		return string(settings.Stringify(whole, ""))
	}
	var out []string
	var part []any
	size := 0
	for _, sp := range spans {
		n := utf16Len(string(settings.Stringify(sp, "")))
		if len(part) > 0 && size+n > maxRequestBytes {
			out = append(out, wrap(part))
			part, size = nil, 0
		}
		part = append(part, sp)
		size += n
	}
	if len(part) > 0 {
		out = append(out, wrap(part))
	}
	return out
}

// Sender sends traces for one host.
type Sender struct {
	Settings func() settings.Settings
	// TaskTags is langfuseTaskTags' lookup: the task's key + repo names (nil = no task tags).
	TaskTags func(taskID int64) []string
	HTTP     *http.Client
}

// Tags is langfuseTaskTags: a task's key and repos, or nil when tracing is off.
func (s *Sender) Tags(taskID int64) []string {
	if taskID == 0 || s.TaskTags == nil || Read(s.Settings()) == nil {
		return nil
	}
	return s.TaskTags(taskID)
}

// Send is sendLangfuseTrace: a no-op while off; never blocks the caller, never fails it.
func (s *Sender) Send(t *Trace, taskID int64) {
	l := Read(s.Settings())
	if l == nil || len(t.Observations) == 0 {
		return
	}
	cp := *t
	if absent(cp.UserID) {
		cp.UserID = l.UserID
	}
	cp.Tags = append(append([]string{}, t.Tags...), s.Tags(taskID)...)
	client := s.HTTP
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	for _, body := range Bodies(&cp) {
		go func(body string) {
			req, _ := http.NewRequest(http.MethodPost, l.Host+"/api/public/otel/v1/traces", strings.NewReader(body))
			req.Header.Set("authorization", "Basic "+l.Auth)
			req.Header.Set("content-type", "application/json")
			req.Header.Set("x-langfuse-ingestion-version", "4")
			res, err := client.Do(req)
			if err != nil {
				log.Printf("[langfuse] %s trace not sent: %v", t.Service, err)
				return
			}
			res.Body.Close()
			if res.StatusCode < 200 || res.StatusCode > 299 {
				log.Printf("[langfuse] %s trace rejected: HTTP %d", t.Service, res.StatusCode)
			}
		}(body)
	}
}
