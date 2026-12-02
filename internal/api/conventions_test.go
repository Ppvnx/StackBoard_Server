package api

// The Go-native form of the TS host's static v2 checks (test/api-v2/conventions.test.mjs §
// presentation and test/api-v2/completeness.test.mjs § contract coverage). Those walk lib/api_v2/
// schemas and app/api/v2, which this repo does not have; these read what it does: the exported wire
// contract (schema/v2) and the conformance suite.

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/schema"
)

var (
	presentation = regexp.MustCompile(`(?i)display|formatted|_html|_text`)
	temporal     = regexp.MustCompile(`(?i)(^|_)(at|ts|time|timestamp|date|datetime|duration|elapsed|age|uptime|eta|created|updated|started|finished|expires|deadline)($|_)`)
	clockTime    = `^([01]?\d|2[0-3]):[0-5]\d$`
	// slackIDs are Slack's message ids ("1781804052.238179"): opaque keys a client hands back to Slack,
	// never a date to format. TS's source-regex check never saw them — they are declared through a
	// named schema, not an inline z.string() — so they are excluded here by name.
	slackIDs = map[string]bool{"ts": true, "thread_ts": true}
)

// stringly reports whether a property schema admits a plain string that is neither an ISO-8601
// instant (format date-time) nor a validated clock time ("07:00", a real domain value).
func stringly(s map[string]any) bool {
	if s["format"] == "date-time" || s["pattern"] == clockTime {
		return false
	}
	switch t := s["type"].(type) {
	case string:
		if t == "string" {
			return true
		}
	case []any:
		for _, x := range t {
			if x == "string" {
				return true
			}
		}
	}
	for _, k := range []string{"anyOf", "oneOf"} {
		for _, b := range asList(s[k]) {
			if m, ok := b.(map[string]any); ok && stringly(m) {
				return true
			}
		}
	}
	return false
}

func asList(v any) []any { l, _ := v.([]any); return l }

// walk visits every "properties" map in a JSON Schema document.
func walk(v any, at string, visit func(at, name string, prop map[string]any)) {
	switch x := v.(type) {
	case map[string]any:
		if props, ok := x["properties"].(map[string]any); ok {
			for name, p := range props {
				if m, ok := p.(map[string]any); ok {
					visit(at, name, m)
				}
			}
		}
		for k, c := range x {
			walk(c, at+"/"+k, visit)
		}
	case []any:
		for _, c := range x {
			walk(c, at, visit)
		}
	}
}

// The server returns facts, not presentation: no field named for how it is displayed, and no
// pre-formatted date or duration string (epoch ms, or ISO-8601 passed through from an outside system).
func TestContractCarriesNoPresentation(t *testing.T) {
	entries, err := schema.V2.ReadDir("v2")
	if err != nil || len(entries) < 10 {
		t.Fatalf("schema/v2: %v (%d files)", err, len(entries))
	}
	var bad []string
	for _, e := range entries {
		b, _ := schema.V2.ReadFile("v2/" + e.Name())
		var doc any
		if err := json.Unmarshal(b, &doc); err != nil {
			t.Fatal(err)
		}
		walk(doc, e.Name(), func(at, name string, prop map[string]any) {
			if presentation.MatchString(name) {
				bad = append(bad, at+": "+name+" (named for display)")
			}
			if temporal.MatchString(name) && stringly(prop) && !slackIDs[name] {
				bad = append(bad, at+": "+name+" (a date or duration as a string)")
			}
		})
	}
	sort.Strings(bad)
	if len(bad) > 0 {
		t.Errorf("%d presentation-shaped field(s):\n  %s", len(bad), strings.Join(bad, "\n  "))
	}
}

var requested = regexp.MustCompile("/api/v2/[^`\"'\\s)]*")
var interpolation = regexp.MustCompile(`\$\{[^}]*\}|%[-+# 0-9.]*[a-zA-Z]`)

