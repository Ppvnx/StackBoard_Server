package auxsession

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/hooks"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
	"github.com/Ppvnx/StackBoard_Server/internal/terminal"
)

// Wire is an auxSessionSchema row: the stored row plus live/crashed, timestamps in ms.
type Wire struct {
	ID              int64   `json:"id"`
	TaskID          int64   `json:"task_id"`
	Kind            string  `json:"kind"`
	Label           string  `json:"label"`
	Cwd             string  `json:"cwd"`
	RemoteHost      *string `json:"remote_host"`
	LauncherName    *string `json:"launcher_name"`
	ClaudeSessionID *string `json:"claude_session_id"`
	Status          string  `json:"status"`
	Activity        string  `json:"activity"`
	LastUserPrompt  *string `json:"last_user_prompt"`
	Live            bool    `json:"live"`
	Crashed         bool    `json:"crashed"`
	CreatedAt       int64   `json:"created_at"`
	EndedAt         *int64  `json:"ended_at"`
}

// ToWire is toAuxSession: the one place stored seconds become wire milliseconds.
func ToWire(v View) Wire {
	w := Wire{v.ID, v.TaskID, v.Kind, v.Label, v.Cwd, v.RemoteHost, v.LauncherName, v.ClaudeSessionID, v.Status,
		v.Activity, v.LastUserPrompt, v.Live, v.Crashed, v.CreatedAt * 1000, nil}
	if v.EndedAt != nil {
		ms := *v.EndedAt * 1000
		w.EndedAt = &ms
	}
	return w
}

// view is one pane with its flags, or a 404.
func (m *Manager) view(id int64) (Wire, error) {
	r, err := m.GetRow(id)
	if err != nil {
		return Wire{}, err
	}
	if r == nil {
		return Wire{}, api.NotFound(fmt.Sprintf("aux session %d", id))
	}
	return ToWire(m.views([]Row{*r})[0]), nil
}

func wires(vs []View) []Wire {
	out := make([]Wire, len(vs))
	for i, v := range vs {
		out[i] = ToWire(v)
	}
	return out
}

// Register mounts /api/v2/aux-sessions.
func (m *Manager) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v2/aux-sessions", api.Handle(func(r *http.Request) (any, error) {
		tid, err := terminal.TaskIDFilter(r)
		if err != nil {
			return nil, err
		}
		var vs []View
		if tid == nil {
			vs, err = m.ListAll()
		} else {
			vs, err = m.ListForTask(*tid)
		}
		if err != nil {
			return nil, err
		}
		return map[string]any{"items": wires(vs)}, nil
	}))
	mux.HandleFunc("POST /api/v2/aux-sessions", api.Handle(func(r *http.Request) (any, error) {
		var body struct {
			TaskID       int64  `json:"task_id"`
			Kind         string `json:"kind"`
			Label        string `json:"label"`
			LauncherName string `json:"launcher_name"`
		}
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		row, err := m.Create(body.TaskID, body.Kind, strings.TrimSpace(body.Label), body.LauncherName)
		if err != nil {
			return nil, api.Invalid(err.Error(), nil)
		}
		return m.view(row.ID)
	}))
	mux.HandleFunc("GET /api/v2/aux-sessions/{id}", api.Handle(func(r *http.Request) (any, error) {
		id, err := terminal.SessionID(r, "aux session")
		if err != nil {
			return nil, err
		}
		return m.view(id)
	}))
	mux.HandleFunc("DELETE /api/v2/aux-sessions/{id}", api.Handle(func(r *http.Request) (any, error) {
		id, err := terminal.SessionID(r, "aux session")
		if err != nil {
			return nil, err
		}
		if _, err := m.view(id); err != nil {
			return nil, err
		}
		m.Remove(id)
		return map[string]bool{"deleted": true}, nil
	}))
	mux.HandleFunc("POST /api/v2/aux-sessions/{id}/messages", api.Handle(func(r *http.Request) (any, error) {
		var body struct {
			Text   string `json:"text"`
			Submit *bool  `json:"submit"`
		}
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		id, err := terminal.SessionID(r, "aux session")
		if err != nil {
			return nil, err
		}
		if !m.WriteTo(id, body.Text) {
			return nil, api.Conflict(fmt.Sprintf("aux session %d is not active", id))
		}
		if body.Submit == nil || *body.Submit {
			m.WriteTo(id, "\r")
		}
		return terminal.OK, nil
	}))
	mux.HandleFunc("POST /api/v2/aux-sessions/{id}/resize", api.Handle(func(r *http.Request) (any, error) {
		var body struct{ Cols, Rows int }
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		id, err := terminal.SessionID(r, "aux session")
		if err != nil {
			return nil, err
		}
		if !m.ResizeTo(id, body.Cols, body.Rows) {
			return nil, api.Conflict(fmt.Sprintf("aux session %d is not active", id))
		}
		return terminal.OK, nil
	}))
	mux.HandleFunc("POST /api/v2/aux-sessions/{id}/resume", api.Handle(func(r *http.Request) (any, error) {
		id, err := terminal.SessionID(r, "aux session")
		if err != nil {
			return nil, err
		}
		if _, err := m.view(id); err != nil {
			return nil, err
		}
		if _, err := m.Resume(id); err != nil {
			return nil, api.Invalid(err.Error(), nil)
		}
		return m.view(id)
	}))
	mux.HandleFunc("POST /api/v2/aux-sessions/{id}/stop", api.Handle(func(r *http.Request) (any, error) {
		id, err := terminal.SessionID(r, "aux session")
		if err != nil {
			return nil, err
		}
		if _, err := m.view(id); err != nil {
			return nil, err
		}
		m.Stop(id)
		return terminal.OK, nil
	}))
	mux.HandleFunc("POST /api/v2/aux-sessions/{id}/uploads", api.Handle(func(r *http.Request) (any, error) {
		id, err := terminal.SessionID(r, "aux session")
		if err != nil {
			return nil, err
		}
		cwd, host := m.Cwd(id)
		if cwd == "" {
			return nil, api.Conflict(fmt.Sprintf("aux session %d is not active", id))
		}
		return terminal.SaveUploads(cwd, r, host)
	}))
}

