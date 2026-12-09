// Package prcomments is the PR review buffer (lib/pr_comment_queue.ts): every agent-authored effect on
// a pull request is a `pr_comment` row first, approved (or cancelled) by the user before gh ever runs.
//
// Rows are TYPED by what they do (Actions). Whether a row can also leave on its own is
// slack.pr_comment_on_timeout: `hold` (default) gives it no fire_at — approval only, the sweep skips
// it; `post`/`reject` give it fire_at = now + pr_comment_delay_minutes, which the per-minute sweep
// resolves. Approve claims the row ATOMICALLY (pending|failed → sent) before posting, so an approve
// racing the sweep cannot double-post; a crash mid-post leaves `sent` with no comment_url (kept: the
// claim-first order is what prevents double posts). The badge goes on at SEND time, never queue time.
// Every state change emits pr_comment.queue_changed.
package prcomments

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/github"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/suffix"
)

// Actions is what a queued row does to the PR when it fires.
var Actions = []string{"comment", "reply", "approve", "request_changes", "close", "merge", "resolve", "edit", "ready", "draft", "reopen"}

// IsAction reports whether a is a queueable action.
func IsAction(a string) bool { return slices.Contains(Actions, a) }

// prose are the rows whose body is review prose — the only ones the badge belongs on. close/merge
// bodies ride into the repo's history, resolve carries a thread id, edit carries JSON.
var prose = map[string]bool{"comment": true, "reply": true, "approve": true, "request_changes": true}

// botCommand is a comment that is an order to a bot (Conftest's `accept terraform.destroy`,
// `terrateam plan`, `/ai-review`): it goes out exactly as written, never badged — a bot may want the bare line.
var botCommand = regexp.MustCompile(`^\s*(accept\s+\S+|terrateam\s+\w+|/[\w-]+)\s*$`)

// groupOrder is the order a PR's rows go out in when the whole PR is approved at once: the PR's own
// state first (an edit against a merged PR fails), then the words, then the two that END it.
var groupOrder = []string{"reopen", "edit", "draft", "ready", "comment", "reply", "resolve", "request_changes", "approve", "merge", "close"}

// Row is one pr_comment row. Times are the table's unix SECONDS.
type Row struct {
	ID         int64
	TaskID     *int64
	TaskKey    *string
	PRURL      string
	Body       string
	Path       *string
	Line       *int64
	Side       *string
	Action     string
	ThreadID   *string
	Quote      *string
	Status     string
	FireAt     *int64
	CommentURL *string
	Error      *string
	CreatedAt  int64
}

// Wire is prCommentSchema: quote and thread_id stay off the wire; times are epoch ms.
type Wire struct {
	ID         int64   `json:"id"`
	TaskID     *int64  `json:"task_id"`
	TaskKey    *string `json:"task_key"`
	PRURL      string  `json:"pr_url"`
	Body       string  `json:"body"`
	Path       *string `json:"path"`
	Line       *int64  `json:"line"`
	Side       *string `json:"side"`
	Action     string  `json:"action"`
	Status     string  `json:"status"`
	FireAt     *int64  `json:"fire_at"`
	CommentURL *string `json:"comment_url"`
	Error      *string `json:"error"`
	CreatedAt  int64   `json:"created_at"`
}

// Present is the row as the wire resource.
func (r Row) Present() Wire {
	return Wire{r.ID, r.TaskID, r.TaskKey, r.PRURL, r.Body, r.Path, r.Line, r.Side, r.Action, r.Status,
		api.MsOrNull(r.FireAt), r.CommentURL, r.Error, api.Ms(r.CreatedAt)}
}

const cols = `id, task_id, task_key, pr_url, body, path, line, side, action, thread_id, quote, status,
  fire_at, comment_url, error, created_at`

func scan(sc interface{ Scan(...any) error }) (Row, error) {
	var r Row
	err := sc.Scan(&r.ID, &r.TaskID, &r.TaskKey, &r.PRURL, &r.Body, &r.Path, &r.Line, &r.Side, &r.Action,
		&r.ThreadID, &r.Quote, &r.Status, &r.FireAt, &r.CommentURL, &r.Error, &r.CreatedAt)
	return r, err
}

