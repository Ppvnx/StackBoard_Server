package api

// The shared /api/v2 primitives — lib/api_v2/primitives.ts. TS infers its wire types from zod schemas
// whose parse OUTPUT ships; Go has no parse step on the way out, so what a zod transform did there
// (0/1 → boolean, seconds → milliseconds, the page cut) is a helper here, called by the presenter.

import (
	"bytes"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

// ── scalars ───────────────────────────────────────────────────────────────

// Ms is a SQLite unixepoch() SECONDS stamp as the epoch MILLISECONDS every v2 timestamp is.
func Ms(seconds int64) int64 { return seconds * 1000 }

// MsOrNull is Ms for a stamp that may never have been set (nil ships as null).
func MsOrNull(seconds *int64) *int64 {
	if seconds == nil {
		return nil
	}
	ms := Ms(*seconds)
	return &ms
}

var isoOffsetNoColon = regexp.MustCompile(`([+-]\d\d)(\d\d)$`)

// IsoMs is an external ISO-8601 instant (a gh or Jira timestamp) as epoch ms; nil when absent or
// unparseable, never a NaN. Date-only reads as UTC midnight, as Date.parse does.
// ponytail: RFC 3339 (+ Jira's colon-less offset) and date-only — not Date.parse's whole legacy
// grammar, which no source this host reads emits.
func IsoMs(iso string) *int64 {
	if iso == "" {
		return nil
	}
	s := isoOffsetNoColon.ReplaceAllString(iso, "$1:$2")
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			ms := t.UnixMilli()
			return &ms
		}
	}
	return nil
}

// Bool01 is the `bool` primitive: SQLite has no boolean, so rows carry 0/1. It accepts a boolean or
// 0/1 on the way in (a JSON body, or a column scanned from a row) and always EMITS a real boolean.
type Bool01 bool

func (b *Bool01) UnmarshalJSON(data []byte) error {
	switch strings.TrimSpace(string(data)) {
	case "true", "1":
		*b = true
	case "false", "0":
		*b = false
	default:
		return fmt.Errorf("expected a boolean or 0/1, got %s", data)
	}
	return nil
}

// Scan reads an INTEGER 0/1 (or a boolean) column.
func (b *Bool01) Scan(src any) error {
	switch v := src.(type) {
	case int64:
		if v != 0 && v != 1 {
			return fmt.Errorf("Bool01: %d is not 0/1", v)
		}
		*b = v == 1
	case bool:
		*b = Bool01(v)
	default:
		return fmt.Errorf("Bool01: cannot scan %T", src)
	}
	return nil
}

// Value stores it back as 0/1.
func (b Bool01) Value() (driver.Value, error) {
	if b {
		return int64(1), nil
	}
	return int64(0), nil
}

// ── collections ───────────────────────────────────────────────────────────

// Collection is a bounded collection, returned whole: {"items": [...]}. Most of StackBoard is this.
type Collection[T any] struct {
	Items []T `json:"items"`
}

// Items wraps a list; nil ships as [] (zod's z.array never accepts null).
func Items[T any](items []T) Collection[T] {
	if items == nil {
		items = []T{}
	}
	return Collection[T]{items}
}

// PagedCollection is a page of a genuinely UNBOUNDED collection. NextCursor is opaque: handed back
// as ?cursor= for the following page; nil (null) means that was the last one.
type PagedCollection[T any] struct {
	Items      []T     `json:"items"`
	NextCursor *string `json:"next_cursor"`
}

// Page cuts an over-fetched row list into a page. Ask the store for limit+1 rows: the extra one is
// how a next page is known to exist without a second count query. cursorOf names the value the
// following request resumes after.
func Page[T any](rows []T, limit int, cursorOf func(T) string) PagedCollection[T] {
	more := len(rows) > limit
	items := rows
	if more {
		items = rows[:limit]
	}
	if items == nil {
		items = []T{}
	}
	var next *string
	if more && len(items) > 0 {
		c := cursorOf(items[len(items)-1])
		next = &c
	}
	return PagedCollection[T]{items, next}
}

// ── query strings ─────────────────────────────────────────────────────────

// Issue is one RAW zod issue, keys in zod's order — what a TS route ships as `details` when it
// answers invalidRequest("bad query parameters", parsed.error.issues). (Body failures ship the
// flattened {path, message} instead; see internal/contract.)
type Issue []kv

type kv struct {
	k string
	v any
}

