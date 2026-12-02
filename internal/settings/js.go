package settings

import (
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf16"
)

// The TypeScript normaliser leans on JavaScript's coercions — Number(null) is 0 but Number(undefined) is
// NaN, spreading a string copies its characters, `typeof [] === "object"`. These helpers reproduce
// exactly the ones lib/settings.ts uses, so a hand-edited file normalises the same on both hosts.

type undefinedT struct{}

// undef is JavaScript's undefined: an absent property. JSON null is Go nil.
var undef = undefinedT{}

func nullish(v any) bool { return v == nil || v == undef }

// get is a property read that never throws: `v?.[k]` (undefined unless v is an object holding k).
func get(v any, k string) any {
	if o, ok := v.(*Obj); ok && o != nil {
		return o.Get(k)
	}
	return undef
}

// getPath reads a chain of properties, `v?.a?.b`.
func getPath(v any, keys ...string) any {
	for _, k := range keys {
		v = get(v, k)
	}
	return v
}

func asObj(v any) (*Obj, bool)  { o, ok := v.(*Obj); return o, ok }
func asArr(v any) ([]any, bool) { a, ok := v.([]any); return a, ok }

// isPlainObject: `v && typeof v === "object" && !Array.isArray(v)`.
func isPlainObject(v any) bool { _, ok := v.(*Obj); return ok }

// objectLike: `v && typeof v === "object"` (an array counts).
func objectLike(v any) bool {
	switch v.(type) {
	case *Obj, []any:
		return true
	}
	return false
}

func isString(v any) bool { _, ok := v.(string); return ok }
func isBool(v any) bool   { _, ok := v.(bool); return ok }

func truthy(v any) bool {
	switch x := v.(type) {
	case nil, undefinedT:
		return false
	case bool:
		return x
	case float64:
		return x != 0 && !math.IsNaN(x)
	case string:
		return x != ""
	}
	return true
}

// or is `a ?? b`.
func or(a, b any) any {
	if nullish(a) {
		return b
	}
	return a
}

func strOr(v any, fb string) string {
	if s, ok := v.(string); ok {
		return s
	}
	return fb
}

func boolOr(v any, fb bool) bool {
	if b, ok := v.(bool); ok {
		return b
	}
	return fb
}

// entries is Object.entries: an object's own keys in enumeration order, an array's indexes, a string's
// UTF-16 units. (TS guards every call it makes on null, so null reads as empty here.)
func entries(v any) []kv {
	switch x := v.(type) {
	case *Obj:
		out := make([]kv, 0, x.Len())
		for _, k := range x.Keys() {
			out = append(out, kv{k, x.vals[k]})
		}
		return out
	case []any:
		out := make([]kv, len(x))
		for i, e := range x {
			out[i] = kv{strconv.Itoa(i), e}
		}
		return out
	case string:
		units := utf16.Encode([]rune(x))
		out := make([]kv, len(units))
		for i, u := range units {
			out[i] = kv{strconv.Itoa(i), unitString(u)}
		}
		return out
	}
	return nil
}

type kv struct {
	k string
	v any
}

// spread copies v's own properties into dst, as `{...dst, ...v}` does: an object's keys, an array's
// indexes, a string's characters; anything else adds nothing.
func spread(dst *Obj, v any) *Obj {
	for _, e := range entries(v) {
		dst.Set(e.k, e.v)
	}
	return dst
}

// merged builds `{...a, ...b, ...}`.
func merged(parts ...any) *Obj {
	o := NewObj()
	for _, p := range parts {
		spread(o, p)
	}
	return o
}

// jsNumber is Number(v).
func jsNumber(v any) float64 {
	switch x := v.(type) {
	case nil:
		return 0
	case undefinedT:
		return math.NaN()
	case bool:
		if x {
			return 1
		}
		return 0
	case float64:
		return x
	case string:
		return stringToNumber(x)
	case []any:
		return stringToNumber(jsString(x))
	}
	return math.NaN()
}

