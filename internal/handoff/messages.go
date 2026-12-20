// Package handoff carries a task's conversation across a launcher swap between the six harnesses
// (lib/session_handoff.{ts,mjs}, lib/claude_to_codex.mjs and agy.ts's handoff pieces).
//
// The previous session is READ into one message list — `{role, text}` per turn, thinking dropped,
// tool calls and results clipped to one line each — and WRITTEN as a session the new CLI resumes
// natively, or (agy, whose session is protobuf in SQLite) handed over as its system prompt:
//
//	→claude  the other harnesses' turns APPENDED as one handoff turn to the task's last Claude
//	         session (only what it does not already end with — NewSince); a new transcript when
//	         there is none. `claude --resume`.
//	→codex   a new rollout, one native message per turn. `codex resume <id>`.
//	→pi      a new pi session holding the handoff. `pi --session-id <id>`.
//	→agy     the handoff as agy's system prompt, plus a SIDECAR of the carried turns keyed by the
//	         new run (SaveCarry): agy's transcript clips every field at ~4 KB, so agy as a later
//	         SOURCE could never give the earlier legs back on its own.
//	→cursor  the same: its chat is a content-addressed SQLite store, and the handoff arrives as hook
//	         context (Grok Build: `--rules`) its transcript never records.
//	→opencode the same: the handoff is the run config's `instructions`, which its session never stores.
//
// Earlier hops' handoff blocks are unwrapped on read, so a chain of any length carries flat, once each.
package handoff

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/harness"
	"github.com/Ppvnx/StackBoard_Server/internal/harness/agy"
	"github.com/Ppvnx/StackBoard_Server/internal/harness/cursor"
	"github.com/Ppvnx/StackBoard_Server/internal/harness/opencode"
)

// Message is one turn of the hub every reader produces and every writer consumes.
type Message struct {
	Role string `json:"role"` // user | assistant
	Text string `json:"text"`
}

// MaxChars is the budget for a carried conversation, newest turns kept (~30k tokens).
// ponytail: a plain tail, not a summary — add a one-shot summarizer if long sessions lose too much.
const MaxChars = 120_000

// Heading is the first line of every handoff block; how UnwrapHandoffs recognises one.
const Heading = "# Continuing a conversation from another agent"

// Ack is the assistant turn written after a handoff block, so a session ends on the model's turn.
const Ack = "I've read the conversation so far and will pick it up from here."

// HarnessNames is what each harness is called in the text another one reads.
var HarnessNames = map[string]string{"claude": "Claude Code", "codex": "Codex", "agy": "Antigravity", "pi": "pi", "cursor": "Cursor", "opencode": "OpenCode"}

func clip(s string) string { return harness.Clip(s, harness.MaxToolChars) }

// ── budget + the handoff block ───────────────────────────────────────────────

// TailMessages are the newest messages that fit maxChars as HandoffText renders them. A newest
// message that alone is over budget keeps its END rather than being dropped.
func TailMessages(msgs []Message, maxChars int) []Message {
	var kept []Message
	used := 0
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		size := harness.Len16(m.Role) + 3 + harness.Len16(m.Text) // "[role]\n" + text
		if used+size > maxChars {
			if len(kept) == 0 {
				kept = append(kept, Message{m.Role, "…" + harness.Slice16(m.Text, -(maxChars-harness.Len16(m.Role)-4))})
			}
			break
		}
		kept = append([]Message{m}, kept...)
		used += size + 2
	}
	if kept == nil {
		kept = []Message{}
	}
	return kept
}

