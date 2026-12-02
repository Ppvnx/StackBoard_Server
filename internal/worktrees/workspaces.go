// Package worktrees is a task's workspaces (one repo each, usually an isolated git worktree): attach,
// detach and primary election, the provisioning state machine (lazy per-repo worktrees at
// <WORKTREES_ROOT>/<task-key>/<repo> on <branch_prefix>/<task-key>), deprovisioning, the worktree GC
// (builtin:worktree-gc), where a workspace's agent runs, and the /api/v2/workspaces routes. The TS
// source of all of it is the workspace half of lib/tasks.ts.
package worktrees

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/git"
	"github.com/Ppvnx/StackBoard_Server/internal/repos"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// Service owns the workspace table's lifecycle.
type Service struct {
	DB       *sql.DB
	Repos    *repos.Store
	Settings *settings.Store

	// mu serialises provisioning, deprovisioning and the GC. TS relied on its single event loop: a
	// provision wrote its workspace row synchronously, so the orphan sweep's directory listing could
	// never interleave with one — and a GC deprovision could never race a task dragged back and
	// re-provisioned. Go needs the lock to keep both true.
	// Invalidate is lib/tasks invalidateTaskCache (the task model's stats cache + stats.dirty); nil
	// emits stats.dirty alone.
	Invalidate func()

	// ponytail: one global lock — provisions serialise as they did in TS (where they blocked the whole
	// host); per-task locks plus an RWMutex for the sweep if concurrent provisions ever matter.
	mu sync.Mutex
}

// Workspace is one row as the v2 wire carries it (repos.workspaceSchema): 0/1 as booleans, and the
// detached ref (which has no wire field) kept off it.
type Workspace struct {
	ID           int64   `json:"id"`
	TaskID       int64   `json:"task_id"`
	RepoID       int64   `json:"repo_id"`
	RepoName     string  `json:"repo_name"`
	RepoSSHHost  *string `json:"repo_ssh_host"`
	BranchName   *string `json:"branch_name"`
	BaseBranch   string  `json:"base_branch"`
	WorktreePath *string `json:"worktree_path"`
	Status       string  `json:"status"`
	IsPrimary    bool    `json:"is_primary"`
	UseWorktree  bool    `json:"use_worktree"`
	DetachedRef  *string `json:"-"`
}

const wsCols = `w.id, w.task_id, w.repo_id, r.name, r.ssh_host, w.branch_name, w.base_branch, w.worktree_path,
       w.status, w.is_primary, w.use_worktree, w.detached_ref`

