// Package contract validates /api/v2 traffic against the wire contract (schema/v2, exported from the
// TypeScript host's zod schemas), exactly where the TS kit's route() wrapper did:
//
//   - a request body that misses its route's declared schema is a 400 invalid_request
//     "request body failed validation" with details [{path:"a.b.0", message}]; a body that is not JSON is
//     a 400 "request body is not valid JSON"; an absent or blank body reads as {};
//   - a 200 response that misses its declared schema is a 500 internal "response failed its declared
//     schema", the payload never shipped — checked only when STACKBOARD_VALIDATE_RESPONSES=1 (tests, dev).
//
// Validation is all it does: zod's parse also stripped unknown keys, filled defaults and ran .trim()
// (marked "x-trim" in the schema); a Go handler does those itself.
package contract

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
	"golang.org/x/text/language"
	"golang.org/x/text/message"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/ext"
	"github.com/Ppvnx/StackBoard_Server/schema"
)

// base is where the embedded documents are registered; nothing is ever fetched from it.
const base = "https://stackboard.invalid/schema/v2/"

// Route is one routes.json entry: refs (relative to schema/v2/) of its body and response schemas.
type Route struct {
	Body     string `json:"body"`
	Response string `json:"response"`
	Raw      bool   `json:"raw"` // a handler not built from route(): SSE, bytes, preflight, passthrough
}

// Detail is one validation issue, shaped like the TS kit's flattened zod issue.
type Detail struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

var (
	loadOnce sync.Once
	loadErr  error
	routes   map[string]Route   // key: normalized "METHOD /path"
	docs     = map[string]any{} // file name → parsed document, to read annotations an error points at
	compiler *jsonschema.Compiler

	mu       sync.Mutex // the compiler is not safe for concurrent use
	compiled = map[string]*jsonschema.Schema{}
)

func load() error {
	loadOnce.Do(func() {
		c := jsonschema.NewCompiler()
		c.UseLoader(jsonschema.SchemeURLLoader{}) // every document is embedded; never load a URL
		entries, err := schema.V2.ReadDir("v2")
		if err != nil {
			loadErr = err
			return
		}
		for _, e := range entries {
			b, err := schema.V2.ReadFile("v2/" + e.Name())
			if err != nil {
				loadErr = err
				return
			}
			doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(b))
			if err != nil {
				loadErr = fmt.Errorf("%s: %w", e.Name(), err)
				return
			}
			docs[e.Name()] = doc
			if err := c.AddResource(base+e.Name(), doc); err != nil {
				loadErr = err
				return
			}
			if e.Name() == "routes.json" {
				var m struct{ Routes map[string]Route }
				if err := json.Unmarshal(b, &m); err != nil {
					loadErr = err
					return
				}
				routes = make(map[string]Route, len(m.Routes))
				for k, r := range m.Routes {
					routes[normalize(k)] = r
				}
			}
		}
		compiler = c
	})
	return loadErr
}

// schemaFor compiles (once) the schema a routes.json ref names.
func schemaFor(ref string) (*jsonschema.Schema, error) {
	if err := load(); err != nil {
		return nil, err
	}
	mu.Lock()
	defer mu.Unlock()
	if s, ok := compiled[ref]; ok {
		return s, nil
	}
	s, err := compiler.Compile(base + ref)
	if err != nil {
		return nil, err
	}
	compiled[ref] = s
	return s, nil
}

var wildcard = regexp.MustCompile(`\{[^}]*?(\.\.\.)?\}`)

// normalize makes a mux pattern comparable to a routes.json key whatever its wildcards are named:
// "GET /api/v2/tasks/{taskId}" and "GET /api/v2/tasks/{id}" are the same route.
func normalize(pattern string) string {
	return wildcard.ReplaceAllString(pattern, "{$1}")
}

