// Package runs is the agent_run row store (lib/runs.ts) — one row per spawned session: creation with
// role inheritance and carried-forward activity, status transitions, the hook-stamped markers — and
// the /api/v2/runs + legacy /api/runs/* routes (routes.go, legacy.go).
//
// The PTY layer is the source of truth for whether a run is LIVE; this package reaches it only through
// the Sessions interface (routes.go), which the host wires to internal/pty.
package runs

import (
	"database/sql"
	"errors"
	"math"
	"slices"
	"strings"
	"time"
)

// Roles is every RunRole (runs.runRole), in schema order.
var Roles = []string{
	"discovery", "reviewer", "designer", "planner", "worker", "pr_reviewer", "verifier", "auditor",
	"researcher", "keeper", "meeting", "pr_review", "slack_reply", "email_reply",
}

// transientRoles are single-pass visitors (PRD review rounds, planner, PR reviewer, verifier, auditor)
// that must never become the task's resume pointer, nor a role a later spawn inherits.
var transientRoles = []string{"reviewer", "designer", "planner", "pr_reviewer", "verifier", "auditor"}

// standingRoles are the service agents that are each the canonical session of their OWN task; the
// PTY layer re-stamps the role on a start that names none.
var standingRoles = []string{"keeper", "meeting", "pr_review", "slack_reply", "email_reply"}

func IsTransientRole(role string) bool { return role != "" && slices.Contains(transientRoles, role) }
func IsStandingRole(role string) bool  { return role != "" && slices.Contains(standingRoles, role) }

// Statuses is every run status.
var Statuses = []string{"running", "paused", "completed", "failed", "killed"}

// Run is one agent_run row. Timestamps are unix SECONDS, as stored.
type Run struct {
	ID                 int64
	TaskID             int64
	Status             string
	StartedAt          int64
	EndedAt            *int64
	ExitReason         *string
	CostUSD            *float64
	DurationMS         *int64
	LastActivityAt     *int64
	ContextTokens      *int64
	CompactedAt        *int64
	ClearedAt          *int64
	BgTaskAt           *int64
	BgWaitSince        *int64
	TokenSavingActedAt *int64
	AutoCompactAt      *int64
	InjectedPendingAt  *int64
	PendingQuestion    *string
	QueuedCompactAt    *int64
	CacheTTL           *string
	Role               *string
	ClaudeSessionID    *string
	SpawnSettings      *string
}

// RoleOr is the role, or "" when none.
func (r Run) RoleOr() string {
	if r.Role == nil {
		return ""
	}
	return *r.Role
}

const runCols = `id, task_id, status, started_at, ended_at, exit_reason, cost_usd, duration_ms, last_activity_at,
  context_tokens, compacted_at, cleared_at, bg_task_at, bg_wait_since, token_saving_acted_at, auto_compact_at,
  injected_pending_at, pending_question, queued_compact_at, cache_ttl, role, claude_session_id, spawn_settings`

type scanner interface{ Scan(dest ...any) error }

func scanRun(sc scanner) (Run, error) {
	var r Run
	err := sc.Scan(&r.ID, &r.TaskID, &r.Status, &r.StartedAt, &r.EndedAt, &r.ExitReason, &r.CostUSD, &r.DurationMS,
		&r.LastActivityAt, &r.ContextTokens, &r.CompactedAt, &r.ClearedAt, &r.BgTaskAt, &r.BgWaitSince,
		&r.TokenSavingActedAt, &r.AutoCompactAt, &r.InjectedPendingAt, &r.PendingQuestion, &r.QueuedCompactAt,
		&r.CacheTTL, &r.Role, &r.ClaudeSessionID, &r.SpawnSettings)
	return r, err
}

