package github

import (
	"context"
	"encoding/json"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/git"
)

// tokenForRepo is the GH_TOKEN for owner/repo ("" = plain gh).
func tokenForRepo(repo string) string {
	owner, _, _ := strings.Cut(repo, "/")
	return TokenForOwner(owner)
}

// ApplyLabel adds label to the PR at url (lib/github_labels.ts applyPrLabel). The label may not exist in
// the repo yet, so a failed add creates it (never --force: an existing label keeps its colour) and
// retries once. Best-effort: every failure is logged, never returned. true when the label ends up on.
func ApplyLabel(url, label string) bool {
	repo := RepoFromPR(url)
	o := Opts{Timeout: 15 * time.Second, Token: tokenForRepo(repo)}
	ctx := context.Background()
	if _, err := Run(ctx, o, "pr", "edit", url, "--add-label", label); err == nil {
		return true
	}
	if repo == "" {
		log.Printf("[github-labels] can't parse repo from %s", url)
		return false
	}
	_, _ = Run(ctx, o, "label", "create", label, "--repo", repo) // already exists is fine
	if _, err := Run(ctx, o, "pr", "edit", url, "--add-label", label); err != nil {
		log.Printf("[github-labels] failed to apply %q to %s: %v", label, url, err)
		return false
	}
	return true
}

// labeledPRURLs is the PR urls in repo already carrying label (any state); empty on any failure.
func labeledPRURLs(repo, label string) map[string]bool {
	out, err := Run(context.Background(), Opts{Timeout: 20 * time.Second, Token: tokenForRepo(repo)},
		"pr", "list", "--repo", repo, "--label", label, "--state", "all", "--json", "url", "--limit", "500")
	have := map[string]bool{}
	if err != nil {
		return have
	}
	var rows []struct{ URL string }
	if json.Unmarshal([]byte(out), &rows) == nil {
		for _, r := range rows {
			have[r.URL] = true
		}
	}
	return have
}

// LabelResult is ensurePrLabels' counts.
type LabelResult struct {
	Already int `json:"already"`
	Labeled int `json:"labeled"`
	Failed  int `json:"failed"`
}

// EnsureLabels puts label on every url with the fewest gh calls: one bulk read per repo (in parallel),
// then an add only for the PRs missing it. Never fails.
func EnsureLabels(urls []string, label string) LabelResult {
	var order []string
	byRepo := map[string][]string{}
	for _, u := range urls {
		repo := RepoFromPR(u)
		if repo == "" {
			continue
		}
		if _, ok := byRepo[repo]; !ok {
			order = append(order, repo)
		}
		byRepo[repo] = append(byRepo[repo], u)
	}
	have := make([]map[string]bool, len(order))
	var wg sync.WaitGroup
	for i, repo := range order {
		wg.Add(1)
		go func() { defer wg.Done(); have[i] = labeledPRURLs(repo, label) }()
	}
	wg.Wait()
	var r LabelResult
	for i, repo := range order {
		for _, u := range byRepo[repo] {
			switch {
			case have[i][u]:
				r.Already++
			case ApplyLabel(u, label):
				r.Labeled++
			default:
				r.Failed++
			}
		}
	}
	return r
}

// EnsureEpicBranch makes the epic integration branch exist on origin, created off origin/<base>'s tip
// when absent — a ref push, no checkout (lib/epic_branch.ts). Idempotent: an existing branch is never
// moved. A failed fetch is tolerated (a stale base beats no branch).
func EnsureEpicBranch(repoPath, branch, base string) error {
	_ = git.FetchOrigin(repoPath, "")
	existing, err := git.Run(repoPath, "", 0, "ls-remote", "--heads", "origin", branch)
	if err != nil {
		return err
	}
	if strings.TrimSpace(existing) != "" {
		return nil
	}
	_, err = git.Run(repoPath, "", 0, "push", "origin", "origin/"+base+":refs/heads/"+branch)
	return err
}

// RetargetChildPR ensures the epic branch, then `gh pr edit <url> --base <branch>` (plain gh, no
// GH_TOKEN — as TS). Best-effort: logs and answers false on any failure.
func RetargetChildPR(url, repoPath, branch, base string) bool {
	if err := EnsureEpicBranch(repoPath, branch, base); err != nil {
		log.Printf("[epic-branch] failed to ensure %s in %s: %v", branch, repoPath, err)
		return false
	}
	if _, err := Run(context.Background(), Opts{Timeout: 15 * time.Second}, "pr", "edit", url, "--base", branch); err != nil {
		log.Printf("[epic-branch] failed to retarget %s onto %s: %v", url, branch, err)
		return false
	}
	return true
}
