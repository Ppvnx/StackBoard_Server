package settings

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The golden corpus: every document in testdata/gen/corpus.mjs was normalised (GET) or merged (PATCH)
// by the TypeScript host's own lib/settings.ts — read-only, via testdata/gen/gen.mjs — and Go must
// produce the same bytes: the normalised document, the file it writes back, and the wire response.
//
// agents / flows are the agent registry's (AgentHooks, internal/agents): with no registry plugged in,
// a case whose TS agents/flows came out non-empty is compared with those two values masked on both
// sides; every other byte must still match.

var testEnv = Env{Home: "/home/tester", User: "tester", Root: "/srv/stackboard", Python3: func() string { return "python3" }}

func testStore(t *testing.T, text *string) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state", "settings.json")
	if text != nil {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(*text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s, err := Open(path, Options{Env: &testEnv})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func readGolden(t *testing.T, name string, v any) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatal(err)
	}
}

// agentsMasked reports whether TS's document has agent/flow content Go cannot reproduce without the
// registry, and masks agents/flows in both texts when it does. Both texts are JSON as JSON.stringify
// wrote them; indent is the one they were written with.
func agentsMasked(t *testing.T, want, got, indent string) (string, string, bool) {
	t.Helper()
	w, err := Parse([]byte(want))
	if err != nil {
		t.Fatalf("golden is not JSON: %v", err)
	}
	g, err := Parse([]byte(got))
	if err != nil {
		t.Fatalf("Go output is not JSON: %v\n%s", err, got)
	}
	wo, ok1 := w.(*Obj)
	gobj, ok2 := g.(*Obj)
	if !ok1 || !ok2 {
		return want, got, false
	}
	empty := func(v any) bool { a, ok := v.([]any); return ok && len(a) == 0 }
	if empty(wo.Get("agents")) && empty(wo.Get("flows")) {
		return want, got, false
	}
	for _, o := range []*Obj{wo, gobj} {
		for _, k := range []string{"agents", "flows"} {
			if o.Has(k) {
				o.Set(k, "<agent registry>")
			}
		}
	}
	return string(Stringify(wo, indent)), string(Stringify(gobj, indent)), true
}

func diffText(t *testing.T, what, want, got string) {
	t.Helper()
	if want == got {
		return
	}
	wl, gl := strings.Split(want, "\n"), strings.Split(got, "\n")
	for i := 0; i < len(wl) || i < len(gl); i++ {
		var a, b string
		if i < len(wl) {
			a = wl[i]
		}
		if i < len(gl) {
			b = gl[i]
		}
		if a != b {
			if len(wl) == 1 { // compact JSON: show the neighbourhood of the first difference
				j := 0
				for j < len(a) && j < len(b) && a[j] == b[j] {
					j++
				}
				lo := max(0, j-120)
				t.Errorf("%s differs at byte %d:\n  TS: …%s\n  Go: …%s", what, j, a[lo:min(len(a), j+120)], b[lo:min(len(b), j+120)])
				return
			}
			t.Errorf("%s differs at line %d:\n  TS: %s\n  Go: %s", what, i+1, a, b)
			return
		}
	}
}

