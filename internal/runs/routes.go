package runs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/git"
	"github.com/Ppvnx/StackBoard_Server/internal/repos"
	"github.com/Ppvnx/StackBoard_Server/internal/worktrees"
)

// Sessions is the PTY layer as the run routes use it — internal/pty's Manager behind a host adapter.
// A run is LIVE when the PTY layer holds it, whatever its row says.
type Sessions interface {
	Alive(runID int64) bool    // ptyManager.isRunning
	Stopping(runID int64) bool // a stop is in flight
	Cwd(runID int64) string    // "" when no PTY is bound
	RemoteHost(runID int64) string
	LiveRunIDForTask(taskID int64) (int64, bool)
	LiveRunIDs() []int64
	// Start spawns the task's session (ptyManager.start) and returns the run it created.
	Start(taskID int64, o StartOpts) (int64, error)
	// Kill SIGTERMs (hard: SIGKILL) the PTY; silent = a requested stop, no crash notification.
	// false: no live PTY.
	Kill(runID int64, hard, silent bool) bool
	// Restart respawns the PTY resuming the conversation; ok false: no live PTY.
	Restart(runID int64) (newRunID int64, ok bool, err error)
	Write(runID int64, data string, fromUser bool) bool
	// WriteAndSubmit types text and presses Enter once the TUI echoed it (so the Enter cannot
	// coalesce into the same read and land as a literal newline).
	WriteAndSubmit(runID int64, text string) bool
	Resize(runID int64, cols, rows int) bool
	// Buffer is ensureSeeded + getBufferState: the replay buffer, a dead session's retained one, or an
	// empty default for an id the PTY layer never saw.
	Buffer(runID int64) Buffer
}

// StartOpts are ptyManager.start's options for a manual start.
type StartOpts struct {
	ResumeTitle string // resume this conversation (--resume)
	AutoTitle   string // first start: name the session this
	Role        string
}

// Buffer is ptyManager.getBufferState — the legacy route ships it as-is.
type Buffer struct {
	Data              string  `json:"data"`
	Offset            int64   `json:"offset"`
	Running           bool    `json:"running"`
	InputLocked       bool    `json:"inputLocked"`
	LockReason        string  `json:"lockReason"`
	Cols              int     `json:"cols"`
	Rows              int     `json:"rows"`
	BottomPaddingRows float64 `json:"bottomPaddingRows"`
	ScrollSensitivity float64 `json:"scrollSensitivity"`
	Fullscreen        bool    `json:"fullscreen"`
}

// DroppedFile is one uploaded file headed for a remote session.
type DroppedFile struct {
	Name string
	Data []byte
}

// Deps is everything the run routes reach outside this package. Required: Runs, Worktrees, Sessions.
type Deps struct {
	Runs      *Store
	Worktrees *worktrees.Service
	Sessions  Sessions
	// MoveTask is lib/tasks moveTask followed by the Jira mirror (onColumnChange, fire-and-forget).
	MoveTask func(taskID int64, column string) error
	// Kickoff queues prompt on the task and delivers it now (enqueueMessage + deliverKickoffNow).
	Kickoff func(taskID, runID int64, prompt string)
	// RestartFor is the spawn-settings drift of a live run (lib/spawn_settings restartFor). nil: none.
	RestartFor func(spawnSettings *string) []string
	// CompactAndRestart is launcher_swap's compact mode: wait idle, /compact, restart.
	CompactAndRestart func(runID int64)
	// RenderText replays a raw stream through a headless terminal (legacy ?format=text). nil: raw.
	RenderText func(data string, cols, rows int) (string, error)
	// PushDroppedFiles ships uploads to a remote session's cwd (lib/remote_runtime). nil: refused.
	PushDroppedFiles func(host, cwd string, files []DroppedFile) ([]string, error)
	// ManagerVoided is lib/manager_preempt isVoidedManagerRequest; checked before any write.
	ManagerVoided func(r *http.Request) bool
	// ManagerActed marks a Manager's turn handled (managerSession.markActed).
	ManagerActed func(managerID int64)
	// AdoptModel is launcher_swap maybeAdoptModelLauncher (legacy /api/runs/model).
	AdoptModel func(runID int64, modelID, modelName string)
	// Invalidate is lib/tasks invalidateTaskCache (after the auto_resume_suppressed write); nil emits
	// stats.dirty alone.
	Invalidate func()
	// NudgeRunMeta pushes run.meta_changed so viewers refetch (cache_expiry nudgeRunMeta). nil: the bus
	// event is emitted directly.
	NudgeRunMeta func(runID, taskID int64)
}