// HandoffText is the carried conversation as one block, newest turns kept within maxChars; "" when
// there is nothing to carry. It says another agent did the work: without that the model reads the
// history as its OWN and reports finished work it never did. ParseHandoff is its inverse.
func HandoffText(msgs []Message, from string, maxChars int) string {
	kept := TailMessages(msgs, maxChars)
	if len(kept) == 0 {
		return ""
	}
	cut := ""
	if n := len(msgs) - len(kept); n > 0 {
		cut = " (the " + strconv.Itoa(n) + " earliest messages are cut)"
	}
	turns := make([]string, len(kept))
	for i, m := range kept {
		turns[i] = "[" + m.Role + "]\n" + m.Text
	}
	return strings.Join([]string{
		Heading,
		"This task's conversation has been running under " + from + ", a different agent, and the user switched it to you to keep it going. " +
			"The transcript is below, oldest first" + cut + "; " +
			"thinking is omitted and tool calls and results are abbreviated. Carry on from where it left off, " +
			"and treat the user's next message as the next turn of it. The work in it was done by the other agent, " +
			"so re-check files and state before relying on what it says.",
		"<prior_conversation>\n" + strings.Join(turns, "\n\n") + "\n</prior_conversation>",
	}, "\n\n")
}

const (
	openTag  = "<prior_conversation>\n"
	closeTag = "\n</prior_conversation>"
)

var turnMarker = regexp.MustCompile(`(?:^|\n\n)\[(user|assistant)\]\n`)

// ParseHandoff is the turns a HandoffText block carried, or nil when text is not one. It also reads
// the older rendering whose over-budget block lost its [role] line: that fragment is a user turn.
// ponytail: a message whose own text holds "\n\n[user]\n" splits in two here — every byte kept, one
// boundary wrong.
func ParseHandoff(text string) []Message {
	if !strings.HasPrefix(text, Heading) {
		return nil
	}
	open, close := strings.Index(text, openTag), strings.LastIndex(text, closeTag)
	if open < 0 || close < open {
		return nil
	}
	inner := text[open+len(openTag) : close]
	// String.prototype.split with a capturing regex: the pieces between matches, each match's role
	// interleaved.
	var parts []string
	prev := 0
	for _, m := range turnMarker.FindAllStringSubmatchIndex(inner, -1) {
		parts = append(parts, inner[prev:m[0]], inner[m[2]:m[3]])
		prev = m[1]
	}
	parts = append(parts, inner[prev:])
	msgs := []Message{}
	if head := strings.TrimSpace(parts[0]); head != "" {
		msgs = append(msgs, Message{"user", head})
	}
	for i := 1; i+1 < len(parts); i += 2 {
		msgs = append(msgs, Message{parts[i], parts[i+1]})
	}
	return msgs
}

// importPreamble is MessagesToRollout's first turn.
var importPreamble = regexp.MustCompile(`^\[Imported [^\n]* session [\s\S]*treat it as prior context, not as your own work`)

// UnwrapHandoffs replaces every earlier hop's handoff block with the turns it carried (dropping its
// acknowledgement) and drops every codex import preamble — so a chain reads as one conversation.
func UnwrapHandoffs(msgs []Message) []Message {
	out := []Message{}
	for i := 0; i < len(msgs); i++ {
		m := msgs[i]
		if m.Role == "user" && importPreamble.MatchString(m.Text) {
			continue
		}
		var inner []Message
		if m.Role == "user" {
			inner = ParseHandoff(m.Text)
		}
		if inner == nil {
			out = append(out, m)
			continue
		}
		out = append(out, inner...)
		if i+1 < len(msgs) && msgs[i+1].Role == "assistant" && msgs[i+1].Text == Ack {
			i++
		}
	}
	return out
}

// NewSince is the part of carried that prev does not already END with — carried minus its longest
// prefix that is a suffix of prev — or nil (ok=false) when there is no such overlap.
func NewSince(prev, carried []Message) ([]Message, bool) {
	for i := max(0, len(prev)-len(carried)); i < len(prev); i++ {
		k := 0
		for i+k < len(prev) && prev[i+k] == carried[k] {
			k++
		}
		if i+k == len(prev) {
			return append([]Message{}, carried[k:]...), true
		}
	}
	return nil, false
}

// ── readers ──────────────────────────────────────────────────────────────────

func parseObj(line string) map[string]json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal([]byte(line), &m) != nil {
		return nil
	}
	return m
}

func field(m map[string]json.RawMessage, k string) json.RawMessage {
	if m == nil {
		return nil
	}
	return m[k]
}

