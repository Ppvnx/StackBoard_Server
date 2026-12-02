// Package people is the People view (lib/people.ts, people_merge.mjs, people_summary.ts,
// people_summary_pure.mjs): who you work with, read SIDEWAYS off rows other subsystems already store —
// the Jira mirror, the Slack feed, the PR snapshots, the Meet transcripts, the Email feed — plus ONE
// live call (Slack's user groups). No roster, no sync job.
//
// The rules that matter, because their failures are silent:
//   - The merge unions over SHARED IDENTIFIERS only (email · Slack id · GitHub login · Jira account
//     id · normalised name) and nothing fuzzier: a false join attributes one colleague's work to
//     another, a split merely shows a person twice.
//   - Machine accounts are dropped BEFORE scoring (closeness is a share of the busiest person, so a
//     bot left in sets the denominator), and a Slack author is asked users.info only when nothing else
//     corroborates them.
//   - What somebody is working on is WRITTEN by a model from local rows only, and no item survives
//     without citing a record it was handed (ParseSummaries).
package people

import (
	"cmp"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// Name ranks: who names a person best, lower wins (NAME_RANK).
const (
	RankSlack  = 0
	RankMeet   = 1
	RankJira   = 2
	RankGithub = 3
	rankNone   = 9
)

// Record is one partial sighting of a person (PersonRecord). Nil pointers are absent fields.
type Record struct {
	Name          string
	Email         *string
	SlackID       *string
	GithubLogin   *string
	JiraAccountID *string
	Avatar        *string
	NameRank      *int
	Channels      map[string]int
	Sources       []string
	LastSeen      *int64
	IsMe, Team    bool
}

// Merged is one person after the merge, with every identifier the union was made over.
type Merged struct {
	Record
	Keys []string
	// Filled by scoring.
	Closeness int
	Close     bool
	Why       []string
}

var nonAlnum = regexp.MustCompile(`[^a-z0-9]`)

// NormaliseName is normaliseName: case, punctuation, an email's domain and a trailing org suffix
// (`-acme`, taken from the repo owners) are the only fuzziness allowed. A name that IS the suffix
// stays itself.
func NormaliseName(name string, orgSuffixes []string) string {
	s := strings.ToLower(name)
	if at := strings.Index(s, "@"); at > 0 {
		s = s[:at] // an email address identifies by its local part
	}
	s = nonAlnum.ReplaceAllString(s, "")
	for _, suf := range orgSuffixes {
		n := nonAlnum.ReplaceAllString(strings.ToLower(suf), "")
		if n != "" && len(s) > len(n) && strings.HasSuffix(s, n) {
			return s[:len(s)-len(n)]
		}
	}
	return s
}

func hasSpace(s string) bool { return strings.IndexFunc(s, jsSpace) >= 0 }

// jsSpace is JavaScript's \s.
func jsSpace(r rune) bool { return unicode.IsSpace(r) || r == 0xFEFF }

func rank(r Record) int {
	if r.NameRank != nil {
		return *r.NameRank
	}
	return rankNone
}

// betterName: a full name (it has a space) beats a handle; among equals the lower rank wins — Slack,
// then a caption, then Jira's LEGAL name, then a login.
func betterName(acc, rec Record) bool {
	if rec.Name == "" {
		return false
	}
	if a, b := hasSpace(acc.Name), hasSpace(rec.Name); a != b {
		return b
	}
	return rank(rec) < rank(acc)
}

// keysOf is every identifier a record joins on; a record with none stands alone.
func keysOf(r Record, suffixes []string) []string {
	var keys []string
	if r.Email != nil && *r.Email != "" {
		keys = append(keys, "email:"+strings.ToLower(*r.Email))
	}
	if r.SlackID != nil && *r.SlackID != "" {
		keys = append(keys, "slack:"+*r.SlackID)
	}
	if r.GithubLogin != nil && *r.GithubLogin != "" {
		keys = append(keys, "gh:"+strings.ToLower(*r.GithubLogin))
	}
	if r.JiraAccountID != nil && *r.JiraAccountID != "" {
		keys = append(keys, "jira:"+*r.JiraAccountID)
	}
	n := NormaliseName(r.Name, suffixes)
	if n != "" {
		keys = append(keys, "name:"+n)
	}
	// A GitHub login is a name in its own right — the only join the GitHub half ever gets.
	if r.GithubLogin != nil && *r.GithubLogin != "" {
		if g := NormaliseName(*r.GithubLogin, suffixes); g != "" && g != n {
			keys = append(keys, "name:"+g)
		}
	}
	// So is a work email's LOCAL PART — what half a workspace's Slack display names literally are.
	if r.Email != nil && *r.Email != "" {
		if local := NormaliseName(*r.Email, suffixes); local != "" && local != n {
			keys = append(keys, "name:"+local)
		}
	}
	return keys
}

// MergeIdentities is mergeIdentities: union the records over the identifiers they share, one merged
// record per person in order of first sighting. Counts add up; other fields take the first non-nil,
// so the authoritative sources go first.
func MergeIdentities(records []Record, suffixes []string) []*Merged {
	parent := make([]int, len(records))
	for i := range parent {
		parent[i] = i
	}
	var find func(int) int
	find = func(i int) int {
		if parent[i] != i {
			parent[i] = find(parent[i])
		}
		return parent[i]
	}
	seen := map[string]int{}
	for i, r := range records {
		for _, k := range keysOf(r, suffixes) {
			if first, ok := seen[k]; ok {
				if x, y := find(first), find(i); x != y {
					parent[max(x, y)] = min(x, y)
				}
			} else {
				seen[k] = i
			}
		}
	}
	byRoot := map[int]*Merged{}
	var out []*Merged
	for i, r := range records {
		root := find(i)
		acc := byRoot[root]
		if acc == nil {
			m := &Merged{Record: r, Keys: keysOf(r, suffixes)}
			rk := rank(r)
			m.NameRank = &rk
			m.Channels = map[string]int{}
			for k, v := range r.Channels {
				m.Channels[k] = v
			}
			m.Sources = append([]string{}, r.Sources...)
			byRoot[root] = m
			out = append(out, m)
			continue
		}
		for _, k := range keysOf(r, suffixes) {
			if !slices.Contains(acc.Keys, k) {
				acc.Keys = append(acc.Keys, k)
			}
		}
		fill(&acc.Email, r.Email)
		fill(&acc.SlackID, r.SlackID)
		fill(&acc.GithubLogin, r.GithubLogin)
		fill(&acc.JiraAccountID, r.JiraAccountID)
		fill(&acc.Avatar, r.Avatar)
		if betterName(acc.Record, r) {
			acc.Name = r.Name
			acc.NameRank = r.NameRank
		}
		acc.IsMe = acc.IsMe || r.IsMe
		acc.Team = acc.Team || r.Team
		var a, b int64
		if acc.LastSeen != nil {
			a = *acc.LastSeen
		}
		if r.LastSeen != nil {
			b = *r.LastSeen
		}
		if m := max(a, b); m != 0 {
			acc.LastSeen = &m
		} else {
			acc.LastSeen = nil
		}
		for k, v := range r.Channels {
			acc.Channels[k] += v
		}
		for _, s := range r.Sources {
			if !slices.Contains(acc.Sources, s) {
				acc.Sources = append(acc.Sources, s)
			}
		}
	}
	return out
}

func fill(dst **string, v *string) {
	if *dst == nil && v != nil {
		*dst = v
	}
}

// Channels, in the order their weight and phrase are applied (CHANNEL_WEIGHTS).
var channelOrder = []string{"slack", "github", "meetings", "jira"}

var channelWeights = map[string]float64{"slack": 40, "github": 30, "meetings": 20, "jira": 10}

// CloseScore is the "you work with them" cut.
const CloseScore = 20

var channelPhrase = map[string][2]string{
	"slack": {"Slack thread", "Slack threads"}, "github": {"pull request", "pull requests"},
	"meetings": {"meeting", "meetings"}, "jira": {"shared epic", "shared epics"},
}

// ScoreCloseness is scoreCloseness: each channel's share of the busiest NON-me person, weighted, as
// an ORDER (the top is 100 by construction). The user is scored too, but never sets the bar and is
// never their own close colleague.
func ScoreCloseness(people []*Merged) {
	top := map[string]int{}
	for _, p := range people {
		if p.IsMe {
			continue
		}
		for _, ch := range channelOrder {
			top[ch] = max(top[ch], p.Channels[ch])
		}
	}
	for _, p := range people {
		score := 0.0
		why := []string{}
		for _, ch := range channelOrder {
			n := p.Channels[ch]
			if n == 0 {
				continue
			}
			if top[ch] > 0 {
				score += channelWeights[ch] * math.Min(1, float64(n)/float64(top[ch]))
			}
			w := channelPhrase[ch][1]
			if n == 1 {
				w = channelPhrase[ch][0]
			}
			why = append(why, strconv.Itoa(n)+" "+w)
		}
		p.Closeness = int(math.Floor(score + 0.5)) // Math.round
		p.Close = !p.IsMe && score >= CloseScore
		p.Why = why
	}
}

// LoadLabel is loadLabel: a plate, not a number.
func LoadLabel(active int) string {
	switch {
	case active <= 0:
		return "free"
	case active <= 2:
		return "light"
	case active <= 5:
		return "steady"
	case active <= 9:
		return "busy"
	}
	return "heavy"
}

// WorkTicket is one active ticket of someone's.
type WorkTicket struct {
	Key, Title string
	ParentKey  *string
	UpdatedAt  int64
}

// WorkItem is one line of "what they are working on": an epic with how many of their tickets sit
// under it, or an orphan ticket of its own.
type WorkItem struct {
	Key       string `json:"key"`
	Title     string `json:"title"`
	IsEpic    bool   `json:"is_epic"`
	Count     int    `json:"count"`
	updatedAt int64
}

// RollUpWork is rollUpWork: active tickets rolled up to their epics, newest-touched first, capped at
// limit (a standup answer, not a backlog export). An epic the board has no card for falls back to the
// ticket's own title.
func RollUpWork(tickets []WorkTicket, epicTitles map[string]string, limit int) []WorkItem {
	var order []string
	by := map[string]*WorkItem{}
	for _, t := range tickets {
		key := t.Key
		if t.ParentKey != nil && *t.ParentKey != "" {
			key = *t.ParentKey
		}
		if acc := by[key]; acc != nil {
			acc.Count++
			acc.updatedAt = max(acc.updatedAt, t.UpdatedAt)
			continue
		}
		it := &WorkItem{Key: key, Title: t.Title, Count: 1, updatedAt: t.UpdatedAt}
		if t.ParentKey != nil && *t.ParentKey != "" {
			it.IsEpic = true
			if title := epicTitles[*t.ParentKey]; title != "" {
				it.Title = title
			}
		}
		by[key] = it
		order = append(order, key)
	}
	out := make([]WorkItem, 0, len(order))
	for _, k := range order {
		out = append(out, *by[k])
	}
	slices.SortStableFunc(out, func(a, b WorkItem) int {
		if a.updatedAt != b.updatedAt {
			return cmp.Compare(b.updatedAt, a.updatedAt)
		}
		return b.Count - a.Count
	})
	if len(out) > limit {
		out = out[:max(limit, 0)]
	}
	return out
}
