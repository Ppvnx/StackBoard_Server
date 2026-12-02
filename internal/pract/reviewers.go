package pract

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/github"
	"github.com/Ppvnx/StackBoard_Server/internal/repos"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// Reviewer suggestions (lib/reviewers.ts + lib/codeowners.mjs): who to ask, best first, weighed from
// four things the board already knows — CODEOWNERS over this PR's changed files (the only source that
// names TEAMS), who the user has asked on this repo before (reviewer_tag), who reviews this repo
// (pr_snapshot) and who wrote the code being changed (git log). Each weight is the user's
// (settings.priority.reviewer_weights; 0 turns a source off).

// ReviewerWeights are the code defaults.
var ReviewerWeights = map[string]float64{"codeowners": 50, "tagged": 30, "reviewed": 20, "touched": 15}

var sourceLabel = map[string]string{
	"codeowners": "code owner", "tagged": "you have asked them before",
	"reviewed": "reviews this repo", "touched": "wrote this code",
}

// Suggestion is one reviewSuggestionsSchema item.
type Suggestion struct {
	Login       string   `json:"login"`
	Kind        string   `json:"kind"` // user | team
	Score       int64    `json:"score"`
	Reasons     []string `json:"reasons"`
	SlackUserID *string  `json:"slack_user_id"`
	SlackName   *string  `json:"slack_name"`
}

// Teammate is a Slack user a suggestion can be matched to (slack's listGroupTeammates).
type Teammate struct{ ID, Name string }

// Reviewers suggests reviewers and records the habit.
type Reviewers struct {
	DB       *sql.DB
	Repos    *repos.Store
	Settings func() settings.Settings
	// Teammates is the Slack roster (nil: no Slack matching).
	Teammates func(ctx context.Context) []Teammate
}

var (
	prSlugRe     = regexp.MustCompile(`(?i)github\.com/([^/]+)/([^/]+)/pull/\d+`)
	remoteSlugRe = regexp.MustCompile(`(?i)github\.com[:/]([^/]+)/([^/.]+)(?:\.git)?`)
	noreplyRe    = regexp.MustCompile(`(?i)^(?:\d+\+)?([^@]+)@users\.noreply\.github\.com$`)
	nonAlnum     = regexp.MustCompile(`[^a-z0-9]`)
)

// RepoSlugFromPR is the lowercased owner/repo of a PR url, "" when none.
func RepoSlugFromPR(url string) string {
	if m := prSlugRe.FindStringSubmatch(url); m != nil {
		return strings.ToLower(m[1] + "/" + m[2])
	}
	return ""
}

func normalise(name string) string { return nonAlnum.ReplaceAllString(strings.ToLower(name), "") }

func (rv *Reviewers) localClone(slug string) string {
	list, err := rv.Repos.List()
	if err != nil {
		return ""
	}
	for _, r := range list {
		if r.Host() != "" || r.RemoteURL == nil {
			continue // its working copy is on another machine
		}
		if m := remoteSlugRe.FindStringSubmatch(*r.RemoteURL); m != nil && strings.ToLower(m[1]+"/"+m[2]) == slug {
			return r.Path
		}
	}
	return ""
}

func (rv *Reviewers) weight(source string) float64 {
	if rv.Settings != nil {
		if v, ok := rv.Settings().Lookup("priority", "reviewer_weights", source).(float64); ok && !math.IsNaN(v) && !math.IsInf(v, 0) {
			return v
		}
	}
	return ReviewerWeights[source]
}

func changedFiles(ctx context.Context, url, slug string) []string {
	owner, _, _ := strings.Cut(slug, "/")
	out, err := github.Run(ctx, github.Opts{Token: github.TokenForOwner(owner), Timeout: 20 * time.Second, MaxOut: 4 << 20},
		"pr", "diff", url, "--name-only")
	if err != nil {
		return nil
	}
	var files []string
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			files = append(files, l)
		}
	}
	return files
}

func readCodeowners(clone string) string {
	for _, rel := range []string{".github/CODEOWNERS", "CODEOWNERS", "docs/CODEOWNERS"} {
		if b, err := os.ReadFile(filepath.Join(clone, rel)); err == nil {
			return string(b)
		}
	}
	return ""
}

func touchedBy(ctx context.Context, clone string, files []string, known map[string]string) ([]string, map[string]int) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", append([]string{"-C", clone, "log", "-n120", "--format=%ae%x09%an", "--"}, files...)...).Output()
	counts := map[string]int{}
	var order []string
	if err != nil {
		return order, counts
	}
	for _, line := range strings.Split(string(out), "\n") {
		email, name, _ := strings.Cut(line, "\t")
		if email == "" {
			continue
		}
		login := ""
		if m := noreplyRe.FindStringSubmatch(strings.TrimSpace(email)); m != nil {
			login = m[1]
		} else {
			login = known[normalise(name)]
		}
		if login == "" {
			continue
		}
		key := strings.ToLower(login)
		if _, ok := counts[key]; !ok {
			order = append(order, key)
		}
		counts[key]++
	}
	return order, counts
}

