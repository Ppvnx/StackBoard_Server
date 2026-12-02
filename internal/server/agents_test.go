package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// The settings golden corpus (normalised by the TS host's own getSettings) compares agents/flows
// MASKED inside internal/settings, which has no agent registry. Wired to internal/agents here, the
// whole normalised document must match TS — compared as JSON values, since Go structs order keys
// differently from TS objects.
func TestSettingsGoldenWithAgentRegistry(t *testing.T) {
	b, err := os.ReadFile("../settings/testdata/golden_get.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name       string  `json:"name"`
		Input      *string `json:"input"`
		Normalized *string `json:"normalized"`
		Error      bool    `json:"error"`
	}
	if err := json.Unmarshal(b, &cases); err != nil {
		t.Fatal(err)
	}
	env := settings.Env{Home: "/home/tester", User: "tester", Root: "/srv/stackboard", Python3: func() string { return "python3" }}
	withAgents := 0
	for _, c := range cases {
		if c.Error || c.Normalized == nil {
			continue
		}
		t.Run(c.Name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "settings.json")
			if c.Input != nil {
				if err := os.WriteFile(path, []byte(*c.Input), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			s, err := settings.Open(path, settings.Options{Env: &env, Hooks: agentHooks()})
			if err != nil {
				t.Fatal(err)
			}
			cur, err := s.Current()
			if err != nil {
				t.Fatal(err)
			}
			var want, got map[string]any
			_ = json.Unmarshal([]byte(*c.Normalized), &want)
			_ = json.Unmarshal(settings.Stringify(cur.Doc(), ""), &got)
			if a, _ := want["agents"].([]any); len(a) > 0 {
				withAgents++
			}
			for _, doc := range []map[string]any{want, got} {
				dropBotAllowlist(doc["flows"])
			}
			for _, k := range []string{"agents", "flows"} {
				if !reflect.DeepEqual(want[k], got[k]) {
					w, _ := json.MarshalIndent(want[k], "", " ")
					g, _ := json.MarshalIndent(got[k], "", " ")
					t.Errorf("%s differ:\nTS: %s\nGo: %s", k, w, g)
				}
			}
			delete(want, "agents")
			delete(want, "flows")
			delete(got, "agents")
			delete(got, "flows")
			if !reflect.DeepEqual(want, got) {
				t.Errorf("document (minus agents/flows) differs from TS")
			}
		})
	}
	if withAgents == 0 {
		t.Fatal("no corpus document exercised the agent registry")
	}
}

// dropBotAllowlist removes the one documented deviation: TS ships a team's review-bot login in the
// builtin pr_review flow's botAllowlist; this public port ships [] (a team re-adds it as an override).
func dropBotAllowlist(flows any) {
	list, _ := flows.([]any)
	for _, f := range list {
		if m, _ := f.(map[string]any); m != nil && m["builtin"] == "pr_review" {
			if c, _ := m["conditions"].(map[string]any); c != nil {
				delete(c, "botAllowlist")
			}
		}
	}
}