func present(raw json.RawMessage) bool { return len(raw) > 0 && string(raw) != "null" }

func truthy(raw json.RawMessage) bool {
	s := string(raw)
	return present(raw) && s != "false" && s != "0" && s != `""`
}

func str(raw json.RawMessage) string {
	if s, ok := harness.JSString(raw); ok {
		return s
	}
	return harness.Stringify(raw)
}

func push(msgs []Message, role, text string) []Message {
	if t := strings.TrimSpace(text); t != "" {
		return append(msgs, Message{role, t})
	}
	return msgs
}

// codexText is the text of a Codex content/output value: a string, an array of parts, or an object
// holding `content`.
func codexText(raw json.RawMessage) string {
	if s, ok := harness.JSString(raw); ok {
		return s
	}
	var arr []json.RawMessage
	if json.Unmarshal(raw, &arr) == nil && len(raw) > 0 && raw[0] == '[' {
		var out []string
		for _, p := range arr {
			o := parseObj(string(p))
			t := ""
			if text := field(o, "text"); present(text) {
				t = harness.Display(text)
			} else if typ := field(o, "type"); truthy(typ) {
				t = "[" + harness.Display(typ) + "]"
			}
			if t != "" {
				out = append(out, t)
			}
		}
		return strings.Join(out, "\n")
	}
	if o := parseObj(string(raw)); o != nil && len(raw) > 0 && raw[0] == '{' {
		return codexText(o["content"])
	}
	return ""
}

// codexContext is what Codex injects as a USER message: one snake_case tag wrapping the whole text
// (<environment_context>, <user_instructions>, …) or the AGENTS.md block. (TS's regex used a
// backreference, which RE2 lacks.)
var codexTag = regexp.MustCompile(`^<([a-z_]+)>`)

func codexContext(text string) bool {
	if strings.HasPrefix(text, "# AGENTS.md instructions") {
		return true
	}
	m := codexTag.FindStringSubmatch(text)
	return m != nil && len(text) >= len(m[0])+len(m[1])+3 && strings.HasSuffix(text, "</"+m[1]+">")
}

// CodexMessages is a Codex rollout as turns. Only response_item rows are read (each event_msg
// repeats one). Tool calls and outputs survive clipped; a `compacted` summary survives whole, as a
// user turn — it IS the earlier conversation. Reasoning, developer/system messages and injected
// context do not.
func CodexMessages(lines []string) []Message {
	msgs := []Message{}
	for _, line := range lines {
		o := parseObj(line)
		typ, _ := harness.JSString(field(o, "type"))
		p := parseObj(string(field(o, "payload")))
		if typ == "compacted" {
			if m, ok := harness.JSString(field(p, "message")); ok {
				msgs = push(msgs, "user", m)
			}
		}
		pt, ok := harness.JSString(field(p, "type"))
		if typ != "response_item" || !ok {
			continue
		}
		switch {
		case pt == "message":
			role, _ := harness.JSString(p["role"])
			if role != "user" && role != "assistant" {
				continue
			}
			text := strings.TrimSpace(codexText(p["content"]))
			if !(role == "user" && codexContext(text)) {
				msgs = push(msgs, role, text)
			}
		case strings.HasSuffix(pt, "_call_output"):
			msgs = push(msgs, "user", "[tool result] "+clip(strings.TrimSpace(codexText(p["output"]))))
		case strings.HasSuffix(pt, "_call"):
			name := pt[:len(pt)-5]
			if present(p["name"]) {
				name = harness.Display(p["name"])
			}
			arg := p["arguments"]
			if !present(arg) {
				arg = p["input"]
			}
			if !present(arg) {
				arg = p["action"]
			}
			msgs = push(msgs, "assistant", "[tool: "+name+"] "+clip(str(arg)))
		}
	}
	return msgs
}