// Service is the run routes' behaviour, exported for the routes that address the same acts through a
// task (POST /api/v2/tasks/{id}/start).
type Service struct{ d Deps }

func New(d Deps) *Service { return &Service{d} }

// Register mounts /api/v2/runs* and the retained legacy /api/runs/* machine routes.
func Register(mux *http.ServeMux, s *Service) {
	mux.HandleFunc("GET /api/v2/runs", api.Handle(s.list))
	mux.HandleFunc("POST /api/v2/runs", api.Handle(s.start))
	mux.HandleFunc("POST /api/v2/runs/restart-all", api.Handle(s.restartAll))
	mux.HandleFunc("GET /api/v2/runs/{id}", api.Handle(s.get))
	mux.HandleFunc("GET /api/v2/runs/{id}/buffer", api.Handle(s.buffer))
	mux.HandleFunc("GET /api/v2/runs/{id}/question", api.Handle(s.question))
	mux.HandleFunc("POST /api/v2/runs/{id}/feedback", api.Handle(s.feedback))
	mux.HandleFunc("POST /api/v2/runs/{id}/resize", api.Handle(s.resize))
	mux.HandleFunc("POST /api/v2/runs/{id}/stop", api.Handle(s.stop))
	mux.HandleFunc("POST /api/v2/runs/{id}/restart", api.Handle(s.restart))
	mux.HandleFunc("POST /api/v2/runs/{id}/launcher-swap", api.Handle(s.launcherSwap))
	mux.HandleFunc("POST /api/v2/runs/{id}/uploads", api.Handle(s.uploads))
	registerLegacy(mux, s)
}

// ── presenting ───────────────────────────────────────────────────────────────

type wireSession struct {
	Cwd        *string `json:"cwd"`
	RemoteHost *string `json:"remote_host"`
	Launcher   *string `json:"launcher"`
	Stopping   bool    `json:"stopping"`
}

// WireRun is runs.runSchema: the row's declared fields only, timestamps in epoch MILLISECONDS.
type WireRun struct {
	ID              int64        `json:"id"`
	TaskID          int64        `json:"task_id"`
	Status          string       `json:"status"`
	Role            *string      `json:"role"`
	StartedAt       int64        `json:"started_at"`
	EndedAt         *int64       `json:"ended_at"`
	ExitReason      *string      `json:"exit_reason"`
	CostUSD         *float64     `json:"cost_usd"`
	DurationMS      *int64       `json:"duration_ms"`
	LastActivityAt  *int64       `json:"last_activity_at"`
	ContextTokens   *int64       `json:"context_tokens"`
	CompactedAt     *int64       `json:"compacted_at"`
	ClearedAt       *int64       `json:"cleared_at"`
	ClaudeSessionID *string      `json:"claude_session_id"`
	SessionIDShared bool         `json:"session_id_shared"`
	RestartFor      []string     `json:"restart_for"`
	Session         *wireSession `json:"session"`
}

