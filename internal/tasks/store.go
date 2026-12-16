package tasks

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
)

// Task is one `task` row with its workspaces (lib/tasks.ts TaskWithWorkspaces). Timestamps are the
// row's unix SECONDS; nullable columns are pointers.
type Task struct {
	ID                    int64
	Title                 string
	Description           string
	ColumnID              string
	JiraKey               string
	CreatedAt             int64
	UpdatedAt             int64
	JiraAssigneeAccountID *string
	JiraAssigneeName      *string
	JiraAssigneeEmail     *string
	ClaudeSessionID       *string
	JiraIssueType         *string
	JiraParentKey         *string
	JiraInSprint          int64
	JudgeEnabled          int64
	JudgeLastColumn       *string
	JudgeLastReason       *string
	JudgeLastAt           *int64
	JudgeLastSource       *string
	FirstInProgressAt     *int64
	DoneAt                *int64
	BlockedAt             *int64
	LauncherName          *string
	LastLaunchedWith      *string
	AutoResumeSuppressed  int64
	IdleClosed            int64
	LastUserPrompt        *string
	QueuedMessages        *string
	MCPOverrides          *string
	LastLaunchedMCP       *string
	ExtraOverrides        *string
	ManagerEnabled        int64
	AutoCompactEnabled    int64
	SlackPermalink        *string
	Pastebin              *string
	GithubLabel           *string
	IntegrationBranch     *string
	Archived              int64
	FolderID              *int64
	Orchestrator          *string
	SeenAt                *int64

	Workspaces []Workspace
}

// Workspace is one `workspace` row joined with its repo's name and ssh host.
type Workspace struct {
	ID           int64
	TaskID       int64
	RepoID       int64
	RepoName     string
	RepoSSHHost  *string
	BranchName   *string
	Status       string
	IsPrimary    bool
	UseWorktree  bool
	WorktreePath *string
	BaseBranch   *string
	DetachedRef  *string
}

const taskCols = `t.id, t.title, t.description, t.column_id, t.jira_key, t.created_at, t.updated_at,
  t.jira_assignee_account_id, t.jira_assignee_name, t.jira_assignee_email, t.claude_session_id,
  t.jira_issue_type, t.jira_parent_key, t.jira_in_sprint, t.judge_enabled, t.judge_last_column,
  t.judge_last_reason, t.judge_last_at, t.judge_last_source, t.first_in_progress_at, t.done_at,
  t.blocked_at, t.launcher_name, t.last_launched_with, t.auto_resume_suppressed, t.idle_closed,
  t.last_user_prompt, t.queued_messages, t.mcp_overrides, t.last_launched_mcp, t.extra_overrides,
  t.manager_enabled, t.auto_compact_enabled, t.slack_permalink, t.pastebin, t.github_label,
  t.integration_branch, t.archived, t.folder_id, t.orchestrator, t.seen_at`

func scanTask(sc interface{ Scan(...any) error }) (*Task, error) {
	var t Task
	err := sc.Scan(&t.ID, &t.Title, &t.Description, &t.ColumnID, &t.JiraKey, &t.CreatedAt, &t.UpdatedAt,
		&t.JiraAssigneeAccountID, &t.JiraAssigneeName, &t.JiraAssigneeEmail, &t.ClaudeSessionID,
		&t.JiraIssueType, &t.JiraParentKey, &t.JiraInSprint, &t.JudgeEnabled, &t.JudgeLastColumn,
		&t.JudgeLastReason, &t.JudgeLastAt, &t.JudgeLastSource, &t.FirstInProgressAt, &t.DoneAt,
		&t.BlockedAt, &t.LauncherName, &t.LastLaunchedWith, &t.AutoResumeSuppressed, &t.IdleClosed,
		&t.LastUserPrompt, &t.QueuedMessages, &t.MCPOverrides, &t.LastLaunchedMCP, &t.ExtraOverrides,
		&t.ManagerEnabled, &t.AutoCompactEnabled, &t.SlackPermalink, &t.Pastebin, &t.GithubLabel,
		&t.IntegrationBranch, &t.Archived, &t.FolderID, &t.Orchestrator, &t.SeenAt)
	if err != nil {
		return nil, err
	}
	t.Workspaces = []Workspace{}
	return &t, nil
}