// requestedPaths are the /api/v2 paths the conformance suite requests — its Go files (a fmt verb such
// as %d matching any one segment) and the JS files not yet ported (a `${…}` likewise).
func requestedPaths(t *testing.T, root string) [][]string {
	var out [][]string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == "node_modules" {
			return filepath.SkipDir
		}
		if d.IsDir() || !(strings.HasSuffix(p, ".test.mjs") || strings.HasSuffix(p, ".go")) || strings.HasSuffix(p, "completeness.test.mjs") {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for _, m := range requested.FindAllString(string(b), -1) {
			path := interpolation.ReplaceAllString(m, "*")
			path, _, _ = strings.Cut(path, "?")
			path = strings.TrimRight(strings.TrimPrefix(path, "/api/v2/"), "/")
			if path != "" {
				out = append(out, strings.Split(path, "/"))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// Every route the contract declares is requested by some conformance test: a route nobody calls has
// never had its live response validated against its declared schema.
func TestEveryContractRouteIsExercised(t *testing.T) {
	b, err := schema.V2.ReadFile("v2/routes.json")
	if err != nil {
		t.Fatal(err)
	}
	var m struct{ Routes map[string]json.RawMessage }
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	reqs := requestedPaths(t, filepath.Join("..", "..", "conformance"))
	if len(reqs) < 100 {
		t.Fatalf("found only %d requests in conformance/", len(reqs))
	}
	seen := map[string]bool{}
	var orphaned []string
	for key := range m.Routes {
		_, path, _ := strings.Cut(key, " ")
		path = strings.TrimPrefix(path, "/api/v2/")
		if seen[path] {
			continue
		}
		seen[path] = true
		route := strings.Split(path, "/")
		hit := false
		for _, r := range reqs {
			if addresses(route, r) {
				hit = true
				break
			}
		}
		if !hit {
			orphaned = append(orphaned, path)
		}
	}
	sort.Strings(orphaned)
	if len(orphaned) > 0 {
		t.Errorf("%d contract route(s) no conformance test requests:\n  %s", len(orphaned), strings.Join(orphaned, "\n  "))
	}
}

// addresses: a {param} route segment and a `*` request segment each match any one segment.
func addresses(route, req []string) bool {
	if len(route) != len(req) {
		return false
	}
	for i, seg := range route {
		if req[i] != "*" && !(strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}")) && seg != req[i] {
			return false
		}
	}
	return true
}

func TestTheChecksThemselves(t *testing.T) {
	if !addresses([]string{"tasks", "{id}", "ci"}, []string{"tasks", "42", "ci"}) ||
		!addresses([]string{"tasks", "{id}", "ci"}, []string{"tasks", "*", "ci"}) ||
		addresses([]string{"tasks", "{id}", "ci"}, []string{"tasks", "42", "diff"}) ||
		addresses([]string{"tasks", "{id}"}, []string{"tasks", "42", "ci"}) ||
		addresses([]string{"runs", "restart-all"}, []string{"runs", "12"}) {
		t.Error("addresses")
	}
	if got := interpolation.ReplaceAllString("/api/v2/tasks/%d/queue ${id} %v", "*"); got != "/api/v2/tasks/*/queue * *" {
		t.Error("interpolation:", got)
	}
	if !stringly(map[string]any{"type": "string"}) || stringly(map[string]any{"type": "integer"}) ||
		stringly(map[string]any{"type": "string", "format": "date-time"}) ||
		stringly(map[string]any{"type": "string", "pattern": clockTime}) ||
		!stringly(map[string]any{"anyOf": []any{map[string]any{"type": "string"}, map[string]any{"type": "null"}}}) {
		t.Error("stringly")
	}
	if !presentation.MatchString("title_html") || presentation.MatchString("label") ||
		!temporal.MatchString("created_at") || temporal.MatchString("category") {
		t.Error("patterns")
	}
}
