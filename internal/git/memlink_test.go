package git_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/git"
	"github.com/Ppvnx/StackBoard_Server/internal/git/gittest"
)

func TestLinkWorktreeStatesAndMigration(t *testing.T) {
	home := gittest.Isolate(t)
	repo, wt := "/src/repo", "/wts/sb-1/repo"
	canon := filepath.Join(home, ".claude", "projects", "-src-repo")
	link := filepath.Join(home, ".claude", "projects", "-wts-sb-1-repo")

	if got := git.InspectLink(repo, wt).State; got != git.LinkMissing {
		t.Fatalf("fresh state = %s", got)
	}
	// A real dir from before the link existed: migrated in, canonical wins a collision, stale memory
	// symlink dropped.
	if err := os.MkdirAll(canon, 0o777); err != nil {
		t.Fatal(err)
	}
	gittest.Write(t, filepath.Join(canon, "both.jsonl"), "canonical")
	if err := os.MkdirAll(link, 0o777); err != nil {
		t.Fatal(err)
	}
	gittest.Write(t, filepath.Join(link, "both.jsonl"), "worktree")
	gittest.Write(t, filepath.Join(link, "only.jsonl"), "kept")
	if err := os.Symlink("/elsewhere", filepath.Join(link, "memory")); err != nil {
		t.Fatal(err)
	}
	if got := git.InspectLink(repo, wt).State; got != git.LinkRealDir {
		t.Fatalf("state = %s", got)
	}
	if err := git.LinkWorktree(repo, wt); err != nil {
		t.Fatal(err)
	}
	info := git.InspectLink(repo, wt)
	if info.State != git.LinkCorrect || info.Target != canon {
		t.Fatalf("after link: %+v", info)
	}
	if b, _ := os.ReadFile(filepath.Join(canon, "both.jsonl")); string(b) != "canonical" {
		t.Fatal("canonical must win a collision")
	}
	if b, _ := os.ReadFile(filepath.Join(canon, "only.jsonl")); string(b) != "kept" {
		t.Fatal("worktree history lost")
	}
	if fi, err := os.Lstat(filepath.Join(canon, "memory")); err != nil || !fi.IsDir() {
		t.Fatal("canonical memory/ dir missing")
	}
	// A wrong link is replaced; a correct one is left.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/wrong", link); err != nil {
		t.Fatal(err)
	}
	if got := git.InspectLink(repo, wt).State; got != git.LinkWrong {
		t.Fatalf("state = %s", got)
	}
	if err := git.LinkWorktree(repo, wt); err != nil || git.InspectLink(repo, wt).State != git.LinkCorrect {
		t.Fatalf("relink: %v", err)
	}
	if err := git.UnlinkWorktreeProjectDir(repo, wt); err != nil || git.InspectLink(repo, wt).State != git.LinkMissing {
		t.Fatalf("unlink: %v", err)
	}
}

func TestRenameCanonicalProjectDirMerges(t *testing.T) {
	home := gittest.Isolate(t)
	from := filepath.Join(home, ".claude", "projects", "-src-old")
	to := filepath.Join(home, ".claude", "projects", "-src-new")
	if err := git.RenameCanonicalProjectDir("/src/old", "/src/new"); err != nil {
		t.Fatal(err) // nothing to move is not an error
	}
	for _, d := range []string{from, to} {
		if err := os.MkdirAll(d, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	gittest.Write(t, filepath.Join(from, "a.jsonl"), "old")
	gittest.Write(t, filepath.Join(to, "b.jsonl"), "new")
	if err := git.RenameCanonicalProjectDir("/src/old", "/src/new"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(to, "a.jsonl")); err != nil {
		t.Fatal("history not merged into the new name")
	}
	if _, err := os.Stat(from); err == nil {
		t.Fatal("the emptied old dir should be gone")
	}
}

func TestLinkStateWindowsComparesCaseInsensitively(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "l")
	if err := os.Symlink(filepath.Join(dir, "Target"), link); err != nil {
		t.Fatal(err)
	}
	if st, _ := git.LinkState("windows", link, filepath.Join(dir, "target")); st != git.LinkCorrect {
		t.Fatalf("windows: %s", st)
	}
	if st, _ := git.LinkState("darwin", link, filepath.Join(dir, "target")); st != git.LinkWrong {
		t.Fatalf("posix: %s", st)
	}
}