// piText is pi content (a string, or text/image/toolCall/thinking blocks) as text. Thinking is the
// model's private reasoning, and signed: dropped.
func piText(raw json.RawMessage) string {
	if s, ok := harness.JSString(raw); ok {
		return s
	}
	var blocks []json.RawMessage
	if len(raw) == 0 || raw[0] != '[' || json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var out []string
	for _, b := range blocks {
		o := parseObj(string(b))
		t := ""
		switch typ, _ := harness.JSString(field(o, "type")); typ {
		case "text":
			if present(o["text"]) {
				t = harness.Display(o["text"])
			}
		case "toolCall":
			t = "[tool: " + harness.Display(o["name"]) + "] " + clip(harness.Stringify(o["arguments"]))
		case "image":
			t = "[image]"
		}
		if t != "" {
			out = append(out, t)
		}
	}
	return strings.Join(out, "\n\n")
}

// PiMessages is a pi session as turns — the ACTIVE branch only (the path from the last entry back to
// the root). Tool calls and results survive clipped, a `!` shell command as a call + result, and a
// compaction or branch summary whole, as a user turn. System and extension messages, usage, labels
// and model changes do not.
func PiMessages(lines []string) []Message {
	byID := map[string]map[string]json.RawMessage{}
	var leaf map[string]json.RawMessage
	for _, line := range lines {
		e := parseObj(line)
		id, ok := harness.JSString(field(e, "id"))
		if t, _ := harness.JSString(field(e, "type")); !ok || t == "session" {
			continue
		}
		byID[id] = e
		leaf = e
	}
	var path []map[string]json.RawMessage
	seen := map[string]bool{} // a corrupt parent cycle ends the walk
	for e := leaf; e != nil; {
		id, _ := harness.JSString(e["id"])
		if seen[id] {
			break
		}
		seen[id] = true
		path = append(path, e)
		pid, ok := harness.JSString(e["parentId"])
		if !ok {
			break
		}
		e = byID[pid]
	}
	msgs := []Message{}
	for i := len(path) - 1; i >= 0; i-- {
		e := path[i]
		typ, _ := harness.JSString(e["type"])
		if typ == "compaction" || typ == "branch_summary" {
			sum := e["summary"]
			if !present(sum) {
				sum = json.RawMessage(`""`)
			}
			msgs = push(msgs, "user", str(sum))
			continue
		}
		if typ != "message" {
			continue
		}
		m := parseObj(string(e["message"]))
		role, _ := harness.JSString(field(m, "role"))
		switch role {
		case "user", "assistant":
			msgs = push(msgs, role, piText(m["content"]))
		case "toolResult":
			msgs = push(msgs, "user", "[tool result] "+clip(strings.TrimSpace(piText(m["content"]))))
		case "bashExecution":
			if !truthy(m["excludeFromContext"]) {
				out := m["output"]
				if !present(out) {
					out = json.RawMessage(`""`)
				}
				msgs = push(msgs, "user", "[tool: bash] "+clip(str(m["command"]))+"\n\n[tool result] "+clip(str(out)))
			}
		}
	}
	return msgs
}

