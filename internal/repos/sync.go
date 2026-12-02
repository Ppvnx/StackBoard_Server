package repos

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/git"
)

// SyncResult is POST /api/v2/repos/{id}/sync's answer (repos.repoSyncSchema).
type SyncResult struct {
	Repo           Repo     `json:"repo"`
	Renamed        bool     `json:"renamed"`
	PreviousPath   string   `json:"previous_path"`
	Branch         string   `json:"branch"`
	MovedWorktrees []string `json:"moved_worktrees"`
	Warnings       []string `json:"warnings"`
}

const syncGitTimeout = 120 * time.Second

func syncGit(dir string, args ...string) (string, error) {
	out, err := git.Run(dir, "", syncGitTimeout, args...)
	return strings.TrimSpace(out), err
}

// resolveRemote: origin when it exists, else the first configured remote.
func resolveRemote(repoPath string) (string, error) {
	out, err := syncGit(repoPath, "remote")
	if err != nil {
		return "", err
	}
	var remotes []string
	for _, r := range strings.Split(out, "\n") {
		if r = strings.TrimSpace(r); r != "" {
			remotes = append(remotes, r)
		}
	}
	if len(remotes) == 0 {
		return "", errors.New("this checkout has no git remote")
	}
	for _, r := range remotes {
		if r == "origin" {
			return r, nil
		}
	}
	return remotes[0], nil
}

// remoteIdentity is what the remote CURRENTLY calls the repo. For GitHub that must come from the API —
// the rename redirect keeps the old URL working, so the URL is stale by definition; `gh api` follows
// the redirect and answers the new full_name. Any other remote's URL IS the answer. Empty name: nothing
// authoritative could be read (no gh, offline), which degrades the sync to its fetch/checkout half.
func remoteIdentity(url string, ghToken func(owner string) string) (name, fullName string) {
	slug := OwnerRepoFromRemote(url)
	if slug == "" {
		base := filepath.Base(strings.TrimRight(url, "/"))
		if strings.TrimRight(url, "/") == "" {
			base = ""
		}
		return strings.TrimSuffix(base, ".git"), ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "gh", "api", "repos/"+slug, "--jq", ".full_name")
	if ghToken != nil {
		if tok := ghToken(strings.Split(slug, "/")[0]); tok != "" {
			cmd.Env = append(os.Environ(), "GH_TOKEN="+tok)
		}
	}
	out, err := cmd.Output()
	if err != nil {
		return "", ""
	}
	fullName = strings.TrimSpace(string(out))
	if i := strings.LastIndex(fullName, "/"); i >= 0 {
		return fullName[i+1:], fullName
	}
	return fullName, fullName
}

// rewriteRemoteURL swaps the URL's owner/name for the one the remote reports, keeping the ssh-vs-https
// form it was cloned with.
func rewriteRemoteURL(url, oldSlug, newSlug string) string {
	re := regexp.MustCompile(`(?i)` + regexp.QuoteMeta(oldSlug) + `(\.git)?$`)
	m := re.FindStringSubmatchIndex(url)
	if m == nil {
		return url
	}
	suffix := ""
	if m[2] >= 0 {
		suffix = url[m[2]:m[3]]
	}
	return url[:m[0]] + newSlug + suffix
}

