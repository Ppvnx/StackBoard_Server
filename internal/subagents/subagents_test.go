package subagents

import (
	"strings"
	"testing"
)

func TestParseTranscript(t *testing.T) {
	raw := strings.Join([]string{
		`partial line from the clipped tail`,
		`{"type":"user","message":{"content":"do the thing"}}`,
		`{"type":"assistant","message":{"content":[{"type":"thinking","thinking":"x"},{"type":"text","text":"on it"},{"type":"tool_use","name":"Bash","input":{"z":1,"a":"<b>"}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","content":[{"type":"text","text":"ok"},{"type":"image"}]}]}}`,
		`{"type":"attachment"}`,
		`not json`,
	}, "\n")
	got := ParseTranscript(raw, true)
	want := []string{"prompt||do the thing", "text||on it", `tool_use|Bash|{"z":1,"a":"<b>"}`, "tool_result||ok"}
	if len(got) != len(want) {
		t.Fatalf("got %d entries: %+v", len(got), got)
	}
	for i, e := range got {
		tool := ""
		if e.Tool != nil {
			tool = *e.Tool
		}
		if s := e.Kind + "|" + tool + "|" + e.Text; s != want[i] {
			t.Errorf("entry %d: %s, want %s", i, s, want[i])
		}
	}
	if long := ParseTranscript(`{"type":"user","message":{"content":"`+strings.Repeat("x", 4005)+`"}}`, false); long[0].Text != strings.Repeat("x", 4000)+"…" {
		t.Error("clip at 4000 + …")
	}
	if TranscriptPath("/p/s.jsonl", "a1") != "/p/s/subagents/agent-a1.jsonl" || TranscriptPath("/p/s.txt", "a1") != "" || TranscriptPath("/p/s.jsonl", "../x") != "" {
		t.Error("TranscriptPath")
	}
}
