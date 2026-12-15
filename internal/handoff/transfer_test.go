package handoff

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/harness/codex"
	"github.com/Ppvnx/StackBoard_Server/internal/harness/pi"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
)

// The port of test/session-handoff.test.mjs: every ordered pair of claude / codex / agy / pi keeps
// the conversation, and a chain carries it FLAT — the first leg still there at the end, nothing twice.

type env struct {
	t         *testing.T
	cwd, pool string
}

func setup(t *testing.T) *env {
	tmp := t.TempDir()
	t.Setenv("CODEX_HOME", filepath.Join(tmp, "codex"))
	t.Setenv("AGY_HOME", filepath.Join(tmp, "agy"))
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(tmp, "pi"))
	t.Setenv("CURSOR_DATA_DIR", filepath.Join(tmp, "cursor"))
	t.Setenv("OPENCODE_DB", filepath.Join(tmp, "opencode.db"))
	t.Setenv("STACKBOARD_DB", filepath.Join(tmp, "sb", "db.sqlite"))
	e := &env{t, filepath.Join(tmp, "wt"), filepath.Join(tmp, "claude-pool")}
	_ = os.MkdirAll(e.cwd, 0o755)
	return e
}

const ts = "2026-11-20T10:00:00.000Z"

func appendRows(t *testing.T, file string, rows ...any) {
	t.Helper()
	_ = os.MkdirAll(filepath.Dir(file), 0o755)
	f, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, r := range rows {
		b, _ := json.Marshal(r)
		f.Write(append(b, '\n'))
	}
}

type obj = map[string]any

func (e *env) addClaude(id, ask, reply string) string {
	file := filepath.Join(e.pool, id+".jsonl")
	var parent any
	if b, err := os.ReadFile(file); err == nil {
		lines := strings.Split(strings.TrimSpace(string(b)), "\n")
		var last obj
		_ = json.Unmarshal([]byte(lines[len(lines)-1]), &last)
		parent = last["uuid"]
	}
	row := func(typ string, content any, extra obj) obj {
		u := pty.NewUUID()
		r := obj{"type": typ, "uuid": u, "parentUuid": parent, "sessionId": id, "isSidechain": false, "message": obj{"role": typ, "content": content}}
		for k, v := range extra {
			r[k] = v
		}
		parent = u
		return r
	}
	appendRows(e.t, file,
		row("user", ask, nil),
		row("assistant", []obj{{"type": "thinking", "thinking": "private", "signature": "sig"}, {"type": "tool_use", "id": "t1", "name": "Bash", "input": obj{"command": "ls"}}}, nil),
		row("user", []obj{{"type": "tool_result", "tool_use_id": "t1", "content": "a.txt"}}, nil),
		row("user", "local-command plumbing", obj{"isMeta": true}),
		row("assistant", []obj{{"type": "text", "text": reply}}, nil),
	)
	return id
}

func ri(payload obj) obj { return obj{"timestamp": ts, "type": "response_item", "payload": payload} }
func cmsg(role, text string) obj {
	part := "input_text"
	if role == "assistant" {
		part = "output_text"
	}
	return ri(obj{"type": "message", "role": role, "content": []obj{{"type": part, "text": text}}})
}

func codexTurn(cwd, ask, reply string) []any {
	return []any{
		obj{"timestamp": ts, "type": "turn_context", "payload": obj{"cwd": cwd}},
		cmsg("developer", "<permissions instructions>sandboxed</permissions instructions>"),
		cmsg("user", "<environment_context>\n  <cwd>/x</cwd>\n</environment_context>"),
		cmsg("user", "# AGENTS.md instructions for /x\n\n<INSTRUCTIONS>\nbe nice\n</INSTRUCTIONS>"),
		cmsg("user", ask),
		obj{"timestamp": ts, "type": "event_msg", "payload": obj{"type": "user_message", "message": ask}},
		ri(obj{"type": "reasoning", "summary": []any{}, "encrypted_content": "gAAAA"}),
		ri(obj{"type": "function_call", "name": "shell", "arguments": `{"cmd":"ls"}`, "call_id": "c1"}),
		ri(obj{"type": "function_call_output", "call_id": "c1", "output": []obj{{"type": "input_text", "text": "a.txt"}}}),
		cmsg("assistant", reply),
		obj{"timestamp": ts, "type": "event_msg", "payload": obj{"type": "agent_message", "message": reply}},
	}
}

