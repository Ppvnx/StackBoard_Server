package settings

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"unicode/utf8"
)

// Obj is a JSON object that keeps JavaScript's property order, so a document read, normalised and
// written by Go comes out byte-identical to the TypeScript host's JSON.stringify: array-index keys
// ("0", "42") first in numeric order, then every other key in insertion order. Setting an existing key
// keeps its position; values are nil (null), bool, float64, string, []any, *Obj, or undef (a key that
// exists but holds undefined: it keeps its slot, and Stringify skips it like JSON.stringify does).
type Obj struct {
	keys []string
	vals map[string]any
}

// NewObj returns an empty object; kv is alternating key, value pairs.
func NewObj(kv ...any) *Obj {
	o := &Obj{vals: map[string]any{}}
	for i := 0; i+1 < len(kv); i += 2 {
		o.Set(kv[i].(string), kv[i+1])
	}
	return o
}

func (o *Obj) Len() int { return len(o.keys) }

// Has reports whether k is an own property (even one holding undefined).
func (o *Obj) Has(k string) bool { _, ok := o.vals[k]; return ok }

// Get returns k's value, or undef when k is absent.
func (o *Obj) Get(k string) any {
	if v, ok := o.vals[k]; ok {
		return v
	}
	return undef
}

// Set assigns k, keeping its position when it already exists.
func (o *Obj) Set(k string, v any) *Obj {
	if _, ok := o.vals[k]; !ok {
		o.keys = append(o.keys, k)
	}
	o.vals[k] = v
	return o
}

func (o *Obj) Delete(k string) {
	if _, ok := o.vals[k]; !ok {
		return
	}
	delete(o.vals, k)
	for i, x := range o.keys {
		if x == k {
			o.keys = append(o.keys[:i:i], o.keys[i+1:]...)
			break
		}
	}
}

// Keys returns the own keys in JavaScript's enumeration order.
func (o *Obj) Keys() []string {
	var idx, rest []string
	for _, k := range o.keys {
		if isArrayIndex(k) {
			idx = append(idx, k)
		} else {
			rest = append(rest, k)
		}
	}
	if len(idx) == 0 {
		return rest
	}
	sort.Slice(idx, func(i, j int) bool {
		a, _ := strconv.ParseUint(idx[i], 10, 64)
		b, _ := strconv.ParseUint(idx[j], 10, 64)
		return a < b
	})
	return append(idx, rest...)
}

// isArrayIndex: a canonical decimal integer below 2^32-1, which JavaScript enumerates first.
func isArrayIndex(k string) bool {
	if k == "" || len(k) > 10 || (len(k) > 1 && k[0] == '0') {
		return false
	}
	for i := 0; i < len(k); i++ {
		if k[i] < '0' || k[i] > '9' {
			return false
		}
	}
	n, err := strconv.ParseUint(k, 10, 64)
	return err == nil && n < math.MaxUint32
}

// MarshalJSON lets an *Obj ride encoding/json (the api kit's WriteJSON) with its order intact.
func (o *Obj) MarshalJSON() ([]byte, error) { return Stringify(o, ""), nil }

// UnmarshalJSON decodes a JSON object into o, order kept, so an *Obj can sit in a struct.
func (o *Obj) UnmarshalJSON(b []byte) error {
	v, err := Parse(b)
	if err != nil {
		return err
	}
	src, ok := v.(*Obj)
	if !ok {
		return errors.New("settings: not a JSON object")
	}
	*o = *src
	return nil
}

// Clone deep-copies a JSON value.
func Clone(v any) any {
	switch x := v.(type) {
	case *Obj:
		c := &Obj{keys: append([]string(nil), x.keys...), vals: make(map[string]any, len(x.vals))}
		for k, val := range x.vals {
			c.vals[k] = Clone(val)
		}
		return c
	case []any:
		c := make([]any, len(x))
		for i, val := range x {
			c[i] = Clone(val)
		}
		return c
	}
	return v
}

// Parse decodes JSON text the way JSON.parse does: numbers as float64, objects ordered, a duplicate
// key keeping its first position and its last value.
func Parse(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	v, err := parseValue(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("unexpected data after the JSON value")
	}
	return v, nil
}