// Sync is "Sync with Remote": follow an upstream RENAME — the directory, `git worktree repair`, the
// remote URL, the canonical Claude project dir, every task worktree — then fetch, re-resolve the
// default branch from the remote's HEAD, check it out and fast-forward, and write the identity in ONE
// row update. The new name is read from the remote, never typed. Local repos only. After the rename
// lands nothing is fatal: every later step is best-effort and reported in Warnings.
//
// ghToken picks the gh account for a GitHub owner (github-outbound ghTokenForOwner); nil = gh's own.
func (s *Store) Sync(id int64, ghToken func(owner string) string) (*SyncResult, error) {
	repo, err := s.Get(id)
	if err != nil {
		return nil, err
	}
	if repo == nil {
		return nil, fmt.Errorf("repo %d not found", id)
	}
	if repo.SSHHost != nil {
		return nil, errors.New("sync is not supported for remote (ssh) repos")
	}
	if _, err := os.Stat(filepath.Join(repo.Path, ".git")); err != nil {
		return nil, fmt.Errorf("%s is gone from disk", repo.Path)
	}

	warnings := []string{}
	prev := repo.Path
	remote, err := resolveRemote(repo.Path)
	if err != nil {
		return nil, err
	}
	url, _ := syncGit(repo.Path, "remote", "get-url", remote)
	var remoteName, fullName string
	if url != "" {
		remoteName, fullName = remoteIdentity(url, ghToken)
	}
	renamed := remoteName != "" && remoteName != filepath.Base(repo.Path)

	path := repo.Path
	// What the checkout's remote says NOW: an origin re-pointed by hand is adopted too — the cached URL
	// picks a session's gh account, and a stale one hands it a token that cannot see the repo.
	remoteURL := repo.RemoteURL
	if url != "" {
		remoteURL = &url
	}
	moved := []string{}

	if renamed {
		path = filepath.Join(filepath.Dir(repo.Path), remoteName)
		if _, err := os.Lstat(path); err == nil {
			return nil, fmt.Errorf("%s already exists — move it aside first", path)
		}
		if err := os.Rename(repo.Path, path); err != nil {
			return nil, err
		}
		// Every linked worktree's .git points INTO the directory just moved; repair before anything
		// (the worktree moves below) uses one.
		if _, err := syncGit(path, "worktree", "repair"); err != nil {
			warnings = append(warnings, "git worktree repair failed: "+err.Error())
		}
		if oldSlug := OwnerRepoFromRemote(url); oldSlug != "" && fullName != "" && fullName != oldSlug && url != "" {
			next := rewriteRemoteURL(url, oldSlug, fullName)
			remoteURL = &next
			if _, err := syncGit(path, "remote", "set-url", remote, next); err != nil {
				warnings = append(warnings, fmt.Sprintf("could not update the %s URL: %s", remote, err))
			}
		}
		// History + memory/ live under a dir named for the OLD path: move them before anything re-links.
		if err := git.RenameCanonicalProjectDir(prev, path); err != nil {
			warnings = append(warnings, "could not move the repo's claude project dir: "+err.Error())
		}
		next := *repo
		next.Path, next.Name = path, remoteName
		m, err := s.moveWorktrees(next, &warnings)
		if err != nil {
			return nil, err
		}
		moved = m
	}

	if _, err := syncGit(path, "fetch", remote, "--prune"); err != nil {
		warnings = append(warnings, "fetch failed: "+err.Error())
	}
	// Re-point <remote>/HEAD at the remote's default branch NOW, so a master → main rename lands.
	_, _ = syncGit(path, "remote", "set-head", remote, "-a")
	// Adopt the detected branch only once it is checked out: offline, detection guesses main/master,
	// and writing that into default_base would cut every future worktree from a branch that may not exist.
	detected := git.DetectDefaultBranch(path, "", remote)
	base := repo.DefaultBase
	if _, err := syncGit(path, "checkout", detected); err != nil {
		warnings = append(warnings, fmt.Sprintf("could not check out %s: %s", detected, err))
	} else {
		base = detected
		if _, err := syncGit(path, "merge", "--ff-only", remote+"/"+detected); err != nil {
			warnings = append(warnings, fmt.Sprintf("%s could not fast-forward: %s", detected, err))
		}
	}

	name := repo.Name
	if renamed {
		name = remoteName
	}
	if err := s.SetIdentity(id, name, path, remoteURL, base); err != nil {
		return nil, err
	}
	updated, err := s.Get(id)
	if err != nil {
		return nil, err
	}
	if updated == nil {
		return nil, fmt.Errorf("repo %d vanished", id)
	}
	return &SyncResult{Repo: *updated, Renamed: renamed, PreviousPath: prev, Branch: base, MovedWorktrees: moved, Warnings: warnings}, nil
}

// moveWorktrees follows the rename into every task worktree of the repo (its last path segment is the
// repo name). Per-worktree best-effort: a live session's lock refusing one move must not strand the
// rest. A worktree already gone just has its stored path rewritten (provisioning reuses it) and is not
// reported as moved.
func (s *Store) moveWorktrees(repo Repo, warnings *[]string) ([]string, error) {
	rows, err := s.DB.Query(`SELECT w.id, w.worktree_path, w.branch_name, t.jira_key
	   FROM workspace w JOIN task t ON t.id = w.task_id
	  WHERE w.repo_id = ? AND w.use_worktree = 1 AND w.worktree_path IS NOT NULL`, repo.ID)
	if err != nil {
		return nil, err
	}
	type row struct {
		id           int64
		path, branch string
		key          string
	}
	var all []row
	for rows.Next() {
		var r row
		var branch *string
		if err := rows.Scan(&r.id, &r.path, &branch, &r.key); err != nil {
			rows.Close()
			return nil, err
		}
		if branch != nil {
			r.branch = *branch
		}
		all = append(all, r)
	}
	rows.Close()

	moved := []string{}
	changed := false
	for _, r := range all {
		next, err := git.WorktreePathFor(r.key, repo.Name, "")
		if err != nil || next == r.path {
			continue
		}
		if !git.WorktreeExists(r.path, "") {
			if _, err := s.DB.Exec("UPDATE workspace SET worktree_path = ? WHERE id = ?", next, r.id); err != nil {
				return moved, err
			}
			changed = true
			continue
		}
		// The branch is named for the task, not the repo — nothing to rename.
		if err := git.MoveWorktreeAndBranch(repo.Path, r.path, next, r.branch, r.branch, ""); err != nil {
			*warnings = append(*warnings, fmt.Sprintf("%s: worktree not moved — %s", r.key, err))
			continue
		}
		if _, err := s.DB.Exec("UPDATE workspace SET worktree_path = ? WHERE id = ?", next, r.id); err != nil {
			return moved, err
		}
		err = git.UnlinkWorktreeProjectDir(repo.Path, r.path)
		if err == nil {
			err = git.LinkWorktree(repo.Path, next)
		}
		if err != nil {
			*warnings = append(*warnings, fmt.Sprintf("%s: worktree not moved — %s", r.key, err))
			continue
		}
		moved = append(moved, next)
		changed = true
	}
	if changed {
		s.invalidate()
	}
	return moved, nil
}