func (e *env) addCodex(id, ask, reply string) string {
	file := filepath.Join(codex.Home(), "sessions", "2026", "11", "20", "rollout-2026-11-20T10-00-00-"+id+".jsonl")
	appendRows(e.t, file, append([]any{obj{"timestamp": ts, "type": "session_meta", "payload": obj{"id": id, "session_id": id, "cwd": e.cwd}}}, codexTurn(e.cwd, ask, reply)...)...)
	return id
}

func (e *env) addAgy(id, ask, reply string) string {
	appendRows(e.t, filepath.Join(os.Getenv("AGY_HOME"), "brain", id, ".system_generated", "logs", "transcript.jsonl"),
		obj{"type": "USER_INPUT", "content": "<USER_REQUEST>" + ask + "</USER_REQUEST>"},
		obj{"type": "PLANNER_RESPONSE", "content": "", "tool_calls": []obj{{"name": "run_command", "args": obj{"cmd": "ls"}}}},
		obj{"type": "GENERIC", "content": "a.txt"},
		obj{"type": "PLANNER_RESPONSE", "content": reply},
	)
	return id
}

func (e *env) addCursor(id, ask, reply string) string {
	appendRows(e.t, filepath.Join(os.Getenv("CURSOR_DATA_DIR"), "projects", "wt", "agent-transcripts", id, id+".jsonl"),
		obj{"role": "user", "message": obj{"content": []obj{{"type": "text", "text": "<timestamp>Mon</timestamp>\n<user_query>\n" + ask + "\n</user_query>"}}}},
		obj{"role": "assistant", "message": obj{"content": []obj{{"type": "tool_use", "name": "Shell", "input": obj{"command": "ls"}}}}},
		obj{"role": "assistant", "message": obj{"content": []obj{{"type": "text", "text": reply}}}},
		obj{"type": "turn_ended", "status": "success"},
	)
	return id
}