// Hooks are what a row that actually posted sets off — owned elsewhere, nil-safe.
type Hooks struct {
	// ParkReviewer is parkReviewerAfterComment (a posted comment/reply hands the PR back to its author).
	ParkReviewer func(taskID int64, prURL string)
	// SettleApproved is settleApprovedPr (an approval reached GitHub from the host).
	SettleApproved func(prURL string)
	// NoteMergedHere suppresses the poller's duplicate "PR Merged" bell (lib/notifications).
	NoteMergedHere func(prURL string)
	// TickPRs re-polls after an approve that posted, so Focus signals are not a minute stale.
	TickPRs func(ctx context.Context)
}

// Queue is the buffer over one database.
type Queue struct {
	DB       *sql.DB
	Settings func() settings.Settings
	Bus      *bus.Bus
	Hooks    Hooks
}

func (q *Queue) bus() *bus.Bus {
	if q.Bus != nil {
		return q.Bus
	}
	return bus.Default
}

func (q *Queue) settings() settings.Settings {
	if q.Settings == nil {
		return settings.Settings{}
	}
	return q.Settings()
}

func lookupString(s settings.Settings, path ...string) string {
	v, _ := s.Lookup(path...).(string)
	return v
}

// FireAt is when a row queued now under policy/delay leaves on its own: nil under `hold`, else now +
// max(0, round(delay·60)) seconds (a non-finite delay falls back to 10). Shared with the Gmail buffer.
func FireAt(policy string, delay any, now time.Time) *int64 {
	if policy == "hold" || policy == "" {
		return nil
	}
	d, ok := delay.(float64)
	if !ok || math.IsNaN(d) || math.IsInf(d, 0) {
		d = 10
	}
	at := now.Unix() + int64(math.Max(0, jsRound(d*60)))
	return &at
}

// jsRound is Math.round (halves toward +∞).
func jsRound(x float64) float64 { return math.Floor(x + 0.5) }

// EnqueueInput is one row to queue.
type EnqueueInput struct {
	TaskID   *int64
	TaskKey  *string
	PRURL    string
	Body     string
	Path     *string
	Line     *int64
	Side     *string
	Action   string // "" ⇒ comment
	Quote    *string
	ThreadID *string
}

// Enqueue parks one row behind the buffer.
func (q *Queue) Enqueue(in EnqueueInput) (int64, *int64, error) {
	s := q.settings()
	fireAt := FireAt(lookupString(s, "slack", "pr_comment_on_timeout"), s.Lookup("slack", "pr_comment_delay_minutes"), time.Now())
	action := in.Action
	if action == "" {
		action = "comment"
	}
	res, err := q.DB.Exec(`INSERT INTO pr_comment
         (task_id, task_key, pr_url, body, path, line, side, action, quote, thread_id, status, fire_at)
       VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?)`,
		in.TaskID, in.TaskKey, in.PRURL, in.Body, in.Path, in.Line, in.Side, action, in.Quote, in.ThreadID, fireAt)
	if err != nil {
		return 0, nil, err
	}
	id, _ := res.LastInsertId()
	q.emit()
	return id, fireAt, nil
}

// EditFields is what an `edit` row changes (its body is the JSON of the tool's fields), nil when the
// body names nothing usable. Unknown keys and empty values are dropped; body is kept on type alone (a
// description may be cleared to "").
type EditFields struct {
	Title       string   `json:"title,omitempty"`
	Body        *string  `json:"body,omitempty"`
	Base        string   `json:"base,omitempty"`
	AddLabel    string   `json:"add_label,omitempty"`
	AddReviewer []string `json:"add_reviewer,omitempty"`
}

// ParseEditFields is editFields.
func ParseEditFields(body string) *EditFields {
	var raw any
	if json.Unmarshal([]byte(body), &raw) != nil {
		return nil
	}
	src, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	var f EditFields
	str := func(k string) string {
		v, _ := src[k].(string)
		return api.JSTrim(v)
	}
	f.Title, f.Base, f.AddLabel = str("title"), str("base"), str("add_label")
	if b, ok := src["body"].(string); ok {
		f.Body = &b
	}
	if arr, ok := src["add_reviewer"].([]any); ok {
		for _, r := range arr {
			if s, ok := r.(string); ok && api.JSTrim(s) != "" {
				f.AddReviewer = append(f.AddReviewer, s)
			}
		}
	}
	if f.Title == "" && f.Body == nil && f.Base == "" && f.AddLabel == "" && len(f.AddReviewer) == 0 {
		return nil
	}
	return &f
}

