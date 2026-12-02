package contract

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

func TestEveryRouteCompiles(t *testing.T) {
	if err := load(); err != nil {
		t.Fatal(err)
	}
	if len(routes) < 300 {
		t.Fatalf("only %d routes in routes.json", len(routes))
	}
	for key, r := range routes {
		if r.Raw != (r.Body == "" && r.Response == "") {
			t.Errorf("%s: raw=%v with body %q response %q", key, r.Raw, r.Body, r.Response)
		}
		for _, ref := range []string{r.Body, r.Response} {
			if ref == "" {
				continue
			}
			if _, err := schemaFor(ref); err != nil {
				t.Errorf("%s: %s: %v", key, ref, err)
			}
		}
	}
}

// TestBodiesMatchZod replays the probe bodies tools/export-contract ran through zod and checks the Go
// validator reaches the same verdict, and reports the same issue paths.
func TestBodiesMatchZod(t *testing.T) {
	b, err := os.ReadFile("testdata/zod_bodies.json")
	if err != nil {
		t.Fatal(err)
	}
	var golden map[string][]struct {
		Body  json.RawMessage
		OK    bool
		Paths []string
	}
	if err := json.Unmarshal(b, &golden); err != nil {
		t.Fatal(err)
	}
	n := 0
	for ref, cases := range golden {
		for _, c := range cases {
			n++
			inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(c.Body))
			if err != nil {
				t.Fatal(err)
			}
			details := validate(ref, inst)
			if (details == nil) != c.OK {
				t.Errorf("%s %s: zod ok=%v, Go details=%v", ref, c.Body, c.OK, details)
				continue
			}
			paths := map[string]bool{}
			for _, d := range details {
				paths[d.Path] = true
			}
			got := make([]string, 0, len(paths))
			for p := range paths {
				got = append(got, p)
			}
			sort.Strings(got)
			if !c.OK && !reflect.DeepEqual(got, c.Paths) {
				t.Errorf("%s %s: zod paths %q, Go %q (%v)", ref, c.Body, c.Paths, got, details)
			}
		}
	}
	if n < 1000 {
		t.Fatalf("only %d golden cases", n)
	}
}

func serve(t *testing.T, h http.Handler, method, path, body string) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("%s %s: response is not JSON: %q", method, path, rec.Body.String())
	}
	return rec.Code, out
}

// reply registers a handler that echoes the body it received under "seen" next to fixed fields.
func reply(mux *http.ServeMux, pattern string, res map[string]any) {
	mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		out := map[string]any{"seen": string(b)}
		for k, v := range res {
			out[k] = v
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	})
}

func errorOf(t *testing.T, out map[string]any) (code, message string, details []any) {
	t.Helper()
	e, ok := out["error"].(map[string]any)
	if !ok {
		t.Fatalf("not the v2 error shape: %v", out)
	}
	details, _ = e["details"].([]any)
	return e["code"].(string), e["message"].(string), details
}

