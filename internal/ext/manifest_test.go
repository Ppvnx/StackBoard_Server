package ext

import (
	"encoding/json"
	"io/fs"
	"os"
	"reflect"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/extensions"
)

// tsShape is a Manifest as lib/extensions.ts's ExtensionManifest serialises.
func tsShape(m *Manifest) any {
	o := m.Owns
	var main any
	if m.Main != "" {
		main = m.Main
	}
	b, _ := json.Marshal(map[string]any{"id": m.ID, "name": m.Name, "version": m.Version, "description": m.Description,
		"category": m.Category, "default_enabled": m.DefaultEnabled, "main": main, "pages": m.Pages, "settings": m.Settings,
		"setup": m.Setup, "cors_origins": m.CorsOrigins, "owns": map[string]any{"settings_sections": o.SettingsSections,
			"mcp_tools": o.McpTools, "jobs": o.Jobs, "checks": o.Checks, "harnesses": o.Harnesses, "agents": o.Agents,
			"flows": o.Flows, "flow_events": o.FlowEvents, "api": o.API, "guards": o.Guards}})
	var v any
	_ = json.Unmarshal(b, &v)
	return v
}

// The golden is the TypeScript parseManifest / normalizeExtensionUrl / deriveExtensionDirName run over
// the same inputs (testdata/manifest_golden.json).
func TestParseManifestMatchesTS(t *testing.T) {
	b, err := os.ReadFile("testdata/manifest_golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var g struct {
		Cases []any `json:"cases"`
		Out   []struct {
			OK  any    `json:"ok"`
			Err string `json:"err"`
		} `json:"out"`
		URLs  []string  `json:"urls"`
		Norm  []*string `json:"norm"`
		Names []string  `json:"names"`
	}
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	for i, c := range g.Cases {
		m, err := ParseManifest(c)
		want := g.Out[i]
		if want.Err != "" {
			if err == nil || err.Error() != want.Err {
				t.Errorf("case %d: err %v, want %q", i, err, want.Err)
			}
			continue
		}
		if err != nil {
			t.Errorf("case %d: %v", i, err)
			continue
		}
		if got := tsShape(m); !reflect.DeepEqual(got, want.OK) {
			gj, _ := json.Marshal(got)
			wj, _ := json.Marshal(want.OK)
			t.Errorf("case %d:\n got %s\nwant %s", i, gj, wj)
		}
	}
	for i, u := range g.URLs {
		want := ""
		if g.Norm[i] != nil {
			want = *g.Norm[i]
		}
		if got := NormalizeURL(u); got != want {
			t.Errorf("NormalizeURL(%q) = %q, want %q", u, got, want)
		}
	}
	for i, u := range []string{"https://github.com/Own/Repo.git", "git@github.com:a/b.git", "/tmp/sb-ext-fixture-abc",
		"file:///tmp/x/", "https://h/a b/c", "x", "", "a/b/c/d.git/", "https://h/ä/ö"} {
		if got := DirName(u); got != g.Names[i] {
			t.Errorf("DirName(%q) = %q, want %q", u, got, g.Names[i])
		}
	}
}

// The bundled manifests (test/extension-manifests.test.mjs, the rules that need no other package).
func TestBundledManifests(t *testing.T) {
	entries, err := fs.ReadDir(extensions.FS, ".")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, e := range entries {
		text, err := fs.ReadFile(extensions.FS, e.Name()+"/"+manifestFile)
		if err != nil {
			t.Fatal(err)
		}
		var raw map[string]any
		if err := json.Unmarshal(text, &raw); err != nil {
			t.Fatalf("%s: %v", e.Name(), err)
		}
		m, err := ParseManifest(raw)
		if err != nil {
			t.Fatalf("%s: %v", e.Name(), err)
		}
		ids = append(ids, m.ID)
		if m.ID != e.Name() {
			t.Errorf("%s is named %s", e.Name(), m.ID)
		}
		if _, ok := raw["main"]; ok {
			t.Errorf("%s has a main: its code is compiled into the host", m.ID)
		}
		if _, ok := raw["owns"].(map[string]any)["presets"]; ok {
			t.Errorf("%s owns presets: configuration is not a switch", m.ID)
		}
		o := m.Owns
		n := len(m.Pages)
		for _, l := range [][]string{o.SettingsSections, o.McpTools, o.Jobs, o.Checks, o.Harnesses, o.Agents, o.Flows, o.FlowEvents, o.API, o.Guards} {
			n += len(l)
		}
		if n == 0 {
			t.Errorf("%s owns nothing — it is settings, not an extension", m.ID)
		}
		for _, h := range o.Harnesses {
			if h != m.ID {
				t.Errorf("harness %s is owned by %s, not the extension named for it", h, m.ID)
			}
		}
		for _, p := range o.API {
			if len(p) < 8 || p[:8] != "/api/v2/" {
				t.Errorf("%s owns %s, outside /api/v2", m.ID, p)
			}
		}
		if s := m.Setup; s != nil {
			for _, v := range s.Verify {
				found := false
				for _, c := range o.Checks {
					found = found || c == v
				}
				if !found {
					t.Errorf("%s's setup verifies on %s, which it does not own", m.ID, v)
				}
			}
		}
	}
	want := []string{"agy", "claude", "claude-platform", "codex", "colab", "cursor", "forced-break", "google", "google-ai-studio",
		"google-flow", "google-meet", "grafana", "jira", "langfuse", "language", "opencode", "pi", "slack"}
	if !reflect.DeepEqual(ids, want) {
		t.Errorf("bundled = %v, want %v", ids, want)
	}
}

// runtime: node unless it says go; a Go extension's main is its package dir, "." when unset.
func TestManifestRuntime(t *testing.T) {
	for _, c := range []struct{ in, runtime, main, err string }{
		{`{"id":"a","name":"A","main":"index.mjs"}`, "node", "index.mjs", ""},
		{`{"id":"a","name":"A","runtime":"go"}`, "go", ".", ""},
		{`{"id":"a","name":"A","runtime":"go","main":"cmd/ext"}`, "go", "cmd/ext", ""},
		{`{"id":"a","name":"A","runtime":"go","main":"../x"}`, "", "", "manifest: main must be a relative path inside the extension"},
		{`{"id":"a","name":"A","runtime":"rust"}`, "", "", `manifest: runtime must be "node" or "go" (got "rust")`},
	} {
		m, err := ParseManifestJSON([]byte(c.in))
		if c.err != "" {
			if err == nil || err.Error() != c.err {
				t.Errorf("%s: err %v, want %q", c.in, err, c.err)
			}
			continue
		}
		if err != nil || m.Runtime != c.runtime || m.Main != c.main {
			t.Errorf("%s: %+v %v", c.in, m, err)
		}
	}
}