func (rv *Reviewers) reviewedHere(slug string, me map[string]bool) ([]string, map[string]int) {
	counts := map[string]int{}
	var order []string
	rows, err := rv.DB.Query(`SELECT reviews_json FROM pr_snapshot WHERE LOWER(url) LIKE ? AND reviews_json IS NOT NULL`,
		"https://github.com/"+slug+"/pull/%")
	if err != nil {
		return order, counts
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		if rows.Scan(&raw) != nil {
			continue
		}
		var reviews []struct {
			Author *struct {
				Login    *string `json:"login"`
				Typename *string `json:"__typename"`
			} `json:"author"`
		}
		if json.Unmarshal([]byte(raw), &reviews) != nil {
			continue
		}
		seen := map[string]bool{}
		var onThisPR []string
		for _, r := range reviews {
			if r.Author == nil || r.Author.Login == nil {
				continue
			}
			login := strings.TrimSpace(*r.Author.Login)
			if login == "" || me[strings.ToLower(login)] {
				continue
			}
			if r.Author.Typename != nil && *r.Author.Typename != "User" {
				continue
			}
			if !seen[login] {
				seen[login] = true
				onThisPR = append(onThisPR, login)
			}
		}
		for _, l := range onThisPR {
			k := strings.ToLower(l)
			if _, ok := counts[k]; !ok {
				order = append(order, k)
			}
			counts[k]++
		}
	}
	return order, counts
}

type pick struct {
	login, kind string
	score       float64
	reasons     []string
}

func plural(n int, s string) string {
	if n == 1 {
		return ""
	}
	return s
}

// Suggest is suggestReviewers: at most 8, highest score first.
func (rv *Reviewers) Suggest(ctx context.Context, prURL string) []Suggestion {
	slug := RepoSlugFromPR(prURL)
	if slug == "" {
		return []Suggestion{}
	}
	me := map[string]bool{}
	for _, l := range github.Logins() {
		me[strings.ToLower(l)] = true
	}
	picks := map[string]*pick{}
	var order []string
	add := func(login, kind, source string, strength float64, reason string) {
		if login == "" || me[strings.ToLower(login)] {
			return
		}
		w := rv.weight(source)
		if w <= 0 {
			return
		}
		key := strings.ToLower(login)
		p := picks[key]
		if p == nil {
			p = &pick{login: login, kind: kind}
			picks[key] = p
			order = append(order, key)
		}
		p.score += w * math.Min(1, math.Max(0, strength))
		p.reasons = append(p.reasons, reason)
	}

	clone := rv.localClone(slug)
	var files []string
	if clone != "" || rv.weight("codeowners") > 0 {
		files = changedFiles(ctx, prURL, slug)
	}
	if clone != "" && len(files) > 0 {
		if text := readCodeowners(clone); text != "" {
			for _, o := range CodeownerTally(ParseCodeowners(text), files) {
				add(o.Login, o.Kind, "codeowners", float64(o.Files)/float64(len(files)),
					sourceLabel["codeowners"]+" for "+strconv.Itoa(o.Files)+" of "+strconv.Itoa(len(files))+" changed file"+plural(len(files), "s"))
			}
		}
	}
	if rows, err := rv.DB.Query(`SELECT LOWER(login), COUNT(*) FROM reviewer_tag WHERE repo = ? GROUP BY LOWER(login)`, slug); err == nil {
		type tag struct {
			login string
			n     int
		}
		var tags []tag
		for rows.Next() {
			var t tag
			if rows.Scan(&t.login, &t.n) == nil {
				tags = append(tags, t)
			}
		}
		rows.Close()
		for _, t := range tags {
			kind := "user"
			if strings.Contains(t.login, "/") {
				kind = "team"
			}
			add(t.login, kind, "tagged", float64(t.n)/3, sourceLabel["tagged"]+" ("+strconv.Itoa(t.n)+"×)")
		}
	}
	rOrder, rCounts := rv.reviewedHere(slug, me)
	for _, l := range rOrder {
		n := rCounts[l]
		add(l, "user", "reviewed", float64(n)/3, sourceLabel["reviewed"]+" ("+strconv.Itoa(n)+" PR"+plural(n, "s")+")")
	}
	if clone != "" && len(files) > 0 && rv.weight("touched") > 0 {
		known := map[string]string{}
		for _, k := range order {
			known[normalise(picks[k].login)] = picks[k].login
		}
		tOrder, tCounts := touchedBy(ctx, clone, files, known)
		for _, l := range tOrder {
			add(l, "user", "touched", float64(tCounts[l])/5, sourceLabel["touched"]+" ("+strconv.Itoa(tCounts[l])+" commits)")
		}
	}
	if len(order) == 0 {
		return []Suggestion{}
	}
	var roster map[string]Teammate
	if rv.Teammates != nil {
		roster = map[string]Teammate{}
		for _, u := range rv.Teammates(ctx) {
			roster[normalise(u.Name)] = u
		}
	}
	list := make([]*pick, 0, len(order))
	for _, k := range order {
		list = append(list, picks[k])
	}
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].score != list[j].score {
			return list[i].score > list[j].score
		}
		return list[i].login < list[j].login
	})
	if len(list) > 8 {
		list = list[:8]
	}
	out := make([]Suggestion, len(list))
	for i, p := range list {
		s := Suggestion{Login: p.login, Kind: p.kind, Score: int64(math.Floor(p.score + 0.5)), Reasons: p.reasons}
		if p.kind == "user" {
			if u, ok := roster[normalise(p.login)]; ok {
				s.SlackUserID, s.SlackName = &u.ID, &u.Name
			}
		}
		out[i] = s
	}
	return out
}

