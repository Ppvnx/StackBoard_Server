// Package harness is the shared leaf of the non-Claude session backends (internal/harness/codex,
// agy, pi) and the cross-harness handoff (internal/handoff): the TS ResolvedMcpServer wire shape,
// JavaScript string arithmetic, tail reads and the `.agents/.gitignore` writer. The builders that
// hand these to pty.Start live in internal/harness/launch.
package harness

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/Ppvnx/StackBoard_Server/internal/pty"
)

// ── JS strings ───────────────────────────────────────────────────────────────
// TS "chars" are UTF-16 code units: every .length and .slice() budget below counts them. Go cuts
// on a code-point boundary instead, so a slice that would split a surrogate pair keeps it whole on
// the dropped side (JS would leave a lone surrogate, which UTF-8 cannot carry anyway).

// Len16 is String.length.
func Len16(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}

// Head16 is s.slice(0, n) for n ≥ 0.
func Head16(s string, n int) string {
	used := 0
	for i, r := range s {
		w := utf16.RuneLen(r)
		if used+w > n {
			return s[:i]
		}
		used += w
	}
	return s
}

// Tail16 is s.slice(-n) for n > 0 (n ≤ 0 is JS's slice(-0) = the whole string).
func Tail16(s string, n int) string {
	if n <= 0 {
		return s
	}
	used := 0
	for i := len(s); i > 0; {
		r, size := utf8.DecodeLastRuneInString(s[:i])
		w := utf16.RuneLen(r)
		if used+w > n {
			return s[i:]
		}
		used += w
		i -= size
	}
	return s
}

// Slice16 is s.slice(start): a negative start counts from the end.
func Slice16(s string, start int) string {
	if start < 0 {
		return Tail16(s, -start)
	}
	used := 0
	for i, r := range s {
		if used >= start {
			return s[i:]
		}
		used += utf16.RuneLen(r)
	}
	return ""
}

// MaxToolChars is the per-payload clip for a tool call or result carried in a handoff or read back
// from a transcript (lib/claude_to_codex.mjs MAX_TOOL_CHARS).
const MaxToolChars = 2000

// Clip is `s.length > n ? s.slice(0, n) + "… [+<rest> chars]" : s`.
func Clip(s string, n int) string {
	if l := Len16(s); l > n {
		return Head16(s, n) + "… [+" + strconv.Itoa(l-n) + " chars]"
	}
	return s
}

// ── JSON ─────────────────────────────────────────────────────────────────────

// JSON is JSON.stringify(v): compact, no HTML escaping (a hook command holds `>` and `&`).
func JSON(v any) string {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	_ = e.Encode(v)
	return strings.TrimSuffix(b.String(), "\n")
}

// JSONIndent is JSON.stringify(v, null, 2).
func JSONIndent(v any) string {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	e.SetIndent("", "  ")
	_ = e.Encode(v)
	return strings.TrimSuffix(b.String(), "\n")
}

// Obj is a JSON object that keeps its keys in insertion order (a JS object literal), so a file TS
// compared or pinned byte-for-byte comes out the same.
type Obj []KV

// KV is one member of an Obj.
type KV struct {
	K string
	V any
}

// O builds an Obj from alternating keys and values: O("id", id, "transport", "stdio").
func O(kv ...any) Obj {
	o := make(Obj, 0, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		o = append(o, KV{kv[i].(string), kv[i+1]})
	}
	return o
}

// Add appends one member.
func (o Obj) Add(k string, v any) Obj { return append(o, KV{k, v}) }

// Set replaces k's value in place (a JS assignment to an existing key), or appends it.
func (o Obj) Set(k string, v any) Obj {
	for i := range o {
		if o[i].K == k {
			o[i].V = v
			return o
		}
	}
	return o.Add(k, v)
}

