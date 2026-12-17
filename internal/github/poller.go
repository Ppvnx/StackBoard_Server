package github

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/repos"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// The PR/CI poller (lib/poller.ts): diffs gh's latest PR and workflow-run state against the last-seen
// snapshot in SQLite and emits the transitions — pr.merged, ci.snapshot_changed and the three Auto
// Start arms (ci.failed_on_pr, pr.review_received, pr.merge_blocked). It runs as the cron builtins
// pr-fetch / ci-fetch (the cron engine owns the loop; exactly ONE process may run them).
//
// Tracked PRs never drive a task: they are fetched SLIM (no reviews/comments/threads/rollup — 100 FULL
// fragments in one batch is an HTTP 504 that would be swallowed forever) and only snapshotted, with ONE
// role-scoped exception: a reviewer task closes when its PR TRANSITIONS to merged/closed/approved.
//
// Write amplification: pr_checked moves every fetch; pr_snapshot is rewritten only when one of its 17
// content fields differs, the JSON columns compared as strings — so they are serialised exactly as
// JSON.stringify does (settings.Stringify: JS key order, no HTML escaping, U+2028/9 raw), or the TS and
// Go writers would flap-rewrite every row during the strangler.

const (
	prRecentDays    = 30
	runRecentHours  = 6
	prFieldsTimeout = 20 * time.Second
)

// PRFieldsFull is everything an OWNED PR drives.
const PRFieldsFull = `number state title mergedAt closedAt reviewDecision mergeable mergeStateStatus isDraft
           author { __typename login }
           labels(first: 20) { nodes { name color } }
           reviews(first: 50) { nodes { author { __typename login } state body submittedAt } }
           comments(first: 50) { nodes { author { __typename login } body createdAt } }
           reviewThreads(first: 50) { nodes { comments(first: 20) { nodes { author { __typename login } body path createdAt } } } }
           commits(last: 1) {
             nodes {
               commit {
                 committedDate
                 statusCheckRollup {
                   contexts(first: 100) {
                     nodes {
                       __typename
                       ... on CheckRun { name status conclusion }
                       ... on StatusContext { context state }
                     }
                   }
                 }
               }
             }
           }`

// PRFieldsSlim is all a TRACKED PR is ever rendered as — and nothing it drives.
const PRFieldsSlim = `number state title mergedAt closedAt reviewDecision isDraft
           author { login }
           labels(first: 20) { nodes { name color } }
           commits(last: 1) { nodes { commit { committedDate } } }`

// Poller is the PR/CI poller over one database.
type Poller struct {
	DB       *sql.DB
	Tasks    *tasks.Service
	Repos    *repos.Store
	Settings func() settings.Settings
	Bus      *bus.Bus
	Reviews  *ReviewTasks // finishReviewTasksForPr on a tracked PR's settle; nil skips it

	// IsAutoStartBusy is agent-driver's gate (another wake just claimed the task, a turn in flight, an
	// unsubmitted inject draft); nil = never busy.
	IsAutoStartBusy func(taskID int64) bool
	// SweepReviewedItems is action_items' sweepReviewedPrItems (resolved count); nil skips it.
	SweepReviewedItems func(ctx context.Context) int
	// Wake queues prompt to the card's agent (autostart.Wake, kind as its rule) and answers whether it
	// was delivered; nil wakes nothing.
	Wake func(ctx context.Context, taskID int64, kind, prompt, reason string) bool
	// Triaged: the user handed this kind of row to BBot Triage; nil = never.
	Triaged func(ctx context.Context, kind string) bool
	// Actionable is the PR feedback noise filter (the pr_feedback_triage agent): false = nothing in the
	// feedback needs doing. nil, the agent switched off or a failed run read as actionable (fail open).
	Actionable func(ctx context.Context, taskID int64, prURL, feedback string) bool

	mu          sync.Mutex // one PR tick at a time: two would double every emit
	loginsMu    sync.Mutex
	selfLogins  []string
	selfRetryAt time.Time
	now         func() time.Time
}

func (p *Poller) bus() *bus.Bus {
	if p.Bus != nil {
		return p.Bus
	}
	return bus.Default
}

func (p *Poller) clock() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

// ── gh payloads ──────────────────────────────────────────────────────────────

type ghCheck struct {
	Name       *string `json:"name"`
	Context    *string `json:"context"`
	Status     *string `json:"status"`
	Conclusion *string `json:"conclusion"`
	State      *string `json:"state"`
}

type ghLabel struct {
	Name  string
	Color *string
}

type reviewComment struct {
	Author    *Author
	Body      *string
	Path      *string
	CreatedAt *string
}

type ghPR struct {
	Number           *int64
	State            *string
	Title            *string
	MergedAt         *string
	ClosedAt         *string
	Author           *string
	AuthorType       *string // the author's __typename ("Bot" for a GitHub App): what demotes an owned bot PR
	IsDraft          *bool
	ReviewDecision   *string
	Mergeable        *string
	MergeStateStatus *string
	Checks           []ghCheck
	Labels           []ghLabel
	Reviews          []Review
	Comments         []Comment
	ReviewComments   []reviewComment
	LastCommitAt     *string
}

type rawActor struct {
	Login    *string `json:"login"`
	Typename *string `json:"__typename"`
}

func (a *rawActor) author() *Author {
	if a == nil || a.Login == nil || *a.Login == "" {
		return nil
	}
	return &Author{Login: *a.Login, Typename: a.Typename}
}

type rawPR struct {
	Number           *int64    `json:"number"`
	State            *string   `json:"state"`
	Title            *string   `json:"title"`
	MergedAt         *string   `json:"mergedAt"`
	ClosedAt         *string   `json:"closedAt"`
	ReviewDecision   *string   `json:"reviewDecision"`
	Mergeable        *string   `json:"mergeable"`
	MergeStateStatus *string   `json:"mergeStateStatus"`
	IsDraft          *bool     `json:"isDraft"`
	Author           *rawActor `json:"author"`
	Labels           *struct {
		Nodes []struct {
			Name  *string `json:"name"`
			Color *string `json:"color"`
		} `json:"nodes"`
	} `json:"labels"`
	Reviews *struct {
		Nodes []struct {
			Author      *rawActor `json:"author"`
			State       *string   `json:"state"`
			Body        *string   `json:"body"`
			SubmittedAt *string   `json:"submittedAt"`
		} `json:"nodes"`
	} `json:"reviews"`
	Comments *struct {
		Nodes []struct {
			Author    *rawActor `json:"author"`
			Body      *string   `json:"body"`
			CreatedAt *string   `json:"createdAt"`
		} `json:"nodes"`
	} `json:"comments"`
	ReviewThreads *struct {
		Nodes []struct {
			Comments *struct {
				Nodes []struct {
					Author    *rawActor `json:"author"`
					Body      *string   `json:"body"`
					Path      *string   `json:"path"`
					CreatedAt *string   `json:"createdAt"`
				} `json:"nodes"`
			} `json:"comments"`
		} `json:"nodes"`
	} `json:"reviewThreads"`
	Commits *struct {
		Nodes []struct {
			Commit *struct {
				CommittedDate     *string `json:"committedDate"`
				StatusCheckRollup *struct {
					Contexts *struct {
						Nodes []ghCheck `json:"nodes"`
					} `json:"contexts"`
				} `json:"statusCheckRollup"`
			} `json:"commit"`
		} `json:"nodes"`
	} `json:"commits"`
}

