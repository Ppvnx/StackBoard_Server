package git_test

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/git"
	"github.com/Ppvnx/StackBoard_Server/internal/git/gittest"
)

func TestPureLeaves(t *testing.T) {
	for in, want := range map[string]string{"": "''", "abc": "abc", "a/b.c:d=e@f,g+h-i_j": "a/b.c:d=e@f,g+h-i_j",
		"a b": "'a b'", "it's": `'it'\''s'`, "$HOME": "'$HOME'"} {
		if got := git.ShellQuote(in); got != want {
			t.Errorf("ShellQuote(%q) = %q, want %q", in, got, want)
		}
	}
	if got := git.Slugify("  SB-12 Fix: the Thing!! "); got != "sb-12-fix-the-thing" {
		t.Errorf("Slugify = %q", got)
	}
	if got := git.BranchNameFor("Oct.O", "ABC-1549"); got != "oct-o/abc-1549" {
		t.Errorf("BranchNameFor = %q", got)
	}
	if got := git.EncodeCwd("/Users/a.b/dev/StackBoard_Client"); got != "-Users-a-b-dev-StackBoard-Client" {
		t.Errorf("EncodeCwd = %q", got)
	}
}

// The local worktrees root is STACKBOARD_WORKTREES, read at call time — a test host that resolved it
// from $HOME would have the orphan GC delete every live checkout.
func TestWorktreePathForHonoursOverride(t *testing.T) {
	root := t.TempDir()
	t.Setenv("STACKBOARD_WORKTREES", root)
	got, err := git.WorktreePathFor("SB-7", "repo", "")
	if err != nil || got != filepath.Join(root, "sb-7", "repo") {
		t.Fatalf("WorktreePathFor = %q, %v", got, err)
	}
}