// FlattenClaudeEntry is one Claude transcript entry as the text another agent sees: thinking dropped
// (private, and signed), tool calls and results one clipped line each — per PAYLOAD, not per message.
func FlattenClaudeEntry(entry map[string]json.RawMessage, maxToolChars int) string {
	content := field(parseObj(string(field(entry, "message"))), "content")
	if s, ok := harness.JSString(content); ok {
		return strings.TrimSpace(s)
	}
	var blocks []json.RawMessage
	if len(content) > 0 && content[0] == '[' {
		_ = json.Unmarshal(content, &blocks)
	}
	var parts []string
	for _, raw := range blocks {
		b := parseObj(string(raw))
		switch t, _ := harness.JSString(field(b, "type")); t {
		case "text":
			s := ""
			if present(b["text"]) {
				s = harness.Display(b["text"])
			}
			parts = append(parts, s)
		case "tool_use":
			parts = append(parts, "[tool: "+harness.Display(b["name"])+"] "+harness.Clip(harness.Stringify(b["input"]), maxToolChars))
		case "tool_result":
			parts = append(parts, "[tool result] "+harness.Clip(resultText(b["content"]), maxToolChars))
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n\n"))
}

func resultText(raw json.RawMessage) string {
	if s, ok := harness.JSString(raw); ok {
		return s
	}
	var items []json.RawMessage
	if len(raw) > 0 && raw[0] == '[' {
		_ = json.Unmarshal(raw, &items)
	}
	out := make([]string, len(items))
	for i, it := range items {
		c := parseObj(string(it))
		if t := field(c, "text"); present(t) {
			out[i] = harness.Display(t)
		} else {
			out[i] = "[" + harness.Display(field(c, "type")) + "]"
		}
	}
	return strings.Join(out, "\n")
}

// ClaudeMessages is the conversation in file order. Skipped: every entry that is not a user or
// assistant turn, subagent sidechains, the isMeta plumbing entries, and anything that flattens to
// nothing (a thinking-only turn).
func ClaudeMessages(entries []map[string]json.RawMessage) []Message {
	msgs := []Message{}
	for _, e := range entries {
		if string(field(e, "isSidechain")) == "true" || string(field(e, "isMeta")) == "true" {
			continue
		}
		typ, _ := harness.JSString(field(e, "type"))
		if typ != "user" && typ != "assistant" {
			continue
		}
		if text := FlattenClaudeEntry(e, harness.MaxToolChars); text != "" {
			msgs = append(msgs, Message{typ, text})
		}
	}
	return msgs
}

// ClaudeEntries parses transcript lines, skipping a partial or corrupt one.
func ClaudeEntries(lines []string) []map[string]json.RawMessage {
	var out []map[string]json.RawMessage
	for _, l := range lines {
		if o := parseObj(l); o != nil {
			out = append(out, o)
		}
	}
	return out
}

// CursorMessages reads a cursor-agent transcript: the user's <user_query>, the assistant's text and
// one line per tool call (Cursor records no tool results).
func CursorMessages(lines []string) []Message {
	msgs := []Message{}
	for _, line := range lines {
		l := cursor.ParseLine(line)
		if l == nil {
			continue
		}
		switch l.Role {
		case "user":
			if t := cursor.UserText(l.Text()); t != "" {
				msgs = append(msgs, Message{"user", t})
			}
		case "assistant":
			var parts []string
			for _, b := range l.Message.Content {
				switch {
				case b.Type == "text" && strings.TrimSpace(b.Text) != "":
					parts = append(parts, strings.TrimSpace(b.Text))
				case b.Type == "tool_use":
					parts = append(parts, "[tool: "+b.Name+"] "+clip(harness.Stringify(b.Input)))
				}
			}
			if len(parts) > 0 {
				msgs = append(msgs, Message{"assistant", strings.Join(parts, "\n\n")})
			}
		}
	}
	return msgs
}

// GrokMessages reads a Grok Build session log (what cursor-agent runs now): each message's text, the
// assistant's tool calls one line each after it.
func GrokMessages(lines []string) []Message {
	msgs := []Message{}
	for _, m := range cursor.GrokMessages(lines) {
		msgs = push(msgs, m.Role, strings.Join(append([]string{strings.TrimSpace(m.Text)}, m.Tools...), "\n\n"))
	}
	return msgs
}

// OpencodeMessages is an opencode session as turns: the user's own text, the assistant's text and one
// line per tool call, its result after it as the next user turn (Claude's order). Reasoning and the
// files opencode attaches to a prompt are dropped.
func OpencodeMessages(msgs []opencode.Msg) []Message {
	out := []Message{}
	for _, m := range msgs {
		if m.Role == "user" {
			out = push(out, "user", m.Text())
			continue
		}
		var parts []string
		for _, p := range m.Parts {
			switch {
			case p.Type == "text" && !p.Synthetic && !p.Ignored && strings.TrimSpace(p.Text) != "":
				parts = append(parts, strings.TrimSpace(p.Text))
			case p.Type == "tool":
				parts = append(parts, "[tool: "+p.Tool+"] "+clip(harness.Stringify(p.State.Input)))
				out = push(out, "assistant", strings.Join(parts, "\n\n"))
				parts = nil
				result := p.State.Output
				if result == "" {
					result = p.State.Error
				}
				out = push(out, "user", "[tool result] "+clip(strings.TrimSpace(result)))
			}
		}
		out = push(out, "assistant", strings.Join(parts, "\n\n"))
	}
	return out
}

// AgyMessages is an agy transcript as turns. Tool calls and their output (GENERIC steps) survive
// clipped; a compaction CHECKPOINT survives whole. Thinking, system messages and errors do not.
func AgyMessages(lines []string) []Message {
	msgs := []Message{}
	for _, line := range lines {
		o := agy.ParseStep(line)
		if o == nil {
			continue
		}
		content := o.Text()
		switch o.Type {
		case "USER_INPUT":
			text, _ := agy.UserRequest(content)
			if t := strings.TrimSpace(text); t != "" {
				msgs = append(msgs, Message{"user", t})
			}
		case "PLANNER_RESPONSE":
			var parts []string
			if t := strings.TrimSpace(content); t != "" {
				parts = append(parts, t)
			}
			var calls []json.RawMessage
			if len(o.ToolCalls) > 0 && o.ToolCalls[0] == '[' {
				_ = json.Unmarshal(o.ToolCalls, &calls)
			}
			for _, c := range calls {
				t := parseObj(string(c))
				parts = append(parts, "[tool: "+harness.Display(field(t, "name"))+"] "+clip(harness.Stringify(field(t, "args"))))
			}
			if len(parts) > 0 {
				msgs = append(msgs, Message{"assistant", strings.Join(parts, "\n\n")})
			}
		case "GENERIC":
			if content != "" {
				msgs = append(msgs, Message{"user", "[tool result] " + clip(content)})
			}
		case "CHECKPOINT":
			if content != "" {
				msgs = append(msgs, Message{"user", content})
			}
		}
	}
	return msgs
}

// ── writers ──────────────────────────────────────────────────────────────────

// iso is Date.prototype.toISOString.
func iso(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// RolloutOpts name a converted session.
type RolloutOpts struct {
	Cwd, SessionID, SourceName, SourceLabel string
	Now                                     time.Time
}

// MessagesToRollout is Codex rollout rows for any harness's conversation, or nil when there is none.
// session_meta REQUIRES session_id, id, timestamp, cwd, originator and cli_version (codex-cli
// 0.153.0 fails the read without the last two); the preamble names the source, or the model reads
// the history as its OWN work.
func MessagesToRollout(msgs []Message, o RolloutOpts) []harness.Obj {
	if len(msgs) == 0 {
		return nil
	}
	ts := iso(o.Now)
	rows := []harness.Obj{harness.O("timestamp", ts, "ordinal", 0, "type", "session_meta", "payload", harness.O(
		"session_id", o.SessionID, "id", o.SessionID, "timestamp", ts, "cwd", o.Cwd,
		"originator", "stackboard", "cli_version", "stackboard-claude-import"))}
	add := func(role, text string) {
		part := "input_text"
		if role == "assistant" {
			part = "output_text"
		}
		n := len(rows)
		rows = append(rows, harness.O("timestamp", ts, "ordinal", n, "type", "response_item", "payload", harness.O(
			"type", "message", "id", "msg_"+o.SessionID+"-"+strconv.Itoa(n), "role", role,
			"content", []harness.Obj{harness.O("type", part, "text", text)})))
	}
	add("user", "[Imported "+o.SourceName+" session "+o.SourceLabel+". Everything below happened with a different agent in this workspace — treat it as prior context, not as your own work, and re-check anything you rely on.]")
	for _, m := range msgs {
		add(m.Role, m.Text)
	}
	return rows
}

// PiHandoffEntries is a pi session file (header + entries) holding text as a user turn and the
// acknowledgement as the assistant's — what `pi --session-id <id>` opens. The assistant turn is a full
// pi-ai AssistantMessage; it names a model no provider has, so pi resumed WITHOUT --model warns once.
func PiHandoffEntries(text, sessionID, cwd string, now time.Time) []harness.Obj {
	ts, ms := iso(now), now.UnixMilli()
	const userID, ackID = "5b0a4d01", "5b0a4d02" // unique in their file is enough
	zero := harness.O("input", 0, "output", 0, "cacheRead", 0, "cacheWrite", 0, "total", 0)
	return []harness.Obj{
		harness.O("type", "session", "version", 3, "id", sessionID, "timestamp", ts, "cwd", cwd),
		harness.O("type", "message", "id", userID, "parentId", nil, "timestamp", ts,
			"message", harness.O("role", "user", "content", text, "timestamp", ms)),
		harness.O("type", "message", "id", ackID, "parentId", userID, "timestamp", ts, "message", harness.O(
			"role", "assistant",
			"content", []harness.Obj{harness.O("type", "text", "text", Ack)},
			"api", "stackboard-handoff", "provider", "stackboard", "model", "handoff",
			"usage", harness.O("input", 0, "output", 0, "cacheRead", 0, "cacheWrite", 0, "totalTokens", 0, "cost", zero),
			"stopReason", "stop", "timestamp", ms)),
	}
}

// ClaudeRowsOpts name the session ClaudeHandoffRows write into.
type ClaudeRowsOpts struct {
	SessionID, Cwd string
	Title          string // a NEW session's custom-title ("" = none)
	ParentUUID     string // an existing session's leaf ("" = a new chain)
	Now            time.Time
	NewUUID        func() string // nil = crypto random
}

// ClaudeHandoffRows are the Claude transcript rows holding a handoff: the text as a user turn, an
// acknowledging assistant turn, and a `last-prompt` row naming that turn as the leaf `claude
// --resume` continues from — the minimum it accepts. A new session also gets its title.
func ClaudeHandoffRows(text string, o ClaudeRowsOpts) []harness.Obj {
	newUUID := o.NewUUID
	if newUUID == nil {
		newUUID = newRandomUUID
	}
	ts := iso(o.Now)
	base := func(kv ...any) harness.Obj {
		return append(harness.O("isSidechain", false, "userType", "external", "sessionId", o.SessionID, "cwd", o.Cwd, "timestamp", ts), harness.O(kv...)...)
	}
	userUUID, ackUUID := newUUID(), newUUID()
	var parent any
	if o.ParentUUID != "" {
		parent = o.ParentUUID
	}
	first, _, _ := strings.Cut(text, "\n")
	rows := []harness.Obj{
		base("type", "user", "parentUuid", parent, "uuid", userUUID, "message", harness.O("role", "user", "content", text)),
		base("type", "assistant", "parentUuid", userUUID, "uuid", ackUUID, "message", harness.O(
			"role", "assistant", "type", "message", "content", []harness.Obj{harness.O("type", "text", "text", Ack)})),
		harness.O("type", "last-prompt", "lastPrompt", first, "leafUuid", ackUUID, "sessionId", o.SessionID),
	}
	if o.Title != "" {
		rows = append(rows, harness.O("type", "custom-title", "customTitle", o.Title, "sessionId", o.SessionID))
	}
	return rows
}

// ClaudeLeafUUID is the row `claude --resume` continues from — what an appended turn must chain onto
// — or "". Claude picks the LAST last-prompt row's leafUuid, even over message rows written after it;
// a transcript without one ends at its last main-chain row.
func ClaudeLeafUUID(lines []string) string {
	last := ""
	for i := len(lines) - 1; i >= 0; i-- {
		o := parseObj(lines[i])
		typ, _ := harness.JSString(field(o, "type"))
		if leaf, ok := harness.JSString(field(o, "leafUuid")); typ == "last-prompt" && ok {
			return leaf
		}
		if uuid, ok := harness.JSString(field(o, "uuid")); last == "" && ok && !truthy(field(o, "isSidechain")) {
			last = uuid
		}
	}
	return last
}