// RecordTags is recordReviewerTags: one reviewer_tag row per login asked for (only after GitHub took
// the request — learning from a failed call would teach the wrong thing).
func (rv *Reviewers) RecordTags(prURL string, logins []string) {
	slug := RepoSlugFromPR(prURL)
	if slug == "" {
		return
	}
	for _, l := range logins {
		if c := strings.TrimPrefix(strings.TrimSpace(l), "@"); c != "" {
			_, _ = rv.DB.Exec(`INSERT INTO reviewer_tag (repo, login) VALUES (?, ?)`, slug, c)
		}
	}
}

// ── CODEOWNERS (lib/codeowners.mjs): gitignore syntax, mostly — `*`, `**`, a leading `/`, a trailing
// `/` and a bare name at any depth. Not `?`, classes or `!`: a wrong owner is worse than a missing one.
// LAST MATCH WINS.

// CodeownerRule is one parsed line.
type CodeownerRule struct {
	Pattern string
	Owners  []string
}

var commentRe = regexp.MustCompile(`#.*`)

// ParseCodeowners parses the file: comments, blank lines and owner-less lines skipped.
func ParseCodeowners(text string) []CodeownerRule {
	var rules []CodeownerRule
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(commentRe.ReplaceAllString(raw, ""))
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		rules = append(rules, CodeownerRule{f[0], f[1:]})
	}
	return rules
}

var segSpecial = regexp.MustCompile(`[.+^${}()|\[\]\\?]`)

// CodeownerMatches reports whether pattern covers the repo-relative path.
func CodeownerMatches(pattern, path string) bool {
	if pattern == "" || path == "" {
		return false
	}
	if pattern == "*" || pattern == "**" {
		return true
	}
	anyDepth := !strings.Contains(pattern, "/")
	body := pattern
	anchored := strings.HasPrefix(body, "/")
	if anchored {
		body = body[1:]
	}
	dirOnly := strings.HasSuffix(body, "/")
	if dirOnly {
		body = body[:len(body)-1]
	}
	segs := strings.Split(body, "/")
	for i, s := range segs {
		if s == "**" {
			segs[i] = " "
		} else {
			segs[i] = strings.ReplaceAll(segSpecial.ReplaceAllString(s, `\$0`), "*", "[^/]*")
		}
	}
	source := strings.ReplaceAll(strings.ReplaceAll(strings.Join(segs, "/"), " /", "(?:.*/)?"), " ", ".*")
	tail := "(?:/.*)?"
	if dirOnly {
		tail = "/.*"
	}
	prefix := ""
	if !anchored && anyDepth {
		prefix = "(?:.*/)?"
	}
	re, err := regexp.Compile("^" + prefix + source + tail + "$")
	return err == nil && re.MatchString(path)
}

// CodeownerOwner is one tallied owner.
type CodeownerOwner struct {
	Login, Kind string
	Files       int
}

// CodeownerTally is every @owner across the paths with how many each owns, most first (emails dropped).
func CodeownerTally(rules []CodeownerRule, paths []string) []CodeownerOwner {
	idx := map[string]int{}
	var out []CodeownerOwner
	for _, p := range paths {
		var owners []string
		for _, r := range rules {
			if CodeownerMatches(r.Pattern, p) {
				owners = r.Owners
			}
		}
		for _, o := range owners {
			login, ok := strings.CutPrefix(o, "@")
			if !ok || login == "" {
				continue
			}
			k := strings.ToLower(login)
			if i, ok := idx[k]; ok {
				out[i].Files++
				continue
			}
			kind := "user"
			if strings.Contains(login, "/") {
				kind = "team"
			}
			idx[k] = len(out)
			out = append(out, CodeownerOwner{login, kind, 1})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Files > out[j].Files })
	return out
}
