package handoff

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/harness"
)

// golden is what the TypeScript host answered (lib/session_handoff.mjs, claude_to_codex.mjs and
// agy.ts).
type golden struct {
	Handoff struct {
		Claude, Codex, Pi, Agy struct {
			Lines []string
			Out   []Message
		}
		Tail []struct {
			Max int
			Out []Message
		}
		Text []struct {
			Max  int
			Msgs []Message
			Out  *string
		}
		TextClaude string
		Parse      []struct {
			Text string
			Out  []Message
		}
		Rollout struct {
			Msgs []Message
			Out  json.RawMessage
		}
		PiEntries  json.RawMessage
		ClaudeRows []map[string]any
		Leaf       []struct {
			Lines []string
			Out   *string
		}
	}
}

// compact is the golden's own bytes, key order kept: what JSON.stringify wrote.
func compact(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var b bytes.Buffer
	if err := json.Compact(&b, raw); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestMatchesTheTypeScriptGolden(t *testing.T) {
	b, err := os.ReadFile("../harness/testdata/golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var g golden
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	h := g.Handoff
	if len(h.Claude.Out) == 0 || len(h.Codex.Out) == 0 || len(h.Pi.Out) == 0 || len(h.Agy.Out) == 0 || h.TextClaude == "" {
		t.Fatal("golden did not decode")
	}
	for name, c := range map[string]struct {
		got  []Message
		want []Message
	}{
		"claude": {ClaudeMessages(ClaudeEntries(h.Claude.Lines)), h.Claude.Out},
		"codex":  {CodexMessages(h.Codex.Lines), h.Codex.Out},
		"pi":     {PiMessages(h.Pi.Lines), h.Pi.Out},
		"agy":    {AgyMessages(h.Agy.Lines), h.Agy.Out},
	} {
		if !reflect.DeepEqual(c.got, c.want) {
			t.Errorf("%s reader:\n got %q\nwant %q", name, c.got, c.want)
		}
	}
	msgs := h.Text[0].Msgs
	for _, c := range h.Tail {
		if got := TailMessages(msgs, c.Max); !reflect.DeepEqual(got, c.Out) {
			t.Errorf("tail %d: got %q want %q", c.Max, got, c.Out)
		}
	}
	for _, c := range h.Text {
		want := ""
		if c.Out != nil {
			want = *c.Out
		}
		if got := HandoffText(c.Msgs, "gpt (codex)", c.Max); got != want {
			t.Errorf("text %d:\n got %q\nwant %q", c.Max, got, want)
		}
	}
	if got := HandoffText(h.Claude.Out, "opus (claude)", MaxChars); got != h.TextClaude {
		t.Errorf("claude text:\n got %q\nwant %q", got, h.TextClaude)
	}
	for _, c := range h.Parse {
		if got := ParseHandoff(c.Text); !reflect.DeepEqual(got, c.Out) {
			t.Errorf("parse %q: got %q want %q", c.Text, got, c.Out)
		}
	}
	now := time.Date(2026, 11, 21, 8, 9, 10, 123e6, time.UTC)
	if got := harness.JSON(MessagesToRollout(h.Rollout.Msgs, RolloutOpts{Cwd: "/w", SessionID: "sid", SourceName: "pi", SourceLabel: "abc", Now: now})); got != compact(t, h.Rollout.Out) {
		t.Errorf("rollout:\n got %s\nwant %s", got, compact(t, h.Rollout.Out))
	}
	if got := harness.JSON(PiHandoffEntries("THE TEXT", "sid", "/w", now)); got != compact(t, h.PiEntries) {
		t.Errorf("pi entries:\n got %s\nwant %s", got, compact(t, h.PiEntries))
	}
	// Claude rows carry random uuids: compare with the golden's own uuids substituted in.
	ids := []string{h.ClaudeRows[0]["uuid"].(string), h.ClaudeRows[1]["uuid"].(string)}
	rows := ClaudeHandoffRows("line one\nline two", ClaudeRowsOpts{SessionID: "s-1", Cwd: "/w", Title: "T", Now: now,
		NewUUID: func() string { id := ids[0]; ids = ids[1:]; return id }})
	for _, r := range h.ClaudeRows[:2] {
		r["timestamp"] = iso(now) // the golden ran on its own clock
	}
	var got []map[string]any
	_ = json.Unmarshal([]byte(harness.JSON(rows)), &got)
	if !reflect.DeepEqual(got, h.ClaudeRows) {
		t.Errorf("claude rows:\n got %v\nwant %v", got, h.ClaudeRows)
	}
	for _, c := range h.Leaf {
		want := ""
		if c.Out != nil {
			want = *c.Out
		}
		if got := ClaudeLeafUUID(c.Lines); got != want {
			t.Errorf("leaf %q: got %q want %q", c.Lines, got, want)
		}
	}
}

func TestNewSince(t *testing.T) {
	m := func(ts ...string) []Message {
		out := []Message{}
		for _, s := range ts {
			out = append(out, Message{"user", s})
		}
		return out
	}
	for _, c := range []struct {
		prev, carried, want []Message
		ok                  bool
	}{
		{m("a", "b", "c"), m("b", "c", "d"), m("d"), true},
		{m("a", "b"), m("a", "b", "x"), m("x"), true},
		{m("a", "b"), m("b"), m(), true},
		{m("a", "b"), m("x", "b"), nil, false},
		{m("a", "b", "c"), m("a", "b"), nil, false}, // prev moved on past carried: no overlap at its end
		{m(), m("a"), nil, false},
	} {
		got, ok := NewSince(c.prev, c.carried)
		if ok != c.ok || !reflect.DeepEqual(got, c.want) {
			t.Errorf("NewSince(%v, %v) = %v, %v", c.prev, c.carried, got, ok)
		}
	}
}

func TestBudgetCountsUTF16(t *testing.T) {
	// 🎉 is two UTF-16 units: 30 of them are 60 "chars" to TS, whatever their bytes.
	msgs := []Message{{"user", strings.Repeat("🎉", 30)}}
	if got := TailMessages(msgs, 4+3+60); !reflect.DeepEqual(got, msgs) {
		t.Fatalf("an exact fit was cut: %q", got)
	}
	cut := TailMessages(msgs, 4+3+59)
	if !strings.HasPrefix(cut[0].Text, "…") || harness.Len16(cut[0].Text) > 4+3+59 {
		t.Fatalf("over budget: %q", cut[0].Text)
	}
}

func TestUnwrapDropsTheImportPreambleAndTheAck(t *testing.T) {
	msgs := []Message{{"user", "do X"}, {"assistant", "on it"}}
	rows := MessagesToRollout(msgs, RolloutOpts{Cwd: "/w", SessionID: "s", SourceName: "pi", SourceLabel: "abc", Now: time.Now()})
	var lines []string
	for _, r := range rows {
		lines = append(lines, harness.JSON(r))
	}
	if got := UnwrapHandoffs(CodexMessages(lines)); !reflect.DeepEqual(got, msgs) {
		t.Fatalf("codex import: %q", got)
	}
	var claude []string
	for _, r := range ClaudeHandoffRows(HandoffText(msgs, "x", MaxChars), ClaudeRowsOpts{SessionID: "s", Cwd: "/w"}) {
		claude = append(claude, harness.JSON(r))
	}
	read := ClaudeMessages(ClaudeEntries(claude))
	if len(read) != 2 || read[1].Text != Ack {
		t.Fatalf("claude rows read back %q", read)
	}
	if got := UnwrapHandoffs(append(read, Message{"user", "next"})); !reflect.DeepEqual(got, append(msgs, Message{"user", "next"})) {
		t.Fatalf("unwrap %q", got)
	}
}

func TestGrokMessages(t *testing.T) {
	lines := []string{
		`{"params":{"update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"fix it"}}}}`,
		`{"params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Done."}}}}`,
		`{"params":{"update":{"sessionUpdate":"tool_call","title":"ls","rawInput":{"command":"ls"}}}}`,
	}
	got := GrokMessages(lines)
	if len(got) != 2 || got[0] != (Message{"user", "fix it"}) || got[1] != (Message{"assistant", "Done.\n\n[tool: ls] {\"command\":\"ls\"}"}) {
		t.Errorf("%+v", got)
	}
}