// flatten is the TS flat GhPr: the commit→rollup chain as a check list (this repo's ignored checks
// dropped up front), labels without a name dropped, actors with no login as null.
func (r *rawPR) flatten(ignore map[string]bool) ghPR {
	pr := ghPR{Number: r.Number, State: r.State, Title: r.Title, MergedAt: r.MergedAt, ClosedAt: r.ClosedAt,
		IsDraft: r.IsDraft, ReviewDecision: r.ReviewDecision, Mergeable: r.Mergeable, MergeStateStatus: r.MergeStateStatus,
		Labels: []ghLabel{}, Reviews: []Review{}, Comments: []Comment{}}
	if r.Author != nil && r.Author.Login != nil && *r.Author.Login != "" {
		pr.Author, pr.AuthorType = r.Author.Login, r.Author.Typename
	}
	if r.Commits != nil && len(r.Commits.Nodes) > 0 && r.Commits.Nodes[0].Commit != nil {
		c := r.Commits.Nodes[0].Commit
		pr.LastCommitAt = c.CommittedDate
		if c.StatusCheckRollup != nil && c.StatusCheckRollup.Contexts != nil {
			for _, ck := range c.StatusCheckRollup.Contexts.Nodes {
				name := ck.Name
				if name == nil {
					name = ck.Context
				}
				if ignore != nil && ignore[strings.ToLower(strings.TrimSpace(deref(name)))] {
					continue
				}
				pr.Checks = append(pr.Checks, ck)
			}
		}
	}
	if r.Labels != nil {
		for _, l := range r.Labels.Nodes {
			if l.Name != nil && *l.Name != "" {
				pr.Labels = append(pr.Labels, ghLabel{*l.Name, l.Color})
			}
		}
	}
	if r.Reviews != nil {
		for _, v := range r.Reviews.Nodes {
			pr.Reviews = append(pr.Reviews, Review{v.Author.author(), v.State, v.Body, v.SubmittedAt})
		}
	}
	if r.Comments != nil {
		for _, v := range r.Comments.Nodes {
			pr.Comments = append(pr.Comments, Comment{v.Author.author(), v.Body, v.CreatedAt})
		}
	}
	if r.ReviewThreads != nil {
		for _, th := range r.ReviewThreads.Nodes {
			if th.Comments == nil {
				continue
			}
			for _, v := range th.Comments.Nodes {
				pr.ReviewComments = append(pr.ReviewComments, reviewComment{v.Author.author(), v.Body, v.Path, v.CreatedAt})
			}
		}
	}
	return pr
}

// rollup counts checks: SUCCESS passed; FAILURE/TIMED_OUT/ACTION_REQUIRED/ERROR failed; everything else
// (CANCELLED — concurrency cancels flooded wakes — NEUTRAL, SKIPPED, in flight) pending.
// rollup counts the checks by outcome; applying is the pending ones that are a Terrateam or Atlantis
// APPLY, which in an apply-before-merge repo only the apply comment finishes.
func rollup(checks []ghCheck) (passed, failed, pending, applying int64) {
	for _, c := range checks {
		v := c.Conclusion
		if v == nil {
			v = c.State
		}
		if v == nil {
			if c.Status != nil && *c.Status == "COMPLETED" {
				s := "SUCCESS"
				v = &s
			} else {
				v = c.Status
			}
		}
		switch strings.ToUpper(deref(v)) {
		case "SUCCESS":
			passed++
		case "FAILURE", "TIMED_OUT", "ACTION_REQUIRED", "ERROR":
			failed++
		default:
			pending++
			if n := strings.ToLower(deref(c.Name) + deref(c.Context)); strings.HasPrefix(n, "terrateam apply") || strings.HasPrefix(n, "atlantis/apply") {
				applying++
			}
		}
	}
	return
}

// ── batched fetch ────────────────────────────────────────────────────────────

// fetchPRs runs ONE GraphQL query per gh account (a batch mixing repos only a secondary account can see
// with the active account's would fail for the former). Any error ⇒ that group fetches nothing.
func (p *Poller) fetchPRs(ctx context.Context, urls []string, slim map[string]bool) map[string]ghPR {
	out := map[string]ghPR{}
	type group struct {
		token string
		urls  []string
	}
	var groups []*group
	byToken := map[string]*group{}
	for _, u := range urls {
		pr, ok := ParsePR(u)
		if !ok {
			continue
		}
		tok := TokenForOwner(pr.Owner)
		g := byToken[tok]
		if g == nil {
			g = &group{token: tok}
			byToken[tok] = g
			groups = append(groups, g)
		}
		g.urls = append(g.urls, u)
	}
	var ignore map[string]map[string]bool
	if p.Repos != nil {
		ignore, _ = p.Repos.CIIgnoreChecksBySlug()
	}
	for _, g := range groups {
		var frags []string
		alias := map[string]string{}
		for i, u := range g.urls {
			pr, _ := ParsePR(u)
			n, _ := strconv.Atoi(pr.Number)
			a := fmt.Sprintf("pr%d", i)
			alias[a] = u
			fields := PRFieldsFull
			if slim[u] {
				fields = PRFieldsSlim
			}
			owner, _ := json.Marshal(pr.Owner)
			name, _ := json.Marshal(pr.Repo)
			frags = append(frags, fmt.Sprintf("%s: repository(owner: %s, name: %s) {\n         pullRequest(number: %d) {\n           %s\n         }\n       }",
				a, owner, name, n, fields))
		}
		stdout, err := Run(ctx, Opts{Token: g.token, Timeout: prFieldsTimeout, MaxOut: 16 << 20},
			"api", "graphql", "-f", "query=query { "+strings.Join(frags, "\n")+" }")
		if err != nil {
			continue
		}
		var resp struct {
			Data map[string]*struct {
				PullRequest *rawPR `json:"pullRequest"`
			} `json:"data"`
		}
		if json.Unmarshal([]byte(stdout), &resp) != nil || resp.Data == nil {
			continue
		}
		for a, u := range alias {
			node := resp.Data[a]
			if node == nil || node.PullRequest == nil {
				continue
			}
			pr, _ := ParsePR(u)
			out[u] = node.PullRequest.flatten(ignore[strings.ToLower(pr.Slug())])
		}
	}
	return out
}