const workspaceSelect = `SELECT w.id, w.task_id, w.repo_id, r.name, r.ssh_host, w.branch_name, w.status,
  w.is_primary, w.use_worktree, w.worktree_path, w.base_branch, w.detached_ref
  FROM workspace w JOIN repo r ON r.id = w.repo_id`

func scanWorkspace(sc interface{ Scan(...any) error }) (Workspace, error) {
	var w Workspace
	err := sc.Scan(&w.ID, &w.TaskID, &w.RepoID, &w.RepoName, &w.RepoSSHHost, &w.BranchName, &w.Status,
		&w.IsPrimary, &w.UseWorktree, &w.WorktreePath, &w.BaseBranch, &w.DetachedRef)
	return w, err
}

// queryTasks runs one task query and attaches workspaces from ONE workspace query.
func (s *Service) queryTasks(ctx context.Context, where string, args ...any) ([]*Task, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+taskCols+` FROM task t `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Task
	byID := map[int64]*Task{}
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
		byID[t.ID] = t
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return out, nil
	}
	wsWhere := ""
	var wsArgs []any
	if len(out) == 1 {
		wsWhere, wsArgs = " WHERE w.task_id = ?", []any{out[0].ID}
	}
	wrows, err := s.DB.QueryContext(ctx, workspaceSelect+wsWhere+` ORDER BY w.is_primary DESC, w.id ASC`, wsArgs...)
	if err != nil {
		return nil, err
	}
	defer wrows.Close()
	for wrows.Next() {
		w, err := scanWorkspace(wrows)
		if err != nil {
			return nil, err
		}
		if t := byID[w.TaskID]; t != nil {
			t.Workspaces = append(t.Workspaces, w)
		}
	}
	return out, wrows.Err()
}

// List is listTasks(): the board — every non-archived task, id ASC.
func (s *Service) List(ctx context.Context) ([]*Task, error) {
	return s.queryTasks(ctx, `WHERE t.archived = 0 ORDER BY t.id ASC`)
}

// ListArchived is listArchivedTasks(): the archived complement.
func (s *Service) ListArchived(ctx context.Context) ([]*Task, error) {
	return s.queryTasks(ctx, `WHERE t.archived = 1 ORDER BY t.id ASC`)
}

// Get is getTask(id): archived tasks are served by id too. Nil (and no error) when absent.
func (s *Service) Get(ctx context.Context, id int64) (*Task, error) {
	ts, err := s.queryTasks(ctx, `WHERE t.id = ?`, id)
	if err != nil || len(ts) == 0 {
		return nil, err
	}
	return ts[0], nil
}