func scanRuns(rows *sql.Rows, err error) ([]Run, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Run{}
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Store reads and writes agent_run.
type Store struct {
	DB *sql.DB
	// OnEnded runs after a run reaches a terminal status: the session took its background work with it
	// and no Stop follows an exit, so agent-driver settles the task's background tasks and subagents
	// (reconcileBackgroundTasks(task, []), settleSubagents(task)). nil: nothing to settle.
	OnEnded func(taskID int64)
}

func (s *Store) one(q string, args ...any) (*Run, error) {
	r, err := scanRun(s.DB.QueryRow(q, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// Get is one run; nil when there is none.
func (s *Store) Get(id int64) (*Run, error) {
	return s.one("SELECT "+runCols+" FROM agent_run WHERE id = ?", id)
}

// CreateOpts are createRun's options.
type CreateOpts struct {
	ResumesConversation bool
	Role                string // "" = inherit the task's latest non-transient role
	SpawnSettings       string // "" = NULL
}

// Create inserts a 'running' row. A resume inherits the prior run's last_activity_at (spawning writes
// no prompt cache, so the expiry warning must survive the restart) and cleared_at (a resumed /clear'd
// conversation is still empty); a fresh start begins with NULL activity. A role-less spawn inherits
// the latest NON-transient role, so a woken keeper/worker keeps its agent identity.
func (s *Store) Create(taskID int64, o CreateOpts) (*Run, error) {
	var activity, cleared *int64
	if o.ResumesConversation {
		err := s.DB.QueryRow("SELECT last_activity_at, cleared_at FROM agent_run WHERE task_id = ? ORDER BY id DESC LIMIT 1", taskID).
			Scan(&activity, &cleared)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	var role any
	if o.Role != "" {
		role = o.Role
	} else {
		inherited, err := s.inheritedRole(taskID)
		if err != nil {
			return nil, err
		}
		if inherited != "" {
			role = inherited
		}
	}
	var spawn any
	if o.SpawnSettings != "" {
		spawn = o.SpawnSettings
	}
	res, err := s.DB.Exec(`INSERT INTO agent_run (task_id, status, last_activity_at, cleared_at, role, spawn_settings)
	  VALUES (?, 'running', ?, ?, ?, ?)`, taskID, activity, cleared, role, spawn)
	if err != nil {
		return nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	return s.Get(id)
}

func (s *Store) inheritedRole(taskID int64) (string, error) {
	q := "SELECT role FROM agent_run WHERE task_id = ? AND role IS NOT NULL AND role NOT IN (?" +
		strings.Repeat(", ?", len(transientRoles)-1) + ") ORDER BY id DESC LIMIT 1"
	args := []any{taskID}
	for _, r := range transientRoles {
		args = append(args, r)
	}
	var role string
	err := s.DB.QueryRow(q, args...).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return role, err
}

// ListForTask is a task's run history, newest first, capped.
func (s *Store) ListForTask(taskID int64, limit int) ([]Run, error) {
	return scanRuns(s.DB.Query("SELECT "+runCols+" FROM agent_run WHERE task_id = ? ORDER BY id DESC LIMIT ?", taskID, limit))
}

// Latest is a task's newest run; nil when it has none.
func (s *Store) Latest(taskID int64) (*Run, error) {
	return s.one("SELECT "+runCols+" FROM agent_run WHERE task_id = ? ORDER BY id DESC LIMIT 1", taskID)
}

// Running is a task's newest running/paused run; nil when none.
func (s *Store) Running(taskID int64) (*Run, error) {
	return s.one("SELECT "+runCols+" FROM agent_run WHERE task_id = ? AND status IN ('running','paused') ORDER BY id DESC LIMIT 1", taskID)
}

// LatestRolesByTask is every task's latest run's role in ONE query (task.agent for the whole board);
// "" for a role-less run; a task with no run is absent.
func (s *Store) LatestRolesByTask() (map[int64]string, error) {
	rows, err := s.DB.Query("SELECT task_id, role FROM agent_run WHERE id IN (SELECT MAX(id) FROM agent_run GROUP BY task_id)")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var role sql.NullString
		if err := rows.Scan(&id, &role); err != nil {
			return nil, err
		}
		out[id] = role.String
	}
	return out, rows.Err()
}

// EndFields are setRunStatus' optional fields (nil keeps the stored value).
type EndFields struct {
	ExitReason *string
	CostUSD    *float64
	DurationMS *int64
}

// SetStatus moves a run to status; a terminal one stamps ended_at and settles the task's background
// work (OnEnded).
// ponytail: settles by TASK, not run — a new run's first bg task started inside the old run's exit
// window is re-marked running by its next Stop.
func (s *Store) SetStatus(id int64, status string, f EndFields) error {
	var ended any
	terminal := status != "running" && status != "paused"
	if terminal {
		ended = time.Now().Unix()
	}
	if _, err := s.DB.Exec(`UPDATE agent_run SET status = ?, ended_at = COALESCE(?, ended_at),
	   exit_reason = COALESCE(?, exit_reason), cost_usd = COALESCE(?, cost_usd), duration_ms = COALESCE(?, duration_ms)
	 WHERE id = ?`, status, ended, f.ExitReason, f.CostUSD, f.DurationMS, id); err != nil {
		return err
	}
	if terminal && s.OnEnded != nil {
		if r, err := s.Get(id); err == nil && r != nil {
			s.OnEnded(r.TaskID)
		}
	}
	return nil
}

// Revive flips a mis-swept run back to running with a clean end.
func (s *Store) Revive(id int64) error {
	_, err := s.DB.Exec("UPDATE agent_run SET status = 'running', ended_at = NULL, exit_reason = NULL WHERE id = ?", id)
	return err
}

// ListOpts filter List; zero values are "no filter". Role "any" is every role-stamped run.
type ListOpts struct {
	TaskID   int64
	Status   string
	Role     string
	BeforeID int64
	Limit    int
}

// List is run history across the board, newest first (GET /api/v2/runs). BeforeID is the cursor;
// callers ask for limit+1 rows to learn whether another page exists.
func (s *Store) List(o ListOpts) ([]Run, error) {
	var where []string
	var args []any
	if o.TaskID != 0 {
		where, args = append(where, "task_id = ?"), append(args, o.TaskID)
	}
	if o.Status != "" {
		where, args = append(where, "status = ?"), append(args, o.Status)
	}
	switch o.Role {
	case "":
	case "any":
		where = append(where, "role IS NOT NULL")
	default:
		where, args = append(where, "role = ?"), append(args, o.Role)
	}
	if o.BeforeID != 0 {
		where, args = append(where, "id < ?"), append(args, o.BeforeID)
	}
	q := "SELECT " + runCols + " FROM agent_run"
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	limit := o.Limit
	if limit == 0 {
		limit = 100
	}
	limit = max(1, min(1000, limit))
	return scanRuns(s.DB.Query(q+" ORDER BY id DESC LIMIT ?", append(args, limit)...))
}

// LiveSessions is (id, task, transcript session) of every running/paused run — the input to
// SessionShared. The scan is unindexed, so a response computes it ONCE (TS cached it on a
// per-connection data_version, which a connection pool cannot honour).
func (s *Store) LiveSessions() ([]LiveSession, error) {
	rows, err := s.DB.Query("SELECT id, task_id, claude_session_id FROM agent_run WHERE status IN ('running','paused')")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LiveSession
	for rows.Next() {
		var l LiveSession
		var sid sql.NullString
		if err := rows.Scan(&l.RunID, &l.TaskID, &sid); err != nil {
			return nil, err
		}
		l.SessionID = sid.String
		out = append(out, l)
	}
	return out, rows.Err()
}

// LiveSession is one live run's identity.
type LiveSession struct {
	RunID, TaskID int64
	SessionID     string
}

// SessionShared reports whether another LIVE run of a DIFFERENT task is bound to the same transcript
// session — two terminals rendering (and renaming) one conversation.
func SessionShared(live []LiveSession, r Run) bool {
	if r.ClaudeSessionID == nil || *r.ClaudeSessionID == "" {
		return false
	}
	for _, l := range live {
		if l.SessionID == *r.ClaudeSessionID && l.TaskID != r.TaskID && l.RunID != r.ID {
			return true
		}
	}
	return false
}

// HasPendingInjectedInput: an inject_only prompt still sits unsent in the composer — stamped and not
// yet overtaken by a real turn.
func HasPendingInjectedInput(r Run) bool {
	if r.InjectedPendingAt == nil {
		return false
	}
	return r.LastActivityAt == nil || *r.LastActivityAt < *r.InjectedPendingAt
}

// ── hook-stamped markers (one UPDATE each) ───────────────────────────────────

func (s *Store) exec(q string, args ...any) error { _, err := s.DB.Exec(q, args...); return err }

// Touch stamps last_activity_at = now (every live, non-lifecycle hook event).
func (s *Store) Touch(id int64) error {
	return s.exec("UPDATE agent_run SET last_activity_at = unixepoch() WHERE id = ?", id)
}

// SetContextTokens records the statusline's context usage, rounded and clamped at 0.
func (s *Store) SetContextTokens(id int64, tokens float64) error {
	n := int64(math.Floor(tokens + 0.5)) // Math.round
	if n < 0 {
		n = 0
	}
	return s.exec("UPDATE agent_run SET context_tokens = ? WHERE id = ?", n, id)
}

// ResetContext clears activity + token count after a /clear or /compact in the same PTY.
func (s *Store) ResetContext(id int64) error {
	return s.exec("UPDATE agent_run SET last_activity_at = NULL, context_tokens = NULL WHERE id = ?", id)
}

func (s *Store) MarkCompacted(id int64) error {
	return s.exec("UPDATE agent_run SET compacted_at = unixepoch() WHERE id = ?", id)
}

func (s *Store) MarkCleared(id int64) error {
	return s.exec("UPDATE agent_run SET cleared_at = unixepoch() WHERE id = ?", id)
}

// ClearedSessionID is the conversation a run's /clear mark was made on: its own session once stamped,
// else that of the run it inherited the mark from.
func (s *Store) ClearedSessionID(r Run) (string, error) {
	if r.ClaudeSessionID != nil && *r.ClaudeSessionID != "" {
		return *r.ClaudeSessionID, nil
	}
	var sid sql.NullString
	err := s.DB.QueryRow("SELECT claude_session_id FROM agent_run WHERE task_id = ? AND id < ? ORDER BY id DESC LIMIT 1", r.TaskID, r.ID).Scan(&sid)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return sid.String, err
}

// ClearResetMarkers drops the /compact + /clear markers once the user prompts again.
func (s *Store) ClearResetMarkers(id int64) error {
	return s.exec("UPDATE agent_run SET compacted_at = NULL, cleared_at = NULL, auto_compact_at = NULL WHERE id = ?", id)
}

func (s *Store) MarkAutoCompactPending(id int64) error {
	return s.exec("UPDATE agent_run SET auto_compact_at = unixepoch() WHERE id = ?", id)
}

// ConsumeAutoCompactPending reads-and-clears the auto-compact marker: true = the last /compact was the
// sweep's (stay silent).
func (s *Store) ConsumeAutoCompactPending(id int64) (bool, error) {
	res, err := s.DB.Exec("UPDATE agent_run SET auto_compact_at = NULL WHERE id = ? AND auto_compact_at IS NOT NULL", id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SetBgTask records whether the last Stop still had a live background task (and starts/clears the
// stuck-wait clock).
func (s *Store) SetBgTask(id int64, has bool) error {
	if has {
		return s.exec("UPDATE agent_run SET bg_task_at = unixepoch(), bg_wait_since = COALESCE(bg_wait_since, unixepoch()) WHERE id = ?", id)
	}
	return s.exec("UPDATE agent_run SET bg_task_at = NULL, bg_wait_since = NULL WHERE id = ?", id)
}

func (s *Store) ClearBgWait(id int64) error {
	return s.exec("UPDATE agent_run SET bg_wait_since = NULL WHERE id = ?", id)
}

func (s *Store) SetTokenSavingActed(id, activityAt int64) error {
	return s.exec("UPDATE agent_run SET token_saving_acted_at = ? WHERE id = ?", activityAt, id)
}

func (s *Store) MarkInjectedPending(id int64) error {
	return s.exec("UPDATE agent_run SET injected_pending_at = unixepoch() WHERE id = ?", id)
}

func (s *Store) MarkQueuedCompact(id int64) error {
	return s.exec("UPDATE agent_run SET queued_compact_at = unixepoch() WHERE id = ?", id)
}

func (s *Store) ClearQueuedCompact(id int64) error {
	return s.exec("UPDATE agent_run SET queued_compact_at = NULL WHERE id = ?", id)
}

// SetCacheTTL records which prompt cache ("5m" | "1h") the last Claude request wrote.
func (s *Store) SetCacheTTL(id int64, ttl string) error {
	return s.exec("UPDATE agent_run SET cache_ttl = ? WHERE id = ?", ttl, id)
}

func (s *Store) SetPendingQuestion(id int64, json string) error {
	return s.exec("UPDATE agent_run SET pending_question = ? WHERE id = ?", json, id)
}

func (s *Store) ClearPendingQuestion(id int64) error {
	return s.exec("UPDATE agent_run SET pending_question = NULL WHERE id = ?", id)
}

func (s *Store) SetClaudeSessionID(id int64, sessionID string) error {
	return s.exec("UPDATE agent_run SET claude_session_id = ? WHERE id = ?", sessionID, id)
}