// ── snapshots ────────────────────────────────────────────────────────────────

// snapshot is one pr_snapshot row's content fields (the before-state of a diff).
type snapshot struct {
	State, ReviewDecision, MergedAt                 *string
	ChecksPassed, ChecksFailed, ChecksPending       *int64
	ChecksPendingApply                              *int64
	MergeStateStatus, ClosedAt                      *string
	PRNumber                                        *int64
	Title, Mergeable, Author                        *string
	IsDraft                                         *int64
	ReviewsJSON, CommentsJSON, LastCommitAt, Labels *string
}

const snapCols = `state, review_decision, merged_at, checks_passed, checks_failed, checks_pending, merge_state_status,
  closed_at, pr_number, title, mergeable, author, is_draft, reviews_json, comments_json, last_commit_at, labels_json,
  checks_pending_apply`

func (p *Poller) snapshots(urls []string) map[string]*snapshot {
	out := map[string]*snapshot{}
	for i := 0; i < len(urls); i += 500 {
		chunk := urls[i:min(i+500, len(urls))]
		args := make([]any, len(chunk))
		for j, u := range chunk {
			args[j] = u
		}
		rows, err := p.DB.Query(`SELECT url, `+snapCols+` FROM pr_snapshot WHERE url IN (?`+strings.Repeat(",?", len(chunk)-1)+`)`, args...)
		if err != nil {
			continue
		}
		for rows.Next() {
			var u string
			var s snapshot
			if rows.Scan(&u, &s.State, &s.ReviewDecision, &s.MergedAt, &s.ChecksPassed, &s.ChecksFailed, &s.ChecksPending,
				&s.MergeStateStatus, &s.ClosedAt, &s.PRNumber, &s.Title, &s.Mergeable, &s.Author, &s.IsDraft,
				&s.ReviewsJSON, &s.CommentsJSON, &s.LastCommitAt, &s.Labels, &s.ChecksPendingApply) == nil {
				out[u] = &s
			}
		}
		rows.Close()
	}
	return out
}

// pollStates is the two columns needsPoll reads, for every owned url (the full row only for
// candidates: most owned rows are MERGED, and reading their JSON every minute to drop it was waste).
func (p *Poller) pollStates(urls []string) map[string]*snapshot {
	out := map[string]*snapshot{}
	for i := 0; i < len(urls); i += 500 {
		chunk := urls[i:min(i+500, len(urls))]
		args := make([]any, len(chunk))
		for j, u := range chunk {
			args[j] = u
		}
		rows, err := p.DB.Query(`SELECT url, state, closed_at FROM pr_snapshot WHERE url IN (?`+strings.Repeat(",?", len(chunk)-1)+`)`, args...)
		if err != nil {
			continue
		}
		for rows.Next() {
			var u string
			var s snapshot
			if rows.Scan(&u, &s.State, &s.ClosedAt) == nil {
				out[u] = &s
			}
		}
		rows.Close()
	}
	return out
}

// needsPoll: no snapshot ⇒ poll; MERGED ⇒ never again; CLOSED ⇒ until closed_at is older than the
// recent window (a NULL closed_at polls, to backfill it); otherwise poll.
func needsPoll(s *snapshot, cutoff float64) bool {
	if s == nil {
		return true
	}
	switch deref(s.State) {
	case "MERGED":
		return false
	case "CLOSED":
		if deref(s.ClosedAt) == "" {
			return true
		}
		t, ok := jsDateParse(*s.ClosedAt)
		return !(ok && t/1000 < cutoff)
	}
	return true
}

// JSON columns, exactly as JSON.stringify writes them.
func actorObj(a *Author) any {
	if a == nil {
		return nil
	}
	o := settings.NewObj("login", a.Login)
	if a.Typename != nil {
		o.Set("__typename", *a.Typename)
	}
	return o
}

func sv(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}

func reviewsJSON(rs []Review) string {
	arr := make([]any, len(rs))
	for i, r := range rs {
		arr[i] = settings.NewObj("author", actorObj(r.Author), "state", sv(r.State), "body", sv(r.Body), "submittedAt", sv(r.SubmittedAt))
	}
	return string(settings.Stringify(arr, ""))
}

func commentsJSON(cs []Comment) string {
	arr := make([]any, len(cs))
	for i, c := range cs {
		arr[i] = settings.NewObj("author", actorObj(c.Author), "body", sv(c.Body), "createdAt", sv(c.CreatedAt))
	}
	return string(settings.Stringify(arr, ""))
}

func labelsJSON(ls []ghLabel) string {
	arr := make([]any, len(ls))
	for i, l := range ls {
		arr[i] = settings.NewObj("name", l.Name, "color", sv(l.Color))
	}
	return string(settings.Stringify(arr, ""))
}

