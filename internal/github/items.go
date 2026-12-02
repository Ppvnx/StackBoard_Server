package github

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
)

// PRMeta is prMeta (lib/action_items.ts): did one of the logged-in accounts WRITE this PR, and what
// it is called. A `review_pr` for your own PR is the one wrong item relaying keeps producing, so this
// asks GitHub, which cannot be talked round. Unknown (gh missing, offline, a repo no account sees,
// not a PR) is mine=false with nil title/author, which KEEPS the item.
func PRMeta(ctx context.Context, url string) (mine bool, title, author *string) {
	logins := Logins()
	out, err := Run(ctx, Opts{Token: TokenForOwner(OwnerFromURL(url)), Timeout: 15 * time.Second},
		"pr", "view", url, "--json", "author,title")
	if err != nil {
		return false, nil, nil
	}
	var pr struct {
		Author *struct {
			Login string `json:"login"`
		} `json:"author"`
		Title string `json:"title"`
	}
	if json.Unmarshal([]byte(out), &pr) != nil {
		return false, nil, nil
	}
	if pr.Author != nil {
		if a := api.JSTrim(pr.Author.Login); a != "" {
			author = &a
			mine = slices.ContainsFunc(logins, func(l string) bool { return strings.EqualFold(l, a) })
		}
	}
	if t := api.JSTrim(pr.Title); t != "" {
		title = &t
	}
	return mine, title, author
}

// PRVerdict is prVerdictState: the PR's state and the (lowercased) logins that filed an APPROVED or
// CHANGES_REQUESTED review. ok=false for anything that did not answer, which keeps the item.
func PRVerdict(ctx context.Context, url string) (state string, approvers []string, ok bool) {
	out, err := Run(ctx, Opts{Token: TokenForOwner(OwnerFromURL(url)), Timeout: 15 * time.Second},
		"pr", "view", url, "--json", "state,reviews")
	if err != nil {
		return "", nil, false
	}
	var pr struct {
		State   string `json:"state"`
		Reviews []struct {
			Author *struct {
				Login string `json:"login"`
			} `json:"author"`
			State string `json:"state"`
		} `json:"reviews"`
	}
	if json.Unmarshal([]byte(out), &pr) != nil {
		return "", nil, false
	}
	approvers = []string{}
	for _, r := range pr.Reviews {
		if r.State != "APPROVED" && r.State != "CHANGES_REQUESTED" {
			continue
		}
		login := ""
		if r.Author != nil {
			login = strings.ToLower(r.Author.Login)
		}
		approvers = append(approvers, login)
	}
	return pr.State, approvers, true
}
