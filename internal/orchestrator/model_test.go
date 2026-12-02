package orchestrator

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
)

// The TS demo* self-checks (demoSelectReadyCards, demoDescribeChildState, demoGitFailureReason,
// demoStopFailureAction, demoMissionPhases) are the spec for these pure functions.

func TestSelectReadyCards(t *testing.T) {
	cases := []struct {
		name  string
		cards []CardState
		want  []int64
	}{
		{"F0 only", []CardState{{ID: 0}, {ID: 1, Deps: []int64{0}}, {ID: 2, Deps: []int64{0}}}, []int64{0}},
		{"fan-out", []CardState{{ID: 0, Terminal: true}, {ID: 1, Deps: []int64{0}}, {ID: 2, Deps: []int64{0}}}, []int64{1, 2}},
		{"cap counts live", []CardState{{ID: 0, Live: true}, {ID: 1, Live: true}, {ID: 2}, {ID: 3}}, []int64{2}},
		{"multi-dep", []CardState{{ID: 1, Terminal: true}, {ID: 2}, {ID: 3, Deps: []int64{1, 2}}}, []int64{2}},
		{"waiting", []CardState{{ID: 0, Waiting: true}, {ID: 1, Deps: []int64{0}}, {ID: 2}}, []int64{2}},
		{"blocked", []CardState{{ID: 0, Terminal: true}, {ID: 1, Blocked: true, Deps: []int64{0}}, {ID: 2, Deps: []int64{0}}}, []int64{2}},
		{"phase fairness", []CardState{{ID: 10, Phase: "M1"}, {ID: 11, Phase: "M1"}, {ID: 12, Phase: "M1"},
			{ID: 20, Phase: "M2"}, {ID: 21, Phase: "M2"}}, []int64{10, 20, 11}},
		{"least busy first", []CardState{{ID: 10, Live: true, Phase: "M1"}, {ID: 11, Phase: "M1"}, {ID: 20, Phase: "M2"}}, []int64{20, 11}},
		{"empty queue drains", []CardState{{ID: 10, Phase: "M1"}, {ID: 11, Phase: "M1"}, {ID: 20, Phase: "M2", Blocked: true}}, []int64{10, 11}},
	}
	for _, c := range cases {
		if got := SelectReadyCards(c.cards, 3); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestDescribeChildState(t *testing.T) {
	base := ChildStateInput{Column: "backlog", CascadeActive: true}
	with := func(f func(*ChildStateInput)) ChildStateInput { c := base; f(&c); return c }
	park := "cap"
	taste := "Taste gate: try it"
	cases := []struct {
		in   ChildStateInput
		tone string
	}{
		{with(func(c *ChildStateInput) { c.Column = "done" }), "done"},
		{with(func(c *ChildStateInput) { c.BlockedBy = []string{"F0"} }), "blocked"},
		{base, "waiting"},
		{with(func(c *ChildStateInput) { c.CascadeActive = false }), "blocked"},
		{with(func(c *ChildStateInput) { c.Column, c.LiveRole = "in_progress", "worker" }), "active"},
		{with(func(c *ChildStateInput) { c.Column, c.ParkReason = "awaiting_user_action", &park }), "parked"},
		{with(func(c *ChildStateInput) { c.Column, c.ParkReason = "awaiting_user_action", &taste }), "yours"},
		{with(func(c *ChildStateInput) { c.Column, c.CardType = "awaiting_feedback", "human" }), "yours"},
		{with(func(c *ChildStateInput) { c.Column, c.SiblingVerifying = "pending_done", true }), "waiting"},
		{with(func(c *ChildStateInput) { c.Blockers = []Blocker{{Type: "decision", Label: "x"}} }), "yours"},
		{with(func(c *ChildStateInput) { c.Blockers = []Blocker{{Type: "external_pr", Label: "x"}} }), "blocked"},
		{with(func(c *ChildStateInput) { c.PendingQuestion = true }), "yours"},
	}
	for i, c := range cases {
		if got := DescribeChildState(c.in); got.Tone != c.tone {
			t.Errorf("case %d: tone %q (%q), want %q", i, got.Tone, got.Label, c.tone)
		}
	}
	got := DescribeChildState(with(func(c *ChildStateInput) {
		c.Blockers = []Blocker{{Type: "external_pr", Label: "PR #88"}, {Type: "decision", Label: "y"}}
	}))
	if got.Label != "Blocked (external PR): PR #88 (+1 more)" {
		t.Errorf("label %q", got.Label)
	}
	if got := DescribeChildState(with(func(c *ChildStateInput) { c.LiveRole, c.ReviewAttempts = "pr_reviewer", 1 })); got.Label != "PR review running (attempt 2/3)" {
		t.Errorf("label %q", got.Label)
	}
}

func TestGitFailureReason(t *testing.T) {
	full := errors.New("Command failed: git -C /repo worktree add /wt me/sb-478\nPreparing worktree (checking out 'me/sb-478')\n" +
		"error: unable to write file public/a.png\nfatal: cannot create directory at 'public/b': No space left on device\n")
	if !strings.Contains(GitFailureReason(full), "disk is FULL") {
		t.Errorf("ENOSPC must read as a full disk: %q", GitFailureReason(full))
	}
	branch := errors.New("ssh me@host failed: fatal: A branch named 'me/sb-80' already exists.")
	if got := GitFailureReason(branch); got != "fatal: A branch named 'me/sb-80' already exists." {
		t.Errorf("fatal line must survive verbatim: %q", got)
	}
	if got := GitFailureReason(errors.New("spawn git ENOENT")); got != "spawn git ENOENT" {
		t.Errorf("fallback: %q", got)
	}
}

func TestStopFailureAction(t *testing.T) {
	for _, c := range []struct {
		err   string
		count int
		want  string
	}{
		{"server_error", 1, "nudge"}, {"rate_limit", 3, "nudge"}, {"authentication_failed", 1, "escalate"},
		{"server_error", StopFailureMaxNudges + 1, "escalate"}, {"server_error", StopFailureMaxNudges, "nudge"},
	} {
		if got := StopFailureAction(c.err, c.count); got != c.want {
			t.Errorf("%s×%d: %s, want %s", c.err, c.count, got, c.want)
		}
	}
}

func TestMissionPaths(t *testing.T) {
	eq := func(got, want string) {
		t.Helper()
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	eq(PhasePRDPath("docs/prds/sb-1-x.md", "M1"), "docs/prds/sb-1-x.m1.md")
	eq(MissionRelPath("docs/prds/sb-1-x.md"), "docs/prds/sb-1-x.master.md")
	eq(MissionBasePath("docs/prds/sb-1-x.master.md"), "docs/prds/sb-1-x.md")
	eq(MissionBasePath("docs/prds/sb-1-x/master.md"), "docs/prds/sb-1-x.md")
	eq(MissionBasePath("docs/prds/sb-1-x.mission.md"), "docs/prds/sb-1-x.md")
	eq(ProjectDesignPath(&ProjectMeta{PRDPath: "docs/prds/sb-1-x.m2.md", MissionPath: "docs/prds/sb-1-x.master.md"}), "docs/prds/sb-1-x.design.md")
	eq(ProjectDesignPath(&ProjectMeta{PRDPath: "docs/prds/sb-1-x.md"}), "docs/prds/sb-1-x.design.md")
	eq(SpecRelPath("docs/prds/a.MD"), "docs/prds/a.spec.md")
	eq(PRDRelPath("SB-12", "My App!"), "docs/prds/sb-12-my-app.md")
	eq(PRDRelPath("", "%%"), "docs/prds/project-project.md")
}

func TestSafeAssetRels(t *testing.T) {
	got := SafeAssetRels([]string{"public/icons/axe.png", "public/icons/axe.png", "/etc/passwd", "../../../.ssh/id_rsa",
		"assets/../../escape.png", "public/gone.png", ""}, func(a string) bool { return a != "public/gone.png" })
	if !reflect.DeepEqual(got, []string{"public/icons/axe.png"}) {
		t.Errorf("got %v", got)
	}
}

func TestRenderKickoff(t *testing.T) {
	nest := "A{#outer}B{#inner}C{/inner}D{/outer}E"
	for _, c := range []struct {
		outer, inner bool
		want         string
	}{{true, true, "ABCDE"}, {true, false, "ABDE"}, {false, true, "AE"}} {
		if got := RenderKickoff(nest, map[string]any{"outer": c.outer, "inner": c.inner}); got != c.want {
			t.Errorf("nest %v/%v: %q, want %q", c.outer, c.inner, got, c.want)
		}
	}
	// An unknown {var} ships VERBATIM; strings are truthy only when non-blank; numbers render bare.
	got := RenderKickoff("  x {base_branch} {round}{^empty} no{/empty}{#blank}B{/blank}\n\n\n\ny  ", map[string]any{"round": int64(2), "empty": "", "blank": "  "})
	if got != "x {base_branch} 2 no\n\ny" {
		t.Errorf("got %q", got)
	}
	// A tag with no close is left as it is and the scan resumes past it.
	if got := RenderKickoff("{#a}x {#b}y{/b}", map[string]any{"a": true, "b": true}); got != "{#a}x y" {
		t.Errorf("unclosed: %q", got)
	}
}

func TestMergeRoadmap(t *testing.T) {
	fresh := MergeRoadmap(nil, []map[string]any{{"id": "M1", "title": "a"}, {"id": "M2", "title": "b"}})
	if fresh[0].Status != "active" || fresh[1].Status != "queued" {
		t.Errorf("fresh: %+v", fresh)
	}
	one := int64(1)
	merged := MergeRoadmap([]Phase{{ID: "M1", Title: "a", Status: "done", DoneAt: &one}, {ID: "M2", Title: "b", Status: "active"}},
		[]map[string]any{{"id": "M1"}, {"id": "M2", "title": "b2"}, {"id": "M3", "title": "c", "depends_on": []any{"M2", "M9"}}})
	if merged[0].Status != "done" || merged[1].Status != "active" || merged[2].Status != "queued" {
		t.Errorf("statuses: %+v", merged)
	}
	if merged[1].Title != "b2" || merged[0].DoneAt == nil || *merged[0].DoneAt != 1 {
		t.Errorf("merge kept/took the wrong fields: %+v", merged)
	}
	if !reflect.DeepEqual(merged[2].DependsOn, []string{"M2"}) {
		t.Errorf("a dangling dep must drop: %v", merged[2].DependsOn)
	}
}

func TestParseRoundTrip(t *testing.T) {
	raw := `{"kind":"child","feature_id":"F1","verification":"v","cardType":"code","delivers":["D1",""],"blockers":[{"type":"decision","label":"q","createdAt":5},{"type":"bogus","label":"x"}],"verifyAttempts":2,"prApproved":true,"parkReason":"why","extra":1}`
	p, c := Parse(&raw)
	if p != nil || c == nil {
		t.Fatal("child blob did not parse as a child")
	}
	if c.CardType != "" || !reflect.DeepEqual(c.Delivers, []string{"D1"}) || len(c.Blockers) != 1 || c.VerifyAttempts != 2 || !c.PRApproved || *c.ParkReason != "why" {
		t.Errorf("parsed %+v", c)
	}
	want := `{"kind":"child","feature_id":"F1","verification":"v","delivers":["D1"],"blockers":[{"type":"decision","label":"q","createdAt":5}],"verifyAttempts":2,"prApproved":true,"parkReason":"why"}`
	if got := c.blob(); got != want {
		t.Errorf("child blob:\n got %s\nwant %s", got, want)
	}
	praw := `{"status":"nope","goal":"g","prd":"legacy","repoIds":[1,"x",2],"audit":{"round":2},"review":{"round":1},"keeperTaskId":9,"stopped":true}`
	pm, _ := Parse(&praw)
	if pm == nil || pm.Status != "discovery" || pm.Audit == nil || pm.Audit.MaxRounds != 2 || pm.Review != nil || *pm.KeeperTaskID != 9 || !reflect.DeepEqual(pm.RepoIDs, []int64{1, 2}) {
		t.Errorf("project parsed %+v", pm)
	}
	wantP := `{"kind":"project","status":"discovery","goal":"g","prdPath":"","prd":"","spec":"","designPath":"","contract":[],"repoIds":[1,2],"audit":{"round":2,"maxRounds":2,"status":"idle"},"stopped":true,"keeperTaskId":9}`
	if got := pm.blob(); got != wantP {
		t.Errorf("project blob (prd is never stored):\n got %s\nwant %s", got, wantP)
	}
	bad := "{not json"
	if p, c := Parse(&bad); p != nil || c != nil {
		t.Error("malformed must read as not orchestrated")
	}
}

var update = flag.Bool("update", false, "rewrite testdata/kickoffs.json's renders (after a kickoff template changes)")

// TestRenderKickoffGolden replays testdata/kickoffs.json — every orchestrator kickoff template over a few
// var sets, first rendered by the TS renderKickoff — through the Go one. A template edit re-records it:
//
//	go test ./internal/orchestrator -run TestRenderKickoffGolden -update
func TestRenderKickoffGolden(t *testing.T) {
	b, err := os.ReadFile("testdata/kickoffs.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name string         `json:"name"`
		Vars map[string]any `json:"vars"`
		Want string         `json:"want"`
	}
	if err := json.Unmarshal(b, &cases); err != nil {
		t.Fatal(err)
	}
	for i, c := range cases {
		got := RenderKickoff(agents.Prompt(c.Name+"_kickoff_template"), c.Vars)
		if *update {
			cases[i].Want = got
		} else if got != c.Want {
			t.Errorf("%s #%d:\n got %q\nwant %q", c.Name, i, got, c.Want)
		}
	}
	if *update {
		var out bytes.Buffer
		enc := json.NewEncoder(&out)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", " ")
		if err := enc.Encode(cases); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile("testdata/kickoffs.json", out.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRenderKickoffBlocksAndUnknownVars(t *testing.T) {
	got := RenderKickoff("Review {pr_url}.\n{#ctx}Context: {ctx}{/ctx}{^ctx}No context.{/ctx}\n\n\n\n{#pr_number}#{pr_number}{#nested}N{/nested}{/pr_number} {unknown}",
		map[string]any{"pr_url": "u", "pr_number": "7", "ctx": " "})
	if got != "Review u.\nNo context.\n\n#7 {unknown}" {
		t.Errorf("render: %q", got)
	}
}
