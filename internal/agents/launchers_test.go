package agents

import "testing"

// The waterfall is re-resolved on EVERY read and nothing is written when a seat runs out, so the alias
// comes back to its first member as soon as the window resets (test/waterfall-launcher.test.mjs).
func TestWaterfallComesBackWhenTheWindowResets(t *testing.T) {
	s := settingsFrom(t, map[string]any{
		"providers": []any{
			map[string]any{"id": "max", "type": "claude-code", "env": map[string]any{"CLAUDE_CODE_OAUTH_TOKEN": "t"}},
			map[string]any{"id": "gw", "type": "claude-code", "env": map[string]any{"ANTHROPIC_API_KEY": "k"}},
		},
		"launchers": []any{
			map[string]any{"name": "seat", "provider": "max", "cmd": "claude"},
			map[string]any{"name": "keyed", "provider": "gw", "cmd": "claude"},
			map[string]any{"name": "wf", "waterfall": []any{"seat", "keyed"}},
		},
		"default_launcher": "wf",
	})
	defer SetSeatUsage(nil)
	session := 0.0
	SetSeatUsage(func(id string) (map[string]float64, bool) {
		return map[string]float64{"session": session}, id == "provider:max"
	})
	for _, c := range []struct {
		session float64
		want    string
	}{{10, "seat"}, {95, "keyed"}, {100, "keyed"}, {3, "seat"}} {
		session = c.session
		if got := s.ResolveLauncher("").Name; got != c.want {
			t.Errorf("session at %v: resolved %s, want %s", c.session, got, c.want)
		}
	}
	// A read that failed is ignorance, not exhaustion: stay on the seat.
	SetSeatUsage(func(string) (map[string]float64, bool) { return nil, false })
	if got := s.ResolveLauncher("wf").Name; got != "seat" {
		t.Errorf("unread seat failed over to %s", got)
	}
}
