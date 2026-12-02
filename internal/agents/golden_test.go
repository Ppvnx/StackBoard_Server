package agents

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

// The goldens under testdata/ are the TypeScript host's own outputs for the same inputs, produced
// read-only by testdata/gen/gen.mjs. Regenerate them there when the TS side changes.

func loadGolden(t *testing.T, name string, v any) {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatal(err)
	}
}

func canon(v any) any {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

func pretty(v any) string {
	b, _ := json.MarshalIndent(v, "", "  ")
	return string(b)
}

// eq compares a Go value with a TS golden after both go through JSON. A Go nil slice equals a TS [].
func eq(t *testing.T, what string, got, want any) {
	t.Helper()
	g, w := canon(got), canon(want)
	if g == nil {
		if arr, ok := w.([]any); ok && len(arr) == 0 {
			return
		}
	}
	if reflect.DeepEqual(g, w) {
		return
	}
	gl, wl := strings.Split(pretty(g), "\n"), strings.Split(pretty(w), "\n")
	for i := range max(len(gl), len(wl)) {
		var a, b string
		if i < len(gl) {
			a = gl[i]
		}
		if i < len(wl) {
			b = wl[i]
		}
		if a != b {
			lo := max(0, i-4)
			t.Errorf("%s differs at line %d\n go: %s\n ts: %s\ncontext (go):\n%s", what, i+1, a, b,
				strings.Join(gl[lo:min(len(gl), i+3)], "\n"))
			return
		}
	}
}

// tsAgents adjusts TS agent JSON for the two representational differences that carry no meaning: Go
// always emits launcher_role (null when unset), and drops an empty kickoff_template.
func tsAgents(list []map[string]any) []map[string]any {
	for _, a := range list {
		if _, ok := a["launcher_role"]; !ok {
			a["launcher_role"] = nil
		}
		if a["kickoff_template"] == "" {
			delete(a, "kickoff_template")
		}
	}
	return list
}

func TestBuiltinsMatchTS(t *testing.T) {
	var g struct {
		Agents  []map[string]any `json:"agents"`
		Flows   any              `json:"flows"`
		Events  any              `json:"events"`
		Actions any              `json:"actions"`
		Locked  any              `json:"locked"`
		Roles   any              `json:"roles"`
	}
	loadGolden(t, "builtins.json", &g)
	eq(t, "builtin agents", BuiltinAgents(), tsAgents(g.Agents))
	eq(t, "builtin flows", BuiltinFlows(), g.Flows)
	eq(t, "flow events", FlowEvents, g.Events)
	eq(t, "builtin actions", BuiltinActions, g.Actions)
	eq(t, "locked fields", LockedFields, g.Locked)
	eq(t, "launcher roles", LauncherRoles, g.Roles)
}

func TestNormalizeMatchesTS(t *testing.T) {
	var cases []struct {
		Name     string           `json:"name"`
		AgentsIn any              `json:"agents_in"`
		FlowsIn  any              `json:"flows_in"`
		Agents   []map[string]any `json:"agents"`
		Flows    any              `json:"flows"`
	}
	loadGolden(t, "normalize.json", &cases)
	for _, c := range cases {
		eq(t, c.Name+": agents", NormalizeAgents(c.AgentsIn), tsAgents(c.Agents))
		eq(t, c.Name+": flows", NormalizeFlows(c.FlowsIn), c.Flows)
		// Normalising is idempotent: settings are re-read through it on every load.
		once := NormalizeFlows(canon(NormalizeFlows(c.FlowsIn)))
		eq(t, c.Name+": flows twice", once, c.Flows)
		eq(t, c.Name+": agents twice", NormalizeAgents(canon(NormalizeAgents(c.AgentsIn))), tsAgents(c.Agents))
	}
}

func TestLegacyMigrationsMatchTS(t *testing.T) {
	var cases []struct {
		Name   string         `json:"name"`
		Parsed map[string]any `json:"parsed"`
		Legacy struct {
			Agents []map[string]any `json:"agents"`
			Flows  any              `json:"flows"`
		} `json:"legacy"`
		Feature      []map[string]any `json:"feature"`
		StoredAgents []map[string]any `json:"stored_agents"`
		StoredFlows  any              `json:"stored_flows"`
	}
	loadGolden(t, "legacy.json", &cases)
	for _, c := range cases {
		la, lf := LegacyMigrationOverrides(c.Parsed)
		eq(t, c.Name+": legacy agents", la, tsAgents(c.Legacy.Agents))
		eq(t, c.Name+": legacy flows", lf, c.Legacy.Flows)
		eq(t, c.Name+": feature launchers", FeatureLauncherOverrides(c.Parsed), tsAgents(c.Feature))
		sa, sf := StoredFromDisk(c.Parsed)
		eq(t, c.Name+": stored agents", sa, tsAgents(c.StoredAgents))
		eq(t, c.Name+": stored flows", sf, c.StoredFlows)
	}
}

func settingsFrom(t *testing.T, v any) *Settings {
	t.Helper()
	b, _ := json.Marshal(v)
	s, err := ParseSettings(b)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestResolveMatchesTS(t *testing.T) {
	var cases []struct {
		Name          string             `json:"name"`
		Settings      any                `json:"settings"`
		Agents        []map[string]any   `json:"agents"`
		Flows         any                `json:"flows"`
		JudgeLauncher string             `json:"judge_launcher"`
		RoleMcp       map[string]any     `json:"role_mcp"`
		RolePinned    map[string]*string `json:"role_pinned"`
	}
	loadGolden(t, "resolve.json", &cases)
	for _, c := range cases {
		s := settingsFrom(t, c.Settings)
		eq(t, c.Name+": agents", ResolveAgents(s), tsAgents(c.Agents))
		eq(t, c.Name+": flows", ResolveFlows(s), c.Flows)
		if got := JudgeLauncherName(s); got != c.JudgeLauncher {
			t.Errorf("%s: judge launcher %q, want %q", c.Name, got, c.JudgeLauncher)
		}
		for role, want := range c.RoleMcp {
			eq(t, c.Name+": role mcp "+role, RoleAttachedMcpIDs(role, s), want)
		}
		for role, want := range c.RolePinned {
			if got := RolePinnedLauncher(role, s); got != deref(want) {
				t.Errorf("%s: role %s pinned %q, want %q", c.Name, role, got, deref(want))
			}
		}
	}
}

type seatGolden struct {
	ID        string `json:"id"`
	Available bool   `json:"available"`
	Buckets   []struct {
		ID          string  `json:"id"`
		Utilization float64 `json:"utilization"`
	} `json:"buckets"`
}

func usageFrom(seats []seatGolden) SeatUsage {
	if seats == nil {
		return nil
	}
	return func(id string) (map[string]float64, bool) {
		for _, s := range seats {
			if s.ID == id && s.Available {
				m := map[string]float64{}
				for _, b := range s.Buckets {
					m[b.ID] = b.Utilization
				}
				return m, true
			}
		}
		return nil, false
	}
}

func TestLaunchersMatchTS(t *testing.T) {
	type result struct {
		OK    *EffectiveLauncher `json:"ok"`
		Error string             `json:"error"`
	}
	var cases []struct {
		Name          string             `json:"name"`
		Usage         []seatGolden       `json:"usage"`
		Settings      any                `json:"settings"`
		Resolve       map[string]result  `json:"resolve"`
		Oneshot       map[string]result  `json:"oneshot"`
		Interactive   map[string]result  `json:"interactive"`
		Member        map[string]*string `json:"member"`
		Enabled       map[string]bool    `json:"enabled"`
		InteractiveOK map[string]bool    `json:"interactive_ok"`
	}
	loadGolden(t, "launchers.json", &cases)
	defer SetSeatUsage(nil)
	for _, c := range cases {
		s := settingsFrom(t, c.Settings)
		SetSeatUsage(usageFrom(c.Usage))
		for name, want := range c.Resolve {
			eq(t, c.Name+": resolve "+name, s.ResolveLauncher(name), want.OK)
		}
		for name, want := range c.Oneshot {
			eq(t, c.Name+": oneshot "+name, s.ResolveOneshotLauncher(name), want.OK)
		}
		for name, want := range c.Interactive {
			got, err := s.ResolveInteractiveLauncher(name)
			if want.Error != "" {
				if err == nil || err.Error() != want.Error {
					t.Errorf("%s: interactive %q: err %v, want %q", c.Name, name, err, want.Error)
				}
				continue
			}
			if err != nil {
				t.Errorf("%s: interactive %q: %v", c.Name, name, err)
			}
			eq(t, c.Name+": interactive "+name, got, want.OK)
		}
		for name, want := range c.Member {
			got := s.WaterfallMember(name)
			if (got == nil) != (want == nil) || (got != nil && got.Name != *want) {
				t.Errorf("%s: waterfall member of %q = %v, want %v", c.Name, name, got, want)
			}
		}
		for _, l := range s.Launchers {
			if got := s.LauncherEnabled(l); got != c.Enabled[l.Name] {
				t.Errorf("%s: enabled(%s) = %v", c.Name, l.Name, got)
			}
			if got := s.IsInteractiveLauncher(l); got != c.InteractiveOK[l.Name] {
				t.Errorf("%s: interactive(%s) = %v", c.Name, l.Name, got)
			}
		}
	}
}

func TestApplyCliModelMatchesTS(t *testing.T) {
	var cases []struct{ Type, Cmd, Model, Out string }
	loadGolden(t, "cli_model.json", &cases)
	for _, c := range cases {
		if got := ApplyCliModel(c.Cmd, c.Type, c.Model); got != c.Out {
			t.Errorf("ApplyCliModel(%q, %s, %q) = %q, want %q", c.Cmd, c.Type, c.Model, got, c.Out)
		}
	}
}

func TestPrPromptMigrationMatchesTS(t *testing.T) {
	var cases []struct {
		In    string `json:"in"`
		Out   string `json:"out"`
		Needs bool   `json:"needs"`
	}
	loadGolden(t, "pr_prompt.json", &cases)
	for _, c := range cases {
		got := MigratePrPromptText(c.In)
		if got != c.Out {
			t.Errorf("MigratePrPromptText(%q)\n got %q\nwant %q", c.In, got, c.Out)
		}
		if (got != c.In) != c.Needs || MigratePrPromptText(got) != got {
			t.Errorf("%q: needs/idempotence wrong", c.In)
		}
	}
}