// ShapeError is prActionShapeError: why action can't carry this shape, "" when it can.
func ShapeError(action string, path *string, body string) string {
	blank := api.JSTrim(body) == ""
	switch action {
	case "comment":
		if blank {
			return "a comment needs a body"
		}
		return ""
	case "reply":
		if blank {
			return "a reply needs a body"
		}
		return ""
	case "resolve":
		if blank {
			return "resolve needs the review thread's id"
		}
		return ""
	}
	if path != nil && *path != "" {
		return "a " + strings.Replace(action, "_", " ", 1) + " applies to the whole PR — omit path/line"
	}
	if action == "request_changes" && blank {
		return "request_changes needs a body saying what must change"
	}
	if action == "edit" && ParseEditFields(body) == nil {
		return "edit needs at least one of: title, body, base, add_label, add_reviewer"
	}
	return ""
}

// EditArgs is the `gh pr edit` argv for fields.
func EditArgs(url string, f *EditFields) []string {
	a := []string{"pr", "edit", url}
	if f.Title != "" {
		a = append(a, "--title", f.Title)
	}
	if f.Body != nil {
		a = append(a, "--body", *f.Body)
	}
	if f.Base != "" {
		a = append(a, "--base", f.Base)
	}
	if f.AddLabel != "" {
		a = append(a, "--add-label", f.AddLabel)
	}
	if len(f.AddReviewer) > 0 {
		a = append(a, "--add-reviewer", strings.Join(f.AddReviewer, ","))
	}
	return a
}

// badged is the row's body as it reaches GitHub: the badge on prose rows only; `{me}` is the gh
// account the post goes out as (asked only when the suffix names it — on GitHub @login is a mention).
func (q *Queue) badged(r Row) string {
	if !prose[r.Action] || botCommand.MatchString(r.Body) {
		return r.Body
	}
	sfx := lookupString(q.settings(), "slack", "pr_comment_suffix")
	me := ""
	if strings.Contains(sfx, "{me}") {
		if l := github.LoginForOwner(github.OwnerFromURL(r.PRURL)); l != "" {
			me = "@" + l
		}
	}
	return suffix.With(r.Body, sfx, me)
}

type postResult struct {
	url  *string
	body string // what GitHub now has (badged, or relocated)
}

func nonEmpty(s string) *string {
	if s = strings.TrimSpace(s); s == "" {
		return nil
	}
	return &s
}

// post carries out one row against GitHub as the user. An inline comment GitHub refuses to anchor
// (HTTP 422 — the file or line is not in this PR's diff) is posted top-level naming the anchor
// instead: the prose is what the user approved, and the agent that wrote it is long gone.
func (q *Queue) post(ctx context.Context, r Row) (postResult, error) {
	pr, ok := github.ParsePR(r.PRURL)
	if !ok {
		return postResult{}, errors.New("unrecognised PR url: " + r.PRURL)
	}
	o := github.Opts{Token: github.TokenForOwner(github.OwnerFromURL(r.PRURL))}
	run := func(args ...string) (string, error) { return github.Run(ctx, o, args...) }
	body := q.badged(r)
	done := func(args ...string) (postResult, error) {
		_, err := run(args...)
		return postResult{url: &r.PRURL, body: body}, err
	}
	nonBlank := strings.TrimSpace(body) != ""
	switch r.Action {
	case "approve", "request_changes":
		event := "REQUEST_CHANGES"
		if r.Action == "approve" {
			event = "APPROVE"
		}
		out, err := run("api", fmt.Sprintf("repos/%s/%s/pulls/%s/reviews", pr.Owner, pr.Repo, pr.Number),
			"-f", "event="+event, "-f", "body="+body, "--jq", ".html_url")
		return postResult{url: nonEmpty(out), body: body}, err
	case "reply":
		if r.ThreadID == nil || *r.ThreadID == "" {
			return postResult{}, errors.New("reply row names no review thread")
		}
		out, err := run("api", "graphql",
			"-f", "query=mutation($id:ID!,$body:String!){ addPullRequestReviewThreadReply(input:{pullRequestReviewThreadId:$id,body:$body}){ comment{ url } } }",
			"-f", "id="+*r.ThreadID, "-f", "body="+body, "--jq", ".data.addPullRequestReviewThreadReply.comment.url")
		u := nonEmpty(out)
		if u == nil {
			u = &r.PRURL
		}
		return postResult{url: u, body: body}, err
	case "resolve":
		return done("api", "graphql",
			"-f", "query=mutation($id:ID!){ resolveReviewThread(input:{threadId:$id}){ thread{ isResolved } } }",
			"-F", "id="+strings.TrimSpace(r.Body))
	case "edit":
		f := ParseEditFields(r.Body)
		if f == nil {
			return postResult{}, errors.New("edit row names nothing to change")
		}
		return done(EditArgs(r.PRURL, f)...)
	case "draft":
		return done("pr", "ready", r.PRURL, "--undo")
	case "ready", "reopen":
		return done("pr", r.Action, r.PRURL)
	case "close":
		args := []string{"pr", "close", r.PRURL}
		if nonBlank {
			args = append(args, "--comment", body)
		}
		return done(args...)
	case "merge":
		args := []string{"pr", "merge", r.PRURL, "--squash"}
		if nonBlank {
			args = append(args, "--body", body)
		}
		return done(args...)
	}
	if r.Path == nil {
		out, err := run("pr", "comment", r.PRURL, "--body", body)
		return postResult{url: nonEmpty(out), body: body}, err
	}
	sha, err := run("pr", "view", r.PRURL, "--json", "headRefOid", "-q", ".headRefOid")
	if err != nil {
		return postResult{}, err
	}
	side := "RIGHT"
	if r.Side != nil && *r.Side != "" {
		side = *r.Side
	}
	line := "null" // `${row.line}` of a NULL column
	if r.Line != nil {
		line = fmt.Sprint(*r.Line)
	}
	out, err := run("api", fmt.Sprintf("repos/%s/%s/pulls/%s/comments", pr.Owner, pr.Repo, pr.Number),
		"-f", "body="+body, "-f", "commit_id="+strings.TrimSpace(sha), "-f", "path="+*r.Path,
		"-F", "line="+line, "-f", "side="+side, "--jq", ".html_url")
	if err == nil {
		return postResult{url: nonEmpty(out), body: body}, nil
	}
	if !strings.Contains(github.Stderr(err), "(HTTP 422)") {
		return postResult{}, err
	}
	relocated := fmt.Sprintf("On `%s:%s` (not in this PR's diff):\n\n%s", *r.Path, line, body)
	out, err = run("pr", "comment", r.PRURL, "--body", relocated)
	return postResult{url: nonEmpty(out), body: relocated}, err
}

