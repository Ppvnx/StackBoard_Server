// Package sessionmsg lets one agent session message another task's session — any harness to any
// harness — behind the same approval as every outward send. It mirrors Claude Code's own SendMessage /
// ListAgents: a message is plain text, the recipient decides whether and how to answer, and an answer
// is just another message back. There is no reply flag and no thread.
//
//   - list_sessions (Peers) and read_session (Read) are what a sender reads to decide WHEN and WHAT:
//     every live session, then one task's context exactly as BBot Triage reads it (taskctx).
//   - message_session (Enqueue) parks a session_message row. Nothing reaches the recipient until the
//     user approves it in Focus, whose pane shows both sessions side by side.
//   - Approve delivers through the scheduled-send path (Deliver = autostart Wake): onto the
//     recipient's message queue, sent once that session is idle, its session resumed when none runs.
package sessionmsg

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/outbound"
	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/taskctx"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// Kind is the outbound kind its rows carry.
const Kind = "session_message"

// Service is the buffer and its reads.
type Service struct {
	DB      *sql.DB
	Bus     *bus.Bus
	Tasks   *tasks.Service
	Runs    *runs.Store
	Context taskctx.Deps
	// Working is the run ids mid-turn right now (tasks.Service.WorkingRunIDs); nil: every run reads idle.
	Working func() []int64
	// Deliver queues prompt on taskID's session, resuming one when none runs (autostart Wake). nil, or
	// false: the approved row is `failed` — never `sent` for a message nobody received.
	Deliver func(ctx context.Context, taskID int64, prompt string) bool
}

// Row is one session_message row; times are unix SECONDS.
type Row struct {
	ID, TaskID, ToTaskID int64
	Body, Status         string
	Error                *string
	CreatedAt            int64
}

func (s *Service) bus() *bus.Bus {
	if s.Bus != nil {
		return s.Bus
	}
	return bus.Default
}

