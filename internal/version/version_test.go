package version

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid", "GIT_CONFIG_GLOBAL=/dev/null")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestBehindTheReleaseBranch(t *testing.T) {
	tmp := t.TempDir()
	origin, clone := filepath.Join(tmp, "origin"), filepath.Join(tmp, "clone")
	git(t, tmp, "init", "-q", "-b", "main", origin)
	git(t, origin, "commit", "-q", "--allow-empty", "-m", "one")
	git(t, tmp, "clone", "-q", origin, clone)
	git(t, clone, "checkout", "-q", "-b", "feature") // a feature branch still compares against main
	for _, m := range []string{"two", "three"} {
		git(t, origin, "commit", "-q", "--allow-empty", "-m", m)
	}

	c := &Checker{Root: clone}
	if got := c.State(context.Background()); got != (State{2, "origin/main", true}) {
		t.Fatalf("first read (fetches) = %+v", got)
	}
	git(t, origin, "commit", "-q", "--allow-empty", "-m", "four")
	if got := c.State(context.Background()); got.Behind != 2 {
		t.Fatalf("within the fetch TTL the refs are not refreshed: %+v", got)
	}
}

func TestNotComparable(t *testing.T) {
	plain := t.TempDir() // not a checkout at all
	if got := (&Checker{Root: plain}).State(context.Background()); got != (State{0, "origin/main", false}) {
		t.Fatalf("no git = %+v", got)
	}
	repo := t.TempDir() // a checkout with no origin/main
	git(t, repo, "init", "-q")
	if got := (&Checker{Root: repo}).State(context.Background()); got.Comparable {
		t.Fatalf("no remote-tracking ref = %+v", got)
	}
}