// failure is the stored error: stderr, else the message, trimmed, ≤500 chars.
func failure(err error) string {
	msg := github.Stderr(err)
	if msg == "" {
		msg = err.Error()
	}
	if msg == "" {
		msg = "gh failed"
	}
	return github.Clip(strings.TrimSpace(msg), 500)
}

// Send posts one row (approve and sweep share it): claim first, then post; success stores the url
// and the body GitHub now has, failure flips the row to `failed` with the reason. true when it posted.
func (q *Queue) Send(ctx context.Context, r Row) bool {
	res, err := q.DB.Exec(`UPDATE pr_comment SET status = 'sent', error = NULL WHERE id = ? AND status IN ('pending', 'failed')`, r.ID)
	if err != nil {
		log.Printf("[pr-comment] claim %d: %v", r.ID, err)
		return false
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false // someone else already posted or cancelled it
	}
	out, perr := q.post(ctx, r)
	if perr == nil {
		if _, err := q.DB.Exec(`UPDATE pr_comment SET comment_url = ?, body = ? WHERE id = ?`, out.url, out.body, r.ID); err != nil {
			log.Printf("[pr-comment] record %d: %v", r.ID, err)
		}
		h := q.Hooks
		switch {
		case (r.Action == "comment" || r.Action == "reply") && r.TaskID != nil:
			if h.ParkReviewer != nil {
				h.ParkReviewer(*r.TaskID, r.PRURL)
			}
		case r.Action == "approve":
			if h.SettleApproved != nil {
				h.SettleApproved(r.PRURL)
			}
		case r.Action == "merge":
			if h.NoteMergedHere != nil {
				h.NoteMergedHere(r.PRURL)
			}
		}
	} else if _, err := q.DB.Exec(`UPDATE pr_comment SET status = 'failed', error = ? WHERE id = ?`, failure(perr), r.ID); err != nil {
		log.Printf("[pr-comment] fail %d: %v", r.ID, err)
	}
	q.emit()
	return perr == nil
}

// Approve posts a pending or failed row now (the second is the retry); false on any other.
func (q *Queue) Approve(ctx context.Context, id int64) bool {
	r, err := q.Get(id)
	if err != nil || r == nil || (r.Status != "pending" && r.Status != "failed") {
		return false
	}
	return q.Send(ctx, *r)
}