func TestHandlerRequestBodies(t *testing.T) {
	t.Setenv("STACKBOARD_VALIDATE_RESPONSES", "")
	mux := http.NewServeMux()
	reply(mux, "POST /api/v2/tasks", nil)
	reply(mux, "PATCH /api/v2/notifications", nil)
	reply(mux, "POST /api/v2/host/restart", nil)
	reply(mux, "PATCH /api/v2/tasks/{taskId}", nil) // a wildcard named unlike the contract's {id}
	reply(mux, "GET /api/v2/events", nil)           // raw: never validated
	reply(mux, "POST /api/v2/not-in-the-contract", nil)
	h := Handler(mux)

	code, out := serve(t, h, "POST", "/api/v2/tasks", `{}`)
	c, msg, details := errorOf(t, out)
	if code != 400 || c != "invalid_request" || msg != "request body failed validation" {
		t.Fatalf("missing title: %d %v", code, out)
	}
	found := false
	for _, d := range details {
		found = found || d.(map[string]any)["path"] == "title"
	}
	if !found {
		t.Fatalf("details lack path title: %v", details)
	}

	if code, out = serve(t, h, "POST", "/api/v2/tasks", `{"title":`); code != 400 {
		t.Fatalf("bad JSON: %d", code)
	}
	if _, msg, _ = errorOf(t, out); msg != "request body is not valid JSON" {
		t.Fatalf("bad JSON message: %q", msg)
	}

	// A valid body reaches the handler byte for byte; a blank one reads as {} (dry_run is optional).
	if code, out = serve(t, h, "POST", "/api/v2/tasks", `{"title":"x","extra":1}`); code != 200 || out["seen"] != `{"title":"x","extra":1}` {
		t.Fatalf("valid body: %d %v", code, out)
	}
	if code, _ = serve(t, h, "POST", "/api/v2/host/restart", ""); code != 200 {
		t.Fatalf("blank body: %d", code)
	}
	if code, out = serve(t, h, "POST", "/api/v2/host/restart", `{"dry_run":"yes"}`); code != 400 {
		t.Fatalf("dry_run string: %d", code)
	}
	if _, _, details = errorOf(t, out); len(details) != 1 || details[0].(map[string]any)["path"] != "dry_run" {
		t.Fatalf("dry_run details: %v", details)
	}

	// The exported refine: exactly one intent.
	for body, want := range map[string]int{`{}`: 400, `{"read_all":true}`: 200, `{"read_all":true,"read_id":3}`: 400} {
		if code, _ = serve(t, h, "PATCH", "/api/v2/notifications", body); code != want {
			t.Errorf("PATCH notifications %s: %d, want %d", body, code, want)
		}
	}

	if code, _ = serve(t, h, "PATCH", "/api/v2/tasks/7", `{"column_id":5}`); code != 400 {
		t.Fatalf("renamed wildcard was not validated: %d", code)
	}
	if code, _ = serve(t, h, "GET", "/api/v2/events", `not json`); code != 200 {
		t.Fatalf("raw route validated: %d", code)
	}
	if code, _ = serve(t, h, "POST", "/api/v2/not-in-the-contract", `not json`); code != 200 {
		t.Fatalf("undeclared route validated: %d", code)
	}

	// A self-checked route's body is its handler's to judge (any wildcard name).
	own := Handler(mux, "POST /api/v2/tasks", "PATCH /api/v2/tasks/{task}")
	if code, _ = serve(t, own, "POST", "/api/v2/tasks", `{}`); code != 200 {
		t.Fatalf("self-checked body validated: %d", code)
	}
	if code, _ = serve(t, own, "PATCH", "/api/v2/tasks/7", `{"column_id":5}`); code != 200 {
		t.Fatalf("self-checked renamed wildcard validated: %d", code)
	}
	if code, _ = serve(t, own, "PATCH", "/api/v2/notifications", `{}`); code != 400 {
		t.Fatalf("an unlisted route lost its validation: %d", code)
	}
}

func TestHandlerResponses(t *testing.T) {
	mux := http.NewServeMux()
	ok := map[string]any{"trigger": "signal", "supervised": true, "restarting": false}
	mux.HandleFunc("POST /api/v2/host/restart", func(w http.ResponseWriter, r *http.Request) {
		res := map[string]any{"trigger": "signal", "supervised": true, "restarting": false}
		if r.URL.Query().Get("bad") == "1" {
			delete(res, "restarting")
			res["stray"] = 1
		}
		if r.URL.Query().Get("fail") == "1" {
			w.WriteHeader(409) // an error answer is never checked against the success schema
			res = map[string]any{"error": map[string]any{"code": "conflict", "message": "no"}}
		}
		_ = json.NewEncoder(w).Encode(res)
	})

	t.Setenv("STACKBOARD_VALIDATE_RESPONSES", "1")
	h := Handler(mux)
	code, out := serve(t, h, "POST", "/api/v2/host/restart", "")
	if code != 200 || !reflect.DeepEqual(out, ok) {
		t.Fatalf("valid response: %d %v", code, out)
	}
	code, out = serve(t, h, "POST", "/api/v2/host/restart?bad=1", "")
	c, msg, details := errorOf(t, out)
	if code != 500 || c != "internal" || msg != "response failed its declared schema" {
		t.Fatalf("bad response: %d %v", code, out)
	}
	paths := []string{}
	for _, d := range details {
		paths = append(paths, d.(map[string]any)["path"].(string))
	}
	sort.Strings(paths)
	if !reflect.DeepEqual(paths, []string{"restarting", "stray"}) {
		t.Fatalf("bad response details: %v", details)
	}
	if code, _ = serve(t, h, "POST", "/api/v2/host/restart?fail=1", ""); code != 409 {
		t.Fatalf("error answer: %d", code)
	}

	t.Setenv("STACKBOARD_VALIDATE_RESPONSES", "")
	if code, _ = serve(t, Handler(mux), "POST", "/api/v2/host/restart?bad=1", ""); code != 200 {
		t.Fatalf("response checked with validation off: %d", code)
	}
}