var decimalLiteral = regexp.MustCompile(`^[+-]?(?:[0-9]+\.?[0-9]*|\.[0-9]+)(?:[eE][+-]?[0-9]+)?$`)

func stringToNumber(s string) float64 {
	s = jsTrim(s)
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
	f, _ := strconv.ParseFloat(s, 64) // range errors give ±Inf / 0, as JavaScript does
	return f
}

// jsString is String(v).
func jsString(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case undefinedT:
		return "undefined"
	case bool:
		if x {
			return "true"
		}
		return "false"
	case float64:
		switch {
		case math.IsNaN(x):
			return "NaN"
		case math.IsInf(x, 1):
			return "Infinity"
		case math.IsInf(x, -1):
			return "-Infinity"
		}
		return numberString(x)
	case string:
		return x
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			if !nullish(e) {
				parts[i] = jsString(e)
			}
		}
		return strings.Join(parts, ",")
	}
	return "[object Object]"
}

func finite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }

// jsRound is Math.round: half rounds toward +Infinity.
func jsRound(f float64) float64 {
	if !finite(f) {
		return f
	}
	r := math.Floor(f)
	if f-r >= 0.5 {
		r++
	}
	return r
}

// numSetting: Number(v) clamped to [lo, hi], else fb when it is not finite.
func numSetting(v any, fb, lo, hi float64) float64 {
	n := jsNumber(v)
	if !finite(n) {
		return fb
	}
	return math.Min(hi, math.Max(lo, n))
}

var inf = math.Inf(1)

// jsSpace is JavaScript's WhiteSpace + LineTerminator — what String.prototype.trim and /\s/ match.
func jsSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0xA0, 0x1680, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000, 0xFEFF:
		return true
	}
	return r >= 0x2000 && r <= 0x200A
}

func jsTrim(s string) string { return strings.TrimFunc(s, jsSpace) }

// wsClass is the body of JavaScript's \s as an RE2 character class (RE2's \s is ASCII-only).
const wsClass = `\t\n\v\f\r \x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}\x{feff}`

// jsRe compiles a pattern written with JavaScript's \s / \S (outside character classes).
func jsRe(pattern string) *regexp.Regexp {
	pattern = strings.ReplaceAll(pattern, `\s`, `[`+wsClass+`]`)
	pattern = strings.ReplaceAll(pattern, `\S`, `[^`+wsClass+`]`)
	return regexp.MustCompile(pattern)
}

// sliceUTF16 is s.slice(0, n): n UTF-16 units. A surrogate pair cut in half leaves its high half,
// which JavaScript keeps as a lone surrogate; it is carried here in WTF-8 so Stringify can print it.
func sliceUTF16(s string, n int) string {
	units := utf16.Encode([]rune(s))
	if len(units) <= n {
		return s
	}
	units = units[:n]
	var lone string
	if last := units[n-1]; last >= 0xD800 && last <= 0xDBFF {
		units = units[:n-1]
		lone = unitString(last)
	}
	return string(utf16.Decode(units)) + lone
}

// unitString renders one UTF-16 unit; a surrogate as its WTF-8 bytes.
func unitString(u uint16) string {
	if u >= 0xD800 && u <= 0xDFFF {
		return string([]byte{0xED, byte(0xA0 | (u>>6)&0x1F), byte(0x80 | u&0x3F)})
	}
	return string(rune(u))
}

// utf16Len is s.length.
func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		if r >= 0x10000 {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// strList: the strings of an array, trimmed, empties dropped; fb when v is not an array.
func strList(v any, fb []any) []any {
	arr, ok := asArr(v)
	if !ok {
		return fb
	}
	out := []any{}
	for _, e := range arr {
		if s, ok := e.(string); ok {
			if t := jsTrim(s); t != "" {
				out = append(out, t)
			}
		}
	}
	return out
}

// uniq is `[...new Set(list)]` over strings.
func uniq(list []any) []any {
	seen := map[string]bool{}
	out := []any{}
	for _, e := range list {
		s := e.(string)
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