// Handler serves mux, validating each request body — and, with STACKBOARD_VALIDATE_RESPONSES=1, each
// 200 response — of a route the contract declares. Routes it does not declare pass through untouched.
//
// selfChecked names patterns whose handler parses its body as zod does itself (issue order, message
// text, .trim()) — this validator reports the same paths in its own order and words, and trips over
// trimmed lengths — so their bodies are left to the handler; their responses are still checked.
func Handler(mux *http.ServeMux, selfChecked ...string) http.Handler {
	if err := load(); err != nil {
		panic(fmt.Sprintf("contract: embedded schema/v2 is broken: %v", err)) // a build defect, not a runtime state
	}
	checkResponses := os.Getenv("STACKBOARD_VALIDATE_RESPONSES") == "1"
	own := map[string]bool{}
	for _, p := range selfChecked {
		own[normalize(p)] = true
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, pattern := mux.Handler(r)
		if pattern != "" && !strings.Contains(pattern, " ") {
			pattern = r.Method + " " + pattern // a method-less registration answers every method
		}
		rt, ok := routes[normalize(pattern)]
		if !ok || rt.Raw {
			mux.ServeHTTP(w, r)
			return
		}
		if ext.APIWithdrawn(r.URL.Path) { // a switched-off extension's routes (`owns.api`) are not there at all
			api.WriteError(w, api.NotFound(r.URL.Path))
			return
		}
		if rt.Body != "" && !own[normalize(pattern)] {
			b, err := io.ReadAll(r.Body)
			if err != nil {
				api.WriteError(w, err) // TS: req.text() threw — not an ApiError, so internal
				return
			}
			if err := validateBody(rt.Body, b); err != nil {
				api.WriteError(w, err)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(b))
		}
		if !checkResponses || rt.Response == "" || r.Method == http.MethodHead {
			mux.ServeHTTP(w, r)
			return
		}
		rec := &recorder{header: http.Header{}, status: http.StatusOK}
		mux.ServeHTTP(rec, r)
		if rec.status == http.StatusOK {
			details := []Detail{{Message: "not valid JSON"}}
			if inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(rec.body.Bytes())); err == nil {
				details = validate(rt.Response, inst)
			}
			if details != nil {
				log.Printf("[api/v2] response failed its declared schema %s %v", r.URL, details)
				api.WriteError(w, &api.Error{Code: api.CodeInternal, Message: "response failed its declared schema", Details: details})
				return
			}
		}
		for k, v := range rec.header {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.status)
		_, _ = w.Write(rec.body.Bytes())
	})
}

// validateBody checks a request body against the schema ref names, returning the v2 400 the TS kit
// answers, or nil. An absent or blank body reads as {}.
func validateBody(ref string, body []byte) *api.Error {
	if len(bytes.TrimSpace(body)) == 0 {
		body = []byte("{}")
	}
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(body))
	if err != nil {
		return api.Invalid("request body is not valid JSON", nil)
	}
	if details := validate(ref, inst); details != nil {
		return api.Invalid("request body failed validation", details)
	}
	return nil
}

// validate returns nil when inst (as jsonschema.UnmarshalJSON decodes it) satisfies the schema ref
// names, else its issues.
func validate(ref string, inst any) []Detail {
	s, err := schemaFor(ref)
	if err != nil {
		return []Detail{{Message: fmt.Sprintf("schema %s: %v", ref, err)}}
	}
	err = s.Validate(inst)
	if err == nil {
		return nil
	}
	var ve *jsonschema.ValidationError
	if !errors.As(err, &ve) {
		return []Detail{{Message: err.Error()}}
	}
	out := []Detail{}
	flatten(ve, inst, &out)
	return out
}

var printer = message.NewPrinter(language.English)