// Cancel moves a pending or failed row to cancelled (a failed row is still the user's to dismiss).
func (q *Queue) Cancel(id int64) bool {
	res, err := q.DB.Exec(`UPDATE pr_comment SET status = 'cancelled' WHERE id = ? AND status IN ('pending', 'failed')`, id)
	if err != nil {
		return false
	}
	if n, _ := res.RowsAffected(); n > 0 {
		q.emit()
		return true
	}
	return false
}

func (q *Queue) rows(query string, args ...any) []Row {
	rs, err := q.DB.Query(query, args...)
	if err != nil {
		return []Row{} // table absent mid-deploy: an empty list, never a 500
	}
	defer rs.Close()
	out := []Row{}
	for rs.Next() {
		r, err := scan(rs)
		if err != nil {
			return []Row{}
		}
		out = append(out, r)
	}
	return out
}

// ForPR is every undecided (pending + failed) row on one PR — the grouped review unit.
func (q *Queue) ForPR(prURL string) []Row {
	return q.rows(`SELECT `+cols+` FROM pr_comment WHERE pr_url = ? AND status IN ('pending', 'failed') ORDER BY id ASC`, prURL)
}

// ApprovePR approves every undecided row on one PR in groupOrder (ties by id); each row still goes
// through the single claim, so one refusal stops nothing after it.
func (q *Queue) ApprovePR(ctx context.Context, prURL string) (applied, failed int) {
	rank := func(a string) int {
		if i := slices.Index(groupOrder, a); i >= 0 {
			return i
		}
		return 99
	}
	rows := q.ForPR(prURL)
	sort.SliceStable(rows, func(i, j int) bool {
		if a, b := rank(rows[i].Action), rank(rows[j].Action); a != b {
			return a < b
		}
		return rows[i].ID < rows[j].ID
	})
	for _, r := range rows {
		if q.Approve(ctx, r.ID) {
			applied++
		} else {
			failed++
		}
	}
	return applied, failed
}

// CancelPR cancels every undecided row on one PR.
func (q *Queue) CancelPR(prURL string) (cancelled int) {
	for _, r := range q.ForPR(prURL) {
		if q.Cancel(r.ID) {
			cancelled++
		}
	}
	return cancelled
}

// Sweep resolves every pending row whose fire_at has passed — posting it, or cancelling it under
// `reject`. Under `hold` it does nothing at all (which also parks rows queued before the flip). The
// cron builtin pr-comment-queue-sweep, every minute.
func (q *Queue) Sweep(ctx context.Context, logf func(string)) error {
	if logf == nil {
		logf = func(string) {}
	}
	policy := lookupString(q.settings(), "slack", "pr_comment_on_timeout")
	if policy == "hold" {
		logf("holding for approval")
		return nil
	}
	due := q.rows(`SELECT `+cols+` FROM pr_comment WHERE status = 'pending' AND fire_at <= ? ORDER BY fire_at ASC, id ASC`, time.Now().Unix())
	if len(due) == 0 {
		logf("nothing due")
		return nil
	}
	if policy == "reject" {
		n := 0
		for _, r := range due {
			if q.Cancel(r.ID) {
				n++
			}
		}
		logf(fmt.Sprintf("rejected %d", n))
		return nil
	}
	sent, failed := 0, 0
	for _, r := range due {
		if q.Send(ctx, r) {
			sent++
		} else {
			failed++
		}
	}
	logf(fmt.Sprintf("posted %d, failed %d", sent, failed))
	return nil
}

// Pending is the queue itself, soonest to fire first (a NULL fire_at sorts FIRST in SQLite ASC).
func (q *Queue) Pending() []Row {
	return q.rows(`SELECT ` + cols + ` FROM pr_comment WHERE status = 'pending' ORDER BY fire_at ASC, id ASC`)
}

// Sent is the outbound log — rows that have left the queue, newest first, capped.
func (q *Queue) Sent(limit int) []Row {
	return q.rows(`SELECT `+cols+` FROM pr_comment WHERE status != 'pending' ORDER BY id DESC LIMIT ?`, limit)
}

// Get is one row by id; nil when there is none.
func (q *Queue) Get(id int64) (*Row, error) {
	r, err := scan(q.DB.QueryRow(`SELECT `+cols+` FROM pr_comment WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// PendingCount seeds the nav badge and rides pr_comment.queue_changed.
func (q *Queue) PendingCount() int64 {
	var n int64
	_ = q.DB.QueryRow(`SELECT COUNT(*) FROM pr_comment WHERE status = 'pending'`).Scan(&n)
	return n
}

func (q *Queue) emit() {
	q.bus().Emit(bus.PRCommentQueueChanged, bus.Pending{Pending: q.PendingCount()})
}