// GetByCwd is getTaskByCwd: the task a hook's cwd belongs to (worktree first, then a live run, then
// the most recently active), or nil.
func (s *Service) GetByCwd(ctx context.Context, cwd string) (*Task, error) {
	var id int64
	err := s.DB.QueryRowContext(ctx, `SELECT w.task_id
         FROM workspace w
         JOIN repo r ON r.id = w.repo_id
        WHERE w.worktree_path = ?
           OR (w.use_worktree = 0 AND r.path = ?)
        ORDER BY
          CASE WHEN w.worktree_path = ? THEN 0 ELSE 1 END,
          CASE WHEN EXISTS (
            SELECT 1 FROM agent_run ar
             WHERE ar.task_id = w.task_id
               AND ar.status IN ('running', 'paused')
          ) THEN 0 ELSE 1 END,
          COALESCE((
            SELECT MAX(ar.last_activity_at) FROM agent_run ar
             WHERE ar.task_id = w.task_id
          ), 0) DESC
        LIMIT 1`, cwd, cwd, cwd).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// exists reports whether task id is a row (archived included).
func (s *Service) exists(ctx context.Context, id int64) (bool, error) {
	var one int
	err := s.DB.QueryRowContext(ctx, `SELECT 1 FROM task WHERE id = ?`, id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// ── column moves ──────────────────────────────────────────────────────────

func terminal(col string) bool { return col == "done" || col == "obsolete" }

// Move is moveTask: set the column with its stamps, in one transaction, and emit task.column_changed
// (after commit) when a row changed. Reports whether the task exists.
//
//   - first_in_progress_at: stamped once, on the first entry into in_progress;
//   - done_at: stamped on ENTRY into done/obsolete from a non-terminal column, cleared on exit;
//   - blocked_at: re-stamped on EVERY entry into blocked (a blocked→blocked re-affirm restarts the
//     recheck clock), cleared on leaving it;
//   - a non-terminal move clears `archived` — a task that moves is a task on the board.
func (s *Service) Move(ctx context.Context, taskID int64, column string) (bool, error) {
	var prev *string
	changed := false
	err := db.WithTx(ctx, s.DB, func(q db.Querier) error {
		var p string
		switch err := q.QueryRowContext(ctx, `SELECT column_id FROM task WHERE id = ?`, taskID).Scan(&p); {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return err
		default:
			prev = &p
		}
		res, err := q.ExecContext(ctx, `UPDATE task SET column_id = ?, updated_at = unixepoch() WHERE id = ?`, column, taskID)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		changed = n > 0
		wasTerminal := prev != nil && terminal(*prev)
		stmts := []string{}
		if column == "in_progress" {
			stmts = append(stmts, `UPDATE task SET first_in_progress_at = unixepoch() WHERE id = ? AND first_in_progress_at IS NULL`)
		}
		if terminal(column) && !wasTerminal {
			stmts = append(stmts, `UPDATE task SET done_at = unixepoch() WHERE id = ?`)
		} else if !terminal(column) && wasTerminal {
			stmts = append(stmts, `UPDATE task SET done_at = NULL WHERE id = ?`)
		}
		if column == "blocked" {
			stmts = append(stmts, `UPDATE task SET blocked_at = unixepoch() WHERE id = ?`)
		} else if prev != nil && *prev == "blocked" {
			stmts = append(stmts, `UPDATE task SET blocked_at = NULL WHERE id = ?`)
		}
		if !terminal(column) {
			stmts = append(stmts, `UPDATE task SET archived = 0 WHERE id = ? AND archived = 1`)
		}
		for _, st := range stmts {
			if _, err := q.ExecContext(ctx, st, taskID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	s.invalidate()
	if changed {
		s.emit(bus.TaskColumnChanged, bus.TaskColumnChangedPayload{TaskID: taskID, Column: column, From: prev})
	}
	return changed, nil
}

// ── creation ──────────────────────────────────────────────────────────────

// RepoConfig is one createTask repoConfigs entry.
type RepoConfig struct {
	RepoID        int64
	UseWorktree   bool
	BaseBranch    string
	CreateBranch  bool
	NewBranchName string
	// DetachedRef pins the worktree, detached, to origin/<ref> (`pull/<n>/head` for a PR reviewer).
	DetachedRef *string
}

// CreateInput is createTask's input.
type CreateInput struct {
	Title, Description string
	RepoIDs            []int64
	NoWorktreeRepoIDs  []int64
	RepoConfigs        []RepoConfig
	JiraKey            string
	AssigneeEmail      *string
	AssigneeName       *string
	AssigneeAccountID  *string
	IssueType          *string
	ParentKey          *string
	SlackPermalink     *string
}

type repoRow struct {
	ID          int64
	Name, Path  string
	DefaultBase string
	SSHHost     *string
}

func (s *Service) repo(ctx context.Context, q db.Querier, id int64) (*repoRow, error) {
	var r repoRow
	err := q.QueryRowContext(ctx, `SELECT id, name, path, default_base, ssh_host FROM repo WHERE id = ?`, id).
		Scan(&r.ID, &r.Name, &r.Path, &r.DefaultBase, &r.SSHHost)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &r, err
}

// ErrUnknownRepo is createTask's "unknown repo N".
type ErrUnknownRepo int64

func (e ErrUnknownRepo) Error() string { return fmt.Sprintf("unknown repo %d", int64(e)) }

// Create is createTask. Repo ids are deduped preserving order (the first is primary). Every git
// branch cut runs BEFORE the transaction — the write lock is never held across git, and a branch
// failure writes no row. The local key SB-<max+1> is computed INSIDE the transaction; seen_at is
// stamped now (only the Jira mirror files a task the user has not seen). It does not emit: the
// caller announces the task.
func (s *Service) Create(ctx context.Context, in CreateInput) (*Task, error) {
	noWT := map[int64]bool{}
	for _, id := range in.NoWorktreeRepoIDs {
		noWT[id] = true
	}
	cfg := map[int64]RepoConfig{}
	for _, c := range in.RepoConfigs {
		cfg[c.RepoID] = c
	}
	type plan struct {
		repo                 *repoRow
		primary, useWorktree bool
		base                 string
		branch, detached     *string
	}
	var plans []plan
	seen := map[int64]bool{}
	for _, id := range in.RepoIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		r, err := s.repo(ctx, s.DB, id)
		if err != nil {
			return nil, err
		}
		if r == nil {
			return nil, ErrUnknownRepo(id)
		}
		c, has := cfg[id]
		p := plan{repo: r, primary: len(plans) == 0, useWorktree: !noWT[id], base: r.DefaultBase}
		if has {
			p.useWorktree = c.UseWorktree
			if c.BaseBranch != "" {
				p.base = c.BaseBranch
			}
			if c.CreateBranch && c.NewBranchName != "" {
				b := c.NewBranchName
				p.branch = &b
			}
			p.detached = c.DetachedRef
		}
		plans = append(plans, p)
	}
	for _, p := range plans {
		if p.branch == nil {
			continue
		}
		if s.Worktrees == nil {
			return nil, errors.New("branch creation is unavailable")
		}
		if err := s.Worktrees.CreateBranch(ctx, p.repo.Path, *p.branch, p.base); err != nil {
			return nil, err
		}
	}
	var id int64
	err := db.WithTx(ctx, s.DB, func(q db.Querier) error {
		key := strings.TrimSpace(in.JiraKey)
		if key == "" {
			var n sql.NullInt64
			if err := q.QueryRowContext(ctx, `SELECT MAX(CAST(substr(jira_key, 4) AS INTEGER)) FROM task
                 WHERE jira_key GLOB 'SB-[0-9]*'`).Scan(&n); err != nil {
				return err
			}
			key = "SB-" + strconv.FormatInt(n.Int64+1, 10)
		}
		res, err := q.ExecContext(ctx, `INSERT INTO task
           (title, description, jira_key,
            jira_assignee_account_id, jira_assignee_name, jira_assignee_email,
            jira_issue_type, jira_parent_key, slack_permalink, seen_at)
         VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, unixepoch())`,
			in.Title, in.Description, key, in.AssigneeAccountID, in.AssigneeName, in.AssigneeEmail,
			in.IssueType, trimmedOrNil(in.ParentKey), in.SlackPermalink)
		if err != nil {
			return err
		}
		if id, err = res.LastInsertId(); err != nil {
			return err
		}
		for _, p := range plans {
			if _, err := q.ExecContext(ctx, `INSERT INTO workspace
                 (task_id, repo_id, base_branch, status, is_primary, use_worktree, branch_name, detached_ref)
                 VALUES (?, ?, ?, 'pending', ?, ?, ?, ?)`,
				id, p.repo.ID, p.base, b2i(p.primary), b2i(p.useWorktree), p.branch, p.detached); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.invalidate()
	return s.Get(ctx, id)
}

var trailingNumber = regexp.MustCompile(`\s*\d+$`)
var onlyNumber = regexp.MustCompile(`^\s*(\d+)$`)

// Duplicate is duplicateTask: a fresh backlog copy titled with the next free trailing number across
// ALL tasks sharing the base name, copying description, repos (use_worktree + base), assignee, issue
// type, parent, the three modes, launcher, both override maps and folder. Never runs, sessions,
// worktrees, the orchestrator blob or edges.
func (s *Service) Duplicate(ctx context.Context, taskID int64) (*Task, error) {
	src, err := s.Get(ctx, taskID)
	if err != nil || src == nil {
		return nil, err
	}
	base := trailingNumber.ReplaceAllString(jsTrim(src.Title), "")
	rows, err := s.DB.QueryContext(ctx, `SELECT title FROM task`)
	if err != nil {
		return nil, err
	}
	max := int64(1) // the base name alone counts as 1
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			rows.Close()
			return nil, err
		}
		t = jsTrim(t)
		if !strings.HasPrefix(t, base) {
			continue
		}
		if m := onlyNumber.FindStringSubmatch(t[len(base):]); m != nil {
			if n, err := strconv.ParseInt(m[1], 10, 64); err == nil && n > max {
				max = n
			}
		}
	}
	rows.Close()
	title := strconv.FormatInt(max+1, 10)
	if base != "" {
		title = base + " " + title
	}
	in := CreateInput{
		Title: title, Description: src.Description,
		AssigneeEmail: src.JiraAssigneeEmail, AssigneeName: src.JiraAssigneeName,
		AssigneeAccountID: src.JiraAssigneeAccountID, IssueType: src.JiraIssueType, ParentKey: src.JiraParentKey,
	}
	for _, w := range src.Workspaces {
		in.RepoIDs = append(in.RepoIDs, w.RepoID)
		c := RepoConfig{RepoID: w.RepoID, UseWorktree: w.UseWorktree}
		if w.BaseBranch != nil {
			c.BaseBranch = *w.BaseBranch
		}
		in.RepoConfigs = append(in.RepoConfigs, c)
	}
	cp, err := s.Create(ctx, in)
	if err != nil {
		return nil, err
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE task SET judge_enabled = ?, manager_enabled = ?, auto_compact_enabled = ?,
         launcher_name = ?, mcp_overrides = ?, extra_overrides = ?, folder_id = ?, updated_at = unixepoch()
       WHERE id = ?`, src.JudgeEnabled, src.ManagerEnabled, src.AutoCompactEnabled, src.LauncherName,
		src.MCPOverrides, src.ExtraOverrides, src.FolderID, cp.ID); err != nil {
		return nil, err
	}
	s.invalidate()
	return s.Get(ctx, cp.ID)
}

// Delete is deleteTask: deprovision the worktrees (forced, best-effort) while their paths are still
// readable, then drop the row — children go by ON DELETE CASCADE (foreign_keys is on for every pooled
// connection). Emits task.deleted. False when the task does not exist. Stopping a live session is
// the caller's job.
func (s *Service) Delete(ctx context.Context, taskID int64) (bool, error) {
	ok, err := s.exists(ctx, taskID)
	if err != nil || !ok {
		return false, err
	}
	if s.Worktrees != nil {
		_ = s.Worktrees.Deprovision(ctx, taskID, true) // a ghost card is worse than a stranded dir (GC reclaims it)
	}
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM task WHERE id = ?`, taskID); err != nil {
		return false, err
	}
	s.invalidate()
	s.emit(bus.TaskDeleted, bus.TaskRef{TaskID: taskID})
	return true, nil
}

// resetDeletes are the rows a task's sessions produced, gone on a Reset as a Delete's cascade drops
// them; resetUnlinks are the ones a Delete detaches (ON DELETE SET NULL, or a plain task_id) instead.
// The audit trails (tool_call, manager_run, oneshot_run) are left alone, as a Delete leaves them.
var (
	resetDeletes = []string{"agent_run", "aux_session", "task_pr", "task_tracking_pr", "task_workflow_run",
		"task_document", "user_prompt", "injected_prompt", "notification", "manager_decision", "jira_update",
		"scheduled_message", "background_task", "subagent"}
	resetUnlinks = []string{"action_item", "slack_sent", "pr_comment", "gmail_sent", "review_file"}
)

// Reset is /stackboard_clear: the task as if deleted and created anew under the same row. Its id,
// key, title, description, repos (worktrees untouched), dependencies, folder, launcher, toggles and
// orchestrator blob stay; everything its sessions produced goes. Stopping the sessions and moving the
// card are the caller's job.
func (s *Service) Reset(ctx context.Context, taskID int64) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, t := range resetDeletes {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+t+` WHERE task_id = ?`, taskID); err != nil {
			return err
		}
	}
	for _, t := range resetUnlinks {
		if _, err := tx.ExecContext(ctx, `UPDATE `+t+` SET task_id = NULL WHERE task_id = ?`, taskID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE task SET claude_session_id = NULL, judge_last_column = NULL,
         judge_last_reason = NULL, judge_last_at = NULL, judge_last_source = NULL, first_in_progress_at = NULL,
         done_at = NULL, blocked_at = NULL, last_launched_with = NULL, last_launched_mcp = NULL,
         auto_resume_suppressed = 0, idle_closed = 0, last_user_prompt = NULL, queued_messages = NULL,
         pastebin = NULL, archived = 0, created_at = unixepoch(), updated_at = unixepoch()
       WHERE id = ?`, taskID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.invalidate()
	s.emit(bus.TaskChanged, bus.TaskRef{TaskID: taskID})
	s.emit(bus.ActionItemChanged, bus.Pending{})
	s.emit(bus.ScheduledChanged, bus.Empty{})
	return nil
}

// ── field setters ─────────────────────────────────────────────────────────

func (s *Service) exec(ctx context.Context, query string, args ...any) (int64, error) {
	res, err := s.DB.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// SetTitle is setTaskTitle (whitespace trimmed).
func (s *Service) SetTitle(ctx context.Context, taskID int64, title string) error {
	_, err := s.exec(ctx, `UPDATE task SET title = ?, updated_at = unixepoch() WHERE id = ?`, jsTrim(title), taskID)
	s.invalidate()
	return err
}

// SetDescription is setTaskDescription.
func (s *Service) SetDescription(ctx context.Context, taskID int64, description string) error {
	_, err := s.exec(ctx, `UPDATE task SET description = ?, updated_at = unixepoch() WHERE id = ?`, description, taskID)
	s.invalidate()
	return err
}

// SetParentKey is setTaskParentKey (blank clears).
func (s *Service) SetParentKey(ctx context.Context, taskID int64, parent *string) error {
	_, err := s.exec(ctx, `UPDATE task SET jira_parent_key = ?, updated_at = unixepoch() WHERE id = ?`, trimmedOrNil(parent), taskID)
	s.invalidate()
	return err
}

// SetClaudeSessionID is setClaudeSessionId: emits task.session_renamed.
func (s *Service) SetClaudeSessionID(ctx context.Context, taskID int64, sessionID *string) error {
	if _, err := s.exec(ctx, `UPDATE task SET claude_session_id = ?, updated_at = unixepoch() WHERE id = ?`, sessionID, taskID); err != nil {
		return err
	}
	s.invalidate()
	s.emit(bus.TaskSessionRenamed, bus.TaskSessionRenamedPayload{TaskID: taskID, SessionID: sessionID})
	return nil
}

// MarkSeen is markTaskSeen: clears the NEW badge once — never an updated_at touch (being read is
// not an edit), and it emits task.changed only the first time.
func (s *Service) MarkSeen(ctx context.Context, taskID int64) error {
	n, err := s.exec(ctx, `UPDATE task SET seen_at = unixepoch() WHERE id = ? AND seen_at IS NULL`, taskID)
	if err != nil || n == 0 {
		return err
	}
	s.invalidate()
	s.emit(bus.TaskChanged, bus.TaskRef{TaskID: taskID})
	return nil
}

// SetLauncher is setTaskLauncher (blank clears).
func (s *Service) SetLauncher(ctx context.Context, taskID int64, name *string) error {
	_, err := s.exec(ctx, `UPDATE task SET launcher_name = ? WHERE id = ?`, trimmedOrNil(name), taskID)
	s.invalidate()
	return err
}

// SetLastLaunched is setTaskLastLaunched — the resolved launcher an actual spawn used.
func (s *Service) SetLastLaunched(ctx context.Context, taskID int64, name string) error {
	_, err := s.exec(ctx, `UPDATE task SET last_launched_with = ? WHERE id = ?`, name, taskID)
	s.invalidate()
	return err
}

// SetLastLaunchedMCP is setTaskLastLaunchedMcp — the tool signature an actual spawn used.
func (s *Service) SetLastLaunchedMCP(ctx context.Context, taskID int64, signature string) error {
	_, err := s.exec(ctx, `UPDATE task SET last_launched_mcp = ? WHERE id = ?`, signature, taskID)
	s.invalidate()
	return err
}

// SetAutoResumeSuppressed is setAutoResumeSuppressed (a user Stop parks the session).
func (s *Service) SetAutoResumeSuppressed(ctx context.Context, taskID int64, suppressed bool) error {
	_, err := s.exec(ctx, `UPDATE task SET auto_resume_suppressed = ? WHERE id = ?`, b2i(suppressed), taskID)
	s.invalidate()
	return err
}

// SetIdleClosed is setIdleClosed (the idle auto-close sweep SIGTERMed it).
func (s *Service) SetIdleClosed(ctx context.Context, taskID int64, closed bool) error {
	_, err := s.exec(ctx, `UPDATE task SET idle_closed = ? WHERE id = ?`, b2i(closed), taskID)
	s.invalidate()
	return err
}

// SetEpicGithubLabel is setEpicGithubLabel (blank clears; the route validates the value).
func (s *Service) SetEpicGithubLabel(ctx context.Context, taskID int64, label *string) error {
	_, err := s.exec(ctx, `UPDATE task SET github_label = ?, updated_at = unixepoch() WHERE id = ?`, trimmedOrNil(label), taskID)
	s.invalidate()
	return err
}

// SetEpicIntegrationBranch is setEpicIntegrationBranch: a non-blank string is that branch, true is
// epic/<slug(key)>, false or "" clears.
func (s *Service) SetEpicIntegrationBranch(ctx context.Context, taskID int64, enabled bool, explicit string) error {
	t, err := s.Get(ctx, taskID)
	if err != nil || t == nil {
		return err
	}
	var v *string
	if e := jsTrim(explicit); e != "" {
		v = &e
	} else if enabled {
		b := DefaultEpicIntegrationBranch(t.JiraKey)
		v = &b
	}
	_, err = s.exec(ctx, `UPDATE task SET integration_branch = ?, updated_at = unixepoch() WHERE id = ?`, v, taskID)
	s.invalidate()
	return err
}

// DefaultEpicIntegrationBranch is the pre-filled feature-branch name for an epic.
func DefaultEpicIntegrationBranch(jiraKey string) string { return "epic/" + Slugify(jiraKey) }

// BackfillSlackPermalink sets slack_permalink only when it is still NULL.
func (s *Service) BackfillSlackPermalink(ctx context.Context, taskID int64, permalink string) error {
	n, err := s.exec(ctx, `UPDATE task SET slack_permalink = ? WHERE id = ? AND slack_permalink IS NULL`, permalink, taskID)
	if n > 0 {
		s.invalidate()
	}
	return err
}

// ── tri-state modes and the verdict banner ────────────────────────────────

// DecodeMode: 1 (and anything unknown) = default, 2 = on, 0 = off.
func DecodeMode(stored int64) string {
	switch stored {
	case 2:
		return "on"
	case 0:
		return "off"
	}
	return "default"
}

// EncodeMode is DecodeMode's inverse.
func EncodeMode(mode string) int64 {
	switch mode {
	case "on":
		return 2
	case "off":
		return 0
	}
	return 1
}

var modeColumns = map[string]string{"judge": "judge_enabled", "manager": "manager_enabled", "auto_compact": "auto_compact_enabled"}

// SetMode is setJudgeMode / setManagerMode / setAutoCompactMode (which = judge|manager|auto_compact).
func (s *Service) SetMode(ctx context.Context, taskID int64, which, mode string) error {
	col, ok := modeColumns[which]
	if !ok {
		return fmt.Errorf("unknown mode %q", which)
	}
	_, err := s.exec(ctx, `UPDATE task SET `+col+` = ?, updated_at = unixepoch() WHERE id = ?`, EncodeMode(mode), taskID)
	s.invalidate()
	return err
}

// RecordVerdict is recordJudgeVerdict: stamps the verdict banner and emits task.judge_updated.
func (s *Service) RecordVerdict(ctx context.Context, taskID int64, column, reason, source string) error {
	var at int64
	err := s.DB.QueryRowContext(ctx, `UPDATE task
         SET judge_last_column = ?, judge_last_reason = ?, judge_last_at = unixepoch(), judge_last_source = ?
         WHERE id = ? RETURNING judge_last_at`, column, reason, source, taskID).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		at, err = nowUnix(ctx, s.DB)
	}
	if err != nil {
		return err
	}
	s.invalidate()
	s.emit(bus.TaskJudgeUpdated, bus.TaskJudgeUpdatedPayload{TaskID: taskID, Column: &column, Reason: &reason, Source: &source, At: &at})
	return nil
}

// ClearManagerVerdict drops a verdict only a Manager stamped (the user preempted it).
func (s *Service) ClearManagerVerdict(ctx context.Context, taskID int64) error {
	return s.clearVerdict(ctx, taskID, `judge_last_source = 'manager'`)
}

// ClearVerdict drops any verdict (`/clear` wiped the conversation it described).
func (s *Service) ClearVerdict(ctx context.Context, taskID int64) error {
	return s.clearVerdict(ctx, taskID, `judge_last_source IS NOT NULL`)
}

func (s *Service) clearVerdict(ctx context.Context, taskID int64, cond string) error {
	n, err := s.exec(ctx, `UPDATE task SET judge_last_column = NULL, judge_last_reason = NULL,
         judge_last_at = NULL, judge_last_source = NULL WHERE id = ? AND `+cond, taskID)
	if err != nil || n == 0 {
		return err
	}
	s.invalidate()
	s.emit(bus.TaskJudgeUpdated, bus.TaskJudgeUpdatedPayload{TaskID: taskID})
	return nil
}

func nowUnix(ctx context.Context, q db.Querier) (int64, error) {
	var n int64
	err := q.QueryRowContext(ctx, `SELECT unixepoch()`).Scan(&n)
	return n, err
}

// ── dependency edges (task_dependency) ────────────────────────────────────

// DependencyMap is task id → the ids it depends on, from one scan.
func (s *Service) DependencyMap(ctx context.Context) (map[int64][]int64, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT task_id, depends_on_task_id FROM task_dependency`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[int64][]int64{}
	for rows.Next() {
		var a, b int64
		if err := rows.Scan(&a, &b); err != nil {
			return nil, err
		}
		m[a] = append(m[a], b)
	}
	return m, rows.Err()
}

// DependenciesOf is the ids taskID depends on (its blockers).
func (s *Service) DependenciesOf(ctx context.Context, taskID int64) ([]int64, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT depends_on_task_id FROM task_dependency WHERE task_id = ?`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []int64{}
	for rows.Next() {
		var b int64
		if err := rows.Scan(&b); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// AddDependency is idempotent and refuses a self-edge silently.
func (s *Service) AddDependency(ctx context.Context, taskID, dependsOn int64) error {
	if taskID == dependsOn {
		return nil
	}
	_, err := s.exec(ctx, `INSERT OR IGNORE INTO task_dependency (task_id, depends_on_task_id) VALUES (?, ?)`, taskID, dependsOn)
	return err
}

// RemoveDependency is idempotent.
func (s *Service) RemoveDependency(ctx context.Context, taskID, dependsOn int64) error {
	_, err := s.exec(ctx, `DELETE FROM task_dependency WHERE task_id = ? AND depends_on_task_id = ?`, taskID, dependsOn)
	return err
}

// LatestRunRoles is every task's latest run's role in ONE query (a task with no run is absent).
func (s *Service) LatestRunRoles(ctx context.Context) (map[int64]*string, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT task_id, role FROM agent_run
        WHERE id IN (SELECT MAX(id) FROM agent_run GROUP BY task_id)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[int64]*string{}
	for rows.Next() {
		var id int64
		var role *string
		if err := rows.Scan(&id, &role); err != nil {
			return nil, err
		}
		m[id] = role
	}
	return m, rows.Err()
}

func (s *Service) latestRunRole(ctx context.Context, taskID int64) (*string, error) {
	var role *string
	err := s.DB.QueryRowContext(ctx, `SELECT role FROM agent_run WHERE task_id = ? ORDER BY id DESC LIMIT 1`, taskID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return role, err
}

// ── small helpers ─────────────────────────────────────────────────────────

func b2i(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func trimmedOrNil(p *string) *string {
	if p == nil {
		return nil
	}
	v := jsTrim(*p)
	if v == "" {
		return nil
	}
	return &v
}
