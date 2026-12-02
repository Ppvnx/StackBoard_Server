//go:build conformance

package conformance_test

// The read-only PR reviewer's worktree (workspace.detached_ref): a worktree pinned, DETACHED, to
// `pull/<n>/head`, brought to the PR's current tip on every provision, carrying the repo's
// auto-memory symlink. Driven through `POST /api/v2/workspaces`, the one route that provisions
// without spawning a session. The ref is set straight on the host's row — there is deliberately no
// wire field for it. Fully offline: `origin` is a bare repo on disk serving `refs/pull/1/head` the
// way GitHub does.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

// prReviewWorktreeMemoryDir is ~/.claude/projects/<encoded>: '/' and '.' → '-'.
func prReviewWorktreeMemoryDir(p string) string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude", "projects", strings.NewReplacer("/", "-", ".", "-").Replace(p))
}

func prReviewWorktreeGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	return strings.TrimSpace(Git(t, dir, args...))
}

// prReviewWorktreePushHead commits file on the `pr` branch of work and publishes it as PR #1's head.
func prReviewWorktreePushHead(t *testing.T, work, file, contents string) string {
	t.Helper()
	Git(t, work, "checkout", "-q", "pr")
	Commit(t, work, file, contents, "pr: "+file)
	sha := prReviewWorktreeGit(t, work, "rev-parse", "HEAD")
	Git(t, work, "push", "-q", "-f", "origin", "pr:refs/pull/1/head")
	Git(t, work, "checkout", "-q", "main")
	return sha
}

func TestPrReviewWorktree(t *testing.T) {
	t.Run("PR reviewer worktree — detached at pull/<n>/head", func(t *testing.T) {
		tmp, err := os.MkdirTemp("", fmt.Sprintf("sb-pr-review-wt-%d-", os.Getpid()))
		if err != nil {
			t.Fatal(err)
		}
		origin, work := filepath.Join(tmp, "origin.git"), filepath.Join(tmp, "work")
		var worktreePath string
		t.Cleanup(func() {
			if worktreePath != "" {
				os.RemoveAll(prReviewWorktreeMemoryDir(worktreePath))
			}
			os.RemoveAll(prReviewWorktreeMemoryDir(work))
			os.RemoveAll(tmp)
		})
		Git(t, tmp, "init", "-q", "--bare", origin)
		if err := os.Mkdir(work, 0o755); err != nil {
			t.Fatal(err)
		}
		Git(t, work, "init", "-q", "-b", "main")
		Commit(t, work, "README.md", "# fixture\n", "initial")
		Git(t, work, "remote", "add", "origin", origin)
		Git(t, work, "push", "-q", "origin", "main")
		Git(t, work, "branch", "pr")
		repo := API(t, "POST", "/api/v2/repos", J{"path": work}).Get("id").Int()
		task := API(t, "POST", "/api/v2/tasks", J{
			"title": "Review: fixture#1", "jira_key": strings.ToUpper(Uniq("SBPRWT")),
			"repo_ids": A{repo}, "no_worktree_repo_ids": A{repo},
		}).Get("id").Int()
		Exec(t, `UPDATE workspace SET use_worktree = 1, detached_ref = 'pull/1/head' WHERE task_id = ?`, task)
		provision := func() V {
			return API(t, "POST", "/api/v2/workspaces", J{"task_id": task, "repo_id": repo, "use_worktree": true})
		}
		read := func(file string) string {
			b, _ := os.ReadFile(filepath.Join(worktreePath, file))
			return string(b)
		}

		t.Run("provisions a detached worktree at the PR's head, with the memory symlink", func(t *testing.T) {
			head := prReviewWorktreePushHead(t, work, "feature.txt", "v1\n")
			ws := provision()
			worktreePath = ws.Get("worktree_path").Str()
			True(t, worktreePath != "", "a worktree path")
			_, err := os.Stat(filepath.Join(worktreePath, ".git"))
			True(t, err == nil, "a real worktree")
			True(t, ws.Get("branch_name").Null(), "no branch of its own")
			Eq(t, prReviewWorktreeGit(t, worktreePath, "rev-parse", "HEAD"), head)
			Eq(t, prReviewWorktreeGit(t, worktreePath, "branch", "--show-current"), "", "detached")
			fi, err := os.Lstat(prReviewWorktreeMemoryDir(worktreePath))
			True(t, err == nil && fi.Mode()&os.ModeSymlink != 0, "the repo's auto-memory is shared into the worktree")
		})

		t.Run("re-fetches and resets to the PR's new tip on the next provision", func(t *testing.T) {
			// Local junk in a read-only reviewer's tree is nobody's work — `-f` drops it.
			if err := os.WriteFile(filepath.Join(worktreePath, "README.md"), []byte("scribbled\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			head := prReviewWorktreePushHead(t, work, "feature.txt", "v2\n")
			provision()
			Eq(t, prReviewWorktreeGit(t, worktreePath, "rev-parse", "HEAD"), head)
			Eq(t, prReviewWorktreeGit(t, worktreePath, "branch", "--show-current"), "", "still detached")
			Eq(t, read("README.md"), "# fixture\n")
			Eq(t, read("feature.txt"), "v2\n")
		})
	})
}