// TestExportIsCurrent re-runs the exporter against a TypeScript checkout (STACKBOARD_TS_CHECKOUT) and
// fails when the committed contract differs from what it produces.
func TestExportIsCurrent(t *testing.T) {
	ts := os.Getenv("STACKBOARD_TS_CHECKOUT")
	if ts == "" {
		t.Skip("STACKBOARD_TS_CHECKOUT not set")
	}
	node := os.Getenv("STACKBOARD_NODE")
	if node == "" {
		node = "node"
	}
	root, _ := filepath.Abs("../..")
	out := t.TempDir()
	cmd := exec.Command(node, "--no-warnings", filepath.Join(root, "tools/export-contract/export.mjs"), ts, "--out", out)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("export: %v\n%s", err, b)
	}
	for _, dir := range []string{"schema/v2", "contract", "internal/contract/testdata"} {
		entries, err := os.ReadDir(filepath.Join(out, dir))
		if err != nil {
			t.Fatal(err)
		}
		committed, _ := filepath.Glob(filepath.Join(root, dir, "*.json"))
		if len(committed) != len(entries) {
			t.Errorf("%s: %d files committed, export wrote %d", dir, len(committed), len(entries))
		}
		for _, e := range entries {
			want, _ := os.ReadFile(filepath.Join(out, dir, e.Name()))
			got, _ := os.ReadFile(filepath.Join(root, dir, e.Name()))
			if !bytes.Equal(got, want) {
				t.Errorf("%s/%s is stale: re-run node tools/export-contract/export.mjs <ts-checkout>", dir, e.Name())
			}
		}
	}
}

// The presentation check (TS test/api-v2/conventions.test.mjs), over the contract instead of zod source:
// no field is named for how it is displayed, and no temporal field is a pre-formatted string — epoch ms,
// or ISO-8601 for a passed-through external value, or a proven HH:MM clock time.
var (
	presentation = regexp.MustCompile(`(?i)display|formatted|_html|_text`)
	temporal     = regexp.MustCompile(`(?i)(^|_)(at|ts|time|timestamp|date|datetime|duration|elapsed|age|uptime|eta|created|updated|started|finished|expires|deadline)($|_)`)
)

func TestPresentation(t *testing.T) {
	if err := load(); err != nil {
		t.Fatal(err)
	}
	var walk func(where string, v any)
	walk = func(where string, v any) {
		switch x := v.(type) {
		case map[string]any:
			props, _ := x["properties"].(map[string]any)
			for name, s := range props {
				if presentation.MatchString(name) {
					t.Errorf("%s.%s is named for how it is displayed", where, name)
				}
				// ts / thread_ts are Slack message ids (TS slackTs): timestamp-shaped, opaque by design.
				if temporal.MatchString(name) && name != "ts" && name != "thread_ts" && formattedString(s) {
					t.Errorf("%s.%s is a temporal string that is neither ISO-8601 nor a clock time", where, name)
				}
			}
			for k, c := range x {
				walk(where+"/"+k, c)
			}
		case []any:
			for _, c := range x {
				walk(where, c)
			}
		}
	}
	for name, doc := range docs {
		walk(name, doc)
	}
}

func formattedString(v any) bool {
	s, _ := v.(map[string]any)
	if s["type"] == "string" {
		pattern, _ := s["pattern"].(string)
		return s["format"] != "date-time" && !strings.Contains(pattern, `([01]?\d|2[0-3])`)
	}
	for _, k := range []string{"anyOf", "oneOf"} {
		for _, b := range asSlice(s[k]) {
			if formattedString(b) {
				return true
			}
		}
	}
	return false
}

func TestPresentationCheckFlags(t *testing.T) {
	for _, name := range []string{"display_name", "formatted_at", "body_html", "summary_text", "displayName"} {
		if !presentation.MatchString(name) {
			t.Errorf("%s should be flagged", name)
		}
	}
	if presentation.MatchString("label") {
		t.Error("label is a real domain field")
	}
	str := map[string]any{"type": "string"}
	cases := []struct {
		s    any
		want bool
	}{
		{str, true},
		{map[string]any{"anyOf": []any{str, map[string]any{"type": "null"}}}, true},
		{map[string]any{"type": "integer"}, false},
		{map[string]any{"type": "string", "format": "date-time"}, false},
		{map[string]any{"type": "string", "pattern": `^([01]?\d|2[0-3]):[0-5]\d$`}, false},
	}
	for _, c := range cases {
		if got := formattedString(c.s); got != c.want {
			t.Errorf("formattedString(%v) = %v", c.s, got)
		}
	}
}
