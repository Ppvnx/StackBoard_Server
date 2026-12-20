package subagents

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/harness/opencode"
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

func TestRecordAndSettle(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	_, _ = d.Exec(`INSERT INTO task (id, title, jira_key) VALUES (1, 't', 'SB-1')`)
	b := bus.New()
	emits := 0
	b.On(bus.TaskSubagentsChanged, func(any) { emits++ })
	s := &Store{DB: d, Bus: b}
	derived := TranscriptPath("/p/sess.jsonl", "a1")
	s.Record(1, "a1", "Explore", false, derived)
	s.Record(1, "a1", "", true, "") // SubagentStop without a type or path keeps both
	a, _ := s.Get(1, "a1")
	if a == nil || a.Status != "completed" || a.AgentType == nil || *a.AgentType != "Explore" || a.TranscriptPath == nil || *a.TranscriptPath != derived {
		t.Fatalf("%+v", a)
	}
	s.Record(1, "a2", "Plan", false, "")
	before := emits
	s.Settle(1)
	s.Settle(1) // nothing left running: no frame
	if a, _ := s.Get(1, "a2"); a.Status != "completed" || emits != before+1 {
		t.Fatalf("settle %+v emits %d", a, emits-before)
	}
	if list, _ := s.List(1); len(list) != 2 || list[0].AgentID != "a2" {
		t.Fatal("newest first")
	}
}

// An opencode subagent is a child session: its "transcript path" is the session id, read from opencode's
// database (opencode.Messages) into the same entries.
func TestOpenCodeEntries(t *testing.T) {
	part := func(s string) opencode.Part {
		var p opencode.Part
		if err := json.Unmarshal([]byte(s), &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	msgs := []opencode.Msg{
		{Role: "user", Parts: []opencode.Part{part(`{"type":"text","text":"say hi"}`), part(`{"type":"text","text":"ctx","synthetic":true}`)}},
		{Role: "assistant", Parts: []opencode.Part{part(`{"type":"reasoning","text":"x"}`), part(`{"type":"text","text":"on it"}`),
			part(`{"type":"tool","tool":"bash","state":{"status":"completed","input":{"command":"ls"},"output":"a.go"}}`),
			part(`{"type":"tool","tool":"read","state":{"status":"error","input":{"filePath":"/x"},"error":"no such file"}}`)}},
	}
	var got []string
	for _, e := range openCodeEntries(msgs) {
		tool := ""
		if e.Tool != nil {
			tool = *e.Tool
		}
		got = append(got, e.Kind+"|"+tool+"|"+e.Text)
	}
	want := []string{"prompt||say hi", "text||on it", `tool_use|bash|{"command":"ls"}`, "tool_result||a.go", `tool_use|read|{"filePath":"/x"}`, "tool_result||no such file"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("entries:\n%s", strings.Join(got, "\n"))
	}
	t.Setenv("OPENCODE_DB", filepath.Join(t.TempDir(), "none.db"))
	if !opencode.IsSessionID("ses_abc123") || HasTranscript("ses_nothere") {
		t.Error("an opencode session id with no database read as a transcript")
	}
}
