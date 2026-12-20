// Package subagents is every subagent a task's Claude Code session spawned (lib/subagents.ts), fed
// by the SubagentStart / SubagentStop hooks. The transcript lives beside the parent's —
// <parent transcript minus .jsonl>/subagents/agent-<id>.jsonl — with a .meta.json carrying the Agent
// call's description and model. An opencode subagent is a child session, its id in place of the path.
package subagents

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"os"
	"regexp"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/bgtasks"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/daemon"
	"github.com/Ppvnx/StackBoard_Server/internal/harness/opencode"
)

// Subagent is one subagent row (created_at / updated_at in stored seconds).
type Subagent struct {
	ID             int64
	TaskID         int64
	AgentID        string
	AgentType      *string
	Status         string // running | completed
	TranscriptPath *string
	CreatedAt      int64
	UpdatedAt      int64
}

// Store reads and writes the subagent table.
type Store struct {
	DB  *sql.DB
	Bus *bus.Bus
}

func (s *Store) emit(taskID int64) {
	b := s.Bus
	if b == nil {
		b = bus.Default
	}
	b.Emit(bus.TaskSubagentsChanged, bus.TaskRef{TaskID: taskID})
}

var agentIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// TranscriptPath derives a subagent's transcript from the PARENT's (SubagentStart carries none).
func TranscriptPath(parent, agentID string) string {
	if !strings.HasSuffix(parent, ".jsonl") || !agentIDRe.MatchString(agentID) {
		return ""
	}
	return strings.TrimSuffix(parent, ".jsonl") + "/subagents/agent-" + agentID + ".jsonl"
}

func nullable(v string) any {
	if v == "" {
		return nil
	}
	return v
}

// Record is SubagentStart / SubagentStop. Never fails the hook.
func (s *Store) Record(taskID int64, agentID, agentType string, finished bool, transcriptPath string) {
	status := "running"
	if finished {
		status = "completed"
	}
	_, err := s.DB.Exec(`INSERT INTO subagent (task_id, agent_id, agent_type, status, transcript_path)
       VALUES (?, ?, ?, ?, ?)
       ON CONFLICT(task_id, agent_id) DO UPDATE SET
         agent_type      = COALESCE(excluded.agent_type, subagent.agent_type),
         status          = excluded.status,
         transcript_path = COALESCE(excluded.transcript_path, subagent.transcript_path),
         updated_at      = unixepoch()`, taskID, agentID, nullable(agentType), status, nullable(transcriptPath))
	if err == nil {
		s.emit(taskID)
	}
}

// Settle marks a task's running subagents completed: a session's end takes them with it.
func (s *Store) Settle(taskID int64) {
	res, err := s.DB.Exec(`UPDATE subagent SET status = 'completed', updated_at = unixepoch()
       WHERE task_id = ? AND status = 'running'`, taskID)
	if err != nil {
		return
	}
	if n, _ := res.RowsAffected(); n > 0 {
		s.emit(taskID)
	}
}

// Meta is the Agent call's description and model, read live from the .meta.json.
func Meta(transcript *string) (description, model *string) {
	if transcript == nil {
		return nil, nil
	}
	b, err := os.ReadFile(strings.TrimSuffix(*transcript, ".jsonl") + ".meta.json")
	if err != nil {
		return nil, nil
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		return nil, nil
	}
	if d, ok := m["description"].(string); ok {
		description = &d
	}
	if v, ok := m["model"].(string); ok {
		model = &v
	}
	return description, model
}

const cols = `id, task_id, agent_id, agent_type, status, transcript_path, created_at, updated_at`

