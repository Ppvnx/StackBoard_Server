package pty

import (
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
)

// test/retire-resume.test.mjs, re-expressed.
func TestRetireResumeTitle(t *testing.T) {
	run := func(role, csid string) *RetireRun { return &RetireRun{role, csid} }
	task := func(mut func(*RetireTask)) *RetireTask {
		x := &RetireTask{ColumnID: "in_progress", ClaudeSessionID: "abc-1457-s3-table-actual-deletion"}
		if mut != nil {
			mut(x)
		}
		return x
	}
	if got := RetireResumeTitle(run("", "run-title"), task(nil), WorkingColumns); got != "abc-1457-s3-table-actual-deletion" {
		t.Fatal(got)
	}
	if got := RetireResumeTitle(run("worker", "run-title"), task(func(x *RetireTask) { x.ColumnID = "in_testing" }), WorkingColumns); got == "" {
		t.Fatal("worker in_testing")
	}
	if got := RetireResumeTitle(run("", "run-title"), task(func(x *RetireTask) { x.ClaudeSessionID = "" }), WorkingColumns); got != "run-title" {
		t.Fatal(got)
	}
	if RetireResumeTitle(run("", ""), task(func(x *RetireTask) { x.ClaudeSessionID = "" }), WorkingColumns) != "" {
		t.Fatal("neither title")
	}
	for name, mut := range map[string]func(*RetireTask){
		"suppressed":   func(x *RetireTask) { x.AutoResumeSuppressed = true },
		"orchestrator": func(x *RetireTask) { x.Orchestrator = `{"kind":"child"}` },
		"archived":     func(x *RetireTask) { x.Archived = true },
		"in_review":    func(x *RetireTask) { x.ColumnID = "in_review" },
		"done":         func(x *RetireTask) { x.ColumnID = "done" },
	} {
		if RetireResumeTitle(run("", "r"), task(mut), WorkingColumns) != "" {
			t.Errorf("%s must stay stopped", name)
		}
	}
	for _, role := range []string{"pr_reviewer", "verifier", "researcher", "keeper", "meeting", "pr_review", "slack_reply"} {
		if RetireResumeTitle(run(role, "r"), task(nil), WorkingColumns) != "" {
			t.Errorf("role %s must stay stopped", role)
		}
	}
	if RetireResumeTitle(nil, task(nil), WorkingColumns) != "" || RetireResumeTitle(run("", "r"), nil, WorkingColumns) != "" {
		t.Fatal("missing rows")
	}
}

func TestPasteWrap(t *testing.T) {
	short := strings.Repeat("a", 1000)
	if PasteWrap(short) != short {
		t.Fatal("1000 bytes is one read: typed semantics")
	}
	long := strings.Repeat("é", 501) // 1002 UTF-8 bytes, 501 chars — the BYTE count gates
	if got := PasteWrap(long); got != "\x1b[200~"+long+"\x1b[201~" {
		t.Fatal("over 1000 bytes is a bracketed paste")
	}
}

func TestComposerModel(t *testing.T) {
	b := bus.New()
	var flips []bool
	b.On(bus.RunComposerChanged, func(p any) { flips = append(flips, p.(bus.RunComposerChangedPayload).HasText) })
	m := New(Deps{Bus: b})
	m.sessions[1] = &session{runID: 1, taskID: 9}
	type step struct {
		in   string
		want string
	}
	for _, s := range []step{
		{"hello", "hello"},
		{"\x7f\x7f", "hel"},
		{"\x1b[A\x1b[<64;10;5M\x1bOP", "hel"}, // arrows, an SGR wheel report, SS3: dropped
		{"\x1b\r", "hel\n"},                   // alt+Enter keeps a newline
		{"\x1b[200~a\nb\x1b[201~", "hel\na\nb"},
		{"\x15", ""},
		{"x\r", ""}, // submit clears
	} {
		m.updateComposer(1, 9, s.in)
		if got := m.composers[1]; got != s.want {
			t.Fatalf("after %q: composer %q, want %q", s.in, got, s.want)
		}
	}
	// "x\r" types and submits in one write: the line ends where it began, so no flip.
	if len(flips) != 2 || flips[0] != true || flips[1] != false {
		t.Fatalf("has-text flips %v", flips)
	}
}

func TestDedupReplies(t *testing.T) {
	m := New(Deps{Bus: bus.New()})
	s := &session{}
	if got := m.dedupReplies(s, "\x1b[?12;40R"); got != "\x1b[?12;40R" {
		t.Fatal("first CPR forwarded")
	}
	if got := m.dedupReplies(s, "x\x1b[12;41Ry"); got != "xy" {
		t.Fatalf("repeat CPR stripped, got %q", got)
	}
	if got := m.dedupReplies(s, "\x1b[>0;276;0c"); got != "\x1b[>0;276;0c" {
		t.Fatal("first DA forwarded")
	}
	if got := m.dedupReplies(s, "\x1b[A"); got != "\x1b[A" {
		t.Fatal("keystrokes never match")
	}
}

func TestLaunchLine(t *testing.T) {
	env := NewEnv()
	env.Set("A", "x y")
	env.Set("B", "it's")
	got := buildLaunchLine("  claude --model opus  ", []string{"--settings", "/p q/s.json", ""}, env.Pairs())
	want := `export A='x y'; export B='it'\''s'; exec claude --model opus --settings '/p q/s.json' ''`
	if got != want {
		t.Fatalf("\n got %s\nwant %s", got, want)
	}
	if buildLaunchLine("", nil, nil) != "claude" {
		t.Fatal("empty cmd is claude")
	}
	file, args := BuildRemoteLaunch("box", "/w t", "claude", []string{"--resume", "x"}, NewEnv())
	if file != "ssh" || args[len(args)-2] != "box" || args[len(args)-3] != "-tt" ||
		!strings.HasPrefix(args[len(args)-1], `exec "$SHELL" -lc 'cd '\''/w t'\'' || {`) {
		t.Fatalf("remote launch %q", args)
	}
}

func TestMcpJSON(t *testing.T) {
	got := McpServersToJSON([]McpServer{
		{ID: "stackboard", Transport: "stdio", Command: "sb", Args: []string{"mcp", "agent-state"}},
		{ID: "web", Transport: "http", URL: "https://x/<mcp>", Headers: map[string]string{"A": "1"}},
		{ID: "playwright", Transport: "stdio", Command: "npx"},
	}, "", "", "http://localhost:9/mcp")
	want := `{"mcpServers":{"stackboard":{"command":"sb","args":["mcp","agent-state"]},"web":{"type":"http","url":"https://x/<mcp>","headers":{"A":"1"}},"playwright":{"type":"http","url":"http://localhost:9/mcp"}}}`
	if got != want {
		t.Fatalf("\n got %s\nwant %s", got, want)
	}
}

func TestStripAnsi(t *testing.T) {
	if got := StripAnsiForScan("\x1b[1;32mok\x1b[0m \x1b]0;title\x07done"); got != "ok done" {
		t.Fatal(got)
	}
}
