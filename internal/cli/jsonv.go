package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The CLI reshapes the server's JSON and prints it back out with --json, and JSON.parse +
// JSON.stringify keep an object's key order — so a value here is the decoded JSON as JavaScript holds
// it: nil, bool, json.Number (or a float64 the CLI computed), string, []any, or *Obj, whose keys stay
// in the order they arrived (a key set again keeps its place; a new one goes last, as a spread does).

// undefined is JavaScript's undefined: a key read off an object that does not have it. JSON.stringify
// drops a key whose value it is, so a reshaped object omits what the server never sent.
type undefinedT struct{}

var undefined any = undefinedT{}

// getU is o[k], undefined when the key is absent.
func getU(v any, k string) any {
	if o, ok := v.(*Obj); ok && o.Has(k) {
		return o.Get(k)
	}
	return undefined
}

// Obj is a JSON object that keeps its key order.
type Obj struct {
	keys []string
	vals map[string]any
}

// obj builds an object from key, value pairs, in order.
func obj(kv ...any) *Obj {
	o := &Obj{vals: map[string]any{}}
	for i := 0; i+1 < len(kv); i += 2 {
		o.Set(kv[i].(string), kv[i+1])
	}
	return o
}

// Set replaces k in place, or appends it.
func (o *Obj) Set(k string, v any) {
	if _, ok := o.vals[k]; !ok {
		o.keys = append(o.keys, k)
	}
	o.vals[k] = v
}

// Get is o[k]; a missing key and null both read as nil.
func (o *Obj) Get(k string) any {
	if o == nil {
		return nil
	}
	return o.vals[k]
}

// Has is `k in o`.
func (o *Obj) Has(k string) bool {
	if o == nil {
		return false
	}
	_, ok := o.vals[k]
	return ok
}

// Keys in order.
func (o *Obj) Keys() []string { return append([]string(nil), o.keys...) }

// Clone is `{...o}`.
func (o *Obj) Clone() *Obj {
	c := &Obj{keys: append([]string(nil), o.keys...), vals: make(map[string]any, len(o.vals))}
	for k, v := range o.vals {
		c.vals[k] = v
	}
	return c
}

// decodeJSON is JSON.parse.
func decodeJSON(b []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	v, err := decodeValue(d)
	if err != nil {
		return nil, err
	}
	if _, err := d.Token(); err == nil {
		return nil, fmt.Errorf("Unexpected non-whitespace character after JSON")
	}
	return v, nil
}

func decodeValue(d *json.Decoder) (any, error) {
	t, err := d.Token()
	if err != nil {
		return nil, err
	}
	switch t := t.(type) {
	case json.Delim:
		switch t {
		case '{':
			o := obj()
			for d.More() {
				kt, err := d.Token()
				if err != nil {
					return nil, err
				}
				v, err := decodeValue(d)
				if err != nil {
					return nil, err
				}
				o.Set(kt.(string), v)
			}
			_, err := d.Token()
			return o, err
		case '[':
			arr := []any{}
			for d.More() {
				v, err := decodeValue(d)
				if err != nil {
					return nil, err
				}
				arr = append(arr, v)
			}
			_, err := d.Token()
			return arr, err
		}
	}
	return t, nil
}

// stringify is JSON.stringify(v) (indent false) or JSON.stringify(v, null, 2).
func stringify(v any, indent bool) string {
	var b strings.Builder
	writeJSON(&b, v, indent, "")
	return b.String()
}

func writeJSON(b *strings.Builder, v any, indent bool, pre string) {
	in := pre + "  "
	switch v := v.(type) {
	case nil, undefinedT:
		b.WriteString("null")
	case bool:
		b.WriteString(strconv.FormatBool(v))
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			b.WriteString(string(v))
			return
		}
		b.WriteString(jsNumberString(f))
	case float64:
		b.WriteString(jsNumberString(v))
	case int:
		b.WriteString(strconv.Itoa(v))
	case int64:
		b.WriteString(strconv.FormatInt(v, 10))
	case string:
		writeJSString(b, v)
	case []string:
		arr := make([]any, len(v))
		for i, s := range v {
			arr[i] = s
		}
		writeJSON(b, arr, indent, pre)
	case []any:
		if len(v) == 0 {
			b.WriteString("[]")
			return
		}
		b.WriteByte('[')
		for i, e := range v {
			if i > 0 {
				b.WriteByte(',')
			}
			if indent {
				b.WriteString("\n" + in)
			}
			writeJSON(b, e, indent, in)
		}
		if indent {
			b.WriteString("\n" + pre)
		}
		b.WriteByte(']')
	case *Obj:
		if v == nil {
			b.WriteString("null")
			return
		}
		if len(v.keys) == 0 {
			b.WriteString("{}")
			return
		}
		b.WriteByte('{')
		n := 0
		for _, k := range v.keys {
			if v.vals[k] == undefined {
				continue
			}
			if n > 0 {
				b.WriteByte(',')
			}
			n++
			if indent {
				b.WriteString("\n" + in)
			}
			writeJSString(b, k)
			b.WriteByte(':')
			if indent {
				b.WriteByte(' ')
			}
			writeJSON(b, v.vals[k], indent, in)
		}
		if n == 0 {
			b.WriteString("}")
			return
		}
		if indent {
			b.WriteString("\n" + pre)
		}
		b.WriteByte('}')
	default:
		raw, _ := json.Marshal(v)
		b.Write(raw)
	}
}