func eqS(a, b *string) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
func eqI(a, b *int64) bool  { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
func i64p(n int64) *int64   { return &n }
func strp(s string) *string { return &s }

// writeSnapshot records a fetch: pr_checked always; pr_snapshot only when its content differs from
// before (the row as this tick loaded it).
func (p *Poller) writeSnapshot(url string, pr ghPR, before *snapshot) {
	passed, failed, pending, applying := rollup(pr.Checks)
	var draft *int64
	if pr.IsDraft != nil {
		draft = i64p(0)
		if *pr.IsDraft {
			draft = i64p(1)
		}
	}
	next := snapshot{State: pr.State, ReviewDecision: pr.ReviewDecision, MergedAt: pr.MergedAt,
		ChecksPassed: &passed, ChecksFailed: &failed, ChecksPending: &pending, ChecksPendingApply: &applying,
		MergeStateStatus: pr.MergeStateStatus, ClosedAt: pr.ClosedAt, PRNumber: pr.Number, Title: pr.Title, Mergeable: pr.Mergeable, Author: pr.Author,
		IsDraft: draft, ReviewsJSON: strp(reviewsJSON(pr.Reviews)), CommentsJSON: strp(commentsJSON(pr.Comments)),
		LastCommitAt: pr.LastCommitAt, Labels: strp(labelsJSON(pr.Labels))}
	if _, err := p.DB.Exec(`INSERT INTO pr_checked (url, checked_at) VALUES (?, unixepoch())
       ON CONFLICT(url) DO UPDATE SET checked_at = unixepoch()`, url); err != nil {
		log.Printf("[poller] pr_checked %s: %v", url, err)
	}
	if before != nil && sameSnapshot(*before, next) {
		return
	}
	_, err := p.DB.Exec(`INSERT INTO pr_snapshot (
         url, state, review_decision, merged_at, checked_at,
         pr_number, title, mergeable, merge_state_status,
         checks_passed, checks_failed, checks_pending,
         author, is_draft, reviews_json, comments_json, last_commit_at, labels_json,
         closed_at, checks_pending_apply)
       VALUES (?, ?, ?, ?, unixepoch(), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
       ON CONFLICT(url) DO UPDATE SET
         state = excluded.state, review_decision = excluded.review_decision, merged_at = excluded.merged_at,
         checked_at = unixepoch(), pr_number = excluded.pr_number, title = excluded.title,
         mergeable = excluded.mergeable, merge_state_status = excluded.merge_state_status,
         checks_passed = excluded.checks_passed, checks_failed = excluded.checks_failed,
         checks_pending = excluded.checks_pending, author = excluded.author, is_draft = excluded.is_draft,
         reviews_json = excluded.reviews_json, comments_json = excluded.comments_json,
         last_commit_at = excluded.last_commit_at, labels_json = excluded.labels_json, closed_at = excluded.closed_at,
         checks_pending_apply = excluded.checks_pending_apply`,
		url, next.State, next.ReviewDecision, next.MergedAt, next.PRNumber, next.Title, next.Mergeable, next.MergeStateStatus,
		next.ChecksPassed, next.ChecksFailed, next.ChecksPending, next.Author, next.IsDraft, next.ReviewsJSON,
		next.CommentsJSON, next.LastCommitAt, next.Labels, next.ClosedAt, next.ChecksPendingApply)
	if err != nil {
		log.Printf("[poller] pr_snapshot %s: %v", url, err)
	}
}

// NoteComment folds a comment the user just posted through StackBoard into url's stored snapshot when
// the re-poll after it did not bring it back — GitHub can list a new comment a beat late — so what reads
// the snapshot (Focus's self-LGTM signal) is current in the same click. The next poll that changes
// anything rewrites the list from GitHub's own.
func (p *Poller) NoteComment(ctx context.Context, taskID int64, url, body string) {
	ref, ok := ParsePR(url)
	login := LoginForOwner(ref.Owner)
	if !ok || login == "" || strings.TrimSpace(body) == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var raw *string
	if p.DB.QueryRowContext(ctx, `SELECT comments_json FROM pr_snapshot WHERE url = ?`, url).Scan(&raw) != nil {
		return // no snapshot yet: the first poll writes one with the comment in it
	}
	var list []Comment
	if raw != nil && json.Unmarshal([]byte(*raw), &list) != nil {
		return
	}
	now := p.clock()
	for _, c := range list {
		// The re-poll already has it (an identical comment from before does not count).
		if c.Author != nil && c.Author.Login == login && strings.TrimSpace(deref(c.Body)) == strings.TrimSpace(body) {
			if t, ok := jsDateParse(deref(c.CreatedAt)); ok && float64(now.UnixMilli())-t < 2*60*1000 {
				return
			}
		}
	}
	user, at := "User", now.UTC().Format(time.RFC3339)
	list = append(list, Comment{Author: &Author{Login: login, Typename: &user}, Body: &body, CreatedAt: &at})
	if _, err := p.DB.ExecContext(ctx, `UPDATE pr_snapshot SET comments_json = ? WHERE url = ?`, commentsJSON(list), url); err != nil {
		log.Printf("[poller] note comment %s: %v", url, err)
		return
	}
	p.bus().Emit(bus.CISnapshotChanged, bus.CISnapshotChangedPayload{TaskID: taskID, Kind: "pr", URL: url})
}

func sameSnapshot(a, b snapshot) bool {
	return eqS(a.State, b.State) && eqS(a.ReviewDecision, b.ReviewDecision) && eqS(a.MergedAt, b.MergedAt) &&
		eqI(a.ChecksPassed, b.ChecksPassed) && eqI(a.ChecksFailed, b.ChecksFailed) && eqI(a.ChecksPending, b.ChecksPending) &&
		eqI(a.ChecksPendingApply, b.ChecksPendingApply) &&
		eqS(a.MergeStateStatus, b.MergeStateStatus) && eqS(a.ClosedAt, b.ClosedAt) && eqI(a.PRNumber, b.PRNumber) &&
		eqS(a.Title, b.Title) && eqS(a.Mergeable, b.Mergeable) && eqS(a.Author, b.Author) && eqI(a.IsDraft, b.IsDraft) &&
		eqS(a.ReviewsJSON, b.ReviewsJSON) && eqS(a.CommentsJSON, b.CommentsJSON) && eqS(a.LastCommitAt, b.LastCommitAt) &&
		eqS(a.Labels, b.Labels)
}

// ── TickPRs ──────────────────────────────────────────────────────────────────

type armed struct {
	row tasks.PRRow
	prs []candidatePR
}

type candidatePR struct {
	url         string
	pr          ghPR
	lastHandled *string
	reason      string
}

// TickPRs is one pass of builtin:pr-fetch: the tracked (slim) and owned (full) candidates in ONE
// batched fetch per account, the tracked snapshot pass, then per owned candidate the snapshot, the
// pr.merged diff, ci.snapshot_changed, and the three Auto Start arms — fired in fixed priority
// (merge-blocked → CI failure → review), a task claimed by a higher rule skipped this tick.
func (p *Poller) TickPRs(ctx context.Context, logf func(string)) error {
	if logf == nil {
		logf = func(string) {}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	cutoff := float64(p.clock().UnixMilli())/1000 - prRecentDays*86400

	tracked, err := p.planTracked(ctx, cutoff, logf)
	if err != nil {
		return err
	}
	if p.SweepReviewedItems != nil {
		if n := p.SweepReviewedItems(ctx); n > 0 {
			logf(fmt.Sprintf("Resolved %d review action item(s) from their PR.", n))
		}
	}
	rows, err := p.Tasks.ListAllPRs(ctx)
	if err != nil {
		return err
	}
	var candidates []tasks.PRRow
	snaps := map[string]*snapshot{}
	if len(rows) == 0 {
		logf("No PRs tracked — nothing to poll.")
	} else {
		logf(fmt.Sprintf("Tracking %d PR(s).", len(rows)))
		urls := make([]string, len(rows))
		for i, r := range rows {
			urls[i] = r.URL
		}
		states := p.pollStates(urls)
		seen := map[string]bool{}
		var uniq []string
		for _, r := range rows {
			if needsPoll(states[r.URL], cutoff) {
				candidates = append(candidates, r)
				if !seen[r.URL] {
					seen[r.URL] = true
					uniq = append(uniq, r.URL)
				}
			}
		}
		snaps = p.snapshots(uniq)
		if len(candidates) == 0 {
			logf("No active PRs to poll (all merged/closed beyond the window).")
		} else {
			logf(fmt.Sprintf("Fetching %d PR(s) from GitHub…", len(candidates)))
		}
	}
	slim := map[string]bool{}
	var urls []string
	if tracked != nil {
		for _, u := range tracked.candidates {
			slim[u] = true
			urls = append(urls, u)
		}
	}
	for _, c := range candidates {
		urls = append(urls, c.URL)
	}
	fetched := p.fetchPRs(ctx, urls, slim)
	if tracked != nil {
		p.applyTracked(tracked, fetched)
	}
	if len(candidates) == 0 {
		return nil
	}
	got := 0
	for _, c := range candidates {
		if _, ok := fetched[c.URL]; ok {
			got++
		}
	}
	logf(fmt.Sprintf("Fetched %d PR(s).", got))

	red, reviewed, blocked := map[int64]*armed{}, map[int64]*armed{}, map[int64]*armed{}
	var redOrder, reviewedOrder, blockedOrder []int64
	entry := func(m map[int64]*armed, order *[]int64, row tasks.PRRow) *armed {
		if e := m[row.TaskID]; e != nil {
			return e
		}
		e := &armed{row: row}
		m[row.TaskID] = e
		*order = append(*order, row.TaskID)
		return e
	}
	changed := 0
	for _, row := range candidates {
		pr, ok := fetched[row.URL]
		if !ok {
			continue
		}
		// A PR a bot opened (a scanner's drafts, dependabot…) is never the task's deliverable, whatever the
		// task did to it: `edit` is an OWNING action (prclassify), so a session fixing a bot PR's title came
		// to own it — then got woken by its CI and reviews and moved by its merge. Demote it to tracked
		// before it drives anything; every attach path (the `pr` tool, the hook backstop, the manual
		// attach) lands in this loop.
		if deref(pr.AuthorType) == "Bot" {
			_ = p.Tasks.RemoveTaskPR(ctx, row.TaskID, row.URL)
			_, _ = p.Tasks.AttachPR(ctx, row.TaskID, row.URL, "tracked", nil)
			logf(fmt.Sprintf("Demoted %s on task #%d to tracked — a bot opened it.", row.URL, row.TaskID))
			continue
		}
		snap := snaps[row.URL]
		var bp, bf, bpe int64
		var bState, bDecision, bMerged, bMergeState, bReviews, bComments, bLastCommit *string
		if snap != nil {
			bp, bf, bpe = derefI(snap.ChecksPassed), derefI(snap.ChecksFailed), derefI(snap.ChecksPending)
			bState, bDecision, bMerged, bMergeState = snap.State, snap.ReviewDecision, snap.MergedAt, snap.MergeStateStatus
			bReviews, bComments, bLastCommit = snap.ReviewsJSON, snap.CommentsJSON, snap.LastCommitAt
		}
		p.writeSnapshot(row.URL, pr, snap)
		p.diffMerged(row, snap, pr)
		ap, af, ape, _ := rollup(pr.Checks)
		// Reviews, comments and the last commit are what Focus's self-LGTM signal reads: an LGTM typed on
		// GitHub must reach an open queue, not wait for some other field to move.
		if !eqS(bState, pr.State) || !eqS(bDecision, pr.ReviewDecision) || !eqS(bMerged, pr.MergedAt) ||
			bp != ap || bf != af || bpe != ape || !eqS(bMergeState, pr.MergeStateStatus) ||
			!eqS(bReviews, strp(reviewsJSON(pr.Reviews))) || !eqS(bComments, strp(commentsJSON(pr.Comments))) ||
			!eqS(bLastCommit, pr.LastCommitAt) {
			changed++
			p.bus().Emit(bus.CISnapshotChanged, bus.CISnapshotChangedPayload{TaskID: row.TaskID, Kind: "pr", URL: row.URL})
		}

		// ci_failure: red checks arm; green re-arms.
		if af > 0 {
			e := entry(red, &redOrder, row)
			if p.mark(row.URL, "failure_notified_at") == nil {
				e.prs = append(e.prs, candidatePR{url: row.URL, pr: pr})
			}
		} else if p.mark(row.URL, "failure_notified_at") != nil {
			p.setMark(row.URL, "failure_notified_at", false)
		}

		// pr_review: anything newer than the mark.
		last := p.lastHandled(row.URL)
		if hasNewerThan(pr, last) {
			e := entry(reviewed, &reviewedOrder, row)
			e.prs = append(e.prs, candidatePR{url: row.URL, pr: pr, lastHandled: last})
		}

		// branch_conflicts: DIRTY/BEHIND arm; only a KNOWN, computed, unblocked state re-arms — never
		// "" or UNKNOWN (GitHub's recompute flap re-fired the rebase prompt endlessly).
		ms := strings.ToUpper(deref(pr.MergeStateStatus))
		if ms == "DIRTY" || ms == "BEHIND" {
			e := entry(blocked, &blockedOrder, row)
			if p.mark(row.URL, "conflict_notified_at") == nil {
				reason := "behind"
				if ms == "DIRTY" {
					reason = "conflicts"
				}
				e.prs = append(e.prs, candidatePR{url: row.URL, pr: pr, reason: reason})
			}
		} else if ms != "" && ms != "UNKNOWN" && p.mark(row.URL, "conflict_notified_at") != nil {
			p.setMark(row.URL, "conflict_notified_at", false)
		}
	}
	logf(fmt.Sprintf("%d PR(s) changed state.", changed))
	claimed := map[int64]bool{}
	p.fireMergeBlocked(ctx, blocked, blockedOrder, claimed)
	p.fireCIFailures(ctx, red, redOrder, claimed)
	p.fireReviewAlerts(ctx, reviewed, reviewedOrder, claimed)
	return nil
}

func derefI(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

type trackedPlan struct {
	tracked    []tasks.PRRow
	candidates []string
	snaps      map[string]*snapshot
}

// planTracked is the tracked urls worth fetching this tick (not owned by any task, needsPoll), or nil.
func (p *Poller) planTracked(ctx context.Context, cutoff float64, logf func(string)) (*trackedPlan, error) {
	all, err := p.Tasks.ListAllTrackingPRs(ctx)
	if err != nil || len(all) == 0 {
		return nil, err
	}
	ownedRows, err := p.Tasks.ListAllPRs(ctx)
	if err != nil {
		return nil, err
	}
	owned := map[string]bool{}
	for _, r := range ownedRows {
		owned[r.URL] = true
	}
	plan := &trackedPlan{}
	seen := map[string]bool{}
	var urls []string
	for _, r := range all {
		if owned[r.URL] {
			continue
		}
		plan.tracked = append(plan.tracked, r)
		if !seen[r.URL] {
			seen[r.URL] = true
			urls = append(urls, r.URL)
		}
	}
	if len(plan.tracked) == 0 {
		return nil, nil
	}
	plan.snaps = p.snapshots(urls)
	// A reviewer started AFTER its PR's settle was snapshotted never sees the transition (a MERGED PR is
	// never re-fetched), so it is closed on STATE. Merged/closed is final, unlike approved.
	if p.Reviews != nil {
		late := map[string][]int64{}
		for _, r := range plan.tracked {
			s := plan.snaps[r.URL]
			if s != nil && (deref(s.State) == "MERGED" || deref(s.State) == "CLOSED") && r.TaskColumn != "done" && r.TaskColumn != "obsolete" {
				late[r.URL] = append(late[r.URL], r.TaskID)
			}
		}
		for u, ids := range late {
			p.Reviews.Finish(u, ids, strings.ToLower(deref(plan.snaps[u].State)))
		}
	}
	for _, u := range urls {
		if needsPoll(plan.snaps[u], cutoff) {
			plan.candidates = append(plan.candidates, u)
		}
	}
	if len(plan.candidates) == 0 {
		return nil, nil
	}
	logf(fmt.Sprintf("Fetching %d tracked PR(s) from GitHub…", len(plan.candidates)))
	return plan, nil
}

// applyTracked snapshots the tracked PRs and closes the reviewer whose PR just SETTLED — on a
// transition, never on state (a reviewer spawned on an already-approved PR was killed 15 s in).
func (p *Poller) applyTracked(plan *trackedPlan, fetched map[string]ghPR) {
	moved := map[string]bool{}
	type settle struct{ url, reason string }
	var settled []settle
	for _, u := range plan.candidates {
		pr, ok := fetched[u]
		if !ok {
			continue
		}
		before := plan.snaps[u]
		p.writeSnapshot(u, pr, before)
		var wasState, wasDecision *string
		if before != nil {
			wasState, wasDecision = before.State, before.ReviewDecision
		}
		if !eqS(wasState, pr.State) {
			moved[u] = true
		}
		now := deref(pr.State)
		if !eqS(wasState, pr.State) && (now == "MERGED" || now == "CLOSED") {
			reason := "closed"
			if now == "MERGED" {
				reason = "merged"
			}
			settled = append(settled, settle{u, reason})
		} else if before != nil && !eqS(wasDecision, pr.ReviewDecision) && deref(pr.ReviewDecision) == "APPROVED" {
			settled = append(settled, settle{u, "approved"})
		}
	}
	if p.Reviews != nil {
		for _, s := range settled {
			var ids []int64
			for _, r := range plan.tracked {
				if r.URL == s.url {
					ids = append(ids, r.TaskID)
				}
			}
			p.Reviews.Finish(s.url, ids, s.reason)
		}
	}
	for _, r := range plan.tracked {
		if moved[r.URL] {
			p.bus().Emit(bus.CISnapshotChanged, bus.CISnapshotChangedPayload{TaskID: r.TaskID, Kind: "pr", URL: r.URL})
		}
	}
}

// diffMerged emits pr.merged on !wasMerged && isMerged (state MERGED or a merged_at on each side). A
// first snapshot of an already-merged PR DOES emit — kept.
func (p *Poller) diffMerged(row tasks.PRRow, before *snapshot, after ghPR) {
	was := before != nil && (deref(before.State) == "MERGED" || deref(before.MergedAt) != "")
	is := deref(after.State) == "MERGED" || deref(after.MergedAt) != ""
	if !was && is {
		p.bus().Emit(bus.PRMerged, bus.PRMergedPayload{URL: row.URL, TaskID: row.TaskID, MergedAt: after.MergedAt, Title: after.Title})
	}
}

func timeOf(s *string) (float64, bool) {
	if s == nil || *s == "" {
		return 0, false
	}
	return jsDateParse(*s)
}

// hasNewerThan: any review, comment or review-thread comment authored after since (nil = ever).
func hasNewerThan(pr ghPR, since *string) bool {
	s := math.Inf(-1)
	if since != nil {
		if t, ok := jsDateParse(*since); ok {
			s = t
		} else {
			s = math.NaN()
		}
	}
	newer := func(at *string) bool {
		t, ok := timeOf(at)
		return ok && t > s
	}
	for _, r := range pr.Reviews {
		if newer(r.SubmittedAt) {
			return true
		}
	}
	for _, c := range pr.Comments {
		if newer(c.CreatedAt) {
			return true
		}
	}
	for _, c := range pr.ReviewComments {
		if newer(c.CreatedAt) {
			return true
		}
	}
	return false
}

// ── marks ────────────────────────────────────────────────────────────────────

func (p *Poller) mark(url, col string) *int64 {
	var v sql.NullInt64
	if err := p.DB.QueryRow(`SELECT `+col+` FROM pr_snapshot WHERE url = ?`, url).Scan(&v); err != nil || !v.Valid {
		return nil
	}
	return &v.Int64
}

func (p *Poller) setMark(url, col string, on bool) {
	q := `UPDATE pr_snapshot SET ` + col + ` = NULL WHERE url = ?`
	if on {
		q = `UPDATE pr_snapshot SET ` + col + ` = unixepoch() WHERE url = ?`
	}
	if _, err := p.DB.Exec(q, url); err != nil {
		log.Printf("[poller] %s %s: %v", col, url, err)
	}
}

func (p *Poller) lastHandled(url string) *string {
	var v sql.NullString
	if err := p.DB.QueryRow(`SELECT last_review_handled_at FROM pr_snapshot WHERE url = ?`, url).Scan(&v); err != nil || !v.Valid {
		return nil
	}
	return &v.String
}

// MarkLastReviewHandled is markPrLastReviewHandled: the review high-water mark, advanced past feedback
// once it is handled — woken onto the agent (only after delivery: a failed wake re-fires next tick),
// handed to the queue, or found to need nothing.
func (p *Poller) MarkLastReviewHandled(url, iso string) {
	if _, err := p.DB.Exec(`UPDATE pr_snapshot SET last_review_handled_at = ? WHERE url = ?`, iso, url); err != nil {
		log.Printf("[poller] last_review_handled_at %s: %v", url, err)
	}
}

// setReviewFeedback hands the PR's newest feedback (at, unix s) to the queue: its pr_review row.
func (p *Poller) setReviewFeedback(url string, at int64) {
	if _, err := p.DB.Exec(`UPDATE pr_snapshot SET review_feedback_at = ? WHERE url = ?`, at, url); err != nil {
		log.Printf("[poller] review_feedback_at %s: %v", url, err)
	}
}

// isoMillis is new Date(ms).toISOString().
func isoMillis(ms float64) string {
	return time.UnixMilli(int64(ms)).UTC().Format("2006-01-02T15:04:05.000Z")
}

// ── CI failure, PR review, branch conflicts ─────────────────────────────────
//
// Each is a row on its card in the queue (priority's ci_failure / pr_review / branch_conflicts). The
// poller only DETECTS an episode — once, behind its mark — and the user's choice for that kind decides
// who handles it: BBot Triage (handed to BBot), Off (`priority.auto_resolve.<kind>: "off"`, the row
// waits for the user) or, unset as each ships, Wake the agent with the prompt below. They were flows
// that woke the agent unasked until 2026-12-17, beside a queue row that knew nothing of them.

// The wake prompts (the old Auto-Start rules' templates) and the review filter's floor.
const (
	ciFailurePrompt       = "CI failed on %s — please fix it."
	prReviewPrompt        = "New review feedback on %s from %s — read the comments and address them. Fix change requests in code; reply only where a reply is needed. Ask me if anything's ambiguous — don't guess."
	branchConflictsPrompt = "%s can't merge: %s.\nRebase onto the base branch and resolve any conflicts, then push. If a conflict resolution is ambiguous, ask me — don't guess."
	reviewMinBodyChars    = 10 // a shorter comment is noise; a change request is exempt
)

// wakes: the user leaves kind to the card's agent — not handed to BBot, not set Off.
func (p *Poller) wakes(ctx context.Context, kind string) bool {
	if p.Triaged != nil && p.Triaged(ctx, kind) {
		return false
	}
	if p.Settings == nil {
		return true
	}
	v, _ := p.Settings().Lookup("priority", "auto_resolve", kind).(string)
	return v != "off"
}

// wake queues prompt to the card's agent off the tick (a PTY spawn settles for seconds first), then —
// once delivered — runs done.
func (p *Poller) wake(taskID int64, kind, prompt, reason string, done func()) {
	if p.Wake == nil {
		return
	}
	go func() {
		if p.Wake(context.Background(), taskID, kind, prompt, reason) && done != nil {
			done()
		}
	}()
}

// autoStartBlockedColumns: the user parked the task to wait on something (or it is shipped); waking it
// would clobber an unanswered question or re-open closed work.
var autoStartBlockedColumns = map[string]bool{
	"awaiting_feedback": true, "awaiting_user_action": true, "blocked": true, "done": true, "obsolete": true,
}

func (p *Poller) blockedByColumn(taskID int64) bool {
	var col string
	if err := p.DB.QueryRow(`SELECT column_id FROM task WHERE id = ?`, taskID).Scan(&col); err != nil {
		return true // vanished — fail closed
	}
	return autoStartBlockedColumns[col]
}

func (p *Poller) parked(taskID int64) bool {
	var n sql.NullInt64
	_ = p.DB.QueryRow(`SELECT auto_resume_suppressed FROM task WHERE id = ?`, taskID).Scan(&n)
	return n.Int64 != 0
}

func (p *Poller) busy(taskID int64) bool {
	return p.IsAutoStartBusy != nil && p.IsAutoStartBusy(taskID)
}

func (p *Poller) taskCount(url string) int64 {
	var n int64
	_ = p.DB.QueryRow(`SELECT COUNT(*) FROM task_pr WHERE url = ?`, url).Scan(&n)
	return n
}

// logins is ghSelfLogins: every logged-in account is "you"; a successful lookup is cached for the
// process, a failed one backs off a minute (never cached empty).
func (p *Poller) logins(ctx context.Context) []string {
	p.loginsMu.Lock()
	defer p.loginsMu.Unlock()
	if p.selfLogins != nil {
		return p.selfLogins
	}
	if p.clock().Before(p.selfRetryAt) {
		return nil
	}
	if l := Logins(); len(l) > 0 {
		p.selfLogins = l
	} else if out, err := Run(ctx, Opts{Timeout: prFieldsTimeout, MaxOut: 16 << 20}, "api", "user", "--jq", ".login"); err == nil && strings.TrimSpace(out) != "" {
		p.selfLogins = []string{strings.TrimSpace(out)}
	}
	if p.selfLogins == nil {
		p.selfRetryAt = p.clock().Add(time.Minute)
	}
	return p.selfLogins
}

func (p *Poller) fireMergeBlocked(ctx context.Context, m map[int64]*armed, order []int64, claimed map[int64]bool) {
	wake := p.wakes(ctx, "branch_conflicts")
	for _, taskID := range order {
		e := m[taskID]
		if len(e.prs) == 0 || (wake && (p.blockedByColumn(taskID) || p.busy(taskID))) {
			continue
		}
		for _, c := range e.prs {
			if wake && p.taskCount(c.url) > 1 {
				continue
			}
			p.bus().Emit(bus.PRMergeBlocked, bus.PRMergeBlockedPayload{TaskID: taskID, PRURL: c.url,
				PRTitle: &e.row.TaskTitle, JiraKey: e.row.JiraKey, Reason: c.reason})
			p.setMark(c.url, "conflict_notified_at", true)
			if !wake {
				continue // the row is the queue's own: DIRTY/BEHIND on an open PR
			}
			reason := "branch is behind base and blocking the merge"
			if c.reason == "conflicts" {
				reason = "branch has merge conflicts"
			}
			p.wake(taskID, "branch_conflicts", fmt.Sprintf(branchConflictsPrompt, c.url, reason), reason, nil)
			claimed[taskID] = true
			break
		}
	}
}

func (p *Poller) fireCIFailures(ctx context.Context, m map[int64]*armed, order []int64, claimed map[int64]bool) {
	if !p.wakes(ctx, "ci_failure") {
		// The row is the queue's own (red checks on an open PR): say it happened, once per episode.
		for _, taskID := range order {
			e := m[taskID]
			for _, c := range e.prs {
				p.emitCIFailed(taskID, e, c.url)
				p.setMark(c.url, "failure_notified_at", true)
			}
		}
		return
	}
	var logins []string
	resolved := false
	var re = SelfReviewRegex(p.selfReviewWords())
	for _, taskID := range order {
		e := m[taskID]
		if len(e.prs) == 0 || p.blockedByColumn(taskID) || claimed[taskID] || p.busy(taskID) {
			continue
		}
		if !resolved {
			logins, resolved = p.logins(ctx), true
		}
		if len(logins) == 0 {
			// Can't tell whether the user self-LGTM'd: fail closed for the whole rule this tick.
			log.Printf("[auto-start] ci_failure: gh returned no login; skipping wake-ups this tick")
			return
		}
		var chosen *candidatePR
		for i := range e.prs {
			c := &e.prs[i]
			if p.taskCount(c.url) > 1 {
				continue
			}
			sr := SelfReviewable{Reviews: c.pr.Reviews, Comments: c.pr.Comments, LastCommitAt: c.pr.LastCommitAt}
			self := false
			for _, l := range logins {
				if IsSelfReviewed(sr, l, re) {
					self = true
					break
				}
			}
			if !self {
				chosen = c
				break
			}
		}
		if chosen == nil {
			continue
		}
		p.emitCIFailed(taskID, e, chosen.url)
		p.setMark(chosen.url, "failure_notified_at", true)
		p.wake(taskID, "ci_failure", fmt.Sprintf(ciFailurePrompt, chosen.url), "CI failed", nil)
		claimed[taskID] = true
	}
}

func (p *Poller) emitCIFailed(taskID int64, e *armed, url string) {
	runURL, workflow := p.latestFailedRun(taskID)
	p.bus().Emit(bus.CIFailedOnPR, bus.CIFailedOnPRPayload{RunURL: runURL, WorkflowName: workflow, TaskID: taskID,
		PRURL: &url, PRTitle: &e.row.TaskTitle, JiraKey: e.row.JiraKey})
}

func (p *Poller) selfReviewWords() []string {
	if p.Settings == nil {
		return nil
	}
	arr, _ := p.Settings().Lookup("slack", "self_review_words").([]any)
	var out []string
	for _, w := range arr {
		if s, ok := w.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// latestFailedRun is the newest tracked failed run for the task (cancelled counts HERE), else "".
func (p *Poller) latestFailedRun(taskID int64) (string, *string) {
	var url string
	var wf, name sql.NullString
	err := p.DB.QueryRow(`SELECT r.url, s.workflow_name, s.name
         FROM task_workflow_run r JOIN run_snapshot s ON s.url = r.url
        WHERE r.task_id = ? AND s.status = 'completed'
          AND LOWER(COALESCE(s.conclusion, '')) IN ('failure','timed_out','cancelled','startup_failure')
        ORDER BY r.created_at DESC, r.id DESC LIMIT 1`, taskID).Scan(&url, &wf, &name)
	if err != nil {
		return "", nil
	}
	if wf.Valid {
		return url, &wf.String
	}
	if name.Valid {
		return url, &name.String
	}
	return url, nil
}

// automated: any actor but a real human user (GraphQL __typename present and not User), unless its
// login — [bot] stripped, case-insensitive — is allowlisted. A blank login is automated.
func automated(a *Author, allow []string) bool {
	if a == nil || a.Typename == nil || *a.Typename == "User" {
		return false
	}
	login := strings.TrimSuffix(strings.ToLower(a.Login), "[bot]")
	if login == "" {
		return true
	}
	for _, x := range allow {
		if strings.TrimSuffix(strings.ToLower(strings.TrimSpace(x)), "[bot]") == login {
			return false
		}
	}
	return true
}

func truncate(s string, max int) string {
	if JSLen(s) <= max {
		return s
	}
	return Clip(s, max-1) + "…"
}

func containsStr(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

type feedbackItem struct {
	author, kind, body string
	at                 float64
}

func (p *Poller) fireReviewAlerts(ctx context.Context, m map[int64]*armed, order []int64, claimed map[int64]bool) {
	wake := p.wakes(ctx, "pr_review")
	minBody, allow := reviewMinBodyChars, agents.PRReviewBotAllowlist
	var logins []string
	resolved := false
	for _, taskID := range order {
		e := m[taskID]
		if len(e.prs) == 0 || (wake && (p.blockedByColumn(taskID) || p.parked(taskID) || claimed[taskID] || p.busy(taskID))) {
			continue
		}
		if !resolved {
			logins, resolved = p.logins(ctx), true
		}
		if len(logins) == 0 {
			log.Printf("[auto-start] pr_review: gh returned no login; skipping wake-ups this tick")
			return
		}
		for _, c := range e.prs {
			if wake && p.taskCount(c.url) > 1 {
				continue
			}
			since := math.Inf(-1) // ponytail: an unparseable mark reads as "never handled" (TS would throw)
			if c.lastHandled != nil {
				if t, ok := jsDateParse(*c.lastHandled); ok {
					since = t
				}
			}
			high := since
			var items []feedbackItem
			consider := func(author *Author, at *string, kind string, body string, exempt bool) {
				t, ok := timeOf(at)
				if !ok || !(t > since) {
					return
				}
				high = math.Max(high, t)
				login := ""
				if author != nil {
					login = author.Login
				}
				if login == "" || containsStr(logins, login) || automated(author, allow) {
					return
				}
				if !exempt && JSLen(body) < minBody {
					return
				}
				items = append(items, feedbackItem{login, kind, body, t})
			}
			for _, r := range c.pr.Reviews {
				state := strings.ToUpper(deref(r.State))
				body := api.JSTrim(deref(r.Body))
				if state == "APPROVED" && body == "" {
					// An LGTM click: it moves the mark but never wakes.
					if t, ok := timeOf(r.SubmittedAt); ok && t > since {
						high = math.Max(high, t)
					}
					continue
				}
				kind := strings.ToLower(state)
				if state == "CHANGES_REQUESTED" {
					kind = "changes requested"
				} else if kind == "" {
					kind = "review"
				}
				consider(r.Author, r.SubmittedAt, kind, body, state == "CHANGES_REQUESTED")
			}
			for _, cm := range c.pr.Comments {
				consider(cm.Author, cm.CreatedAt, "comment", api.JSTrim(deref(cm.Body)), false)
			}
			for _, cm := range c.pr.ReviewComments {
				kind := "comment"
				if deref(cm.Path) != "" {
					kind = "comment on " + *cm.Path
				}
				consider(cm.Author, cm.CreatedAt, kind, api.JSTrim(deref(cm.Body)), false)
			}
			if len(items) == 0 {
				// Newer timestamps but nothing actionable (self, bot, nit): advance the mark.
				if high > since {
					p.MarkLastReviewHandled(c.url, isoMillis(high))
				}
				continue
			}
			sortItems(items)
			var reviewers, feedback []string
			for _, it := range items {
				if !containsStr(reviewers, it.author) {
					reviewers = append(reviewers, it.author)
				}
				feedback = append(feedback, "@"+it.author+" ["+it.kind+"]: "+truncate(it.body, 600))
			}
			url, through, text, who := c.url, isoMillis(high), strings.Join(feedback, "\n\n"), strings.Join(reviewers, ", ")
			if p.Actionable != nil && !p.Actionable(ctx, taskID, url, text) {
				p.MarkLastReviewHandled(url, through) // nothing in it needs doing
				break
			}
			p.bus().Emit(bus.PRReviewReceived, bus.PRReviewReceivedPayload{TaskID: taskID, PRURL: url, PRTitle: &e.row.TaskTitle,
				JiraKey: e.row.JiraKey, Feedback: text, Reviewers: who, HandledThrough: through})
			if wake {
				// The mark moves once the wake is delivered, so a failed wake re-fires next tick.
				p.wake(taskID, "pr_review", fmt.Sprintf(prReviewPrompt, url, who), "new PR feedback from "+who,
					func() { p.MarkLastReviewHandled(url, through) })
				claimed[taskID] = true
			} else {
				p.MarkLastReviewHandled(url, through)
				p.setReviewFeedback(url, int64(high/1000))
			}
			break // one PR per task per tick
		}
	}
}

func sortItems(items []feedbackItem) {
	for i := 1; i < len(items); i++ { // stable insertion sort by time (JS sort is stable)
		for j := i; j > 0 && items[j].at < items[j-1].at; j-- {
			items[j], items[j-1] = items[j-1], items[j]
		}
	}
}
