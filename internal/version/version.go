// Package version is GET /api/v2/version: how far the checkout the server runs from is behind the
// release branch (lib/version.ts) — or, for a host installed from the DMG (no checkout), how far its
// build is behind the latest GitHub release. The test harness and the client both poll it;
// ?refresh=1 (the app's Help ▸ Check for Updates) skips the throttle and waits for a fresh answer.
package version

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/bundle"
)

const (
	// Remote and Branch name the RELEASE branch — always compared against, whichever branch the checkout
	// is on: "a new version is available" means "the release branch moved ahead of me". This is the Go
	// server's own repository, whose release branch is main.
	Remote   = "origin"
	Branch   = "main"
	Upstream = Remote + "/" + Branch

	// fetchTTL throttles `git fetch`: it hits the network, refs do not move second to second, and a
	// polling client must not hammer the remote.
	fetchTTL     = 3 * time.Minute
	fetchTimeout = 8 * time.Second
	countTimeout = 5 * time.Second

	// Repo publishes the releases a DMG install updates to (packaging/macos/install.sh). A release's
	// tag names the host commit its DMG was built from, so "behind" is the commits from this build's
	// commit to the tag. ponytail: a client-only release still needs a new server commit to tag.
	Repo = "Ppvnx/StackBoard_Server"
	// releaseTTL throttles the GitHub API (60 unauthenticated calls an hour, two per check).
	releaseTTL = 15 * time.Minute
)

// State is the wire shape (version.versionSchema). Comparable false — no remote-tracking ref, no git —
// is deliberately a different fact from Behind 0.
type State struct {
	Behind     int    `json:"behind"`
	Upstream   string `json:"upstream"`
	Comparable bool   `json:"comparable"`
}

// Checker compares Root (the checkout; TS: process.cwd()) against Upstream — or, with Commit set
// (a host with no checkout), Commit against the latest release on API (https://api.github.com).
type Checker struct {
	Root   string
	Commit string
	API    string
	// Beta compares against the newest release, betas included. Every push to main is a beta (a
	// GitHub prerelease), which GitHub's "latest" skips; a store release promotes one to latest.
	Beta bool

	mu        sync.Mutex
	lastFetch time.Time
	rel       State
	relAt     time.Time
	relBusy   bool
}

// State fetches (throttled — the stamp is taken BEFORE the fetch, so concurrent reads do not all
// fetch) and counts HEAD..origin/main. Any git failure is comparable:false, never an error.
// refresh skips the throttle.
func (c *Checker) State(ctx context.Context, refresh bool) State {
	if c.Commit != "" {
		return c.release(ctx, refresh)
	}
	c.mu.Lock()
	fetch := refresh || time.Since(c.lastFetch) > fetchTTL
	if fetch {
		c.lastFetch = time.Now()
	}
	c.mu.Unlock()
	if fetch {
		_, _ = c.git(ctx, fetchTimeout, "fetch", "--quiet", Remote, Branch) // offline / no auth: compare what we have
	}
	out, err := c.git(ctx, countTimeout, "rev-list", "--count", "HEAD.."+Upstream)
	if err != nil {
		return State{0, Upstream, false}
	}
	n, err := strconv.Atoi(out)
	if err != nil {
		return State{0, Upstream, false}
	}
	return State{n, Upstream, true}
}

// git runs with no TTY to prompt on: a credential or host-key prompt fails fast instead of hanging.
func (c *Checker) git(ctx context.Context, timeout time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", c.Root}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_SSH_COMMAND=ssh -o BatchMode=yes")
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

// release answers from the cache, refreshing it in the background once stale — a poll never waits
// on GitHub. refresh waits (fetchTimeout) for a fresh answer instead.
func (c *Checker) release(ctx context.Context, refresh bool) State {
	c.mu.Lock()
	cached, stale, busy := c.rel, time.Since(c.relAt) > releaseTTL, c.relBusy
	if stale && !busy && !refresh {
		c.relBusy = true
	}
	c.mu.Unlock()
	if refresh {
		ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
		defer cancel()
		return c.store(c.latest(ctx))
	}
	if stale && !busy {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
			defer cancel()
			c.store(c.latest(ctx))
		}()
	}
	if cached.Upstream == "" {
		return State{0, "release", false}
	}
	return cached
}

func (c *Checker) store(s State) State {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rel, c.relAt, c.relBusy = s, time.Now(), false
	return s
}

// latest asks GitHub for the latest release's tag, then how many commits it is ahead of Commit.
// Offline, rate-limited or a commit GitHub never saw: comparable:false.
func (c *Checker) latest(ctx context.Context) State {
	var rel struct {
		Tag string `json:"tag_name"`
	}
	var err error
	if c.Beta {
		var rels []struct {
			Tag string `json:"tag_name"`
		}
		if err = c.get(ctx, "/repos/"+Repo+"/releases?per_page=1", &rels); err == nil && len(rels) > 0 {
			rel = rels[0]
		}
	} else {
		err = c.get(ctx, "/repos/"+Repo+"/releases/latest", &rel)
	}
	if err != nil || rel.Tag == "" {
		return State{0, "release", false}
	}
	var cmp struct {
		Ahead int `json:"ahead_by"`
	}
	if c.get(ctx, "/repos/"+Repo+"/compare/"+c.Commit+"..."+rel.Tag, &cmp) != nil {
		return State{0, rel.Tag, false}
	}
	return State{cmp.Ahead, rel.Tag, true}
}

func (c *Checker) get(ctx context.Context, path string, v any) error {
	req, err := http.NewRequestWithContext(ctx, "GET", c.API+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", path, res.Status)
	}
	return json.NewDecoder(res.Body).Decode(v)
}

// Register mounts GET /api/v2/version, comparing root (the server's working directory). A root git
// cannot read — the DMG's bundle, a Mac with no git yet — compares this build against the releases;
// ?beta=1 against the newest of them, betas included. A checkout has no channel: it follows main.
func Register(mux *http.ServeMux, root string) {
	c := &Checker{Root: root}
	beta := &Checker{Beta: true}
	if _, err := c.git(context.Background(), countTimeout, "rev-parse", "--git-dir"); err != nil {
		if commit := bundle.Self().Commit; commit != "unknown" {
			c.Commit, c.API = commit, "https://api.github.com"
			beta.Commit, beta.API = c.Commit, c.API
		}
	}
	mux.HandleFunc("GET /api/v2/version", api.Handle(func(r *http.Request) (any, error) {
		q := r.URL.Query()
		if q.Get("beta") == "1" && beta.Commit != "" {
			return beta.State(r.Context(), q.Get("refresh") == "1"), nil
		}
		return c.State(r.Context(), q.Get("refresh") == "1"), nil
	}))
}
