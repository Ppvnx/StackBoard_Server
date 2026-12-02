// Package version is GET /api/v2/version: how far the checkout the server runs from is behind the
// release branch (lib/version.ts). The test harness and the client both poll it.
package version

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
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
)

// State is the wire shape (version.versionSchema). Comparable false — no remote-tracking ref, no git —
// is deliberately a different fact from Behind 0.
type State struct {
	Behind     int    `json:"behind"`
	Upstream   string `json:"upstream"`
	Comparable bool   `json:"comparable"`
}

// Checker compares Root (the checkout; TS: process.cwd()) against Upstream.
type Checker struct {
	Root string

	mu        sync.Mutex
	lastFetch time.Time
}

// State fetches (throttled — the stamp is taken BEFORE the fetch, so concurrent reads do not all
// fetch) and counts HEAD..origin/main. Any git failure is comparable:false, never an error.
func (c *Checker) State(ctx context.Context) State {
	c.mu.Lock()
	fetch := time.Since(c.lastFetch) > fetchTTL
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

// Register mounts GET /api/v2/version, comparing root (the server's working directory).
func Register(mux *http.ServeMux, root string) {
	c := &Checker{Root: root}
	mux.HandleFunc("GET /api/v2/version", api.Handle(func(r *http.Request) (any, error) {
		return c.State(r.Context()), nil
	}))
}
