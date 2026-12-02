package spawn

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// The cases of the TS host's test/spawn-settings.test.mjs.
const base = `{"terminal":{"remote_control":true,"fullscreen":true,"scrollback_rows":1000},
 "token_saving":{"cache_1h":false,"clear_context_on_plan_accept":false,"auto_continue_at_usage_limit":false,"afk_timeout_sec":270},
 "codex":{"web_search":"default","reasoning_summary":"default"},
 "agy":{"remote_control":true,"fullscreen":true,"terminal_sandbox":false}}`

func load(t *testing.T, patch string) settings.Settings {
	t.Helper()
	p := filepath.Join(t.TempDir(), "settings.json")
	_ = os.WriteFile(p, []byte(base), 0o644)
	st, err := settings.Open(p, settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if patch != "" {
		if _, err := st.Patch([]byte(patch)); err != nil {
			t.Fatal(err)
		}
	}
	return st.Get()
}

func ptr(s string) *string { return &s }

func TestSpawnSettings(t *testing.T) {
	b := load(t, "")
	rcOff := load(t, `{"terminal":{"remote_control":false}}`)
	agyOff := load(t, `{"agy":{"remote_control":false}}`)
	claude, agy := Snapshot(b, "claude"), Snapshot(b, "agy")

	if got := RestartFor(&claude, b); len(got) != 0 {
		t.Errorf("a current session: %v", got)
	}
	if got := RestartFor(&claude, rcOff); !slices.Equal(got, []string{"Remote Control"}) {
		t.Errorf("a changed knob is named by its card title: %v", got)
	}
	if got := RestartFor(&claude, agyOff); len(got) != 0 {
		t.Errorf("an agy knob never asks a Claude session to restart: %v", got)
	}
	if got := RestartFor(&agy, agyOff); !slices.Equal(got, []string{"Remote Control"}) {
		t.Errorf("agy: %v", got)
	}
	if len(RestartFor(nil, b)) != 0 || len(RestartFor(ptr("{nope"), b)) != 0 {
		t.Error("a run from before the column, or a garbled one, is never stale")
	}

	if restartOnClear(&claude, b, "claude", HostBuild()) {
		t.Error("current: the clear stays in place")
	}
	if !restartOnClear(&claude, rcOff, "claude", nil) || !restartOnClear(nil, b, "claude", nil) || restartOnClear(nil, b, "codex", nil) {
		t.Error("changed → restart; unknown Claude → restart once; Codex's clear lands on the next submit")
	}
	b1, b0 := "b1", "b0"
	s1, s0 := snapshot(b, "claude", &b1), snapshot(b, "claude", &b0)
	unstamped := snapshot(b, "claude", nil)
	switch {
	case restartOnClear(&s1, b, "claude", &b1):
		t.Error("same build: stays in place")
	case !restartOnClear(&s0, b, "claude", &b1):
		t.Error("rebuilt since the spawn")
	case len(RestartFor(&s0, b)) != 0:
		t.Error("a rebuild is not a setting — no amber row")
	case !restartOnClear(&unstamped, b, "claude", &b1):
		t.Error("spawned before the stamp: restart once")
	case restartOnClear(&s0, b, "claude", nil):
		t.Error("no build to compare: never")
	case restartOnClear(&s0, b, "codex", &b1):
		t.Error("Codex: never")
	}

	if Changed(b.Doc(), load(t, `{"terminal":{"scrollback_rows":2000}}`).Doc()) {
		t.Error("scrollback is not spawn-time")
	}
	if !Changed(b.Doc(), load(t, `{"codex":{"web_search":"live"}}`).Doc()) {
		t.Error("a codex knob is")
	}
}

func TestModelTierMatches(t *testing.T) {
	hay := "claude-sonnet-4-6 sonnet 4.6"
	if !ModelTierMatches(hay, "sonnet") || !ModelTierMatches(hay, "bedrock/claude-sonnet-4-6") || ModelTierMatches(hay, "") || ModelTierMatches(hay, "opus") {
		t.Error("tier keyword or last id segment; empty never")
	}
}

func TestIsOrchestratorChild(t *testing.T) {
	if !IsOrchestratorChild(ptr(`{"kind":"child","stage":"building"}`)) || IsOrchestratorChild(ptr(`{"kind":"project"}`)) ||
		IsOrchestratorChild(ptr("nope")) || IsOrchestratorChild(nil) {
		t.Error("kind === child only")
	}
}
