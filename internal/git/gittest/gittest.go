// Package gittest builds throwaway git fixtures for tests, isolated from the developer's git config.
package gittest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Isolate points git at no global/system config and a fixed identity, and $HOME at a temp dir (the
// Claude project-dir links live under it), for the rest of the test.
func Isolate(t *testing.T) (home string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		t.Setenv(k, "harness")
	}
	for _, k := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(k, "harness@example.invalid")
	}
	return home
}

// Git runs git in dir and returns trimmed stdout, failing the test on error.
func Git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// Repo makes <parent>/<name> a repo on branch main with one commit (README.md).
func Repo(t *testing.T, parent, name string) string {
	t.Helper()
	dir := filepath.Join(parent, name)
	if err := os.MkdirAll(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	Git(t, dir, "init", "-q", "-b", "main")
	Write(t, filepath.Join(dir, "README.md"), "# fixture\n")
	Git(t, dir, "add", "-A")
	Git(t, dir, "commit", "-qm", "initial")
	return dir
}

// WithOrigin makes a bare origin for repo (pushed main) and returns its path.
func WithOrigin(t *testing.T, repo string) string {
	t.Helper()
	origin := repo + "-origin.git"
	Git(t, filepath.Dir(repo), "init", "-q", "--bare", "-b", "main", origin)
	Git(t, repo, "remote", "add", "origin", origin)
	Git(t, repo, "push", "-q", "origin", "main")
	Git(t, repo, "fetch", "-q", "origin")
	return origin
}

func Write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o666); err != nil {
		t.Fatal(err)
	}
}