func ms(s *int64) *int64 {
	if s == nil {
		return nil
	}
	v := *s * 1000
	return &v
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// Present is presentRun. live is LiveSessions(), read once per response.
func (s *Service) Present(r Run, live []LiveSession) (WireRun, error) {
	w := WireRun{
		ID: r.ID, TaskID: r.TaskID, Status: r.Status, Role: r.Role, StartedAt: r.StartedAt * 1000,
		EndedAt: ms(r.EndedAt), ExitReason: r.ExitReason, CostUSD: r.CostUSD, DurationMS: r.DurationMS,
		LastActivityAt: ms(r.LastActivityAt), ContextTokens: r.ContextTokens, CompactedAt: ms(r.CompactedAt),
		ClearedAt: ms(r.ClearedAt), ClaudeSessionID: r.ClaudeSessionID, SessionIDShared: SessionShared(live, r),
		RestartFor: []string{},
	}
	ps := s.d.Sessions
	if !ps.Alive(r.ID) {
		return w, nil
	}
	if s.d.RestartFor != nil {
		if rf := s.d.RestartFor(r.SpawnSettings); rf != nil {
			w.RestartFor = rf
		}
	}
	var launcher sql.NullString
	if err := s.d.Runs.DB.QueryRow("SELECT last_launched_with FROM task WHERE id = ?", r.TaskID).Scan(&launcher); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return w, err
	}
	w.Session = &wireSession{Cwd: nonEmpty(ps.Cwd(r.ID)), RemoteHost: nonEmpty(ps.RemoteHost(r.ID)), Stopping: ps.Stopping(r.ID)}
	if launcher.Valid {
		w.Session.Launcher = &launcher.String
	}
	return w, nil
}

func (s *Service) presentOne(r Run) (any, error) {
	live, err := s.d.Runs.LiveSessions()
	if err != nil {
		return nil, err
	}
	return s.Present(r, live)
}

// ── reads ────────────────────────────────────────────────────────────────────

type detail struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

func badQuery(path, msg string) error {
	return api.Invalid("bad query parameters", []detail{{path, msg}})
}

// list is GET /api/v2/runs: newest first, filtered, paged by id cursor.
func (s *Service) list(r *http.Request) (any, error) {
	q := r.URL.Query()
	last := func(k string) (string, bool) {
		v, ok := q[k]
		if !ok || len(v) == 0 {
			return "", false
		}
		return v[len(v)-1], true // Object.fromEntries keeps the last
	}
	posInt := func(k string) (int64, error) {
		raw, ok := last(k)
		if !ok {
			return 0, nil
		}
		n, isInt := repos.JSInt(raw)
		if !isInt || n <= 0 {
			return 0, badQuery(k, "expected a positive integer")
		}
		return n, nil
	}
	o := ListOpts{Limit: 100}
	var err error
	if o.TaskID, err = posInt("task_id"); err != nil {
		return nil, err
	}
	if o.BeforeID, err = posInt("cursor"); err != nil {
		return nil, err
	}
	if raw, ok := last("status"); ok {
		if !slices.Contains(Statuses, raw) {
			return nil, badQuery("status", "Invalid option: expected one of "+strings.Join(Statuses, "|"))
		}
		o.Status = raw
	}
	if raw, ok := last("limit"); ok {
		n, isInt := repos.JSInt(raw)
		if !isInt || n < 1 || n > 500 {
			return nil, badQuery("limit", "expected an integer between 1 and 500")
		}
		o.Limit = int(n)
	}
	if raw, ok := last("role"); ok {
		if raw == "" {
			return nil, badQuery("role", "Too small: expected string to have >=1 characters")
		}
		if raw != "any" && !slices.Contains(Roles, raw) {
			return nil, badQuery("", "Invalid option: expected one of "+strings.Join(Roles, "|"))
		}
		o.Role = raw
	}
	limit := o.Limit
	o.Limit = limit + 1 // the extra row is how a next page is known
	rows, err := s.d.Runs.List(o)
	if err != nil {
		return nil, err
	}
	var next *string
	if len(rows) > limit {
		rows = rows[:limit]
		c := fmt.Sprint(rows[len(rows)-1].ID)
		next = &c
	}
	live, err := s.d.Runs.LiveSessions()
	if err != nil {
		return nil, err
	}
	items := make([]WireRun, 0, len(rows))
	for _, row := range rows {
		w, err := s.Present(row, live)
		if err != nil {
			return nil, err
		}
		items = append(items, w)
	}
	return map[string]any{"items": items, "next_cursor": next}, nil
}

