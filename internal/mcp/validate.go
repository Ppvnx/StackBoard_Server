package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"unicode/utf16"
)

// The TS server's tool inputs are zod shapes: the SDK parses every call against them before the handler
// runs, and the handler sees the PARSED value — unknown keys stripped, at every level. This is that
// parse over the JSON Schemas the shapes emitted (tools.json), with zod 4's issue messages, for the
// subset the tools use: object/string/number/integer/boolean/array, minLength, enum, maxItems, an
// int's safe range, nullable (anyOf string|null), required.

type schema struct {
	Type      string   `json:"type"`
	Props     props    `json:"properties"`
	Required  []string `json:"required"`
	Items     *schema  `json:"items"`
	Enum      []string `json:"enum"`
	MinLength *int     `json:"minLength"`
	MaxItems  *int     `json:"maxItems"`
	Minimum   *float64 `json:"minimum"`
	Maximum   *float64 `json:"maximum"`
	AnyOf     []schema `json:"anyOf"`
}

// props keeps the properties in document order: zod reports issues (and emits keys) in shape order.
type props []struct {
	name string
	s    schema
}

func (p *props) UnmarshalJSON(b []byte) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	if _, err := dec.Token(); err != nil {
		return err
	}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return err
		}
		var s schema
		if err := dec.Decode(&s); err != nil {
			return err
		}
		*p = append(*p, struct {
			name string
			s    schema
		}{t.(string), s})
	}
	return nil
}

type issue struct {
	msg  string
	path []any
}

// parseArgs validates raw arguments against s: the parsed value (unknown keys dropped), or the SDK's
// error text — "Input validation error: Invalid arguments for tool <name>: <message> at <path>", one
// line per issue.
func parseArgs(tool string, s *schema, raw json.RawMessage) (map[string]any, string) {
	var v any = map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 && string(bytes.TrimSpace(raw)) != "null" {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber() // a number forwards as it was written
		if err := dec.Decode(&v); err != nil {
			return nil, "Input validation error: Invalid arguments for tool " + tool + ": " + err.Error()
		}
	}
	var issues []issue
	out := s.check(v, nil, &issues)
	if len(issues) > 0 {
		lines := make([]string, len(issues))
		for i, is := range issues {
			lines[i] = is.msg
			if len(is.path) > 0 {
				lines[i] += " at " + dotPath(is.path)
			}
		}
		return nil, "Input validation error: Invalid arguments for tool " + tool + ": " + strings.Join(lines, "\n")
	}
	m, _ := out.(map[string]any)
	return m, ""
}

func dotPath(p []any) string {
	var b strings.Builder
	for i, seg := range p {
		switch s := seg.(type) {
		case int:
			fmt.Fprintf(&b, "[%d]", s)
		default:
			if i > 0 {
				b.WriteByte('.')
			}
			fmt.Fprint(&b, s)
		}
	}
	return b.String()
}

func received(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case json.Number:
		return "number"
	case bool:
		return "boolean"
	case []any:
		return "array"
	}
	return "object"
}

func at(path []any, k any) []any { return append(append([]any(nil), path...), k) }

func (s *schema) check(v any, path []any, issues *[]issue) any {
	if len(s.AnyOf) > 0 { // nullable: the first branch, or null
		if v == nil {
			return nil
		}
		return s.AnyOf[0].check(v, path, issues)
	}
	bad := func(want string) any {
		*issues = append(*issues, issue{fmt.Sprintf("Invalid input: expected %s, received %s", want, received(v)), path})
		return nil
	}
	switch s.Type {
	case "object":
		m, ok := v.(map[string]any)
		if !ok {
			return bad("object")
		}
		out := map[string]any{}
		for _, p := range s.Props {
			val, present := m[p.name]
			if !present {
				if containsStr(s.Required, p.name) {
					msg := fmt.Sprintf("Invalid input: expected %s, received undefined", p.s.zodType())
					if p.s.Enum != nil {
						msg = p.s.enumMsg()
					}
					*issues = append(*issues, issue{msg, at(path, p.name)})
				}
				continue
			}
			if val == nil && !containsStr(s.Required, p.name) && len(p.s.AnyOf) == 0 {
				// zod's .optional() takes undefined, never null
				p.s.check(val, at(path, p.name), issues)
				continue
			}
			out[p.name] = p.s.check(val, at(path, p.name), issues)
		}
		return out
	case "string":
		str, ok := v.(string)
		if s.Enum != nil && (!ok || !containsStr(s.Enum, str)) {
			*issues = append(*issues, issue{s.enumMsg(), path})
			return nil
		}
		if !ok {
			return bad("string")
		}
		if s.MinLength != nil && len(utf16.Encode([]rune(str))) < *s.MinLength {
			*issues = append(*issues, issue{fmt.Sprintf("Too small: expected string to have >=%d characters", *s.MinLength), path})
		}
		return str
	case "number", "integer":
		n, ok := v.(json.Number)
		if !ok {
			return bad("number")
		}
		f, _ := n.Float64()
		if s.Type == "integer" {
			if f != math.Trunc(f) {
				return bad("int")
			}
			if s.Maximum != nil && f > *s.Maximum {
				*issues = append(*issues, issue{fmt.Sprintf("Too big: expected int to be <=%d", int64(*s.Maximum)), path})
			}
			if s.Minimum != nil && f < *s.Minimum {
				*issues = append(*issues, issue{fmt.Sprintf("Too small: expected int to be >=%d", int64(*s.Minimum)), path})
			}
		}
		return n
	case "boolean":
		b, ok := v.(bool)
		if !ok {
			return bad("boolean")
		}
		return b
	case "array":
		arr, ok := v.([]any)
		if !ok {
			return bad("array")
		}
		out := make([]any, len(arr))
		for i, e := range arr {
			if s.Items != nil {
				out[i] = s.Items.check(e, at(path, i), issues)
			} else {
				out[i] = e
			}
		}
		if s.MaxItems != nil && len(arr) > *s.MaxItems {
			*issues = append(*issues, issue{fmt.Sprintf("Too big: expected array to have <=%d items", *s.MaxItems), path})
		}
		return out
	}
	return v
}

// zodType is the type zod names in "expected <type>, received undefined".
func (s *schema) zodType() string {
	switch {
	case len(s.AnyOf) > 0:
		return s.AnyOf[0].zodType()
	case s.Type == "integer":
		return "number"
	}
	return s.Type
}

func (s *schema) enumMsg() string {
	q := make([]string, len(s.Enum))
	for i, e := range s.Enum {
		q[i] = `"` + e + `"`
	}
	return "Invalid option: expected one of " + strings.Join(q, "|")
}

func containsStr(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
