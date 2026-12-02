package worktrees

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"

	"github.com/Ppvnx/StackBoard_Server/internal/git"
	"github.com/Ppvnx/StackBoard_Server/internal/repos"
)

// Provision materialises every workspace of a task: its worktree (or the repo root) and the Claude
// project-dir link. captureSource (orchestrator spawns) first commits + pushes the SOURCE checkout's
// local work, since worktrees cut from origin/<base> cannot otherwise see it.
//
// Per workspace, in order: no-worktree → mark created; realign a stored worktree to the key-derived
// path/branch (best-effort); a branch parked in the repo ROOT is taken back (clean tree) or the
// workspace runs in the root; a detached ref is re-synced on EVERY provision; otherwise the worktree
// is created unless status, path AND the .git on disk all say it exists; the link is always ensured.
// Any failure marks the row failed and is returned (the workspaces route turns it into a 400).
//
// Provision and the rest take a ctx so *Service satisfies tasks.Worktrees as-is; like TS, the git ops
// themselves are not cancellable (a half-cancelled `worktree add` is the state this code recovers from).
func (s *Service) Provision(_ context.Context, taskID int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.provision(taskID, false)
}

// ProvisionCapturing is Provision with captureSource (orchestrator spawns).
func (s *Service) ProvisionCapturing(_ context.Context, taskID int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.provision(taskID, true)
}

// CreateBranch cuts branch in the repo ROOT from origin/<base>, else <base> (an existing branch is
// refused). Done BEFORE a workspace row is inserted, so a failure leaves nothing half-attached.
func (s *Service) CreateBranch(_ context.Context, repoPath, branch, base string) error {
	return git.CreateBranch(repoPath, branch, base)
}

func (s *Service) provision(taskID int64, captureSource bool) error {
	var key string
	err := s.DB.QueryRow("SELECT jira_key FROM task WHERE id = ?", taskID).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("task %d not found", taskID)
	}
	if err != nil {
		return err
	}
	ws, err := s.ForTask(taskID)
	if err != nil {
		return err
	}
	prefix := branchPrefix(s.Settings)
	setRow := func(w Workspace, path, branch *string, status string) error {
		_, err := s.DB.Exec("UPDATE workspace SET worktree_path = ?, branch_name = ?, status = ? WHERE id = ?", path, branch, status, w.ID)
		return err
	}
	for _, w := range ws {
		repo, err := s.Repos.Row(w.RepoID)
		if err != nil {
			return err
		}
		if repo == nil {
			continue
		}
		host := repo.Host()
		if captureSource {
			switch c := git.CaptureLocalChanges(repo.Path, w.BaseBranch, host); c.State {
			case "captured", "pushed-ahead":
				log.Printf("[provision] %s: local changes %s for %s", repo.Name, c.State, key)
			case "wrong-branch":
				log.Printf("[provision] %s: NOT capturing local changes — checkout is on '%s', not the base branch; agents won't see them", repo.Name, c.Branch)
			case "failed":
				log.Printf("[provision] %s: local-change capture failed: %s", repo.Name, c.Detail)
			}
		}
		// No worktree: the agent runs in the repo root; nothing to create, no link to lay down.
		if !w.UseWorktree {
			if w.Status != "created" {
				if _, err := s.DB.Exec("UPDATE workspace SET worktree_path = NULL, status = 'created' WHERE id = ?", w.ID); err != nil {
					return err
				}
			}
			continue
		}
		// Self-heal a worktree stranded on an OLD key after a re-key. A live session locking it makes
		// the move fail: keep the old path this run rather than failing the launch.
		if w.WorktreePath != nil && w.BranchName != nil {
			if p, b, err := s.realign(w, *repo, key, prefix); err != nil {
				log.Printf("[provision] %s: worktree realign to %s failed: %v", repo.Name, key, err)
			} else {
				w.WorktreePath, w.BranchName = &p, &b
			}
		}
		path := ""
		if w.WorktreePath != nil {
			path = *w.WorktreePath
		} else if path, err = git.WorktreePathFor(key, repo.Name, host); err != nil {
			return err
		}
		branch := git.BranchNameFor(prefix, key)
		if w.BranchName != nil {
			branch = *w.BranchName
		}
		// The repo's OWN checkout sits on this branch, so git cannot check it out twice. Take it back
		// (non-destructive on a clean tree — the worktree checks the commits out); on a dirty tree the
		// work is the user's, so the workspace runs in the root instead of parking as failed on a
		// directory that was never created.
		if w.DetachedRef == nil && !git.WorktreeExists(path, host) && git.CurrentBranch(repo.Path, host) == branch {
			if git.ReleaseBranchFromRoot(repo.Path, w.BaseBranch, host) {
				log.Printf("[provision] %s: %s was on '%s' — switched it to '%s' so the worktree can own the branch", repo.Name, repo.Path, branch, w.BaseBranch)
			} else {
				log.Printf("[provision] %s: %s is on '%s' with local changes — running in the repo root, no worktree", repo.Name, repo.Path, branch)
				if err := setRow(w, nil, &branch, "created"); err != nil {
					return err
				}
				continue
			}
		}
		if err := s.materialise(w, *repo, path, branch); err != nil {
			var b *string
			if w.DetachedRef == nil {
				b = &branch
			}
			_ = setRow(w, &path, b, "failed")
			s.invalidate()
			return err
		}
	}
	s.invalidate()
	return nil
}

