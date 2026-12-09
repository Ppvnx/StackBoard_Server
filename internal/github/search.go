package github

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"time"
)

// PRs that INVOLVE you, live from `gh search prs` (lib/pr_search.mjs): you authored it
// (--author=@me), YOU were requested by name (user-review-requested:@me — not --review-requested,
// which also matches every team ask), or a team you're on was requested (one search per team).
// Run once per logged-in account, under its own token — every account is you. Cached 60 s per
// process; force bypasses it. Any gh failure is a shorter list.

const searchFields = "url,number,title,author,repository,isDraft,state,createdAt,updatedAt,labels"

// InvolvingLabel is one label on a search row.
type InvolvingLabel struct {
	Name  string  `json:"name"`
	Color *string `json:"color"`
}

// Relations says which searches matched a row.
type Relations struct {
	Mine                bool `json:"mine"`
	ReviewRequested     bool `json:"review_requested"`
	TeamReviewRequested bool `json:"team_review_requested"`
}

// InvolvingPR is one merged search row (the wire's involvingPrSchema minus tracking_task_id).
type InvolvingPR struct {
	URL       string           `json:"url"`
	Number    *int64           `json:"number"`
	Title     *string          `json:"title"`
	Author    *string          `json:"author"`
	Repo      string           `json:"repo"`
	IsDraft   bool             `json:"is_draft"`
	State     *string          `json:"state"`
	CreatedAt *int64           `json:"created_at"`
	UpdatedAt *int64           `json:"updated_at"`
	Labels    []InvolvingLabel `json:"labels"`
	Relations Relations        `json:"relations"`
	Teams     []string         `json:"teams"`
}

// SearchRow is one `gh search prs --json` row, every field optional.
type SearchRow struct {
	URL    string  `json:"url"`
	Number *int64  `json:"number"`
	Title  *string `json:"title"`
	Author *struct {
		Login *string `json:"login"`
	} `json:"author"`
	Repository *struct {
		NameWithOwner string `json:"nameWithOwner"`
	} `json:"repository"`
	IsDraft   *bool   `json:"isDraft"`
	State     *string `json:"state"`
	CreatedAt *string `json:"createdAt"`
	UpdatedAt *string `json:"updatedAt"`
	Labels    []struct {
		Name  string  `json:"name"`
		Color *string `json:"color"`
	} `json:"labels"`
}

// Search is one tagged search's rows.
type Search struct {
	Relation string // mine | review_requested | team_review_requested
	Team     string
	Rows     []SearchRow
}

func isoMsPtr(s *string) *int64 {
	if s == nil || *s == "" {
		return nil
	}
	if t, ok := jsDateParse(*s); ok {
		v := int64(t)
		return &v
	}
	return nil
}

// MergeInvolving merges tagged searches into one deduped list, newest-updated first (url breaks ties).
// Pure, so every branch is unit-testable.
func MergeInvolving(searches []Search) []InvolvingPR {
	byURL := map[string]*InvolvingPR{}
	var order []*InvolvingPR
	for _, s := range searches {
		for _, row := range s.Rows {
			if row.URL == "" {
				continue
			}
			pr := byURL[row.URL]
			if pr == nil {
				pr = &InvolvingPR{URL: row.URL, Number: row.Number, Title: row.Title, State: row.State,
					CreatedAt: isoMsPtr(row.CreatedAt), UpdatedAt: isoMsPtr(row.UpdatedAt),
					Labels: []InvolvingLabel{}, Teams: []string{}}
				if row.Author != nil {
					pr.Author = row.Author.Login
				}
				if row.Repository != nil {
					pr.Repo = row.Repository.NameWithOwner
				}
				if row.IsDraft != nil {
					pr.IsDraft = *row.IsDraft
				}
				for _, l := range row.Labels {
					pr.Labels = append(pr.Labels, InvolvingLabel{l.Name, l.Color})
				}
				byURL[row.URL] = pr
				order = append(order, pr)
			}
			switch s.Relation {
			case "mine":
				pr.Relations.Mine = true
			case "review_requested":
				pr.Relations.ReviewRequested = true
			case "team_review_requested":
				pr.Relations.TeamReviewRequested = true
			}
			if s.Team != "" && !contains(pr.Teams, s.Team) {
				pr.Teams = append(pr.Teams, s.Team)
			}
		}
	}
	ms := func(p *int64) int64 {
		if p == nil {
			return 0
		}
		return *p
	}
	sort.SliceStable(order, func(i, j int) bool {
		a, b := order[i], order[j]
		if ua, ub := ms(a.UpdatedAt), ms(b.UpdatedAt); ua != ub {
			return ua > ub
		}
		return a.URL < b.URL // localeCompare on ASCII urls
	})
	out := make([]InvolvingPR, len(order))
	for i, p := range order {
		out[i] = *p
	}
	return out
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func ghSearch(token string, args ...string) []SearchRow {
	out, err := Run(context.Background(), Opts{Token: token, Timeout: 20 * time.Second, MaxOut: 8 << 20},
		append(append([]string{"search", "prs"}, args...), "--state=open", "--json", searchFields, "--limit", "100")...)
	if err != nil {
		return nil
	}
	var rows []SearchRow
	if json.Unmarshal([]byte(out), &rows) != nil {
		return nil
	}
	return rows
}

func viewerTeams(token string) []string {
	out, err := Run(context.Background(), Opts{Token: token, Timeout: 20 * time.Second, MaxOut: 4 << 20},
		"api", "user/teams", "--paginate", "--jq", `.[] | "\(.organization.login)/\(.slug)"`)
	if err != nil {
		return nil
	}
	var teams []string
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			teams = append(teams, l)
		}
	}
	return teams
}

var (
	searchMu    sync.Mutex
	searchAt    time.Time
	searchCache []InvolvingPR
)

// FetchInvolving is every open PR that involves you, deduped and relation-tagged.
// ponytail: 60 s cache + one search per team; revisit if a user is on dozens of teams.
func FetchInvolving(force bool) []InvolvingPR {
	searchMu.Lock()
	if !force && searchCache != nil && time.Since(searchAt) < time.Minute {
		c := searchCache
		searchMu.Unlock()
		return c
	}
	searchMu.Unlock()

	tokens := accounts().tokens
	if len(tokens) == 0 {
		tokens = []string{""} // no account resolved: plain gh, its active login
	}
	per := make([][]Search, len(tokens))
	var wg sync.WaitGroup
	for i, tok := range tokens {
		wg.Add(1)
		go func() { defer wg.Done(); per[i] = searchAs(tok) }()
	}
	wg.Wait()
	var searches []Search
	for _, s := range per {
		searches = append(searches, s...)
	}
	data := MergeInvolving(searches)
	searchMu.Lock()
	searchAt, searchCache = time.Now(), data
	searchMu.Unlock()
	return data
}

// searchAs is one account's tagged searches: authored, requested by name, then one per team.
func searchAs(token string) []Search {
	teams := viewerTeams(token)
	results := make([][]SearchRow, 2+len(teams))
	var wg sync.WaitGroup
	run := func(i int, args ...string) {
		wg.Add(1)
		go func() { defer wg.Done(); results[i] = ghSearch(token, args...) }()
	}
	run(0, "--author=@me")
	run(1, "user-review-requested:@me")
	for i, t := range teams {
		run(2+i, "team-review-requested:"+t)
	}
	wg.Wait()
	searches := []Search{{Relation: "mine", Rows: results[0]}, {Relation: "review_requested", Rows: results[1]}}
	for i, t := range teams {
		searches = append(searches, Search{Relation: "team_review_requested", Team: t, Rows: results[2+i]})
	}
	return searches
}