func TestCreateWorktreeRecoversAndReuses(t *testing.T) {
	gittest.Isolate(t)
	tmp := t.TempDir()
	repo := gittest.Repo(t, tmp, "repo")
	gittest.WithOrigin(t, repo)
	wt := filepath.Join(tmp, "wts", "sb-1", "repo")

	// A bare leftover dir from an interrupted add is cleared, not mistaken for a worktree.
	if err := os.MkdirAll(filepath.Join(wt, "junk"), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := git.CreateWorktree(repo, wt, "me/sb-1", "main", ""); err != nil {
		t.Fatal(err)
	}
	if !git.WorktreeExists(wt, "") || git.CurrentBranch(wt, "") != "me/sb-1" {
		t.Fatalf("worktree not on its branch: %q", git.CurrentBranch(wt, ""))
	}
	if _, err := os.Stat(filepath.Join(wt, "junk")); err == nil {
		t.Fatal("the partial dir's leftovers survived")
	}
	// Idempotent on a valid worktree.
	if err := git.CreateWorktree(repo, wt, "me/sb-1", "main", ""); err != nil {
		t.Fatal(err)
	}
	// Removed with its branch retained: the next add attaches to the existing branch.
	git.RemoveWorktree(repo, wt, true, "")
	if git.WorktreeExists(wt, "") || !git.BranchExists(repo, "me/sb-1", "") {
		t.Fatal("remove should drop the tree and keep the branch")
	}
	if err := git.CreateWorktree(repo, wt, "me/sb-1", "main", ""); err != nil {
		t.Fatal(err)
	}
	// No origin/<base>: falls back to the local base.
	if err := git.CreateWorktree(repo, filepath.Join(tmp, "wts", "sb-2", "repo"), "me/sb-2", "nope-not-a-branch", ""); err == nil {
		t.Fatal("an add from a base that exists nowhere must fail")
	}
}

func TestSyncDetachedWorktreeFollowsTheTip(t *testing.T) {
	gittest.Isolate(t)
	tmp := t.TempDir()
	repo := gittest.Repo(t, tmp, "repo")
	gittest.WithOrigin(t, repo)
	push := func(content string) string {
		gittest.Git(t, repo, "checkout", "-q", "-B", "pr")
		gittest.Write(t, filepath.Join(repo, "f.txt"), content)
		gittest.Git(t, repo, "add", "-A")
		gittest.Git(t, repo, "commit", "-qm", content)
		sha := gittest.Git(t, repo, "rev-parse", "HEAD")
		gittest.Git(t, repo, "push", "-q", "-f", "origin", "pr:refs/pull/1/head")
		gittest.Git(t, repo, "checkout", "-q", "main")
		return sha
	}
	wt := filepath.Join(tmp, "wts", "rev", "repo")
	head := push("v1")
	if err := git.SyncDetachedWorktree(repo, wt, "pull/1/head", ""); err != nil {
		t.Fatal(err)
	}
	if gittest.Git(t, wt, "rev-parse", "HEAD") != head || git.CurrentBranch(wt, "") != "" {
		t.Fatal("not detached at the PR head")
	}
	gittest.Write(t, filepath.Join(wt, "README.md"), "scribbled")
	head = push("v2")
	if err := git.SyncDetachedWorktree(repo, wt, "pull/1/head", ""); err != nil {
		t.Fatal(err)
	}
	if gittest.Git(t, wt, "rev-parse", "HEAD") != head {
		t.Fatal("not re-synced to the new tip")
	}
	if b, _ := os.ReadFile(filepath.Join(wt, "README.md")); string(b) != "# fixture\n" {
		t.Fatalf("local junk survived -f: %q", b)
	}
}

func TestMoveWorktreeAndBranch(t *testing.T) {
	gittest.Isolate(t)
	tmp := t.TempDir()
	repo := gittest.Repo(t, tmp, "repo")
	old, next := filepath.Join(tmp, "wts", "sb-3", "repo"), filepath.Join(tmp, "wts", "abc-9", "repo")
	if err := git.CreateWorktree(repo, old, "me/sb-3", "main", ""); err != nil {
		t.Fatal(err)
	}
	if err := git.MoveWorktreeAndBranch(repo, old, next, "me/sb-3", "me/abc-9", ""); err != nil {
		t.Fatal(err)
	}
	if !git.WorktreeExists(next, "") || git.WorktreeExists(old, "") || git.CurrentBranch(next, "") != "me/abc-9" {
		t.Fatal("worktree or branch did not move")
	}
	// A gone worktree is skipped, not an error.
	if err := git.MoveWorktreeAndBranch(repo, old, next, "me/abc-9", "me/abc-9", ""); err != nil {
		t.Fatal(err)
	}
}

func TestDiffAndBranches(t *testing.T) {
	gittest.Isolate(t)
	tmp := t.TempDir()
	repo := gittest.Repo(t, tmp, "repo")
	gittest.Git(t, repo, "checkout", "-q", "-b", "feat")
	gittest.Write(t, filepath.Join(repo, "a.txt"), "1\n2\n")
	gittest.Git(t, repo, "add", "-A")
	gittest.Git(t, repo, "commit", "-qm", "a")
	gittest.Write(t, filepath.Join(repo, "README.md"), "changed\n")
	gittest.Write(t, filepath.Join(repo, "new.txt"), "n\n")

	branch := git.ChangedFiles(repo, "branch", "main", "")
	if !reflect.DeepEqual(branch, []git.ChangedFile{{Path: "a.txt", Status: "added", Additions: 2}}) {
		t.Fatalf("branch scope = %+v", branch)
	}
	working := git.ChangedFiles(repo, "working", "main", "")
	if len(working) != 2 || working[0].Path != "README.md" || working[0].Status != "modified" || working[1].Status != "untracked" {
		t.Fatalf("working scope = %+v", working)
	}
	if d := git.DiffText(repo, "working", "main", "new.txt", "", 0); !strings.Contains(d, "+n") {
		t.Fatalf("untracked file diff = %q", d)
	}
	if got := git.ListBranches(repo, ""); !reflect.DeepEqual(got, []string{"feat", "main"}) {
		t.Fatalf("ListBranches = %v", got)
	}
	if got := git.DetectDefaultBranch(repo, "", "origin"); got != "main" {
		t.Fatalf("DetectDefaultBranch = %q", got)
	}
	if git.ReleaseBranchFromRoot(repo, "main", "") {
		t.Fatal("a dirty root must not be switched")
	}
}

func TestCmdErrorReadsLikeNode(t *testing.T) {
	_, err := git.Run(t.TempDir(), "", 0, "rev-parse", "--verify", "refs/heads/nope")
	if err == nil || !strings.HasPrefix(err.Error(), "Command failed: git -C ") {
		t.Fatalf("err = %v", err)
	}
}
