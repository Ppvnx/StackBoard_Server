// Package github is everything the host does to GitHub on its own: the `gh` runner, the multi-account
// map (lib/gh_accounts.ts), labels (lib/github_labels.ts), the epic integration branch
// (lib/epic_branch.ts), self-review detection (lib/self_review.ts), the "involves me" search
// (lib/pr_search.mjs), the PR/CI poller and its Auto Start arms (lib/poller.ts), a task's CI status
// (lib/ci-status.ts) and the read-only reviewer's lifecycle (lib/pr_review_task.ts).
//
// Every GitHub touch is the `gh` CLI (argv exec, no shell, no direct HTTPS). GH_TOKEN is set only when
// the repo owner is claimed by a NON-active account (TokenForOwner); otherwise plain gh uses its own.
package github

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"regexp"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/git"
)

// Bin is the gh executable (tests point it at a fake).
var Bin = "gh"

// Opts are one gh call's knobs. MaxOut is Node's maxBuffer: 0 means its 1 MB default; output past it
// fails the call, as execFile does. Timeout 0 means none.
type Opts struct {
	Dir     string
	Token   string
	Timeout time.Duration
	MaxOut  int
}

// ErrMaxBuffer is execFile's "stdout maxBuffer length exceeded".
var ErrMaxBuffer = errors.New("stdout maxBuffer length exceeded")

// Run runs `gh args…` and answers its stdout. A failure is a *git.CmdError carrying stderr (Node's
// "Command failed: gh …\n<stderr>" wording), with stdout still returned.
func Run(ctx context.Context, o Opts, args ...string) (string, error) {
	if o.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, o.Timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, Bin, args...)
	cmd.Dir = o.Dir
	if o.Token != "" {
		cmd.Env = append(os.Environ(), "GH_TOKEN="+o.Token)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	max := o.MaxOut
	if max <= 0 {
		max = 1 << 20
	}
	if err == nil && stdout.Len() > max {
		err = ErrMaxBuffer
	}
	if err != nil {
		return stdout.String(), &git.CmdError{Argv: append([]string{"gh"}, args...), Stderr: stderr.String(), Err: err}
	}
	return stdout.String(), nil
}

// Stderr is a failed call's stderr ("" for any other error).
func Stderr(err error) string {
	var ce *git.CmdError
	if errors.As(err, &ce) {
		return ce.Stderr
	}
	return ""
}

var (
	ownerRe  = regexp.MustCompile(`(?i)github\.com[:/]([^/\s]+)/`)
	prURLRe  = regexp.MustCompile(`(?i)github\.com[:/]([^/]+)/([^/]+)/pull/(\d+)`)
	runURLRe = regexp.MustCompile(`(?i)github\.com/([^/]+)/([^/]+)/actions/runs/(\d+)`)
	repoRe   = regexp.MustCompile(`github\.com/([^/]+)/([^/]+)/pull/\d+`)
)

// OwnerFromURL is the owner segment of any github.com URL (PR, repo, actions run, ssh remote), "" when
// none.
func OwnerFromURL(url string) string {
	if m := ownerRe.FindStringSubmatch(url); m != nil {
		return m[1]
	}
	return ""
}

// PR is a parsed GitHub PR url.
type PR struct {
	Owner, Repo, Number string
}

// Slug is owner/repo.
func (p PR) Slug() string { return p.Owner + "/" + p.Repo }

// ParsePR parses owner/repo/number out of a PR html url (`github.com/o/r/pull/7` or the ssh form);
// ok is false when it is not one.
func ParsePR(url string) (PR, bool) {
	m := prURLRe.FindStringSubmatch(url)
	if m == nil {
		return PR{}, false
	}
	return PR{m[1], m[2], m[3]}, true
}

// RepoFromPR is owner/repo of a PR url (pr_act/github_labels repoFromPrUrl: case-sensitive, https form
// only), "" when none.
func RepoFromPR(url string) string {
	if m := repoRe.FindStringSubmatch(url); m != nil {
		return m[1] + "/" + m[2]
	}
	return ""
}
