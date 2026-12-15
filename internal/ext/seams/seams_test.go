package seams

import (
	"context"
	"encoding/json"
	"io/fs"
	"path/filepath"
	"slices"
	"sort"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/extensions"
	"github.com/Ppvnx/StackBoard_Server/internal/actionitems"
	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/cron"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/ext"
	"github.com/Ppvnx/StackBoard_Server/internal/outbound"
)

func bundled(t *testing.T) []*ext.Manifest {
	t.Helper()
	entries, _ := fs.ReadDir(extensions.FS, ".")
	var out []*ext.Manifest
	for _, e := range entries {
		text, _ := fs.ReadFile(extensions.FS, e.Name()+"/stackboard-extension.json")
		m, err := ext.ParseManifestJSON(text)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, m)
	}
	return out
}

// test/extension-manifests.test.mjs against the Go sources: every name a bundled manifest owns names
// something that exists, or the switch would withdraw nothing.
func TestOwnedNamesExist(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	jobs, err := (&cron.Engine{DB: d}).List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]bool{}
	for _, j := range jobs {
		keys[j.Key] = true
	}
	ids := map[string]bool{}
	for _, a := range agents.BuiltinAgents() {
		ids[a.ID] = true
	}
	for _, f := range agents.BuiltinFlows() {
		ids[f.ID] = true
	}
	events := map[string]bool{}
	for _, e := range agents.FlowEvents {
		events[e.Event] = true
	}
	guardOwner := map[string]string{}
	var harnesses []string
	for _, m := range bundled(t) {
		for _, k := range m.Owns.Jobs {
			if !keys[k] {
				t.Errorf("%s owns %s, which is not a cron builtin", m.ID, k)
			}
		}
		for _, id := range append(slices.Clone(m.Owns.Agents), m.Owns.Flows...) {
			if !ids[id] {
				t.Errorf("%s owns %s, which is not a builtin agent or flow", m.ID, id)
			}
		}
		for _, ev := range m.Owns.FlowEvents {
			if !events[ev] {
				t.Errorf("%s owns trigger %s, which FlowEvents does not declare", m.ID, ev)
			}
		}
		for _, g := range m.Owns.Guards {
			tool, ok := outbound.Guards[g]
			if !ok || !slices.Contains(m.Owns.McpTools, tool) {
				t.Errorf("%s owns guard %s without the queue tool its deny names (%q)", m.ID, g, tool)
			}
			if prev, dup := guardOwner[g]; dup {
				t.Errorf("guard %s owned by %s and %s", g, prev, m.ID)
			}
			guardOwner[g] = m.ID
		}
		harnesses = append(harnesses, m.Owns.Harnesses...)
	}
	for g := range outbound.Guards {
		if guardOwner[g] == "" {
			t.Errorf("guard %s has no switch", g)
		}
	}
	sort.Strings(harnesses)
	if !slices.Equal(harnesses, []string{"agy", "claude", "codex", "cursor", "opencode", "pi"}) {
		t.Errorf("harness extensions = %v, want every session backend", harnesses)
	}
}

func TestRowIsActionItemRow(t *testing.T) {
	b, _ := json.Marshal(Row(&testItem))
	var got map[string]any
	_ = json.Unmarshal(b, &got)
	for _, k := range []string{"id", "kind", "title", "detail", "source", "source_ref", "source_link", "pr_url", "pr_title",
		"pr_author", "repo_id", "status", "task_id", "created_at", "resolved_at", "links"} {
		if _, ok := got[k]; !ok {
			t.Errorf("ActionItemRow lacks %s", k)
		}
	}
	if got["created_at"] != 1700000000.0 { // seconds, as the TS row
		t.Errorf("created_at = %v", got["created_at"])
	}
}

var testItem = actionitems.Item{ID: 1, Kind: "reply", Title: "t", Source: "extension", SourceRef: "x:1", Status: "pending",
	CreatedAt: 1700000000}
