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

func entries(es []Entry) []string {
	var out []string
	for _, e := range es {
		tool := ""
		if e.Tool != nil {
			tool = *e.Tool
		}
		out = append(out, e.Kind+"|"+tool+"|"+e.Text)
	}
	return out
}

// A Codex subagent's transcript is a rollout: its injected context, developer text and reasoning
// are not the conversation.
func TestParseCodexRollout(t *testing.T) {
	raw := strings.Join([]string{
		`{"type":"session_meta","payload":{"id":"x"}}`,
		`{"type":"response_item","payload":{"type":"message","role":"developer","content":[{"type":"input_text","text":"You are Codex"}]}}`,
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<environment_context>\n  <cwd>/w</cwd>"}]}}`,
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"find the bug"}]}}`,
		`{"type":"response_item","payload":{"type":"reasoning","summary":[]}}`,
		`{"type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"ls\"}","call_id":"c1"}}`,
		`{"type":"response_item","payload":{"type":"function_call_output","call_id":"c1","output":"a.go"}}`,
		`{"type":"response_item","payload":{"type":"custom_tool_call","name":"exec","input":"text(1)"}}`,
		`{"type":"response_item","payload":{"type":"custom_tool_call_output","output":[{"type":"input_text","text":"1"}]}}`,
		`{"type":"event_msg","payload":{"type":"agent_message","message":"dup"}}`,
		`{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"found it"}]}}`,
	}, "\n")
	want := []string{"prompt||find the bug", `tool_use|exec_command|{"cmd":"ls"}`, "tool_result||a.go", "tool_use|exec|text(1)", "tool_result||1", "text||found it"}
	if got := entries(ParseTranscript(raw, false)); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// An agy subagent's transcript: the task its parent sent, the model's words and calls, each output.
func TestParseAgyTranscript(t *testing.T) {
	raw := strings.Join([]string{
		`{"step_index":0,"type":"SYSTEM_MESSAGE","content":"<SYSTEM_MESSAGE>\n[Message] timestamp=t sender=p priority=MESSAGE_PRIORITY_HIGH content=Draw an apple\n</SYSTEM_MESSAGE>"}`,
		`{"step_index":1,"type":"PLANNER_RESPONSE","content":"","tool_calls":[{"name":"run_command","args":{"CommandLine":"\"ls\""}}]}`,
		`{"step_index":2,"type":"GENERIC","content":"Command output:\na.png"}`,
		`{"step_index":3,"type":"CHECKPOINT","input_tokens":5}`,
		`{"step_index":4,"type":"USER_INPUT","content":"<USER_REQUEST>\nnow a pear\n</USER_REQUEST>\n<ADDITIONAL_METADATA>x</ADDITIONAL_METADATA>"}`,
		`{"step_index":5,"type":"PLANNER_RESPONSE","content":"Done."}`,
	}, "\n")
	want := []string{"prompt||Draw an apple", `tool_use|run_command|{"CommandLine":"\"ls\""}`, "tool_result||Command output:\na.png", "prompt||now a pear", "text||Done."}
	if got := entries(ParseTranscript(raw, false)); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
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
