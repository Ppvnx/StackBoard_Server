package hooks

import (
	"bytes"
	"encoding/json"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// payload is a hook body read field by field, the way the TS route read a loosely typed object: a
// field of the wrong type reads as absent instead of failing the whole hook.
type payload struct {
	raw  map[string]json.RawMessage
	keys []string // Object.keys(payload), for the hook log
}

func parsePayload(body []byte) (*payload, bool) {
	var raw map[string]json.RawMessage
	if json.Unmarshal(body, &raw) != nil || raw == nil {
		return nil, false
	}
	p := &payload{raw: raw}
	if v, err := settings.Parse(body); err == nil {
		if o, ok := v.(*settings.Obj); ok {
			p.keys = o.Keys()
		}
	}
	return p, true
}

func (p *payload) has(k string) bool { _, ok := p.raw[k]; return ok }

// str is the field when it is a JSON string, else "".
func (p *payload) str(k string) string { s, _ := strOf(p.raw[k]); return s }

// strp is the field when it is a JSON string, else nil (absent, null, another type).
func (p *payload) strp(k string) *string {
	if s, ok := strOf(p.raw[k]); ok {
		return &s
	}
	return nil
}

// isTrue is `=== true`.
func (p *payload) isTrue(k string) bool {
	return bytes.Equal(bytes.TrimSpace(p.raw[k]), []byte("true"))
}

func (p *payload) set(k string, v any) {
	b, _ := marshalJS(v)
	if !p.has(k) {
		p.keys = append(p.keys, k)
	}
	p.raw[k] = b
}

func strOf(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || raw[0] != '"' {
		return "", false
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

// object decodes a nested object field (tool_input, tool_response) for reading; nil when it is not one.
func object(raw json.RawMessage) map[string]json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	return m
}

// jsonText is JSON.stringify(v ?? {}) of a raw field: compact, never HTML-escaped.
func jsonText(raw json.RawMessage) string {
	if len(bytes.TrimSpace(raw)) == 0 {
		return "{}"
	}
	v, err := settings.Parse(raw)
	if err != nil {
		return "{}"
	}
	return string(settings.Stringify(v, ""))
}

// marshalJS is json.Marshal without HTML escaping (JSON.stringify's bytes).
func marshalJS(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(b.Bytes(), "\n"), nil
}

// slice16 is JS's s.slice(0, n): the first n UTF-16 code units. ponytail: a surrogate pair straddling
// n is dropped whole, where JS keeps its lone high half — never cut inside a UTF-8 sequence.
func slice16(s string, n int) string {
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

// jsTrim is String.prototype.trim.
func jsTrim(s string) string { return api.JSTrim(s) }
