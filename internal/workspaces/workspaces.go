// Package workspaces is the task↔repo attachment (one `workspace` row per repo a task spans) and
// /api/v2/workspaces: attach, elect the primary, detach, and the one rule for where a workspace's
// agent runs (Dir). Materialising the worktree itself is the git half's (tasks.Worktrees).
package workspaces

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// Service is the workspace store over the task model.
type Service struct {
	DB    *sql.DB
	Tasks *tasks.Service
}

// Wire is the repos group's workspaceSchema (status a strict enum, base_branch a string).
type Wire struct {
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
}

func present(w tasks.Workspace) Wire {
	out := Wire{ID: w.ID, TaskID: w.TaskID, RepoID: w.RepoID, RepoName: w.RepoName, RepoSSHHost: w.RepoSSHHost,
		BranchName: w.BranchName, WorktreePath: w.WorktreePath, Status: w.Status, IsPrimary: w.IsPrimary,
		UseWorktree: w.UseWorktree}
	if w.BaseBranch != nil {
		out.BaseBranch = *w.BaseBranch
	}
	return out
}

// All is lookup.ts allWorkspaces: read through the BOARD (listTasks), so an archived task's
// workspaces are invisible here, exactly as in TS.
func (s *Service) All(ctx context.Context, taskID *int64) ([]tasks.Workspace, error) {
	ts, err := s.Tasks.List(ctx)
	if err != nil {
		return nil, err
	}
	out := []tasks.Workspace{}
	for _, t := range ts {
		if taskID == nil || t.ID == *taskID {
			out = append(out, t.Workspaces...)
		}
	}
	return out, nil
}

// Find is lookup.ts findWorkspace.
func (s *Service) Find(ctx context.Context, id int64) (*tasks.Workspace, error) {
	all, err := s.All(ctx, nil)
	if err != nil {
		return nil, err
	}
	for i := range all {
		if all[i].ID == id {
			return &all[i], nil
		}
	}
	return nil, nil
}

// Attach is attachRepoToTask: idempotent (an existing row's id is answered as-is); a requested
// branch is cut BEFORE the row is inserted, so a git failure leaves no half-attached row.
func (s *Service) Attach(ctx context.Context, taskID, repoID int64, useWorktree bool, baseBranch string, createBranch bool, newBranch string) (int64, error) {
	var path, defaultBase string
	err := s.DB.QueryRowContext(ctx, `SELECT path, default_base FROM repo WHERE id = ?`, repoID).Scan(&path, &defaultBase)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("unknown repo %d", repoID)
	}
	if err != nil {
		return 0, err
	}
	var existing int64
	switch err := s.DB.QueryRowContext(ctx, `SELECT id FROM workspace WHERE task_id = ? AND repo_id = ?`, taskID, repoID).Scan(&existing); {
	case err == nil:
		return existing, nil
	case !errors.Is(err, sql.ErrNoRows):
		return 0, err
	}
	base := baseBranch
	if base == "" {
		base = defaultBase
	}
	var branch *string
	if createBranch && newBranch != "" {
		branch = &newBranch
		if s.Tasks.Worktrees == nil {
			return 0, errors.New("branch creation is unavailable")
		}
		if err := s.Tasks.Worktrees.CreateBranch(ctx, path, newBranch, base); err != nil {
			return 0, err
		}
	}
	res, err := s.DB.ExecContext(ctx, `INSERT INTO workspace (task_id, repo_id, base_branch, status, use_worktree, branch_name)
        VALUES (?, ?, ?, 'pending', ?, ?)`, taskID, repoID, base, useWorktree, branch)
	if err != nil {
		return 0, err
	}
	s.Tasks.InvalidateCache()
	return res.LastInsertId()
}

// SetPrimary is setPrimaryWorkspace: demotes the incumbent and promotes this one in one transaction.
func (s *Service) SetPrimary(ctx context.Context, taskID, workspaceID int64) (bool, error) {
	ok := false
	err := db.WithTx(ctx, s.DB, func(q db.Querier) error {
		if _, err := q.ExecContext(ctx, `UPDATE workspace SET is_primary = 0 WHERE task_id = ?`, taskID); err != nil {
			return err
		}
		res, err := q.ExecContext(ctx, `UPDATE workspace SET is_primary = 1 WHERE task_id = ? AND id = ?`, taskID, workspaceID)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		ok = n > 0
		return nil
	})
	if ok {
		s.Tasks.InvalidateCache()
	}
	return ok, err
}