// materialise creates/refreshes one workspace's worktree and (re)ensures its project-dir link.
func (s *Service) materialise(w Workspace, repo repos.Repo, path, branch string) error {
	host := repo.Host()
	switch {
	case w.DetachedRef != nil:
		if err := git.SyncDetachedWorktree(repo.Path, path, *w.DetachedRef, host); err != nil {
			return err
		}
		if _, err := s.DB.Exec("UPDATE workspace SET worktree_path = ?, branch_name = NULL, status = 'created' WHERE id = ?", path, w.ID); err != nil {
			return err
		}
	case w.Status != "created" || w.WorktreePath == nil || !git.WorktreeExists(path, host):
		// Never trust the status alone: an interrupted add or a deleted dir left rows 'created' while
		// the agent launched into a missing cwd.
		_ = git.FetchOrigin(repo.Path, host)
		if err := git.CreateWorktree(repo.Path, path, branch, w.BaseBranch, host); err != nil {
			return err
		}
		if _, err := s.DB.Exec("UPDATE workspace SET worktree_path = ?, branch_name = ?, status = 'created' WHERE id = ?", path, branch, w.ID); err != nil {
			return err
		}
	}
	if host != "" {
		// Best-effort remotely: a failed link must not fail a worktree that is fine.
		if err := git.LinkRemoteWorktree(host, repo.Path, path); err != nil {
			log.Printf("[tasks] remote project-dir link failed for %s: %v", repo.Name, err)
		}
		return nil
	}
	return git.LinkWorktree(repo.Path, path)
}

// realign moves a provisioned worktree + local branch to the key-derived path/branch (after a re-key
// from SB-* to a real Jira key) and repoints the row only once the move landed.
func (s *Service) realign(w Workspace, repo repos.Repo, key, prefix string) (string, string, error) {
	host := repo.Host()
	path, err := git.WorktreePathFor(key, repo.Name, host)
	if err != nil {
		return "", "", err
	}
	branch := git.BranchNameFor(prefix, key)
	if !w.UseWorktree || w.WorktreePath == nil || w.BranchName == nil {
		return path, branch, nil
	}
	if *w.WorktreePath == path && *w.BranchName == branch {
		return path, branch, nil
	}
	if err := git.MoveWorktreeAndBranch(repo.Path, *w.WorktreePath, path, *w.BranchName, branch, host); err != nil {
		return "", "", err
	}
	if _, err := s.DB.Exec("UPDATE workspace SET worktree_path = ?, branch_name = ? WHERE id = ?", path, branch, w.ID); err != nil {
		return "", "", err
	}
	return path, branch, nil
}

// RealignToKey migrates every provisioned worktree + branch of a task to newKey's path/branch — the
// first half of adoptJiraKey, run BEFORE any row is touched: a refused `git worktree move` (a live
// session holding it) returns the error and leaves the task and the absorbed shell intact.
// Unprovisioned workspaces need nothing: their next provision derives from the new key.
func (s *Service) RealignToKey(_ context.Context, taskID int64, newKey string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ws, err := s.ForTask(taskID)
	if err != nil {
		return err
	}
	prefix := branchPrefix(s.Settings)
	for _, w := range ws {
		repo, err := s.Repos.Row(w.RepoID)
		if err != nil {
			return err
		}
		if repo == nil {
			continue
		}
		if _, _, err := s.realign(w, *repo, newKey, prefix); err != nil {
			return err
		}
	}
	s.invalidate()
	return nil
}

// Deprovision tears down a task's worktrees: the processes still rooted in each (dev servers a dead
// session leaked) are killed first, then `git worktree remove` (force: a dirty tree still goes), and
// the row is marked removed even when a remote removal was only fired off — the orphan GC re-lists
// the disk rather than trusting this.
func (s *Service) Deprovision(_ context.Context, taskID int64, force bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deprovision(taskID, force)
}

func (s *Service) deprovision(taskID int64, force bool) error {
	ws, err := s.ForTask(taskID)
	if err != nil {
		return err
	}
	for _, w := range ws {
		if w.Status == "removed" || w.WorktreePath == nil {
			continue
		}
		repo, err := s.Repos.Row(w.RepoID)
		if err != nil {
			return err
		}
		if repo == nil {
			continue
		}
		git.KillWorktreeProcesses(*w.WorktreePath, repo.Host())
		git.RemoveWorktree(repo.Path, *w.WorktreePath, force, repo.Host())
		if _, err := s.DB.Exec("UPDATE workspace SET status = 'removed' WHERE id = ?", w.ID); err != nil {
			return err
		}
	}
	s.invalidate()
	return nil
}