func (s *Service) emit() {
	var n int64
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM session_message WHERE status = 'pending'`).Scan(&n)
	s.bus().Emit(bus.SessionMessageQueueChanged, bus.Pending{Pending: n})
}

// Get is one row; nil when there is none.
func (s *Service) Get(id int64) (*Row, error) {
	var r Row
	err := s.DB.QueryRow(`SELECT id, task_id, to_task_id, body, status, error, created_at FROM session_message WHERE id = ?`, id).
		Scan(&r.ID, &r.TaskID, &r.ToTaskID, &r.Body, &r.Status, &r.Error, &r.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// Wire is the row as outboundItemSchema; target reads as the outbound union's arm does.
func (s *Service) Wire(r Row) outbound.Wire {
	from, to := r.TaskID, r.ToTaskID
	target := fmt.Sprintf("#%d", to)
	var title string
	if s.DB.QueryRow(`SELECT title FROM task WHERE id = ?`, to).Scan(&title) == nil {
		target += " " + title
	}
	return outbound.Row{Kind: Kind, ID: r.ID, TaskID: &from, Action: "message", Target: target, Body: r.Body,
		Status: r.Status, Error: r.Error, CreatedAt: r.CreatedAt, ToTaskID: &to}.Present()
}

// Enqueue parks from's message to task to for the user.
func (s *Service) Enqueue(ctx context.Context, from *tasks.Task, to int64, body string) (Row, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return Row{}, api.Invalid("the message is empty", nil)
	}
	if to == from.ID {
		return Row{}, api.Invalid(fmt.Sprintf("task %d is this session's own task — message another one", to), nil)
	}
	if t, err := s.Tasks.Get(ctx, to); err != nil {
		return Row{}, err
	} else if t == nil {
		return Row{}, api.NotFound(fmt.Sprintf("task %d", to))
	}
	res, err := s.DB.Exec(`INSERT INTO session_message (task_id, to_task_id, body) VALUES (?, ?, ?)`, from.ID, to, body)
	if err != nil {
		return Row{}, err
	}
	id, _ := res.LastInsertId()
	s.emit()
	r, err := s.Get(id)
	if err != nil || r == nil {
		return Row{}, fmt.Errorf("session message %d vanished: %v", id, err)
	}
	return *r, nil
}

// Approve claims a pending row and delivers it; a row the user or the sender decided first is a 409.
func (s *Service) Approve(ctx context.Context, id int64) (Row, error) {
	r, err := s.decidable(id)
	if err != nil {
		return Row{}, err
	}
	res, err := s.DB.Exec(`UPDATE session_message SET status = 'sent' WHERE id = ? AND status = 'pending'`, id)
	if err != nil {
		return Row{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return Row{}, api.Conflict(fmt.Sprintf("session message %d is no longer pending", id))
	}
	if s.Deliver == nil || !s.Deliver(context.WithoutCancel(ctx), r.ToTaskID, s.envelope(ctx, *r)) {
		msg := fmt.Sprintf("task %d's session could not be started or reached", r.ToTaskID)
		if _, err := s.DB.Exec(`UPDATE session_message SET status = 'failed', error = ? WHERE id = ?`, msg, id); err != nil {
			return Row{}, err
		}
	}
	s.emit()
	return s.reread(id)
}

// Cancel moves a pending row to cancelled; false on any other (outbound.Cancellers.Session).
func (s *Service) Cancel(id int64) bool {
	res, err := s.DB.Exec(`UPDATE session_message SET status = 'cancelled' WHERE id = ? AND status = 'pending'`, id)
	if err != nil {
		return false
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false
	}
	s.emit()
	return true
}

func (s *Service) decidable(id int64) (*Row, error) {
	r, err := s.Get(id)
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, api.NotFound(fmt.Sprintf("session message %d", id))
	}
	if r.Status != "pending" {
		return nil, api.Conflict(fmt.Sprintf("session message %d is already %s", id, r.Status))
	}
	return r, nil
}

func (s *Service) reread(id int64) (Row, error) {
	r, err := s.Get(id)
	if err != nil || r == nil {
		return Row{}, fmt.Errorf("session message %d vanished: %v", id, err)
	}
	return *r, nil
}

// envelope is what the recipient reads: who wrote, that the user let it through but did not write it,
// and how to answer — Claude Code's <cross-session-message> framing, for every harness.
func (s *Service) envelope(ctx context.Context, r Row) string {
	title, harness := fmt.Sprintf("task %d", r.TaskID), "agent"
	if t, err := s.Tasks.Get(ctx, r.TaskID); err == nil && t != nil {
		title = t.Title
		if h := harnessOf(t); h != nil {
			harness = *h
		}
	}
	return fmt.Sprintf("A message from another StackBoard session — task #%d %q (%s). Your user approved sending it; "+
		"it is not your user's own words.\n<stackboard-message from=\"%d\">\n%s\n</stackboard-message>\n"+
		"Finish what you are doing, then decide whether and how to respond. To reply, call the stackboard MCP tool "+
		"message_session with to=%d.", r.TaskID, title, harness, r.TaskID, r.Body, r.TaskID)
}

func harnessOf(t *tasks.Task) *string {
	if t.LastLaunchedWith != nil && *t.LastLaunchedWith != "" {
		return t.LastLaunchedWith
	}
	if t.LauncherName != nil && *t.LauncherName != "" {
		return t.LauncherName
	}
	return nil
}

// Peer is one live session, as list_sessions shows it (sessionPeerSchema).
type Peer struct {
	TaskID     int64   `json:"task_id"`
	RunID      int64   `json:"run_id"`
	Key        string  `json:"key"`
	Title      string  `json:"title"`
	Column     string  `json:"column"`
	Harness    *string `json:"harness"`
	Working    bool    `json:"working"`
	LastPrompt *string `json:"last_prompt"`
}

// Peers is every task with a live session but except's, newest run first.
func (s *Service) Peers(except int64) ([]Peer, error) {
	rows, err := s.DB.Query(`SELECT MAX(r.id), t.id, t.jira_key, t.title, t.column_id,
         COALESCE(NULLIF(t.last_launched_with, ''), NULLIF(t.launcher_name, '')), t.last_user_prompt
       FROM agent_run r JOIN task t ON t.id = r.task_id
      WHERE r.status IN ('running', 'paused') AND t.id != ?
      GROUP BY t.id ORDER BY MAX(r.id) DESC`, except)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	working := map[int64]bool{}
	if s.Working != nil {
		for _, id := range s.Working() {
			working[id] = true
		}
	}
	out := []Peer{}
	for rows.Next() {
		var p Peer
		if err := rows.Scan(&p.RunID, &p.TaskID, &p.Key, &p.Title, &p.Column, &p.Harness, &p.LastPrompt); err != nil {
			return nil, err
		}
		p.Working = working[p.RunID]
		out = append(out, p)
	}
	return out, rows.Err()
}

// Read is one task's context as BBot Triage reads a task row: summary, description, scratchpad, the
// live transcript's tail and any pending question.
func (s *Service) Read(ctx context.Context, taskID int64) (string, error) {
	if t, err := s.Tasks.Get(ctx, taskID); err != nil {
		return "", err
	} else if t == nil {
		return "", api.NotFound(fmt.Sprintf("task %d", taskID))
	}
	c, err := taskctx.Build(ctx, s.Context, taskctx.Notification{TaskID: &taskID},
		tasks.ContextCaps{TranscriptTailChars: 6000, DescriptionMaxChars: 2000, ScratchpadMaxChars: 1500})
	if err != nil {
		return "", err
	}
	var parts []string
	for _, p := range c.Pairs() {
		if strings.TrimSpace(p[1]) != "" {
			parts = append(parts, p[1])
		}
	}
	return strings.Join(parts, "\n\n"), nil
}

// Register mounts the agent's three doors (`?run=` names the caller, as on every agent route) and the
// user's approve / cancel.
func Register(mux *http.ServeMux, s *Service) {
	caller := func(r *http.Request, cwd string) (*tasks.Task, error) {
		t, _, err := outbound.ResolveCaller(r.Context(), r, s.Tasks, s.Runs, cwd)
		if err != nil {
			return nil, err
		}
		if t == nil {
			return nil, outbound.ErrNoCaller
		}
		return t, nil
	}
	mux.HandleFunc("GET /api/v2/session-messages/peers", api.Handle(func(r *http.Request) (any, error) {
		var except int64
		if t, err := caller(r, r.URL.Query().Get("cwd")); err == nil {
			except = t.ID
		}
		peers, err := s.Peers(except)
		if err != nil {
			return nil, err
		}
		return api.Items(peers), nil
	}))
	mux.HandleFunc("GET /api/v2/session-messages/peers/{id}", api.Handle(func(r *http.Request) (any, error) {
		id, err := api.PathID(r, "id", "task")
		if err != nil {
			return nil, err
		}
		text, err := s.Read(r.Context(), id)
		if err != nil {
			return nil, err
		}
		return map[string]any{"task_id": id, "context": text}, nil
	}))
	mux.HandleFunc("POST /api/v2/session-messages", api.Handle(func(r *http.Request) (any, error) {
		var body struct {
			To      int64  `json:"to"`
			Message string `json:"message"`
			Cwd     string `json:"cwd"`
		}
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		from, err := caller(r, body.Cwd)
		if err != nil {
			return nil, err
		}
		row, err := s.Enqueue(r.Context(), from, body.To, body.Message)
		if err != nil {
			return nil, err
		}
		return s.Wire(row), nil
	}))
	mux.HandleFunc("POST /api/v2/session-messages/{id}/approve", api.Handle(func(r *http.Request) (any, error) {
		id, err := api.PathID(r, "id", "session message")
		if err != nil {
			return nil, err
		}
		row, err := s.Approve(r.Context(), id)
		if err != nil {
			return nil, err
		}
		return s.Wire(row), nil
	}))
	mux.HandleFunc("POST /api/v2/session-messages/{id}/cancel", api.Handle(func(r *http.Request) (any, error) {
		id, err := api.PathID(r, "id", "session message")
		if err != nil {
			return nil, err
		}
		if _, err := s.decidable(id); err != nil {
			return nil, err
		}
		if !s.Cancel(id) {
			return nil, api.Conflict(fmt.Sprintf("session message %d is no longer pending", id))
		}
		row, err := s.reread(id)
		if err != nil {
			return nil, err
		}
		return s.Wire(row), nil
	}))
}