// writeJSString quotes s as JSON.stringify does: only ", \ and the C0 controls are escaped.
func writeJSString(b *strings.Builder, s string) {
	b.WriteByte('"')
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\b':
			b.WriteString(`\b`)
		case r == '\f':
			b.WriteString(`\f`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20:
			fmt.Fprintf(b, `\u%04x`, r)
		default:
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	b.WriteByte('"')
}

// jsNumberString is how JavaScript prints a number. NaN and ±Infinity stringify to null.
func jsNumberString(f float64) string {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return "null"
	}
	if f == 0 {
		return "0"
	}
	abs := math.Abs(f)
	if abs >= 1e21 || abs < 1e-6 {
		s := strconv.FormatFloat(f, 'e', -1, 64) // 1e+21, 1.5e-7
		mant, exp, _ := strings.Cut(s, "e")
		if exp[0] == '+' || exp[0] == '-' {
			sign := exp[:1]
			exp = strings.TrimLeft(exp[1:], "0")
			return mant + "e" + sign + exp
		}
		return s
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

// ── JavaScript's reading of a value ───────────────────────────────────────

// get walks v[k1][k2]… through objects; anything else on the way is nil (optional chaining).
func get(v any, keys ...string) any {
	for _, k := range keys {
		o, ok := v.(*Obj)
		if !ok {
			return nil
		}
		v = o.Get(k)
	}
	return v
}

// truthy is JavaScript truthiness.
func truthy(v any) bool {
	switch v := v.(type) {
	case nil, undefinedT:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case json.Number, float64, int, int64:
		f := num(v)
		return f != 0 && !math.IsNaN(f)
	}
	return true
}

// num reads a JSON number (NaN for anything else).
func num(v any) float64 {
	switch v := v.(type) {
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return math.NaN()
		}
		return f
	case float64:
		return v
	case int:
		return float64(v)
	case int64:
		return float64(v)
	}
	return math.NaN()
}

// jsNumber is Number(x) for what a flag or positional can hold: true, a string, or absent.
func jsNumber(v any) float64 {
	switch v := v.(type) {
	case bool:
		if v {
			return 1
		}
		return 0
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return 0
		}
		if len(s) > 2 && s[0] == '0' && strings.ContainsRune("xXoObB", rune(s[1])) {
			if n, err := strconv.ParseInt(s, 0, 64); err == nil {
				return float64(n)
			}
			return math.NaN()
		}
		switch strings.TrimLeft(s, "+-") {
		case "Infinity":
			if s[0] == '-' {
				return math.Inf(-1)
			}
			return math.Inf(1)
		}
		for _, c := range s {
			if !strings.ContainsRune("0123456789.eE+-", c) {
				return math.NaN()
			}
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return math.NaN()
		}
		return f
	case nil:
		return math.NaN()
	}
	return num(v)
}

// jsStr is String(v) / a template literal's ${v}.
func jsStr(v any) string {
	switch v := v.(type) {
	case nil:
		return "null"
	case undefinedT:
		return "undefined"
	case string:
		return v
	case bool:
		return strconv.FormatBool(v)
	case json.Number, float64, int, int64:
		f := num(v)
		if math.IsNaN(f) {
			return "NaN"
		}
		if math.IsInf(f, 0) {
			if f > 0 {
				return "Infinity"
			}
			return "-Infinity"
		}
		return jsNumberString(f)
	case []any:
		parts := make([]string, len(v))
		for i, e := range v {
			if e != nil && e != undefined {
				parts[i] = jsStr(e)
			}
		}
		return strings.Join(parts, ",")
	}
	return "[object Object]"
}

// or is `a || b`.
func or(a, b any) any {
	if truthy(a) {
		return a
	}
	return b
}

// items is `v` as an array (nil for anything else).
func items(v any) []any {
	a, _ := v.([]any)
	return a
}

// toSecs: v2 epoch-ms → the unix seconds every formatter here takes (null stays null).
func toSecs(ms any) any {
	if ms == nil || ms == undefined {
		return nil
	}
	return math.Floor(num(ms)/1000 + 0.5) // Math.round
}

// sliceN is arr.slice(0, n) with JavaScript's reading of n.
func sliceN(arr []any, n float64) []any {
	l := float64(len(arr))
	switch {
	case math.IsNaN(n):
		n = 0
	case n < 0:
		n = math.Max(l+math.Ceil(n), 0)
	case n > l:
		n = l
	}
	return arr[:int(math.Trunc(n))]
}

// sameValue is ===, for the scalar values the CLI compares.
func sameValue(a, b any) bool {
	switch a.(type) {
	case json.Number, float64, int, int64:
		switch b.(type) {
		case json.Number, float64, int, int64:
			return num(a) == num(b)
		}
		return false
	}
	return a == b
}

// isNullish is `v == null`.
func isNullish(v any) bool { return v == nil || v == undefined }
