package ext

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// The manifest (lib/extensions.ts parseManifest): `stackboard-extension.json` at an extension's root.
// Parsing validates every rule the TypeScript host does and fails with its reason, never a half-record.

// IDPattern is the id rule for extensions, pages and jobs, spelled as JS prints the regex.
const IDPattern = "/^[a-z][a-z0-9_-]{0,63}$/"

var idRE = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)

// Page is a nav destination the extension declares. Route names a native client screen (a bundled
// extension's); nil = declarative, drawn from GET /api/v2/extensions/{id}/pages/{page}.
type Page struct {
	ID        string  `json:"id"`
	Label     string  `json:"label"`
	Icon      *string `json:"icon"`
	Placement string  `json:"placement"` // sidebar | toolbox | hidden
	Route     *string `json:"route"`
}

// Field is one editable setting, stored under settings.extensions.config[<id>][path].
type Field struct {
	Path    string   `json:"path"`
	Label   string   `json:"label"`
	Type    string   `json:"type"` // text | secret | number | bool | select
	Help    *string  `json:"help"`
	Options []string `json:"options"` // select only; nil otherwise
	Default any      `json:"default"` // string | number | bool | nil
}

// SetupAction is the button that performs a first-run step: an absolute /api/v2/… call.
type SetupAction struct {
	Label  string          `json:"label"`
	Method string          `json:"method"`
	Path   string          `json:"path"`
	Body   json.RawMessage `json:"body"` // an object, `{}` when none
}

// Setup is the ONE act a user must do before the extension works. Pending (setup_done[id] differs
// from Version) parks the id in settings.extensions.disabled.
type Setup struct {
	Version float64      `json:"version"`
	Title   string       `json:"title"`
	Body    string       `json:"body"`
	Action  *SetupAction `json:"action"`
	Verify  []string     `json:"verify"`
}

// Owns is the compiled-in seams a BUNDLED extension owns. Agents, Flows, FlowEvents and API are
// host-side only (never on the wire).
type Owns struct {
	SettingsSections []string
	McpTools         []string
	Jobs             []string
	Checks           []string
	Harnesses        []string
	Agents           []string
	Flows            []string
	FlowEvents       []string
	API              []string
	Guards           []string
}

// kind is one owned list by its manifest name ("jobs", "checks", …).
func (o Owns) kind(k string) []string {
	switch k {
	case "settings_sections":
		return o.SettingsSections
	case "mcp_tools":
		return o.McpTools
	case "jobs":
		return o.Jobs
	case "checks":
		return o.Checks
	case "harnesses":
		return o.Harnesses
	case "agents":
		return o.Agents
	case "flows":
		return o.Flows
	case "flow_events":
		return o.FlowEvents
	case "api":
		return o.API
	case "guards":
		return o.Guards
	}
	return nil
}

// Manifest is a parsed, validated stackboard-extension.json.
type Manifest struct {
	ID             string
	Name           string
	Version        string
	Description    string
	Category       *string
	DefaultEnabled bool
	Runtime        string // go (main is a package dir, built on install) | node (unset: refused when it has a main)
	Main           string // "" for a bundled extension
	Pages          []Page
	Settings       []Field
	Setup          *Setup
	CorsOrigins    []string
	Owns           Owns
}

var (
	placements = []string{"sidebar", "toolbox", "hidden"}
	fieldTypes = []string{"text", "secret", "number", "bool", "select"}
	setupVerbs = []string{"GET", "POST", "PATCH", "DELETE"}
	originRE   = regexp.MustCompile(`^https?://[^\s/]+$`)
)

// jsQuote is JSON.stringify of a string: no HTML escaping, U+2028/9 raw.
func jsQuote(s string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.NewReplacer("\\u2028", "\u2028", "\\u2029", "\u2029").Replace(strings.TrimSuffix(b.String(), "\n"))
}

func str(v any, fb string) string {
	if s, ok := v.(string); ok {
		return s
	}
	return fb
}

func orNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// strs is an array's non-empty strings ([] for anything else).
func strs(v any) []string {
	out := []string{}
	arr, _ := v.([]any)
	for _, x := range arr {
		if s, ok := x.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

func obj(v any) map[string]any {
	m, _ := v.(map[string]any)
	if m == nil {
		return map[string]any{}
	}
	return m
}

// ParseManifestJSON parses manifest text; a JSON error reads as the parse error, prefixed by the caller.
func ParseManifestJSON(text []byte) (*Manifest, error) {
	var raw any
	if err := json.Unmarshal(text, &raw); err != nil {
		return nil, err
	}
	return ParseManifest(raw)
}

// ParseManifest validates a decoded manifest (lib/extensions.ts parseManifest, messages verbatim).
func ParseManifest(raw any) (*Manifest, error) {
	m := obj(raw)
	id := str(m["id"], "")
	if !idRE.MatchString(id) {
		return nil, fmt.Errorf("manifest: id must match %s (got %s)", IDPattern, jsQuote(id))
	}
	name := strings.TrimSpace(str(m["name"], ""))
	if name == "" {
		return nil, errors.New("manifest: name is required")
	}
	runtime := str(m["runtime"], "node")
	if runtime != "node" && runtime != "go" {
		return nil, fmt.Errorf("manifest: runtime must be \"node\" or \"go\" (got %s)", jsQuote(runtime))
	}
	main := strings.TrimSpace(str(m["main"], ""))
	if main == "" && runtime == "go" {
		main = "."
	}
	if main != "" && (strings.HasPrefix(main, "/") || slices.Contains(strings.FieldsFunc(main, func(r rune) bool { return r == '/' || r == '\\' }), "..")) {
		return nil, errors.New("manifest: main must be a relative path inside the extension")
	}
	out := &Manifest{ID: id, Name: name, Runtime: runtime, Main: main, Pages: []Page{}, Settings: []Field{},
		Version: str(m["version"], "0.0.0"), Description: str(m["description"], ""),
		Category: orNil(str(m["category"], "")), DefaultEnabled: m["default_enabled"] != false}
	pages, _ := m["pages"].([]any)
	for _, p := range pages {
		page := obj(p)
		pid := str(page["id"], "")
		if !idRE.MatchString(pid) {
			return nil, fmt.Errorf("manifest: page id %s must match %s", jsQuote(pid), IDPattern)
		}
		placement := str(page["placement"], "sidebar")
		if !slices.Contains(placements, placement) {
			placement = "sidebar"
		}
		out.Pages = append(out.Pages, Page{ID: pid, Label: str(page["label"], pid), Icon: orNil(str(page["icon"], "")),
			Placement: placement, Route: orNil(str(page["route"], ""))})
	}
	fields, _ := m["settings"].([]any)
	for _, f := range fields {
		field := obj(f)
		path := strings.TrimSpace(str(field["path"], ""))
		if path == "" {
			return nil, errors.New("manifest: every settings field needs a path")
		}
		typ := str(field["type"], "text")
		fd := Field{Path: path, Label: str(field["label"], path), Type: typ, Help: orNil(str(field["help"], ""))}
		if !slices.Contains(fieldTypes, typ) {
			fd.Type = "text"
		}
		if typ == "select" { // the RAW type, as TS reads it
			fd.Options = strs(field["options"])
		}
		switch d := field["default"].(type) {
		case string, float64, bool:
			fd.Default = d
		}
		out.Settings = append(out.Settings, fd)
	}
	setup, err := parseSetup(m["setup"])
	if err != nil {
		return nil, err
	}
	out.Setup = setup
	out.CorsOrigins = []string{}
	for _, o := range strs(m["cors_origins"]) {
		if originRE.MatchString(o) {
			out.CorsOrigins = append(out.CorsOrigins, o)
		}
	}
	owns := obj(m["owns"])
	out.Owns = Owns{SettingsSections: strs(owns["settings_sections"]), McpTools: strs(owns["mcp_tools"]),
		Jobs: strs(owns["jobs"]), Checks: strs(owns["checks"]), Harnesses: strs(owns["harnesses"]),
		Agents: strs(owns["agents"]), Flows: strs(owns["flows"]), FlowEvents: strs(owns["flow_events"]),
		API: strs(owns["api"]), Guards: strs(owns["guards"])}
	return out, nil
}

// parseSetup is the manifest's `setup` block, or nil. A block with no title is refused.
func parseSetup(raw any) (*Setup, error) {
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, nil
	}
	title := strings.TrimSpace(str(m["title"], ""))
	if title == "" {
		return nil, errors.New("manifest: setup needs a title")
	}
	s := &Setup{Version: 1, Title: title, Body: str(m["body"], ""), Verify: strs(m["verify"])}
	if v, ok := m["version"].(float64); ok {
		s.Version = v
	}
	if a, ok := m["action"].(map[string]any); ok {
		path := strings.TrimSpace(str(a["path"], ""))
		if !strings.HasPrefix(path, "/api/v2/") {
			return nil, errors.New("manifest: setup.action.path must start with /api/v2/")
		}
		method := strings.ToUpper(str(a["method"], "POST"))
		if !slices.Contains(setupVerbs, method) {
			return nil, fmt.Errorf("manifest: setup.action.method %s is not a method", jsQuote(method))
		}
		body := json.RawMessage(`{}`)
		if b, ok := a["body"].(map[string]any); ok {
			body, _ = json.Marshal(b)
		}
		s.Action = &SetupAction{Label: str(a["label"], "Run setup"), Method: method, Path: path, Body: body}
	}
	return s, nil
}
