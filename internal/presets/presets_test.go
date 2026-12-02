package presets

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// testdata/golden_apply.json was produced by the TypeScript host's own lib/presets.ts applyPreset over
// the same stub extension system as fakeExt (internal/settings/testdata/gen/gen.mjs, read-only).

var testEnv = settings.Env{Home: "/home/tester", User: "tester", Root: "/srv/stackboard", Python3: func() string { return "python3" }}

type fakeExt struct {
	presets []Preset
	calls   []string
}

func (f *fakeExt) Presets() []Preset { return f.presets }
func (f *fakeExt) Get(id string) (bool, bool) {
	f.calls = append(f.calls, "get:"+id)
	if strings.Contains(id, "/") {
		return false, false
	}
	return id != "slack", true
}
func (f *fakeExt) Install(entry string) (string, bool, error) {
	f.calls = append(f.calls, "install:"+entry)
	return "installed-" + entry[strings.LastIndex(entry, "/")+1:], false, nil
}
func (f *fakeExt) SetEnabled(id string, on bool) error {
	state := "false"
	if on {
		state = "true"
	}
	f.calls = append(f.calls, "enable:"+id+":"+state)
	return nil
}

func store(t *testing.T, text *string) *settings.Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "settings.json")
	if text != nil {
		if err := os.WriteFile(path, []byte(*text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s, err := settings.Open(path, settings.Options{Env: &testEnv})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func teamPreset(t *testing.T) Preset {
	t.Helper()
	b, err := os.ReadFile("testdata/team_preset.json")
	if err != nil {
		t.Fatal(err)
	}
	var p Preset
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestStandardMatchesTS(t *testing.T) {
	b, err := os.ReadFile("testdata/standard_preset.json")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.MarshalIndent([]Preset{Standard}, "", "  ")
	var a, w any
	_ = json.Unmarshal(b, &w)
	_ = json.Unmarshal(got, &a)
	if x, y := mustJSON(a), mustJSON(w); x != y {
		t.Errorf("standard preset:\n  Go: %s\n  TS: %s", x, y)
	}
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestGoldenApply(t *testing.T) {
	var cases []struct {
		Name    string  `json:"name"`
		Base    *string `json:"base"`
		Preset  string  `json:"preset"`
		Applies []struct {
			Merged string   `json:"merged"`
			Wire   string   `json:"wire"`
			Calls  []string `json:"calls"`
		} `json:"applies"`
		Written string `json:"written"`
	}
	b, err := os.ReadFile("testdata/golden_apply.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			ext := &fakeExt{presets: []Preset{teamPreset(t)}}
			svc := &Service{Store: store(t, c.Base), Ext: ext}
			for i, want := range c.Applies {
				ext.calls = nil
				next, err := svc.Apply(c.Preset)
				if err != nil {
					t.Fatal(err)
				}
				if got := string(settings.Stringify(next, "  ")); got != want.Merged {
					t.Errorf("apply %d merged differs:\n%s", i, firstDiff(want.Merged, got))
				}
				wire, issues := settings.Wire(next)
				if issues != nil {
					t.Fatalf("apply %d: wire issues %v", i, issues)
				}
				if got := string(settings.Stringify(wire, "")); got != want.Wire {
					t.Errorf("apply %d wire differs:\n%s", i, firstDiff(want.Wire, got))
				}
				if mustJSON(orEmpty(ext.calls)) != mustJSON(orEmpty(want.Calls)) {
					t.Errorf("apply %d extension calls %v, TS %v", i, ext.calls, want.Calls)
				}
			}
			written, _ := os.ReadFile(svc.Store.Path())
			if string(written) != c.Written {
				t.Errorf("written file differs:\n%s", firstDiff(c.Written, string(written)))
			}
		})
	}
}

func firstDiff(a, b string) string {
	i := 0
	for i < len(a) && i < len(b) && a[i] == b[i] {
		i++
	}
	lo := max(0, i-150)
	return "  TS: …" + a[lo:min(len(a), i+150)] + "\n  Go: …" + b[lo:min(len(b), i+150)]
}

type fakeRepos struct {
	ids   []RepoIdentity
	added []string
}

func (f *fakeRepos) Identities() ([]RepoIdentity, error) { return f.ids, nil }
func (f *fakeRepos) AddTinted(path, color string) (any, error) {
	f.added = append(f.added, path+" "+color)
	return map[string]any{"path": path, "color": color}, nil
}

func strp(s string) *string { return &s }

func TestRepoStatesAndRoutes(t *testing.T) {
	team := teamPreset(t)
	team.Repos = append(team.Repos, Repo{Name: "gadgets", URL: "https://github.com/Acme-Org/Gadgets.git", Color: "#00f"}, Repo{Name: "onDisk", URL: "x", Color: "#1"}, Repo{Name: "nothing", URL: "y", Color: "#2"})
	parent := t.TempDir()
	if err := os.MkdirAll(filepath.Join(parent, "onDisk", ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	doc := `{"parent_dir":` + mustJSON(parent) + `,"providers":[{"id":"p","label":"p","type":"claude-code","env":{}}],"launchers":[{"name":"l","provider":"p","cmd":"claude"}]}`
	repos := &fakeRepos{ids: []RepoIdentity{
		{ID: 1, Name: "renamed-gadgets", Path: "/elsewhere/g", RemoteURL: strp("git@github.com:acme-org/gadgets"), Color: strp("#00f")},
		{ID: 2, Name: "widgets", Path: "/elsewhere/w", Color: strp("#old")},
	}}
	svc := &Service{Store: store(t, &doc), Ext: &fakeExt{presets: []Preset{team}}, Repos: repos}
	states, err := svc.RepoStates(team)
	if err != nil {
		t.Fatal(err)
	}
	want := `[{"name":"widgets","url":"git@github.com:acme-org/widgets.git","color":"#ff8800","path":"/elsewhere/w","status":"registered","tinted":false},` +
		`{"name":"gadgets","url":"https://github.com/Acme-Org/Gadgets.git","color":"#00f","path":"/elsewhere/g","status":"registered","tinted":true},` +
		`{"name":"onDisk","url":"x","color":"#1","path":"` + filepath.Join(parent, "onDisk") + `","status":"on_disk","tinted":false},` +
		`{"name":"nothing","url":"y","color":"#2","path":"` + filepath.Join(parent, "nothing") + `","status":"missing","tinted":false}]`
	if got := mustJSON(states); got != want {
		t.Errorf("repo states:\n  got  %s\n  want %s", got, want)
	}

	mux := http.NewServeMux()
	Register(mux, svc)
	do := func(method, path, body string) (int, string) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		return rec.Code, rec.Body.String()
	}
	code, body := do("GET", "/api/v2/setup/presets", "")
	if code != 200 || !strings.Contains(body, `"active":null`) || !strings.Contains(body, `"id":"acme"`) || !strings.Contains(body, `"checks":[]`) {
		t.Errorf("GET presets: %d %s", code, body)
	}
	if code, body = do("POST", "/api/v2/setup/presets/nope/apply", ""); code != 404 {
		t.Errorf("unknown preset apply: %d %s", code, body)
	}
	if code, body = do("POST", "/api/v2/setup/presets/acme/apply", ""); code != 200 || !strings.Contains(body, `"preset":"acme"`) {
		t.Errorf("apply: %d %s", code, body)
	}
	if code, body = do("GET", "/api/v2/setup/presets", ""); !strings.Contains(body, `"active":"acme"`) || !strings.Contains(body, `"applied":true`) {
		t.Errorf("GET after apply: %d %s", code, body)
	}
	// The body is validated before the preset is looked up, as the TS kit does.
	if code, body = do("POST", "/api/v2/setup/presets/nope/repos", `{"name":""}`); code != 400 || !strings.Contains(body, "Too small") {
		t.Errorf("repos bad body: %d %s", code, body)
	}
	if code, body = do("POST", "/api/v2/setup/presets/nope/repos", `{"name":"widgets"}`); code != 404 {
		t.Errorf("repos unknown preset: %d %s", code, body)
	}
	if code, body = do("POST", "/api/v2/setup/presets/acme/repos", `{"name":"ghost"}`); code != 400 || !strings.Contains(body, `has no repo \"ghost\"`) {
		t.Errorf("repos unknown repo: %d %s", code, body)
	}
	if code, body = do("POST", "/api/v2/setup/presets/acme/repos", `{"name":"widgets","path":"/definitely/not/here"}`); code != 400 || !strings.Contains(body, "is not a git repo") {
		t.Errorf("repos bad link: %d %s", code, body)
	}
	if code, body = do("POST", "/api/v2/setup/presets/acme/repos", `{"name":"onDisk"}`); code != 200 || len(repos.added) != 1 || repos.added[0] != filepath.Join(parent, "onDisk")+" #1" {
		t.Errorf("repos link on disk: %d %s %v", code, body, repos.added)
	}
}