func TestGoldenGet(t *testing.T) {
	var cases []struct {
		Name       string  `json:"name"`
		Input      *string `json:"input"`
		Normalized *string `json:"normalized"`
		Wire       *string `json:"wire"`
		WireIssues []Issue `json:"wire_issues"`
		Error      bool    `json:"error"`
		Written    *string `json:"written"`
	}
	readGolden(t, "golden_get.json", &cases)
	if len(cases) < 40 {
		t.Fatalf("corpus has %d documents, want at least 40", len(cases))
	}
	masked := 0
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			s := testStore(t, c.Input)
			cur, err := s.Current()
			if c.Error {
				if err == nil {
					t.Fatalf("TS threw on this document; Go read it")
				}
				return
			}
			if err != nil {
				t.Fatalf("Current: %v", err)
			}
			want, got, m := agentsMasked(t, *c.Normalized, string(Stringify(cur.doc, "  ")), "  ")
			if m {
				masked++
			}
			diffText(t, "normalized", want, got)

			written, _ := os.ReadFile(s.Path())
			if c.Written == nil {
				t.Fatalf("TS left no file")
			}
			want, got, _ = agentsMasked(t, *c.Written, string(written), "  ")
			diffText(t, "written file", want, got)

			doc := cur.doc
			if m {
				// Wire-shape TS's own agents/flows (the registry's output) inside Go's document, which
				// pins agentSchema/flowSchema's stripping and order against zod's.
				tsDoc, _ := Parse([]byte(*c.Normalized))
				doc = Clone(doc).(*Obj)
				doc.Set("agents", tsDoc.(*Obj).Get("agents"))
				doc.Set("flows", tsDoc.(*Obj).Get("flows"))
			}
			wire, issues := Wire(doc)
			if c.WireIssues != nil {
				if !equalJSON(c.WireIssues, issues) {
					t.Errorf("wire issues:\n  TS: %+v\n  Go: %+v", c.WireIssues, issues)
				}
				return
			}
			if issues != nil {
				t.Fatalf("Go wire issues %+v; TS shipped", issues)
			}
			diffText(t, "wire", *c.Wire, string(Stringify(wire, "")))
		})
	}
	t.Logf("%d documents, %d with agents/flows masked (agent registry not plugged in)", len(cases), masked)
}

func TestGoldenDefaultsWire(t *testing.T) {
	b, err := os.ReadFile("testdata/golden_defaults_wire.json")
	if err != nil {
		t.Fatal(err)
	}
	s := testStore(t, nil)
	wire, issues := Wire(s.Defaults())
	if issues != nil {
		t.Fatal(issues)
	}
	diffText(t, "defaults wire", strings.TrimSpace(string(b)), string(Stringify(wire, "")))
}

func TestGoldenPatch(t *testing.T) {
	var cases []struct {
		Name       string          `json:"name"`
		Base       *string         `json:"base"`
		Body       string          `json:"body"`
		Status     int             `json:"status"`
		Error      json.RawMessage `json:"error"`
		Merged     *string         `json:"merged"`
		Wire       *string         `json:"wire"`
		WireIssues []Issue         `json:"wire_issues"`
		Written    *string         `json:"written"`
	}
	readGolden(t, "golden_patch.json", &cases)
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			s := testStore(t, c.Base)
			mux := http.NewServeMux()
			var patched bool
			Register(mux, s, RouteOptions{OnPatched: func(Settings, *Obj, *Obj) { patched = true }})
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest("PATCH", "/api/v2/settings", strings.NewReader(c.Body)))
			if rec.Code != c.Status {
				t.Fatalf("status %d, TS %d: %s", rec.Code, c.Status, rec.Body)
			}
			written, _ := os.ReadFile(s.Path())
			if c.Written == nil {
				if len(written) != 0 {
					t.Fatalf("TS left no file; Go wrote one")
				}
			} else {
				want, got, _ := agentsMasked(t, *c.Written, string(written), "  ")
				diffText(t, "written file", want, got)
			}
			switch c.Status {
			case 400:
				var got struct{ Error json.RawMessage }
				_ = json.Unmarshal(rec.Body.Bytes(), &got)
				if !equalJSONText(c.Error, got.Error) {
					t.Errorf("error:\n  TS: %s\n  Go: %s", c.Error, got.Error)
				}
				if patched {
					t.Errorf("OnPatched ran on a rejected body")
				}
			case 200:
				want, got, _ := agentsMasked(t, *c.Wire, strings.TrimSpace(rec.Body.String()), "")
				// The kit's encoder escapes <, > and & — same JSON, different bytes; compare re-encoded.
				g, _ := Parse([]byte(got))
				diffText(t, "wire", want, string(Stringify(g, "")))
				if !patched {
					t.Errorf("OnPatched did not run")
				}
			case 500:
				var got struct {
					Error struct{ Details []Issue }
				}
				_ = json.Unmarshal(rec.Body.Bytes(), &got)
				if !equalJSON(c.WireIssues, got.Error.Details) {
					t.Errorf("wire issues:\n  TS: %+v\n  Go: %+v", c.WireIssues, got.Error.Details)
				}
			}
		})
	}
}

func equalJSON(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

func equalJSONText(a, b []byte) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	return equalJSON(x, y)
}