func (is Issue) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false) // JSON.stringify leaves "<=" alone
	b.WriteByte('{')
	for i, p := range is {
		if i > 0 {
			b.WriteByte(',')
		}
		if err := enc.Encode(p.k); err != nil {
			return nil, err
		}
		b.Truncate(b.Len() - 1) // Encode's newline
		b.WriteByte(':')
		if err := enc.Encode(p.v); err != nil {
			return nil, err
		}
		b.Truncate(b.Len() - 1)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// Path is the issue's path, for tests and logs.
func (is Issue) Path() string {
	for _, p := range is {
		if p.k == "path" {
			if parts, ok := p.v.([]any); ok && len(parts) > 0 {
				return fmt.Sprint(parts[0])
			}
		}
	}
	return ""
}

// Query reads a query string the way a TS route's
// `schema.safeParse(Object.fromEntries(new URL(req.url).searchParams))` does: the LAST value of a
// repeated key wins, every field is checked, and the issues collect in field order. Read the fields
// in the schema's declaration order, then return Err().
type Query struct {
	vals   url.Values
	issues []Issue
}

func NewQuery(r *http.Request) *Query { return &Query{vals: r.URL.Query()} }

func (q *Query) raw(key string) (string, bool) {
	vs := q.vals[key]
	if len(vs) == 0 {
		return "", false
	}
	return vs[len(vs)-1], true
}

// Int is z.coerce.number().int() with the rule's bounds. ok is false when the key is absent and the
// rule has no Default (zod's .optional()), or when the value failed (an issue was recorded).
func (q *Query) Int(key string, rule IntRule) (n int64, ok bool) {
	s, present := q.raw(key)
	if !present {
		if rule.Default != nil {
			return *rule.Default, true
		}
		return 0, false
	}
	n, issues := coerceInt(key, s, rule)
	q.issues = append(q.issues, issues...)
	return n, len(issues) == 0
}

// String is z.string() with an optional .min(n) (in UTF-16 units, as JavaScript counts).
func (q *Query) String(key string, min int) (s string, ok bool) {
	s, present := q.raw(key)
	if !present {
		return "", false
	}
	if n := len(utf16.Encode([]rune(s))); n < min {
		q.issues = append(q.issues, Issue{{"origin", "string"}, {"code", "too_small"}, {"minimum", min},
			{"inclusive", true}, {"path", []any{key}},
			{"message", fmt.Sprintf("Too small: expected string to have >=%d characters", min)}})
		return "", false
	}
	return s, true
}

// Issues are what failed so far.
func (q *Query) Issues() []Issue { return q.issues }

// Err is the 400 the TS routes answer for a query that failed: "bad query parameters" carrying the raw
// zod issues; nil when every field passed.
func (q *Query) Err() error {
	if len(q.issues) == 0 {
		return nil
	}
	return Invalid("bad query parameters", q.issues)
}

// IntRule is a z.coerce.number().int() chain: .min(Min) / .max(Max) / .positive() / .default(Default).
type IntRule struct {
	Min, Max, Default *int64
	Positive          bool
}

// I is a pointer to n, for IntRule literals.
func I(n int64) *int64 { return &n }

const maxSafe = 1<<53 - 1

// coerceInt runs one value through z.coerce.number().int()…: Number(s), then the type check, then the
// int format (which aborts the rest), then the safe-range note, then min / positive / max in order.
func coerceInt(key, s string, rule IntRule) (int64, []Issue) {
	path := []any{key}
	f := JSNumber(s)
	if math.IsNaN(f) || math.IsInf(f, 0) {
		received := "NaN"
		msg := "Invalid input: expected number, received NaN"
		if math.IsInf(f, 0) {
			received, msg = "Infinity", "Invalid input: expected number, received number"
		}
		return 0, []Issue{{{"expected", "number"}, {"code", "invalid_type"}, {"received", received},
			{"path", path}, {"message", msg}}}
	}
	if f != math.Trunc(f) {
		return 0, []Issue{{{"expected", "int"}, {"format", "safeint"}, {"code", "invalid_type"},
			{"path", path}, {"message", "Invalid input: expected int, received number"}}}
	}
	var out []Issue
	switch {
	case f > maxSafe:
		out = append(out, Issue{{"code", "too_big"}, {"maximum", int64(maxSafe)},
			{"note", "Integers must be within the safe integer range."}, {"origin", "int"},
			{"inclusive", true}, {"path", path}, {"message", fmt.Sprintf("Too big: expected int to be <=%d", int64(maxSafe))}})
	case f < -maxSafe:
		out = append(out, Issue{{"code", "too_small"}, {"minimum", int64(-maxSafe)},
			{"note", "Integers must be within the safe integer range."}, {"origin", "int"},
			{"inclusive", true}, {"path", path}, {"message", fmt.Sprintf("Too small: expected int to be >=%d", int64(-maxSafe))}})
	}
	if rule.Min != nil && f < float64(*rule.Min) {
		out = append(out, Issue{{"origin", "number"}, {"code", "too_small"}, {"minimum", *rule.Min},
			{"inclusive", true}, {"path", path}, {"message", fmt.Sprintf("Too small: expected number to be >=%d", *rule.Min)}})
	}
	if rule.Positive && f <= 0 {
		out = append(out, Issue{{"origin", "number"}, {"code", "too_small"}, {"minimum", 0},
			{"inclusive", false}, {"path", path}, {"message", "Too small: expected number to be >0"}})
	}
	if rule.Max != nil && f > float64(*rule.Max) {
		out = append(out, Issue{{"origin", "number"}, {"code", "too_big"}, {"maximum", *rule.Max},
			{"inclusive", true}, {"path", path}, {"message", fmt.Sprintf("Too big: expected number to be <=%d", *rule.Max)}})
	}
	return int64(f), out
}

// PageParams are the query parameters every paged collection accepts.
type PageParams struct {
	Limit  int
	Cursor *string
}

// ParsePageParams is pageParams: limit = z.coerce.number().int().min(1).max(500).default(100),
// cursor = z.string().optional(). The error is the zod-shaped 400 (Query.Err).
func ParsePageParams(r *http.Request) (PageParams, error) { return NewQuery(r).PageParams() }

// PageParams reads limit and cursor off q (a schema that extends pageParams reads its own fields
// after) and returns q.Err().
func (q *Query) PageParams() (PageParams, error) {
	limit, _ := q.Int("limit", IntRule{Min: I(1), Max: I(500), Default: I(100)})
	var p PageParams
	p.Limit = int(limit)
	if c, ok := q.String("cursor", 0); ok {
		p.Cursor = &c
	}
	return p, q.Err()
}

// ── path parameters ───────────────────────────────────────────────────────

// PathID parses a numeric {id} (z.coerce.number().int().positive()); anything else is the 400
// `invalid <what> id: "<raw>"`.
func PathID(r *http.Request, key, what string) (int64, error) {
	raw := r.PathValue(key)
	n, issues := coerceInt(key, raw, IntRule{Positive: true})
	if len(issues) > 0 {
		q, _ := json.Marshal(raw)
		return 0, Invalid(fmt.Sprintf("invalid %s id: %s", what, q), nil)
	}
	return n, nil
}

// PathSlug decodes a non-numeric {id} (a launcher name, an agent id, a tab id): the mux has already
// percent-decoded it; trimmed, and an empty one is the 400 `missing <what>`.
func PathSlug(r *http.Request, key, what string) (string, error) {
	v := strings.TrimFunc(r.PathValue(key), JSSpace)
	if v == "" {
		return "", Invalid("missing "+what, nil)
	}
	return v, nil
}

// ── JavaScript coercions (Number(), String.prototype.trim) ────────────────

var decimalLiteral = regexp.MustCompile(`^[+-]?(?:[0-9]+\.?[0-9]*|\.[0-9]+)(?:[eE][+-]?[0-9]+)?$`)

// JSNumber is Number(s) for a string.
func JSNumber(s string) float64 {
	s = strings.TrimFunc(s, JSSpace)
	switch s {
	case "":
		return 0
	case "Infinity", "+Infinity":
		return math.Inf(1)
	case "-Infinity":
		return math.Inf(-1)
	}
	if len(s) > 2 && s[0] == '0' {
		base := 0
		switch s[1] {
		case 'x', 'X':
			base = 16
		case 'o', 'O':
			base = 8
		case 'b', 'B':
			base = 2
		}
		if base != 0 {
			f := 0.0
			for _, c := range s[2:] {
				d := strings.IndexRune("0123456789abcdef", c|0x20)
				if d < 0 || d >= base {
					return math.NaN()
				}
				f = f*float64(base) + float64(d)
			}
			return f
		}
	}
	if !decimalLiteral.MatchString(s) {
		return math.NaN()
	}
	f, _ := strconv.ParseFloat(s, 64) // a range error gives ±Inf / 0, as JavaScript does
	return f
}

// JSSpace is JavaScript's WhiteSpace + LineTerminator — what String.prototype.trim strips.
func JSSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0xA0, 0x1680, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000, 0xFEFF:
		return true
	}
	return r >= 0x2000 && r <= 0x200A
}

// JSTrim is String.prototype.trim (zod's .trim()).
func JSTrim(s string) string { return strings.TrimFunc(s, JSSpace) }

// JSInt is Number(s) when it lands on a safe integer; ok is false for NaN, ±Infinity and fractions.
func JSInt(s string) (int64, bool) {
	f := JSNumber(s)
	if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) || math.Abs(f) > 1<<53 {
		return 0, false
	}
	return int64(f), true
}