// runIDOf is a positive integer run id, else 400 `bad run id: <raw>`.
func runIDOf(raw string) (int64, error) {
	n, ok := repos.JSInt(raw)
	if !ok || n <= 0 {
		return 0, api.Invalid("bad run id: "+raw, nil)
	}
	return n, nil
}

func (s *Service) requireRun(raw string) (*Run, error) {
	id, err := runIDOf(raw)
	if err != nil {
		return nil, err
	}
	run, err := s.d.Runs.Get(id)
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, api.NotFound(fmt.Sprintf("run %d", id))
	}
	return run, nil
}

func (s *Service) get(r *http.Request) (any, error) {
	run, err := s.requireRun(r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	return s.presentOne(*run)
}

// buffer is the one-shot replay. The id is NOT resolved against the row: the PTY layer retains a dead
// session's buffer, and an unknown id answers an empty one.
func (s *Service) buffer(r *http.Request) (any, error) {
	id, err := runIDOf(r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	b := s.d.Sessions.Buffer(id)
	return map[string]any{
		"data": b.Data, "offset": b.Offset, "running": b.Running, "input_locked": b.InputLocked,
		"cols": b.Cols, "rows": b.Rows, "fullscreen": b.Fullscreen,
	}, nil
}

// question is the AskUserQuestion the agent is blocked on, passed through loosely; corrupt JSON is "no
// question", not a 500.
func (s *Service) question(r *http.Request) (any, error) {
	run, err := s.requireRun(r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	var q any
	if run.PendingQuestion != nil && *run.PendingQuestion != "" {
		if json.Unmarshal([]byte(*run.PendingQuestion), &q) != nil {
			q = nil
		}
	}
	return map[string]any{"question": q}, nil
}

// ── writes ───────────────────────────────────────────────────────────────────

var ok = map[string]bool{"ok": true}

func (s *Service) feedback(r *http.Request) (any, error) {
	id, err := runIDOf(r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	var body struct {
		Text   string `json:"text"`
		Submit *bool  `json:"submit"`
	}
	if err := api.ReadJSON(r, &body); err != nil {
		return nil, err
	}
	if s.d.Sessions.Stopping(id) {
		return nil, api.Conflict(fmt.Sprintf("run %d is stopping", id))
	}
	var sent bool
	if body.Submit == nil || *body.Submit {
		sent = s.d.Sessions.WriteAndSubmit(id, body.Text)
	} else {
		sent = s.d.Sessions.Write(id, body.Text, true)
	}
	if !sent {
		return nil, api.Conflict(fmt.Sprintf("run %d has no live session", id))
	}
	return ok, nil
}

// resize is a plain resize (no multi-viewer size lease — that is the WebSocket's resize frame).
func (s *Service) resize(r *http.Request) (any, error) {
	id, err := runIDOf(r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	var body struct{ Cols, Rows int }
	if err := api.ReadJSON(r, &body); err != nil {
		return nil, err
	}
	if !s.d.Sessions.Resize(id, body.Cols, body.Rows) {
		return nil, api.Conflict(fmt.Sprintf("run %d has no live session", id))
	}
	return ok, nil
}

// stop PARKS the session first (auto_resume_suppressed), then stops it silently. The row flips to
// killed on the PTY's exit, not here.
func (s *Service) stop(r *http.Request) (any, error) {
	run, err := s.requireRun(r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	var body struct {
		Hard bool `json:"hard"`
	}
	if err := api.ReadJSON(r, &body); err != nil {
		return nil, err
	}
	if err := s.setAutoResumeSuppressed(run.TaskID, true); err != nil {
		return nil, err
	}
	if !s.d.Sessions.Kill(run.ID, body.Hard, true) {
		return nil, api.Conflict(fmt.Sprintf("run %d has no live session", run.ID))
	}
	return ok, nil
}

// restart resumes the conversation in a NEW run and un-parks the session.
func (s *Service) restart(r *http.Request) (any, error) {
	id, err := runIDOf(r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	newID, live, err := s.d.Sessions.Restart(id)
	if err != nil {
		return nil, err
	}
	if !live {
		return nil, api.NotFound(fmt.Sprintf("a live session for run %d", id))
	}
	run, err := s.d.Runs.Get(newID)
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, api.NotFound(fmt.Sprintf("run %d", newID))
	}
	if err := s.setAutoResumeSuppressed(run.TaskID, false); err != nil {
		return nil, err
	}
	return s.presentOne(*run)
}

// launcherSwap moves a LIVE session onto the launcher the task now points at, fire-and-forget: stop
// restarts now; compact waits idle, /compact, then restarts.
func (s *Service) launcherSwap(r *http.Request) (any, error) {
	id, err := runIDOf(r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	var body struct {
		Mode string `json:"mode"`
	}
	if err := api.ReadJSON(r, &body); err != nil {
		return nil, err
	}
	if body.Mode == "" {
		body.Mode = "stop"
	}
	if !s.d.Sessions.Alive(id) {
		return nil, api.NotFound(fmt.Sprintf("a live session for run %d", id))
	}
	if body.Mode == "stop" {
		go func() { _, _, _ = s.d.Sessions.Restart(id) }()
	} else if s.d.CompactAndRestart != nil {
		go s.d.CompactAndRestart(id)
	}
	return map[string]string{"mode": body.Mode}, nil
}

// restartAll restarts every live session IN PARALLEL (one PTY trapping SIGTERM must not wedge the
// batch); a failure is per entry, never the request's.
func (s *Service) restartAll(*http.Request) (any, error) {
	type item struct {
		RunID    int64   `json:"run_id"`
		NewRunID *int64  `json:"new_run_id"`
		Error    *string `json:"error"`
	}
	ids := s.d.Sessions.LiveRunIDs()
	items := make([]item, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			items[i] = item{RunID: id}
			newID, live, err := s.d.Sessions.Restart(id)
			switch {
			case err != nil:
				msg := err.Error()
				items[i].Error = &msg
			case live:
				items[i].NewRunID = &newID
			}
		}()
	}
	wg.Wait()
	return map[string]any{"items": items}, nil
}

func (s *Service) setAutoResumeSuppressed(taskID int64, on bool) error {
	if _, err := s.d.Runs.DB.Exec("UPDATE task SET auto_resume_suppressed = ? WHERE id = ?", on, taskID); err != nil {
		return err
	}
	if s.d.Invalidate != nil {
		s.d.Invalidate()
	} else {
		bus.Default.Emit(bus.StatsDirty, bus.Empty{})
	}
	return nil
}

// restorable are the columns that already imply an active session (pty RESTORABLE_COLUMNS): a start
// from one keeps the lane; a start from backlog/done means "pick this up" and moves to in_progress.
var restorable = []string{"in_progress", "awaiting_feedback", "in_review", "awaiting_user_action", "blocked", "in_testing", "pending_done"}

func (s *Service) start(r *http.Request) (any, error) {
	var body struct {
		TaskID      int64 `json:"task_id"`
		ResumeRunID int64 `json:"resume_run_id"`
	}
	if err := api.ReadJSON(r, &body); err != nil {
		return nil, err
	}
	var resume *int64
	if body.ResumeRunID != 0 {
		resume = &body.ResumeRunID
	}
	return s.StartSession(r.Context(), body.TaskID, resume, nil)
}

// StartSession is startSessionForTask — the MANUAL start (explicit: un-park, restore the lane, spawn),
// shared by POST /api/v2/runs and POST /api/v2/tasks/{id}/start (its signature is tasks.Hooks
// StartSession's). resumeRunID nil = none. A prompt is
// queued only after the spawn succeeded, so a refused start leaves nothing behind. Restart never
// auto-resumes: a resume here is always somebody's explicit request.
func (s *Service) StartSession(ctx context.Context, taskID int64, resumeRunID *int64, prompt *string) (any, error) {
	db := s.d.Runs.DB
	var t struct {
		column, key, title string
		session            sql.NullString
	}
	err := db.QueryRow("SELECT column_id, jira_key, title, claude_session_id FROM task WHERE id = ?", taskID).
		Scan(&t.column, &t.key, &t.title, &t.session)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, api.NotFound(fmt.Sprintf("task %d", taskID))
	}
	if err != nil {
		return nil, err
	}
	// The PTY layer is the source of truth: a live PTY can outlive a row a startup sweep killed…
	if live, ok := s.d.Sessions.LiveRunIDForTask(taskID); ok {
		if row, err := s.d.Runs.Get(live); err == nil && row != nil && row.Status != "running" && row.Status != "paused" {
			_ = s.d.Runs.Revive(live)
		}
		return nil, api.Conflict(fmt.Sprintf("task %d already has a live session (run %d)", taskID, live))
	}
	// …and a 'running' row with no PTY would lock the task out of ever starting again.
	if stale, err := s.d.Runs.Running(taskID); err != nil {
		return nil, err
	} else if stale != nil {
		reason := "stale-no-pty"
		if err := s.d.Runs.SetStatus(stale.ID, "killed", EndFields{ExitReason: &reason}); err != nil {
			return nil, err
		}
	}
	ws, err := s.d.Worktrees.ForTask(taskID)
	if err != nil {
		return nil, err
	}
	if len(ws) == 0 {
		return nil, api.Invalid("attach at least one repo before starting a session", nil)
	}
	if err := s.d.Worktrees.Provision(ctx, taskID); err != nil {
		return nil, err
	}
	if !slices.Contains(restorable, t.column) && s.d.MoveTask != nil {
		if err := s.d.MoveTask(taskID, "in_progress"); err != nil {
			return nil, err
		}
	}
	if err := s.setAutoResumeSuppressed(taskID, false); err != nil {
		return nil, err
	}
	var o StartOpts
	if resumeRunID != nil {
		prev, err := s.d.Runs.Get(*resumeRunID)
		if err != nil {
			return nil, err
		}
		if prev == nil || prev.TaskID != taskID {
			return nil, api.NotFound(fmt.Sprintf("run %d on task %d", *resumeRunID, taskID))
		}
		if prev.ClaudeSessionID == nil || *prev.ClaudeSessionID == "" {
			return nil, api.Invalid(fmt.Sprintf("run %d has no recorded transcript session — it predates per-run session tracking", *resumeRunID), nil)
		}
		o = StartOpts{ResumeTitle: *prev.ClaudeSessionID, Role: prev.RoleOr()}
	} else if t.session.Valid && t.session.String != "" {
		o = StartOpts{ResumeTitle: t.session.String}
	} else {
		// First start: name it `<key>-<slug>` so later starts can resume by that name.
		o = StartOpts{AutoTitle: git.Slugify(t.key + " " + t.title)}
	}
	runID, err := s.d.Sessions.Start(taskID, o)
	if err != nil {
		return nil, err
	}
	if prompt != nil && strings.TrimSpace(*prompt) != "" && s.d.Kickoff != nil {
		s.d.Kickoff(taskID, runID, *prompt)
	}
	run, err := s.d.Runs.Get(runID)
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, api.NotFound(fmt.Sprintf("run %d", runID))
	}
	return s.presentOne(*run)
}