func scan(rows *sql.Rows) ([]Subagent, error) {
	defer rows.Close()
	out := []Subagent{}
	for rows.Next() {
		var a Subagent
		if err := rows.Scan(&a.ID, &a.TaskID, &a.AgentID, &a.AgentType, &a.Status, &a.TranscriptPath, &a.CreatedAt, &a.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// List is a task's subagents, newest first.
func (s *Store) List(taskID int64) ([]Subagent, error) {
	rows, err := s.DB.Query(`SELECT `+cols+` FROM subagent WHERE task_id = ? ORDER BY id DESC`, taskID)
	if err != nil {
		return nil, err
	}
	return scan(rows)
}

// Get is one subagent; nil when absent.
func (s *Store) Get(taskID int64, agentID string) (*Subagent, error) {
	rows, err := s.DB.Query(`SELECT `+cols+` FROM subagent WHERE task_id = ? AND agent_id = ?`, taskID, agentID)
	if err != nil {
		return nil, err
	}
	as, err := scan(rows)
	if err != nil || len(as) == 0 {
		return nil, err
	}
	return &as[0], nil
}

// Entry is one transcript line as the dialog renders it.
type Entry struct {
	Kind string  `json:"kind"` // prompt | text | tool_use | tool_result
	Tool *string `json:"tool"`
	Text string  `json:"text"`
}

const (
	tailBytes  = 4 * 1024 * 1024 // transcripts reach ~50 MB; the client re-reads while the agent runs
	maxEntries = 400
	maxText    = 4000
)

func clip(s string) string {
	if daemon.Len16(s) > maxText {
		return daemon.Head16(s, maxText) + "…"
	}
	return s
}

func flatten(content any) string {
	if s, ok := content.(string); ok {
		return s
	}
	arr, ok := content.([]any)
	if !ok {
		return ""
	}
	var parts []string
	for _, c := range arr {
		if m, ok := c.(map[string]any); ok {
			if t, ok := m["text"].(string); ok && t != "" {
				parts = append(parts, t)
			}
		}
	}
	return strings.Join(parts, "\n")
}

// ParseTranscript is the conversation: the prompt, each text reply, each tool call and result.
// Thinking and bookkeeping lines are dropped; a clipped tail loses its partial first line. Claude's
// format, a Codex rollout's and an agy transcript's are each read as they come (a line says which).
func ParseTranscript(raw string, clipped bool) []Entry {
	lines := strings.Split(raw, "\n")
	if clipped && len(lines) > 0 {
		lines = lines[1:]
	}
	out := []Entry{}
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var o struct {
			Type    string `json:"type"`
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
			Payload   json.RawMessage `json:"payload"`    // Codex
			StepIndex json.RawMessage `json:"step_index"` // agy
		}
		if json.Unmarshal([]byte(line), &o) != nil {
			continue
		}
		if o.Type == "response_item" {
			out = append(out, codexEntries(o.Payload)...)
			continue
		}
		if len(o.StepIndex) > 0 {
			out = append(out, agyEntries(line)...)
			continue
		}
		var text string
		if json.Unmarshal(o.Message.Content, &text) == nil && o.Type == "user" {
			out = append(out, Entry{"prompt", nil, clip(text)})
			continue
		}
		var items []map[string]json.RawMessage
		if json.Unmarshal(o.Message.Content, &items) != nil || (o.Type != "user" && o.Type != "assistant") {
			continue
		}
		for _, c := range items {
			var typ string
			_ = json.Unmarshal(c["type"], &typ)
			switch typ {
			case "text":
				var t string
				if json.Unmarshal(c["text"], &t) == nil && strings.TrimSpace(t) != "" {
					kind := "text"
					if o.Type == "user" {
						kind = "prompt"
					}
					out = append(out, Entry{kind, nil, clip(t)})
				}
			case "tool_use":
				name := "tool"
				if raw, ok := c["name"]; ok && string(raw) != "null" {
					var v any
					_ = json.Unmarshal(raw, &v)
					name = jsString(v)
				}
				// JSON.stringify of the parsed input = the compacted original, key order kept.
				input := []byte("{}")
				if raw, ok := c["input"]; ok && string(raw) != "null" {
					var b bytes.Buffer
					if json.Compact(&b, raw) == nil {
						input = b.Bytes()
					}
				}
				out = append(out, Entry{"tool_use", &name, clip(string(input))})
			case "tool_result":
				var v any
				_ = json.Unmarshal(c["content"], &v)
				out = append(out, Entry{"tool_result", nil, clip(flatten(v))})
			}
		}
	}
	return out
}

func tool(name string) *string { return &name }

// codexEntries is one Codex rollout response_item. A user message Codex injected itself
// (<environment_context>, <subagent_notification> …) is not the prompt; developer and reasoning items
// are dropped.
func codexEntries(raw json.RawMessage) []Entry {
	var p struct {
		Type      string          `json:"type"`
		Role      string          `json:"role"`
		Name      string          `json:"name"`
		Content   any             `json:"content"`
		Arguments json.RawMessage `json:"arguments"`
		Input     json.RawMessage `json:"input"`
		Output    any             `json:"output"`
	}
	if json.Unmarshal(raw, &p) != nil {
		return nil
	}
	switch p.Type {
	case "message":
		t := strings.TrimSpace(flatten(p.Content))
		switch {
		case t == "" || p.Role == "developer" || p.Role == "system":
		case p.Role == "user" && !InjectedCodexText(t):
			return []Entry{{"prompt", nil, clip(t)}}
		case p.Role == "assistant":
			return []Entry{{"text", nil, clip(t)}}
		}
	case "function_call", "custom_tool_call", "local_shell_call":
		args := p.Arguments
		if len(args) == 0 {
			args = p.Input
		}
		var text string
		if json.Unmarshal(args, &text) != nil { // arguments are a JSON string; anything else as written
			text = string(args)
		}
		return []Entry{{"tool_use", tool(p.Name), clip(text)}}
	case "function_call_output", "custom_tool_call_output":
		return []Entry{{"tool_result", nil, clip(flatten(p.Output))}}
	}
	return nil
}

// Codex's own tags are snake_case (an HTML tag a user pastes is not), plus <skill>.
var injectedTag = regexp.MustCompile(`^<(?:skill|[a-z]+(?:_[a-z]+)+)>`)

// InjectedCodexText is a user item Codex wrote itself — <environment_context>,
// <subagent_notification>, <current_time_reminder>, <turn_aborted> … — never what the user typed.
func InjectedCodexText(t string) bool { return injectedTag.MatchString(strings.TrimSpace(t)) }

// agyEntries is one agy transcript step: the task a subagent was handed (its parent's message), the
// model's words and tool calls, each tool's output.
func agyEntries(line string) []Entry {
	var s struct {
		Type      string `json:"type"`
		Content   string `json:"content"`
		ToolCalls []struct {
			Name string          `json:"name"`
			Args json.RawMessage `json:"args"`
		} `json:"tool_calls"`
	}
	if json.Unmarshal([]byte(line), &s) != nil {
		return nil
	}
	var out []Entry
	switch s.Type {
	case "USER_INPUT", "SYSTEM_MESSAGE":
		t := s.Content
		if _, after, ok := strings.Cut(t, " content="); ok { // `[Message] … sender=… content=<the text>`
			t = strings.TrimSuffix(strings.TrimSpace(after), "</SYSTEM_MESSAGE>")
		} else if _, after, ok := strings.Cut(t, "<USER_REQUEST>"); ok {
			t, _, _ = strings.Cut(after, "</USER_REQUEST>")
		}
		if t = strings.TrimSpace(t); t != "" {
			out = append(out, Entry{"prompt", nil, clip(t)})
		}
	case "PLANNER_RESPONSE":
		if t := strings.TrimSpace(s.Content); t != "" {
			out = append(out, Entry{"text", nil, clip(t)})
		}
		for _, c := range s.ToolCalls {
			var b bytes.Buffer
			if json.Compact(&b, c.Args) != nil {
				b.Reset()
				b.WriteString("{}")
			}
			out = append(out, Entry{"tool_use", tool(c.Name), clip(b.String())})
		}
	case "GENERIC":
		out = append(out, Entry{"tool_result", nil, clip(s.Content)})
	}
	return out
}

func jsString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// openCodeEntries is an opencode subagent's conversation, the dialog's way.
func openCodeEntries(msgs []opencode.Msg) []Entry {
	out := []Entry{}
	for _, m := range msgs {
		for _, p := range m.Parts {
			switch {
			case p.Type == "text" && !p.Synthetic && !p.Ignored && strings.TrimSpace(p.Text) != "":
				kind := "text"
				if m.Role == "user" {
					kind = "prompt"
				}
				out = append(out, Entry{kind, nil, clip(p.Text)})
			case p.Type == "tool":
				name, input := p.Tool, []byte("{}")
				var b bytes.Buffer
				if json.Compact(&b, p.State.Input) == nil {
					input = b.Bytes()
				}
				out = append(out, Entry{"tool_use", &name, clip(string(input))})
				if res := p.State.Output + p.State.Error; res != "" {
					out = append(out, Entry{"tool_result", nil, clip(res)})
				}
			}
		}
	}
	return out
}

// HasTranscript: the transcript is there to read.
func HasTranscript(path string) bool {
	if opencode.IsSessionID(path) {
		return opencode.SessionExists("", path)
	}
	_, err := os.Stat(path)
	return err == nil
}

// ReadTranscript is the last maxEntries entries of a 4 MiB tail; nil when unreadable. An opencode
// subagent's "path" is its child session's id (the plugin's agent_transcript_path): the session lives in
// opencode's database.
func ReadTranscript(path string) ([]Entry, bool, bool) {
	var all []Entry
	truncated := false
	if opencode.IsSessionID(path) {
		msgs := opencode.Messages(path)
		if msgs == nil {
			return nil, false, false
		}
		all = openCodeEntries(msgs)
	} else {
		t := bgtasks.ReadTail(path, tailBytes)
		if t == nil {
			return nil, false, false
		}
		all, truncated = ParseTranscript(t.Content, t.Truncated), t.Truncated
	}
	truncated = truncated || len(all) > maxEntries
	if len(all) > maxEntries {
		all = all[len(all)-maxEntries:]
	}
	return all, truncated, true
}