// Detach is detachWorkspace: drops the row only — the worktree on disk is left for the GC.
func (s *Service) Detach(ctx context.Context, taskID, workspaceID int64) (bool, error) {
	res, err := s.DB.ExecContext(ctx, `DELETE FROM workspace WHERE task_id = ? AND id = ?`, taskID, workspaceID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		s.Tasks.InvalidateCache()
	}
	return n > 0, nil
}

// Repo is the slice of a repo row a workspace's caller needs.
type Repo struct {
	ID      int64
	Name    string
	Path    string
	SSHHost *string
}

// WithRepo is workspacesWithRepo: the task's workspaces (primary first) with their repos.
func (s *Service) WithRepo(ctx context.Context, taskID int64) ([]tasks.Workspace, []Repo, error) {
	t, err := s.Tasks.Get(ctx, taskID)
	if err != nil || t == nil {
		return nil, nil, err
	}
	repos := make([]Repo, len(t.Workspaces))
	for i, w := range t.Workspaces {
		r := &repos[i]
		if err := s.DB.QueryRowContext(ctx, `SELECT id, name, path, ssh_host FROM repo WHERE id = ?`, w.RepoID).
			Scan(&r.ID, &r.Name, &r.Path, &r.SSHHost); err != nil {
			return nil, nil, err
		}
	}
	return t.Workspaces, repos, nil
}

// Dir is workspaceDir — THE rule for where a workspace's agent runs: the worktree when it uses one
// AND has a path, else the repo root. A workspace that fell back to the root is use_worktree=1 with
// worktree_path NULL; four readers once inlined the ternary differently and silently dropped that
// repo from the agent's --add-dir list. "" only when there is no repo path either.
func Dir(w tasks.Workspace, repoPath string) string {
	if w.UseWorktree && w.WorktreePath != nil && *w.WorktreePath != "" {
		return *w.WorktreePath
	}
	return repoPath
}

// ResolveTaskCwd is resolveTaskCwd: the first workspace (primary first) whose Dir resolves, or
// ok=false — the caller then refuses to spawn rather than drop a session into $HOME.
func (s *Service) ResolveTaskCwd(ctx context.Context, taskID int64) (repo Repo, cwd string, ok bool, err error) {
	ws, repos, err := s.WithRepo(ctx, taskID)
	if err != nil {
		return Repo{}, "", false, err
	}
	for i, w := range ws {
		if d := Dir(w, repos[i].Path); d != "" {
			return repos[i], d, true, nil
		}
	}
	return Repo{}, "", false, nil
}

// Register mounts /api/v2/workspaces.
func Register(mux *http.ServeMux, s *Service) {
	mux.HandleFunc("GET /api/v2/workspaces", api.Handle(s.listRoute))
	mux.HandleFunc("POST /api/v2/workspaces", api.Handle(s.createRoute))
	mux.HandleFunc("GET /api/v2/workspaces/{id}", api.Handle(s.getRoute))
	mux.HandleFunc("PATCH /api/v2/workspaces/{id}", api.Handle(s.patchRoute))
	mux.HandleFunc("DELETE /api/v2/workspaces/{id}", api.Handle(s.deleteRoute))
}

func pathID(raw, what string) (int64, error) {
	id, ok := tasks.PathID(raw)
	if !ok {
		return 0, api.Invalid(fmt.Sprintf("invalid %s id: %q", what, raw), nil)
	}
	return id, nil
}

func (s *Service) listRoute(r *http.Request) (any, error) {
	ctx := r.Context()
	var taskID *int64
	if raw, ok := r.URL.Query()["task_id"]; ok && len(raw) > 0 {
		id, err := pathID(raw[0], "task")
		if err != nil {
			return nil, err
		}
		t, err := s.Tasks.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		if t == nil {
			return nil, api.NotFound("task")
		}
		taskID = &id
	}
	all, err := s.All(ctx, taskID)
	if err != nil {
		return nil, err
	}
	out := make([]Wire, len(all))
	for i, w := range all {
		out[i] = present(w)
	}
	return map[string]any{"items": out}, nil
}