func (o Obj) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, kv := range o {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(JSON(kv.K))
		b.WriteByte(':')
		b.WriteString(JSON(kv.V))
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// JSString is raw when it is a JSON string (typeof v === "string"); false for null, a number, ….
func JSString(raw json.RawMessage) (string, bool) {
	var s string
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

// Stringify is JSON.stringify(v ?? {}) of a value read from a transcript: its own text, compacted
// (key order and number spelling kept, as JS's round trip keeps them for what JS wrote).
func Stringify(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return "{}"
	}
	var b bytes.Buffer
	if json.Compact(&b, raw) != nil {
		return string(raw)
	}
	return b.String()
}

// Display is `${v}` of a value read from JSON: a string as itself, absent as "undefined", an
// object as "[object Object]", anything else as its literal.
func Display(raw json.RawMessage) string {
	if s, ok := JSString(raw); ok {
		return s
	}
	switch {
	case len(raw) == 0:
		return "undefined"
	case raw[0] == '{':
		return "[object Object]"
	}
	return Stringify(raw)
}

// ── MCP servers ──────────────────────────────────────────────────────────────

// OAuth is the pre-registered client an http MCP server may carry (Settings → MCP oauth).
type OAuth struct {
	ClientID     string
	CallbackPort any // JS Number() of whatever was stored; nil = absent
}

// ParseOAuth reads a server's stored oauth object (nil when absent or unparseable).
func ParseOAuth(raw json.RawMessage) *OAuth {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return nil
	}
	o := &OAuth{CallbackPort: m["callbackPort"]}
	o.ClientID, _ = m["clientId"].(string)
	return o
}

// ServerJSON is a resolved server as TS's ResolvedMcpServer serialises it — {id, transport, command,
// args, env?} or {id, transport, url, headers?, oauth?} — what pi's run config and the agy plugin
// carry. Env and header keys come out sorted (Go maps have no insertion order); every reader parses.
func ServerJSON(s pty.McpServer) Obj {
	if s.Transport == "http" {
		o := O("id", s.ID, "transport", "http", "url", s.URL)
		if len(s.Headers) > 0 {
			o = o.Add("headers", s.Headers)
		}
		if len(s.OAuth) > 0 && string(s.OAuth) != "null" {
			o = o.Add("oauth", s.OAuth)
		}
		return o
	}
	args := s.Args
	if args == nil {
		args = []string{}
	}
	o := O("id", s.ID, "transport", "stdio", "command", s.Command, "args", args)
	if len(s.Env) > 0 {
		o = o.Add("env", s.Env)
	}
	return o
}

// ── files ────────────────────────────────────────────────────────────────────

// ReadTail is the last maxBytes of path: its text, whether the read started mid-file, and false when
// it cannot be read.
func ReadTail(path string, maxBytes int64) (string, bool, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", false, false
	}
	start := max(0, st.Size()-maxBytes)
	buf, err := io.ReadAll(io.NewSectionReader(f, start, st.Size()-start))
	if err != nil {
		return "", false, false
	}
	return string(buf), start > 0, true
}

// Lines is text.split("\n").filter(Boolean).
func Lines(text string) []string {
	var out []string
	for _, l := range strings.Split(text, "\n") {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

// TailLines is ReadTail as non-empty lines, the partial first one dropped when the read started
// mid-file; nil when the file cannot be read.
func TailLines(path string, maxBytes int64) []string {
	text, truncated, ok := ReadTail(path, maxBytes)
	if !ok {
		return nil
	}
	lines := Lines(text)
	if truncated && len(lines) > 0 {
		lines = lines[1:]
	}
	if lines == nil {
		lines = []string{}
	}
	return lines
}

// IgnoreInAgentsDir lists StackBoard's generated files in <cwd>/.agents/.gitignore (appending only
// the entries the file does not mention yet), so a session never shows them in git status.
func IgnoreInAgentsDir(cwd string, entries []string) error {
	path := filepath.Join(cwd, ".agents", ".gitignore")
	b, _ := os.ReadFile(path)
	existing := string(b)
	var add []string
	for _, e := range entries {
		if !strings.Contains(existing, e) {
			add = append(add, e)
		}
	}
	if len(add) == 0 {
		return nil
	}
	if existing != "" && !strings.HasSuffix(existing, "\n") {
		existing += "\n"
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(existing+strings.Join(add, "\n")+"\n"), 0o644)
}

// IsDir reports whether p exists and is a directory (existsSync && statSync().isDirectory()).
func IsDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// Exists is existsSync.
func Exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
