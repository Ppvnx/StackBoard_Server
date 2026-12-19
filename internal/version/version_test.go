package version

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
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
	if got := c.State(context.Background(), false); got != (State{2, "origin/main", true}) {
		t.Fatalf("first read (fetches) = %+v", got)
	}
	git(t, origin, "commit", "-q", "--allow-empty", "-m", "four")
	if got := c.State(context.Background(), false); got.Behind != 2 {
		t.Fatalf("within the fetch TTL the refs are not refreshed: %+v", got)
	}
	if got := c.State(context.Background(), true); got.Behind != 3 {
		t.Fatalf("refresh fetches past the TTL: %+v", got)
	}
}

// A host with no checkout (the DMG's) compares its build commit against the latest release: a poll
// answers from the cache at once, a refresh waits for GitHub.
func TestBehindTheLatestRelease(t *testing.T) {
	var ahead atomic.Int32
	ahead.Store(3)
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/" + Repo + "/releases/latest":
			_, _ = w.Write([]byte(`{"tag_name":"v1.2.0"}`))
		case "/repos/" + Repo + "/compare/abc123...v1.2.0":
			_, _ = w.Write([]byte(`{"ahead_by":` + strconv.Itoa(int(ahead.Load())) + `}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer gh.Close()

	c := &Checker{Root: t.TempDir(), Commit: "abc123", API: gh.URL}
	if got := c.State(context.Background(), false); got != (State{0, "release", false}) {
		t.Fatalf("first poll, nothing cached yet = %+v", got)
	}
	for deadline := time.Now().Add(5 * time.Second); c.State(context.Background(), false) != (State{3, "v1.2.0", true}); {
		if time.Now().After(deadline) {
			t.Fatalf("the background refresh never landed: %+v", c.State(context.Background(), false))
		}
		time.Sleep(10 * time.Millisecond)
	}
	ahead.Store(5)
	if got := c.State(context.Background(), false); got.Behind != 3 {
		t.Fatalf("a poll within the TTL is the cache = %+v", got)
	}
	if got := c.State(context.Background(), true); got != (State{5, "v1.2.0", true}) {
		t.Fatalf("refresh = %+v", got)
	}
	if got := (&Checker{Commit: "unpushed", API: gh.URL}).State(context.Background(), true); got != (State{0, "v1.2.0", false}) {
		t.Fatalf("a commit GitHub never saw = %+v", got)
	}
}

// The beta channel compares against the newest release, a beta (prerelease) included, where the
// stable one keeps to GitHub's latest.
func TestBetaChannel(t *testing.T) {
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/" + Repo + "/releases/latest":
			_, _ = w.Write([]byte(`{"tag_name":"v1.0.90"}`))
		case "/repos/" + Repo + "/releases":
			_, _ = w.Write([]byte(`[{"tag_name":"v1.0.93","prerelease":true}]`))
		case "/repos/" + Repo + "/compare/abc123...v1.0.90":
			_, _ = w.Write([]byte(`{"ahead_by":0}`))
		case "/repos/" + Repo + "/compare/abc123...v1.0.93":
			_, _ = w.Write([]byte(`{"ahead_by":4}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer gh.Close()
	if got := (&Checker{Commit: "abc123", API: gh.URL}).State(context.Background(), true); got != (State{0, "v1.0.90", true}) {
		t.Fatalf("stable = %+v", got)
	}
	if got := (&Checker{Commit: "abc123", API: gh.URL, Beta: true}).State(context.Background(), true); got != (State{4, "v1.0.93", true}) {
		t.Fatalf("beta = %+v", got)
	}
}

func TestNotComparable(t *testing.T) {
	plain := t.TempDir() // not a checkout at all
	if got := (&Checker{Root: plain}).State(context.Background(), false); got != (State{0, "origin/main", false}) {
		t.Fatalf("no git = %+v", got)
	}
	repo := t.TempDir() // a checkout with no origin/main
	git(t, repo, "init", "-q")
	if got := (&Checker{Root: repo}).State(context.Background(), false); got.Comparable {
		t.Fatalf("no remote-tracking ref = %+v", got)
	}
}
