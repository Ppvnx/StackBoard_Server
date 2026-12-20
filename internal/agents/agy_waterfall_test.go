package agents

import "testing"

// An agy Opus step spends agy's Claude/GPT quota, so the waterfall reads that seat, not the Gemini one:
// a spent Claude/GPT seat moves on even while Gemini has budget.
func TestAgyClaudeStepReadsClaudeGPTSeat(t *testing.T) {
	s := settingsFrom(t, map[string]any{
		"providers": []any{
			map[string]any{"id": "alix", "label": "a", "type": "agy", "env": map[string]any{}},
			map[string]any{"id": "leo", "label": "l", "type": "agy", "env": map[string]any{}},
		},
		"launchers": []any{
			map[string]any{"name": "alix-opus", "provider": "alix", "cmd": "agy", "model": "claude-opus-5-5-high"},
			map[string]any{"name": "leo-opus", "provider": "leo", "cmd": "agy", "model": "claude-opus-5-5-high"},
			map[string]any{"name": "w", "waterfall": []any{"alix-opus", "leo-opus"}},
		},
	})
	defer SetSeatUsage(nil)
	SetSeatUsage(func(id string) (map[string]float64, bool) {
		switch id {
		case "provider:alix:claude-gpt":
			return map[string]float64{"session": 100}, true
		case "provider:alix":
			return map[string]float64{"session": 0}, true
		}
		return nil, false
	})
	if got := s.WaterfallMember("w"); got == nil || got.Name != "leo-opus" {
		t.Fatalf("member = %v, want leo-opus", got)
	}
}