// addOpencode writes a session into opencode's database (the columns harness/opencode reads).
func (e *env) addOpencode(id, ask, reply string) string {
	db, err := sql.Open("sqlite", os.Getenv("OPENCODE_DB"))
	if err != nil {
		e.t.Fatal(err)
	}
	defer db.Close()
	js := func(v any) string { b, _ := json.Marshal(v); return string(b) }
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS session (id text PRIMARY KEY, parent_id text, directory text NOT NULL, time_updated integer NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS message (id text PRIMARY KEY, session_id text NOT NULL, data text NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS part (id text PRIMARY KEY, message_id text NOT NULL, data text NOT NULL)`,
	} {
		if _, err := db.Exec(q); err != nil {
			e.t.Fatal(err)
		}
	}
	sid := "ses_" + strings.ReplaceAll(id, "-", "")
	rows := []struct {
		role string
		part obj
	}{
		{"user", obj{"type": "text", "text": ask}},
		{"assistant", obj{"type": "tool", "tool": "bash", "state": obj{"status": "completed", "input": obj{"command": "ls"}, "output": "a.go"}}},
		{"assistant", obj{"type": "text", "text": reply}},
	}
	_, _ = db.Exec(`INSERT INTO session VALUES (?, NULL, ?, 1)`, sid, e.cwd)
	for i, r := range rows {
		mid := fmt.Sprintf("msg_%s_%d", sid, i)
		_, _ = db.Exec(`INSERT INTO message VALUES (?, ?, ?)`, mid, sid, js(obj{"role": r.role}))
		_, _ = db.Exec(`INSERT INTO part VALUES (?, ?, ?)`, "prt_"+mid, mid, js(r.part))
	}
	return sid
}

func pmsg(id string, parent any, message obj) obj {
	return obj{"type": "message", "id": id, "parentId": parent, "timestamp": ts, "message": message}
}

func assistant(content any) obj {
	return obj{"role": "assistant", "content": content, "api": "anthropic-messages", "provider": "anthropic", "model": "claude-x", "usage": obj{}, "stopReason": "stop", "timestamp": 1}
}

func (e *env) addPi(id, ask, reply string) string {
	file := pi.SessionFile(e.cwd, id)
	if file == "" {
		file = filepath.Join(pi.SessionDir(e.cwd), "2026-11-20T10-00-00-000Z_"+id+".jsonl")
		appendRows(e.t, file, obj{"type": "session", "version": 3, "id": id, "timestamp": ts, "cwd": e.cwd},
			pmsg("sys00001", nil, obj{"role": "system", "content": "", "timestamp": 1}))
	}
	b, _ := os.ReadFile(file)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	var last obj
	_ = json.Unmarshal([]byte(lines[len(lines)-1]), &last)
	n := pty.NewUUID()[:6]
	appendRows(e.t, file,
		pmsg(n+"u", last["id"], obj{"role": "user", "content": []obj{{"type": "text", "text": ask}}, "timestamp": 1}),
		pmsg(n+"a", n+"u", assistant([]obj{{"type": "thinking", "thinking": "private"}, {"type": "toolCall", "id": "t1", "name": "bash", "arguments": obj{"command": "ls"}}})),
		pmsg(n+"r", n+"a", obj{"role": "toolResult", "toolCallId": "t1", "toolName": "bash", "content": []obj{{"type": "text", "text": "a.txt"}}, "isError": false, "timestamp": 1}),
		pmsg(n+"b", n+"r", assistant([]obj{{"type": "text", "text": reply}})),
	)
	return id
}

func (e *env) add(kind, id, ask, reply string) string {
	switch kind {
	case "claude":
		return e.addClaude(id, ask, reply)
	case "codex":
		return e.addCodex(id, ask, reply)
	case "agy":
		return e.addAgy(id, ask, reply)
	case "cursor":
		return e.addCursor(id, ask, reply)
	case "opencode":
		return e.addOpencode(id, ask, reply)
	}
	return e.addPi(id, ask, reply)
}

func (e *env) read(kind, id string, runIDs ...int64) []Message {
	return Read(Session{Kind: kind, ID: id, Label: kind, RunIDs: runIDs}, e.cwd, e.pool)
}

func (e *env) transfer(from Session, to string, title, cont string) *Result {
	return Transfer(TransferOpts{From: from, To: to, Cwd: e.cwd, ClaudePool: e.pool, Title: title, ClaudeContinueID: cont})
}

var kinds = []string{"claude", "codex", "agy", "pi", "cursor", "opencode"}

func TestEveryOrderedPairCarriesTheConversation(t *testing.T) {
	e := setup(t)
	for _, from := range kinds {
		for _, to := range kinds {
			if from == to {
				continue
			}
			ask, reply := "ASK "+from+"->"+to, "REPLY "+from+"->"+to
			id := pty.NewUUID()
			if from == "agy" {
				id = "conv-" + from + "-" + to
			}
			src := e.add(from, id, ask, reply)
			before := e.read(from, src)
			if len(before) == 0 || before[0] != (Message{"user", ask}) || before[len(before)-1].Text != reply {
				t.Fatalf("%s reader: %q", from, before)
			}
			r := e.transfer(Session{Kind: from, ID: src, Label: from + "-launcher (" + from + ")"}, to, "My task", "")
			if r == nil {
				t.Fatalf("%s→%s: nothing carried", from, to)
			}
			if !reflect.DeepEqual(r.Carried, before) {
				t.Fatalf("%s→%s carried %q", from, to, r.Carried)
			}
			if to == "agy" || to == "cursor" || to == "opencode" {
				if r.ResumeKey != "" || !strings.HasPrefix(r.SystemPrompt, Heading) || !strings.Contains(r.SystemPrompt, "under "+from+"-launcher") {
					t.Fatalf("%s→%s %+v", from, to, r)
				}
				if got := ParseHandoff(r.SystemPrompt); !reflect.DeepEqual(got, before) {
					t.Fatalf("%s→%s parsed %q", from, to, got)
				}
				continue
			}
			if r.SystemPrompt != "" {
				t.Fatalf("%s→%s wrote a prompt", from, to)
			}
			// The target, read back the way the NEXT hop will read it: the same turns, flat.
			if got := e.read(to, r.ResumeKey); !reflect.DeepEqual(got, before) {
				t.Fatalf("%s→%s read back\n got %q\nwant %q", from, to, got, before)
			}
		}
	}
}

func TestEachNewSessionLandsWhereItsCLIResumesIt(t *testing.T) {
	e := setup(t)
	from := Session{Kind: "claude", ID: e.addClaude(pty.NewUUID(), "where", "here"), Label: "c"}
	cx := e.transfer(from, "codex", "", "")
	f := codex.RolloutPath(cx.ResumeKey)
	if !regexp.MustCompile(`sessions/\d{4}/\d{2}/\d{2}/rollout-[\dT-]+-[\da-f-]{36}\.jsonl$`).MatchString(f) || !codex.SessionExists(cx.ResumeKey) {
		t.Fatalf("rollout at %q", f)
	}
	b, _ := os.ReadFile(f)
	var rows []obj
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var r obj
		_ = json.Unmarshal([]byte(l), &r)
		rows = append(rows, r)
	}
	meta := rows[0]["payload"].(obj)
	for _, k := range []string{"session_id", "id", "timestamp", "cwd", "originator", "cli_version"} {
		if s, _ := meta[k].(string); s == "" {
			t.Fatalf("session_meta.%s missing: codex refuses the file", k)
		}
	}
	if txt := rows[1]["payload"].(obj)["content"].([]any)[0].(obj)["text"].(string); !strings.HasPrefix(txt, "[Imported Claude Code session ") {
		t.Fatalf("preamble %q", txt)
	}

	p := e.transfer(from, "pi", "", "")
	file := pi.SessionFile(e.cwd, p.ResumeKey)
	if !regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T[\d-]+Z_` + p.ResumeKey + `\.jsonl$`).MatchString(filepath.Base(file)) {
		t.Fatalf("pi file %q", file)
	}
	b, _ = os.ReadFile(file)
	var header obj
	_ = json.Unmarshal([]byte(strings.SplitN(string(b), "\n", 2)[0]), &header)
	real, _ := filepath.EvalSymlinks(e.cwd)
	if header["id"] != p.ResumeKey || header["cwd"] != real {
		t.Fatalf("pi header %v", header)
	}

	c := e.transfer(Session{Kind: "pi", ID: p.ResumeKey, Label: "p"}, "claude", "T", "")
	b, _ = os.ReadFile(filepath.Join(e.pool, c.ResumeKey+".jsonl"))
	if !strings.Contains(string(b), `{"type":"custom-title","customTitle":"T","sessionId":"`+c.ResumeKey+`"}`) {
		t.Fatalf("a new Claude session lacks its title: %s", b)
	}
}

func TestNothingToCarryIsNil(t *testing.T) {
	e := setup(t)
	for _, to := range []string{"claude", "agy", "pi"} {
		if r := e.transfer(Session{Kind: "codex", ID: pty.NewUUID(), Label: "x"}, to, "", ""); r != nil {
			t.Fatalf("→%s: %+v", to, r)
		}
	}
}

func count(msgs []Message, needle string) int {
	n := 0
	for _, m := range msgs {
		if strings.Contains(m.Text, needle) {
			n++
		}
	}
	return n
}

func assertFlat(t *testing.T, msgs []Message, legs ...string) {
	t.Helper()
	for _, l := range legs {
		if count(msgs, l+" ask") != 1 || count(msgs, l+" reply") != 1 {
			t.Fatalf("%s not exactly once: %q", l, msgs)
		}
	}
	for _, n := range []string{Heading, Ack, "[Imported ", "STALE"} {
		if count(msgs, n) != 0 {
			t.Fatalf("%q left in %q", n, msgs)
		}
	}
}

// claude → codex → agy → pi → claude.
func TestTheChainComesBackFlat(t *testing.T) {
	e := setup(t)
	P := e.addClaude(pty.NewUUID(), "LEG1 ask: fix the build", "LEG1 reply: fixed")
	toCodex := e.transfer(Session{Kind: "claude", ID: P, Label: "opus (claude)"}, "codex", "", "")
	appendRows(t, codex.RolloutPath(toCodex.ResumeKey), codexTurn(e.cwd, "LEG2 ask: add a test", "LEG2 reply: added")...)
	toAgy := e.transfer(Session{Kind: "codex", ID: toCodex.ResumeKey, Label: "gpt (codex)"}, "agy", "", "")
	SaveCarry(101, toAgy.Carried)
	SaveCarry(103, []Message{{"user", "STALE sidecar of a later run"}})
	e.addAgy("conv-chain", "LEG3 ask: ship it", "LEG3 reply: shipped")
	// Runs 103 and 101 both belong to it; the EARLIEST sidecar wins.
	toPi := e.transfer(Session{Kind: "agy", ID: "conv-chain", Label: "gemini (agy)", RunIDs: []int64{103, 101}}, "pi", "", "")
	e.addPi(toPi.ResumeKey, "LEG4 ask: write the notes", "LEG4 reply: written")

	assertFlat(t, e.read("codex", toCodex.ResumeKey), "LEG1", "LEG2")
	if !regexp.MustCompile(`LEG1 ask[\s\S]*LEG2 reply`).MatchString(toAgy.SystemPrompt) {
		t.Fatal("agy prompt")
	}
	assertFlat(t, e.read("agy", "conv-chain", 103, 101), "LEG1", "LEG2", "LEG3")
	legs := []string{"LEG1", "LEG2", "LEG3", "LEG4"}
	assertFlat(t, e.read("pi", toPi.ResumeKey), legs...)

	// Back to the original Claude session, only the new turns appended.
	before := e.read("claude", P)
	r := e.transfer(Session{Kind: "pi", ID: toPi.ResumeKey, Label: "pi (pi)"}, "claude", "", P)
	if r.ResumeKey != P {
		t.Fatal("did not resume the session the chain started in")
	}
	after := e.read("claude", P)
	if !reflect.DeepEqual(after[:len(before)], before) {
		t.Fatal("the native first leg changed")
	}
	assertFlat(t, after, legs...)
	var order []int
	for _, l := range legs {
		order = append(order, slices.IndexFunc(after, func(m Message) bool { return strings.HasPrefix(m.Text, l+" ask") }))
	}
	if !slices.IsSorted(order) {
		t.Fatalf("out of order %v", order)
	}
	if !reflect.DeepEqual(after, e.read("pi", toPi.ResumeKey)) {
		t.Fatal("not exactly the chain")
	}
	// `claude --resume` continues from the appended turn: the last last-prompt names the ack.
	b, _ := os.ReadFile(filepath.Join(e.pool, P+".jsonl"))
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	leaf := ClaudeLeafUUID(lines)
	found := false
	for _, l := range lines {
		var row obj
		_ = json.Unmarshal([]byte(l), &row)
		if row["uuid"] == leaf {
			found = strings.Contains(l, Ack)
		}
	}
	if !found {
		t.Fatal("the leaf is not the acknowledgement")
	}

	// Without a session to continue, a new one carries the whole chain.
	n := e.transfer(Session{Kind: "pi", ID: toPi.ResumeKey, Label: "pi (pi)"}, "claude", "", "")
	if n.ResumeKey == P {
		t.Fatal("reused the old session")
	}
	assertFlat(t, e.read("claude", n.ResumeKey), legs...)
}

func TestToClaudeWithASessionToContinue(t *testing.T) {
	e := setup(t)
	P := e.addClaude(pty.NewUUID(), "only ask", "only reply")
	file := filepath.Join(e.pool, P+".jsonl")
	st, _ := os.Stat(file)
	toAgy := e.transfer(Session{Kind: "claude", ID: P, Label: "c"}, "agy", "", "")
	SaveCarry(201, toAgy.Carried)
	r := e.transfer(Session{Kind: "agy", ID: "conv-empty", Label: "a", RunIDs: []int64{201}}, "claude", "", P)
	if r.ResumeKey != P {
		t.Fatal("not resumed")
	}
	if st2, _ := os.Stat(file); st2.Size() != st.Size() {
		t.Fatal("appended although the other leg added nothing")
	}

	Q := e.addClaude(pty.NewUUID(), "old ask", "old reply")
	e.addAgy("conv-legacy", "agy ask", "agy reply")
	r = e.transfer(Session{Kind: "agy", ID: "conv-legacy", Label: "a"}, "claude", "", Q)
	after := e.read("claude", Q)
	if r.ResumeKey != Q || count(after, "old ask") != 1 || count(after, "agy ask") != 1 || count(after, "agy reply") != 1 {
		t.Fatalf("no overlap appends the whole leg: %q", after)
	}
}

func TestHandoffAsTheStartSeam(t *testing.T) {
	e := setup(t)
	src := e.addClaude(pty.NewUUID(), "seam ask", "seam reply")
	out := Handoff(pty.HandoffIn{FromKind: "claude", ToKind: "agy", SessionID: src, Label: "opus (claude)", Cwd: e.cwd, PoolDir: e.pool})
	if out == nil || out.ResumeKey != "" || !strings.Contains(out.SystemPrompt, "seam reply") {
		t.Fatalf("%+v", out)
	}
	if c, ok := out.Carried.([]Message); !ok || len(c) == 0 {
		t.Fatal("agy's carry must come back for its sidecar")
	}
	if Handoff(pty.HandoffIn{FromKind: "codex", ToKind: "pi", SessionID: "none", Cwd: e.cwd, PoolDir: e.pool}) != nil {
		t.Fatal("nothing to carry is nil")
	}
}