func parseValue(dec *json.Decoder) (any, error) {
	t, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch x := t.(type) {
	case json.Delim:
		switch x {
		case '{':
			o := NewObj()
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				v, err := parseValue(dec)
				if err != nil {
					return nil, err
				}
				o.Set(kt.(string), v)
			}
			_, err := dec.Token()
			return o, err
		case '[':
			arr := []any{}
			for dec.More() {
				v, err := parseValue(dec)
				if err != nil {
					return nil, err
				}
				arr = append(arr, v)
			}
			_, err := dec.Token()
			return arr, err
		}
		return nil, fmt.Errorf("unexpected %v", x)
	case json.Number:
		f, err := strconv.ParseFloat(string(x), 64)
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			return nil, err
		}
		return f, nil // out of range is ±Inf / 0, as JSON.parse gives
	}
	return t, nil // string, bool, nil
}

// Stringify encodes v as JSON.stringify(v, null, indent) does ("" = compact).
func Stringify(v any, indent string) []byte {
	var b bytes.Buffer
	writeValue(&b, v, indent, "")
	return b.Bytes()
}

func writeValue(b *bytes.Buffer, v any, indent, cur string) {
	switch x := v.(type) {
	case nil, undefinedT:
		b.WriteString("null")
	case bool:
		if x {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			b.WriteString("null")
		} else {
			b.WriteString(numberString(x))
		}
	case int:
		b.WriteString(strconv.Itoa(x))
	case string:
		writeString(b, x)
	case []any:
		if len(x) == 0 {
			b.WriteString("[]")
			return
		}
		next := cur + indent
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			if indent != "" {
				b.WriteString("\n" + next)
			}
			writeValue(b, e, indent, next)
		}
		if indent != "" {
			b.WriteString("\n" + cur)
		}
		b.WriteByte(']')
	case *Obj:
		next := cur + indent
		n := 0
		b.WriteByte('{')
		for _, k := range x.Keys() {
			val := x.vals[k]
			if val == undef {
				continue
			}
			if n > 0 {
				b.WriteByte(',')
			}
			n++
			if indent != "" {
				b.WriteString("\n" + next)
			}
			writeString(b, k)
			b.WriteByte(':')
			if indent != "" {
				b.WriteByte(' ')
			}
			writeValue(b, val, indent, next)
		}
		if n > 0 && indent != "" {
			b.WriteString("\n" + cur)
		}
		b.WriteByte('}')
	default:
		// A value of some other Go type (a test convenience): defer to encoding/json.
		j, err := json.Marshal(x)
		if err != nil {
			b.WriteString("null")
			return
		}
		b.Write(j)
	}
}

const hexDigits = "0123456789abcdef"

// writeString quotes s as JSON.stringify does: only `"`, `\` and control characters are escaped (no
// HTML escaping, U+2028/9 left raw), and a lone surrogate — carried in s as its 3-byte WTF-8 form,
// see sliceUTF16 — comes out as a \udXXX escape.
func writeString(b *bytes.Buffer, s string) {
	b.WriteByte('"')
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			switch c {
			case '"':
				b.WriteString(`\"`)
			case '\\':
				b.WriteString(`\\`)
			case '\b':
				b.WriteString(`\b`)
			case '\f':
				b.WriteString(`\f`)
			case '\n':
				b.WriteString(`\n`)
			case '\r':
				b.WriteString(`\r`)
			case '\t':
				b.WriteString(`\t`)
			default:
				if c < 0x20 {
					b.WriteString(`\u00`)
					b.WriteByte(hexDigits[c>>4])
					b.WriteByte(hexDigits[c&0xf])
				} else {
					b.WriteByte(c)
				}
			}
			i++
			continue
		}
		if c == 0xED && i+2 < len(s) && s[i+1] >= 0xA0 && s[i+1] <= 0xBF && s[i+2] >= 0x80 && s[i+2] <= 0xBF {
			cp := 0xD000 | int(s[i+1]&0x3F)<<6 | int(s[i+2]&0x3F)
			fmt.Fprintf(b, `\u%04x`, cp)
			i += 3
			continue
		}
		_, size := utf8.DecodeRuneInString(s[i:])
		b.WriteString(s[i : i+size])
		i += size
	}
	b.WriteByte('"')
}

// numberString is JavaScript's Number::toString for a finite value (also what JSON.stringify prints).
func numberString(f float64) string {
	if f == 0 {
		return "0" // -0 too
	}
	format := byte('f')
	if abs := math.Abs(f); abs < 1e-6 || abs >= 1e21 {
		format = 'e'
	}
	b := strconv.AppendFloat(nil, f, format, -1, 64)
	if format == 'e' {
		// 1e-07 → 1e-7, like JavaScript.
		if n := len(b); n >= 4 && b[n-4] == 'e' && b[n-3] == '-' && b[n-2] == '0' {
			b[n-2] = b[n-1]
			b = b[:n-1]
		}
	}
	return string(b)
}