// flatten turns the validator's error tree into zod-like issues: one per failing leaf, at the instance
// path of the VALUE at fault.
//   - A missing property sits at its own path (zod: ["title"] "expected string, received undefined").
//   - A union (anyOf/oneOf: nullable, 0|1 bools, the exported refines) is one issue at its own location,
//     as a zod union is — except a discriminated one ("x-discriminator"), which zod reports inside the
//     branch the discriminator names, or at the discriminator when it names none.
//   - zod runs an object's refines only once the object itself parsed: the exported refines sit in
//     allOf, so allOf issues are dropped while the object has others.
func flatten(e *jsonschema.ValidationError, inst any, out *[]Detail) {
	at := e.InstanceLocation
	under := func(p string) string { return dotted(append(at[:len(at):len(at)], p)) }
	switch k := e.ErrorKind.(type) {
	case *kind.Required:
		for _, p := range k.Missing {
			one := &kind.Required{Missing: []string{p}}
			*out = append(*out, Detail{Path: under(p), Message: one.LocalizedString(printer)})
		}
		return
	case *kind.AdditionalProperties:
		for _, p := range k.Properties {
			one := &kind.AdditionalProperties{Properties: []string{p}}
			*out = append(*out, Detail{Path: under(p), Message: one.LocalizedString(printer)})
		}
		return
	case *kind.OneOf:
		if d, branches := discriminator(e.SchemaURL); d != "" && k.Subschemas == nil {
			if obj, ok := valueAt(inst, at).(map[string]any); ok {
				for i, b := range branches {
					if tagged(b, d, obj[d]) && i < len(e.Causes) {
						flatten(e.Causes[i], inst, out)
						return
					}
				}
				*out = append(*out, Detail{Path: under(d), Message: "invalid discriminator value"})
				return
			}
		}
		*out = append(*out, Detail{Path: dotted(at), Message: e.ErrorKind.LocalizedString(printer)})
		return
	case *kind.AnyOf:
		*out = append(*out, Detail{Path: dotted(at), Message: e.ErrorKind.LocalizedString(printer)})
		return
	}
	if len(e.Causes) == 0 {
		*out = append(*out, Detail{Path: dotted(at), Message: e.ErrorKind.LocalizedString(printer)})
		return
	}
	causes := e.Causes
	if own := slices.DeleteFunc(slices.Clone(causes), isAllOf); len(own) > 0 {
		causes = own
	}
	for _, c := range causes {
		flatten(c, inst, out)
	}
}

func isAllOf(e *jsonschema.ValidationError) bool {
	_, ok := e.ErrorKind.(*kind.AllOf)
	return ok
}

// discriminator reads the "x-discriminator" annotation and the branches of the schema at url.
func discriminator(url string) (string, []any) {
	file, ptr, _ := strings.Cut(strings.TrimPrefix(url, base), "#")
	node := docs[file]
	for _, tok := range strings.Split(strings.TrimPrefix(ptr, "/"), "/") {
		if tok == "" {
			continue
		}
		m, _ := node.(map[string]any)
		node = m[strings.NewReplacer("~1", "/", "~0", "~").Replace(tok)]
	}
	m, _ := node.(map[string]any)
	d, _ := m["x-discriminator"].(string)
	branches, _ := m["oneOf"].([]any)
	return d, branches
}

// tagged reports whether a union branch's discriminator property admits v.
func tagged(branch any, d string, v any) bool {
	b, _ := branch.(map[string]any)
	props, _ := b["properties"].(map[string]any)
	p, _ := props[d].(map[string]any)
	if c, ok := p["const"]; ok {
		return reflect.DeepEqual(c, v)
	}
	for _, c := range asSlice(p["enum"]) {
		if reflect.DeepEqual(c, v) {
			return true
		}
	}
	return false
}

func asSlice(v any) []any { s, _ := v.([]any); return s }

// valueAt walks an instance down a validator instance location.
func valueAt(v any, loc []string) any {
	for _, tok := range loc {
		switch x := v.(type) {
		case map[string]any:
			v = x[tok]
		case []any:
			i, err := strconv.Atoi(tok)
			if err != nil || i < 0 || i >= len(x) {
				return nil
			}
			v = x[i]
		default:
			return nil
		}
	}
	return v
}

func dotted(tokens []string) string { return strings.Join(tokens, ".") }

// recorder buffers a response so it can be checked before anything is sent.
type recorder struct {
	header http.Header
	status int
	body   bytes.Buffer
	wrote  bool
}

func (r *recorder) Header() http.Header { return r.header }
func (r *recorder) WriteHeader(code int) {
	if !r.wrote {
		r.status, r.wrote = code, true
	}
}
func (r *recorder) Write(b []byte) (int, error) {
	r.wrote = true
	return r.body.Write(b)
}