func (s *Service) createRoute(r *http.Request) (any, error) {
	ctx := r.Context()
	b := struct {
		TaskID        int64  `json:"task_id"`
		RepoID        int64  `json:"repo_id"`
		UseWorktree   *bool  `json:"use_worktree"`
		BaseBranch    string `json:"base_branch"`
		CreateBranch  bool   `json:"create_branch"`
		NewBranchName string `json:"new_branch_name"`
	}{}
	if err := api.ReadJSON(r, &b); err != nil {
		return nil, err
	}
	t, err := s.Tasks.Get(ctx, b.TaskID)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return nil, api.NotFound("task")
	}
	var one int
	if err := s.DB.QueryRowContext(ctx, `SELECT 1 FROM repo WHERE id = ?`, b.RepoID).Scan(&one); errors.Is(err, sql.ErrNoRows) {
		return nil, api.NotFound("repo")
	} else if err != nil {
		return nil, err
	}
	useWorktree := b.UseWorktree == nil || *b.UseWorktree
	id, err := s.Attach(ctx, b.TaskID, b.RepoID, useWorktree, b.BaseBranch, b.CreateBranch, b.NewBranchName)
	if err != nil {
		return nil, api.Invalid(err.Error(), nil)
	}
	if t, err = s.Tasks.Get(ctx, b.TaskID); err != nil {
		return nil, err
	}
	hasPrimary := false
	for _, w := range t.Workspaces {
		hasPrimary = hasPrimary || w.IsPrimary
	}
	if !hasPrimary {
		if _, err := s.SetPrimary(ctx, b.TaskID, id); err != nil {
			return nil, err
		}
	}
	if s.Tasks.Worktrees != nil {
		if err := s.Tasks.Worktrees.Provision(ctx, b.TaskID); err != nil {
			return nil, api.Invalid(err.Error(), nil)
		}
	}
	return s.found(ctx, id)
}

func (s *Service) found(ctx context.Context, id int64) (any, error) {
	w, err := s.Find(ctx, id)
	if err != nil {
		return nil, err
	}
	if w == nil {
		return nil, api.NotFound("workspace")
	}
	return present(*w), nil
}

func (s *Service) getRoute(r *http.Request) (any, error) {
	id, err := pathID(r.PathValue("id"), "workspace")
	if err != nil {
		return nil, err
	}
	return s.found(r.Context(), id)
}

func (s *Service) patchRoute(r *http.Request) (any, error) {
	ctx := r.Context()
	id, err := pathID(r.PathValue("id"), "workspace")
	if err != nil {
		return nil, err
	}
	var b struct {
		IsPrimary *bool `json:"is_primary"`
	}
	if err := api.ReadJSON(r, &b); err != nil {
		return nil, err
	}
	w, err := s.Find(ctx, id)
	if err != nil {
		return nil, err
	}
	if w == nil {
		return nil, api.NotFound("workspace")
	}
	if b.IsPrimary != nil && *b.IsPrimary {
		if _, err := s.SetPrimary(ctx, w.TaskID, w.ID); err != nil {
			return nil, err
		}
	}
	return s.found(ctx, w.ID)
}

// deleteRoute drops the row and re-elects workspaces[0] as primary if none is left. The worktree on
// disk is NOT removed (the GC reclaims it).
func (s *Service) deleteRoute(r *http.Request) (any, error) {
	ctx := r.Context()
	id, err := pathID(r.PathValue("id"), "workspace")
	if err != nil {
		return nil, err
	}
	w, err := s.Find(ctx, id)
	if err != nil {
		return nil, err
	}
	if w == nil {
		return nil, api.NotFound("workspace")
	}
	if _, err := s.Detach(ctx, w.TaskID, w.ID); err != nil {
		return nil, err
	}
	t, err := s.Tasks.Get(ctx, w.TaskID)
	if err != nil {
		return nil, err
	}
	if t != nil && len(t.Workspaces) > 0 {
		hasPrimary := false
		for _, x := range t.Workspaces {
			hasPrimary = hasPrimary || x.IsPrimary
		}
		if !hasPrimary {
			if _, err := s.SetPrimary(ctx, t.ID, t.Workspaces[0].ID); err != nil {
				return nil, err
			}
		}
	}
	return map[string]bool{"deleted": true}, nil
}