func scanWorkspaces(rows *sql.Rows, err error) ([]Workspace, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Workspace{}
	for rows.Next() {
		var w Workspace
		if err := rows.Scan(&w.ID, &w.TaskID, &w.RepoID, &w.RepoName, &w.RepoSSHHost, &w.BranchName, &w.BaseBranch,
			&w.WorktreePath, &w.Status, &w.IsPrimary, &w.UseWorktree, &w.DetachedRef); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// ForTask is a task's workspaces, primary first (archived tasks included — getTask serves them).
func (s *Service) ForTask(taskID int64) ([]Workspace, error) {
	return scanWorkspaces(s.DB.Query(`SELECT `+wsCols+` FROM workspace w JOIN repo r ON r.id = w.repo_id
	  WHERE w.task_id = ? ORDER BY w.is_primary DESC, w.id ASC`, taskID))
}

// OnBoard is every workspace of a NON-archived task (taskID 0 = all), the board's order: task id,
// then primary first. A workspace is reachable only through a task on the board, as in TS (listTasks).
func (s *Service) OnBoard(taskID int64) ([]Workspace, error) {
	q := `SELECT ` + wsCols + ` FROM workspace w JOIN repo r ON r.id = w.repo_id JOIN task t ON t.id = w.task_id
	  WHERE t.archived = 0`
	args := []any{}
	if taskID != 0 {
		q += " AND t.id = ?"
		args = append(args, taskID)
	}
	return scanWorkspaces(s.DB.Query(q+" ORDER BY t.id ASC, w.is_primary DESC, w.id ASC", args...))
}

// Find is one workspace on the board; nil when absent (or its task is archived).
func (s *Service) Find(id int64) (*Workspace, error) {
	all, err := scanWorkspaces(s.DB.Query(`SELECT `+wsCols+` FROM workspace w JOIN repo r ON r.id = w.repo_id
	  JOIN task t ON t.id = w.task_id WHERE t.archived = 0 AND w.id = ?`, id))
	if err != nil || len(all) == 0 {
		return nil, err
	}
	return &all[0], nil
}

func (s *Service) taskExists(id int64) (bool, error) {
	var one int
	err := s.DB.QueryRow("SELECT 1 FROM task WHERE id = ?", id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// Attach attaches a repo to a task (idempotent: an existing row's id comes back). A branch to create
// is cut BEFORE the row is inserted — CreateBranch fails on an existing branch, and failing first
// leaves no half-attached row.
func (s *Service) Attach(taskID, repoID int64, useWorktree bool, baseBranch string, createBranch bool, newBranch string) (int64, error) {
	repo, err := s.Repos.Row(repoID)
	if err != nil {
		return 0, err
	}
	if repo == nil {
		return 0, fmt.Errorf("unknown repo %d", repoID)
	}
	var id int64
	err = s.DB.QueryRow("SELECT id FROM workspace WHERE task_id = ? AND repo_id = ?", taskID, repoID).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	base := baseBranch
	if base == "" {
		base = repo.DefaultBase
	}
	var branch *string
	if createBranch && newBranch != "" {
		if err := git.CreateBranch(repo.Path, newBranch, base); err != nil {
			return 0, err
		}
		branch = &newBranch
	}
	res, err := s.DB.Exec(`INSERT INTO workspace (task_id, repo_id, base_branch, status, use_worktree, branch_name)
	  VALUES (?, ?, ?, 'pending', ?, ?)`, taskID, repoID, base, useWorktree, branch)
	if err != nil {
		return 0, err
	}
	s.invalidate()
	return res.LastInsertId()
}

// SetPrimary elects one workspace its task's primary (the agent's cwd), demoting the incumbent in the
// same transaction. false: no such workspace on the task.
func (s *Service) SetPrimary(taskID, workspaceID int64) (bool, error) {
	var n int64
	err := db.WithTx(context.Background(), s.DB, func(q db.Querier) error {
		ctx := context.Background()
		if _, err := q.ExecContext(ctx, "UPDATE workspace SET is_primary = 0 WHERE task_id = ?", taskID); err != nil {
			return err
		}
		res, err := q.ExecContext(ctx, "UPDATE workspace SET is_primary = 1 WHERE task_id = ? AND id = ?", taskID, workspaceID)
		if err != nil {
			return err
		}
		n, _ = res.RowsAffected()
		return nil
	})
	if err != nil {
		return false, err
	}
	if n > 0 {
		s.invalidate()
	}
	return n > 0, nil
}

// Detach drops a workspace row. The worktree on disk is NOT removed — the GC reclaims it.
func (s *Service) Detach(taskID, workspaceID int64) (bool, error) {
	res, err := s.DB.Exec("DELETE FROM workspace WHERE task_id = ? AND id = ?", taskID, workspaceID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		s.invalidate()
	}
	return n > 0, nil
}

// SetUseWorktree flips run-in-a-worktree vs the repo root. Non-destructive: a worktree stays on disk
// and is reused if flipped back; the caller re-provisions when turning it on.
func (s *Service) SetUseWorktree(taskID, workspaceID int64, on bool) error {
	_, err := s.DB.Exec("UPDATE workspace SET use_worktree = ? WHERE id = ? AND task_id = ?", on, workspaceID, taskID)
	if err == nil {
		s.invalidate()
	}
	return err
}

// Dir is where a workspace's agent runs: its worktree when it has one, else the repo root; "" when
// neither. ONE function: a workspace that fell back to the root is use_worktree=1 with no path, and
// four readers inlining the pick differently silently dropped that repo from the agent's --add-dir.
func Dir(useWorktree bool, worktreePath *string, repoPath string) string {
	if useWorktree && worktreePath != nil && *worktreePath != "" {
		return *worktreePath
	}
	return repoPath
}

// WithRepo is a workspace and its repo row.
type WithRepo struct {
	Workspace Workspace
	Repo      repos.Repo
}

// WithRepos is a task's workspaces with their repos, primary first (workspacesWithRepo).
func (s *Service) WithRepos(taskID int64) ([]WithRepo, error) {
	ws, err := s.ForTask(taskID)
	if err != nil {
		return nil, err
	}
	out := make([]WithRepo, 0, len(ws))
	for _, w := range ws {
		r, err := s.Repos.Row(w.RepoID)
		if err != nil {
			return nil, err
		}
		if r != nil {
			out = append(out, WithRepo{w, *r})
		}
	}
	return out, nil
}

// TaskCwd is a task's primary working directory for a secondary session (resolveTaskCwd): the first
// workspace, primary first, whose Dir resolves. ok false: nothing provisioned — the caller refuses to
// spawn rather than drop a session in $HOME.
func (s *Service) TaskCwd(taskID int64) (repoID int64, repoName, cwd string, ok bool, err error) {
	all, err := s.WithRepos(taskID)
	if err != nil {
		return 0, "", "", false, err
	}
	for _, wr := range all {
		if d := Dir(wr.Workspace.UseWorktree, wr.Workspace.WorktreePath, wr.Repo.Path); d != "" {
			return wr.Repo.ID, wr.Repo.Name, d, true, nil
		}
	}
	return 0, "", "", false, nil
}

// TaskIDByCwd routes a hook that carries only a cwd (getTaskByCwd): an exact worktree match wins, then
// a task with a live run, then the most recently active. 0 when none.
func (s *Service) TaskIDByCwd(cwd string) (int64, error) {
	var id int64
	err := s.DB.QueryRow(`SELECT w.task_id
	     FROM workspace w JOIN repo r ON r.id = w.repo_id
	    WHERE w.worktree_path = ? OR (w.use_worktree = 0 AND r.path = ?)
	    ORDER BY
	      CASE WHEN w.worktree_path = ? THEN 0 ELSE 1 END,
	      CASE WHEN EXISTS (SELECT 1 FROM agent_run ar WHERE ar.task_id = w.task_id AND ar.status IN ('running', 'paused'))
	           THEN 0 ELSE 1 END,
	      COALESCE((SELECT MAX(ar.last_activity_at) FROM agent_run ar WHERE ar.task_id = w.task_id), 0) DESC
	    LIMIT 1`, cwd, cwd, cwd).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// PathInfo is one workspace's on-disk state for the task page (workspacePathsFor).
type PathInfo struct {
	WorkspaceID         int64
	RepoName            string
	RepoPath            string
	CurrentBranch       string // "" = null
	WorktreePath        string // "" = null
	WorktreeProjectDir  string // "" = null
	CanonicalProjectDir string
	ProjectDirState     string // symlink_correct | symlink_wrong | real_dir | missing | no_worktree
	SymlinkTarget       string // "" = absent
	IsPrimary           bool
}

// PathsFor reads each workspace's live branch and project-dir link (one ssh round trip per remote one).
func (s *Service) PathsFor(taskID int64) ([]PathInfo, error) {
	all, err := s.WithRepos(taskID)
	if err != nil {
		return nil, err
	}
	out := make([]PathInfo, 0, len(all))
	for _, wr := range all {
		w, r := wr.Workspace, wr.Repo
		host := r.Host()
		info := PathInfo{WorkspaceID: w.ID, RepoName: r.Name, RepoPath: r.Path, IsPrimary: w.IsPrimary}
		if w.WorktreePath == nil {
			info.CanonicalProjectDir = git.CanonicalProjectDir(r.Path)
			if host != "" {
				if d, err := git.RemoteProjectDir(host, r.Path); err == nil {
					info.CanonicalProjectDir = d
				}
			}
			info.CurrentBranch = git.CurrentBranch(r.Path, host)
			info.ProjectDirState = "no_worktree"
			out = append(out, info)
			continue
		}
		var link git.LinkInfo
		if host != "" {
			link = git.InspectRemoteLink(host, r.Path, *w.WorktreePath)
		} else {
			link = git.InspectLink(r.Path, *w.WorktreePath)
		}
		info.CurrentBranch = git.CurrentBranch(*w.WorktreePath, host)
		info.WorktreePath = *w.WorktreePath
		info.WorktreeProjectDir, info.CanonicalProjectDir = link.WorktreeProjectDir, link.CanonicalProjectDir
		info.ProjectDirState, info.SymlinkTarget = link.State, link.Target
		out = append(out, info)
	}
	return out, nil
}

func (s *Service) invalidate() {
	if s.Invalidate != nil {
		s.Invalidate()
		return
	}
	bus.Default.Emit(bus.StatsDirty, bus.Empty{})
}

func branchPrefix(st *settings.Store) string {
	v, _ := st.Get().Lookup("branch_prefix").(string)
	return v
}

// keepDays is settings.worktree_gc.keep_days (-1 disables the GC).
func keepDays(st *settings.Store) float64 {
	v, ok := st.Get().Lookup("worktree_gc", "keep_days").(float64)
	if !ok {
		return 3
	}
	return v
}