// RegisterHooks mounts POST /api/aux-hooks/{event}, the aux panes' and chats' hook sink (chats nil:
// ?chat= hooks are dropped). Separate from Register so exactly one subsystem mounts it.
func (m *Manager) RegisterHooks(mux *http.ServeMux, chats HookTargets) {
	mux.HandleFunc("POST /api/aux-hooks/{event}", func(w http.ResponseWriter, r *http.Request) {
		m.hook(r, chats)
		api.WriteJSON(w, http.StatusOK, terminal.OK)
	})
}

// HookTargets is the chat side of the hook sink (?chat=N); nil skips chat hooks.
type HookTargets interface {
	SetClaudeSessionID(id int64, uuid string)
	SetLastPrompt(id int64, text string)
	ClearLastPrompt(id int64)
}

var numericID = regexp.MustCompile(`^\d+$`)

// hook is POST /api/aux-hooks/{event}: an aux pane's activity dot and last prompt (?aux=N), a chat's
// last prompt (?chat=N), and either's live Claude session id. Always answers {ok:true}.
func (m *Manager) hook(r *http.Request, chats HookTargets) {
	event := r.PathValue("event")
	b, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(b, &body)
	field := func(k string) string { s, _ := body[k].(string); return s }
	cleared := event == "SessionStart" && field("source") == "clear"
	sessionID := field("session_id")
	if sessionID == "" {
		sessionID = field("conversationId") // agy's raw payload: an agent chat's hook posts it as agy sent it (hooks.Agy)
	}
	prompt := func() string {
		p := field("prompt")
		if t := strings.TrimSpace(p); tasks.IsHarnessNotification(t) {
			return ""
		}
		return p
	}
	q := r.URL.Query()
	// pi and Codex have no Langfuse hook of their own (Claude's runs in its --settings): the host sends
	// their panes' finished turns, as the sink does a task run's. Their hook URL names them (harness=).
	if harness := q.Get("harness"); event == "Stop" && (harness == "pi" || harness == "codex") && m.d.TraceTurns != nil {
		var taskID int64
		if v := q.Get("aux"); numericID.MatchString(v) {
			if row, _ := m.GetRow(parseID(v)); row != nil {
				taskID = row.TaskID
			}
		}
		go m.d.TraceTurns(hooks.Trace{Backend: harness, SessionID: sessionID, TranscriptPath: field("transcript_path"),
			Cwd: field("cwd"), TaskID: taskID})
	}
	if v := q.Get("chat"); numericID.MatchString(v) {
		if chats != nil {
			id := parseID(v)
			chats.SetClaudeSessionID(id, sessionID)
			if cleared {
				chats.ClearLastPrompt(id)
			} else {
				chats.SetLastPrompt(id, prompt())
			}
		}
		return
	}
	v := q.Get("aux")
	if !numericID.MatchString(v) {
		return
	}
	id := parseID(v)
	m.SetClaudeSessionID(id, sessionID)
	if event == "SessionStart" {
		if cleared {
			m.ClearLastPrompt(id)
		}
		return
	}
	if event == "UserPromptSubmit" {
		m.SetLastPrompt(id, prompt())
	}
	activity := "working" // UserPromptSubmit, PostToolUse
	switch event {
	case "Stop":
		activity = "idle"
	case "PreToolUse", "Notification":
		activity = "needs_input"
	}
	m.SetActivity(id, activity)
}

func parseID(s string) int64 {
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}
