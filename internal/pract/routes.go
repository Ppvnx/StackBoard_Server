package pract

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/github"
	"github.com/Ppvnx/StackBoard_Server/internal/outbound"
	"github.com/Ppvnx/StackBoard_Server/internal/prattach"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// Routes are the seams the PR routes reach outside this package; each nil-safe.
type Routes struct {
	Service   *Service
	Reviewers *Reviewers
	// Refresh is POST /api/v2/prs: run builtin:pr-fetch + builtin:ci-fetch NOW through the cron engine
	// (so a manual refresh shares one run log with the scheduler).
	Refresh func(ctx context.Context)
	// TickPRs re-polls after the user's own pr-act, so Focus signals are current in the same click.
	TickPRs func(ctx context.Context)
	// NoteComment folds the comment pr-act just posted into the PR's snapshot when the re-poll did
	// not list it yet, so an LGTM clears Focus's needs_lgtm row in the same click.
	NoteComment func(ctx context.Context, taskID int64, url, body string)
	// StartReview is startPrReview (a refusal is a plain error → 400 with its message).
	StartReview func(ctx context.Context, url string) (*tasks.Task, error)
	// RecheckReview is recheckPrReview: the reviewer task it nudged, ok false when none is open.
	RecheckReview func(ctx context.Context, url string) (taskID int64, ok bool)
	// CCReview replies `cc: <@user>` into the PR's Slack review-request thread (review_cc); true when
	// it posted.
	CCReview func(ctx context.Context, taskID int64, url, slackUserID string) bool
}

// Register mounts /api/v2/prs{,/involving,/act,/track,/review,/recheck}, the deprecated
// /api/v2/pr-comments/enqueue alias, and the task routes that are thin shells over this package:
// /api/v2/tasks/{id}/{pr-act,pr-diff,review-suggestions,reviewers}.
func Register(mux *http.ServeMux, rt Routes) {
	s := rt.Service
	h := func(fn func(*http.Request) (any, error)) http.HandlerFunc { return api.Handle(fn) }

	mux.HandleFunc("GET /api/v2/prs", h(func(r *http.Request) (any, error) { return s.listPRs(r.Context()) }))
	mux.HandleFunc("POST /api/v2/prs", h(func(r *http.Request) (any, error) {
		if rt.Refresh != nil {
			rt.Refresh(r.Context())
		}
		return s.listPRs(r.Context())
	}))
	mux.HandleFunc("GET /api/v2/prs/involving", h(func(r *http.Request) (any, error) {
		items := github.FetchInvolving(r.URL.Query().Get("force") == "1")
		tracking, err := s.Tasks.TrackingTaskIDsByURL(r.Context())
		if err != nil {
			return nil, err
		}
		type item struct {
			github.InvolvingPR
			TrackingTaskID *int64 `json:"tracking_task_id"`
		}
		out := make([]item, len(items))
		for i, p := range items {
			out[i] = item{InvolvingPR: p}
			if id, ok := tracking[p.URL]; ok {
				out[i].TrackingTaskID = &id
			}
		}
		return api.Items(out), nil
	}))

	mux.HandleFunc("POST /api/v2/prs/act", h(func(r *http.Request) (any, error) {
		var in Input
		if err := api.ReadJSON(r, &in); err != nil {
			return nil, err
		}
		t, role, cwd, err := s.caller(r, in.Cwd)
		if err != nil {
			return nil, err
		}
		in.Cwd = cwd
		res, err := s.Perform(r.Context(), t, role, in)
		return res, AsAPI(err)
	}))

	mux.HandleFunc("POST /api/v2/prs/track", h(func(r *http.Request) (any, error) {
		var body struct {
			Cwd string `json:"cwd"`
			URL string `json:"url"`
		}
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		t, _, _, err := s.caller(r, body.Cwd)
		if err != nil {
			return nil, err
		}
		url := prattach.CanonicalURL(body.URL)
		if url == "" {
			return nil, api.Invalid("not a GitHub PR url (expected https://github.com/owner/repo/pull/123): "+body.URL, nil)
		}
		// attachPr, not trackPrToTask: a PR this task already OWNS gains no contradictory tracking row.
		if _, err := s.Tasks.AttachPR(r.Context(), t.ID, url, "tracked", nil); err != nil {
			return nil, err
		}
		return map[string]any{"tracked": true, "task_id": t.ID, "url": url}, nil
	}))

	mux.HandleFunc("POST /api/v2/prs/review", h(func(r *http.Request) (any, error) {
		var body struct {
			URL string `json:"url"`
		}
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		if rt.StartReview == nil {
			return nil, api.Invalid("could not create the review task", nil)
		}
		t, err := rt.StartReview(r.Context(), body.URL)
		if err != nil {
			return nil, api.Invalid(err.Error(), nil)
		}
		return s.Tasks.Present(r.Context(), t)
	}))

	mux.HandleFunc("POST /api/v2/prs/recheck", h(func(r *http.Request) (any, error) {
		var body struct {
			URL string `json:"url"`
		}
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		var id int64
		ok := false
		if rt.RecheckReview != nil {
			id, ok = rt.RecheckReview(r.Context(), body.URL)
		}
		if !ok {
			return nil, api.Invalid("no open review session on "+body.URL, nil)
		}
		t, err := s.Tasks.Get(r.Context(), id)
		if err != nil || t == nil {
			return nil, api.Invalid("no open review session on "+body.URL, nil)
		}
		return s.Tasks.Present(r.Context(), t)
	}))

	// DEPRECATED alias (queue_pr_comment): an MCP client fetches its tool list once per session, so
	// it keeps working, delegating to the `pr` tool.
	mux.HandleFunc("POST /api/v2/pr-comments/enqueue", h(func(r *http.Request) (any, error) {
		var body struct {
			Cwd     string  `json:"cwd"`
			PRURL   string  `json:"pr_url"`
			Body    *string `json:"body"`
			Path    string  `json:"path"`
			Line    *int64  `json:"line"`
			Side    string  `json:"side"`
			Action  string  `json:"action"`
			Approve bool    `json:"approve"`
		}
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		t, role, cwd, err := s.caller(r, body.Cwd)
		if err != nil {
			return nil, err
		}
		action := body.Action
		if action == "" {
			action = "comment"
			if body.Approve {
				action = "approve"
			}
		}
		res, err := s.Perform(r.Context(), t, role, Input{Action: action, Cwd: cwd, URL: body.PRURL, URLFieldName: "pr_url",
			Body: body.Body, Path: body.Path, Line: body.Line, Side: body.Side})
		if err != nil {
			return nil, AsAPI(err)
		}
		if res.Mode != "queued" || res.ID == nil {
			return nil, api.Invalid(fmt.Sprintf("\"%s\" no longer queues — call the `pr` tool instead: pr(action: \"%s\", …)", action, action), nil)
		}
		return map[string]any{"queued": true, "id": *res.ID}, nil
	}))

	mux.HandleFunc("POST /api/v2/tasks/{id}/pr-act", h(func(r *http.Request) (any, error) {
		t, err := outbound.RequireTask(r, s.Tasks)
		if err != nil {
			return nil, err
		}
		var in Input
		if err := api.ReadJSON(r, &in); err != nil {
			return nil, err
		}
		res, err := s.Perform(r.Context(), t, "user", in)
		if err != nil {
			return nil, AsAPI(err)
		}
		s.readyAfterLGTM(r.Context(), t, in, res.URL)
		if rt.TickPRs != nil {
			rt.TickPRs(r.Context())
		}
		if rt.NoteComment != nil && in.Action == "comment" && res.Mode == "done" && in.Body != nil {
			rt.NoteComment(r.Context(), t.ID, res.URL, *in.Body)
		}
		return res, nil
	}))

	mux.HandleFunc("GET /api/v2/tasks/{id}/pr-diff", h(func(r *http.Request) (any, error) {
		_, url, err := s.attachedPR(r, "this task has no pull request to diff")
		if err != nil {
			return nil, err
		}
		return prDiff(r.Context(), url)
	}))

	mux.HandleFunc("GET /api/v2/tasks/{id}/review-suggestions", h(func(r *http.Request) (any, error) {
		_, url, err := s.attachedPR(r, "this task has no pull request")
		if err != nil {
			return nil, err
		}
		return api.Items(rt.Reviewers.Suggest(r.Context(), url)), nil
	}))

	mux.HandleFunc("POST /api/v2/tasks/{id}/reviewers", h(func(r *http.Request) (any, error) {
		t, err := outbound.RequireTask(r, s.Tasks)
		if err != nil {
			return nil, err
		}
		var body struct {
			URL    string   `json:"url"`
			Logins []string `json:"logins"`
		}
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		mine, err := s.mine(r.Context(), t.ID)
		if err != nil {
			return nil, err
		}
		url := prattach.CanonicalURL(body.URL)
		if url == "" || !contains(mine, url) {
			return nil, api.Invalid(body.URL+" is not attached to this task", nil)
		}
		var logins []string
		for _, l := range body.Logins {
			if l = strings.TrimPrefix(api.JSTrim(l), "@"); l != "" && !contains(logins, l) {
				logins = append(logins, l)
			}
		}
		if len(logins) == 0 {
			return nil, api.Invalid("name at least one reviewer", nil)
		}
		if _, err := s.Perform(r.Context(), t, "user", Input{Action: "edit", URL: url, AddReviewer: logins}); err != nil {
			return nil, AsAPI(err)
		}
		rt.Reviewers.RecordTags(url, logins)
		tagged := []string{}
		if rt.CCReview != nil {
			matched := map[string]Suggestion{}
			for _, sg := range rt.Reviewers.Suggest(r.Context(), url) {
				if sg.SlackUserID != nil {
					matched[strings.ToLower(sg.Login)] = sg
				}
			}
			for _, l := range logins {
				who, ok := matched[strings.ToLower(l)]
				if !ok || !rt.CCReview(r.Context(), t.ID, url, *who.SlackUserID) {
					continue
				}
				name := l
				if who.SlackName != nil {
					name = *who.SlackName
				}
				tagged = append(tagged, name)
			}
		}
		msg := "Requested a review from " + strings.Join(logins, ", ")
		if len(tagged) > 0 {
			msg += ", and tagged " + strings.Join(tagged, ", ") + " in the Slack thread."
		} else {
			msg += "."
		}
		return map[string]any{"added": logins, "slack_tagged": tagged, "message": msg}, nil
	}))
}

// caller resolves the calling task and its role (run.role ?? latest run's role ?? ""), with cwd =
// body cwd ?? ?cwd=.
func (s *Service) caller(r *http.Request, bodyCwd string) (*tasks.Task, string, string, error) {
	cwd := bodyCwd
	if cwd == "" {
		cwd = r.URL.Query().Get("cwd")
	}
	t, run, err := outbound.ResolveCaller(r.Context(), r, s.Tasks, s.Runs, cwd)
	if err != nil {
		return nil, "", "", err
	}
	if t == nil {
		return nil, "", "", outbound.ErrNoCaller
	}
	if run != nil && run.Role != nil {
		return t, *run.Role, cwd, nil
	}
	latest, err := s.Runs.Latest(t.ID)
	if err != nil {
		return nil, "", "", err
	}
	if latest != nil && latest.Role != nil {
		return t, *latest.Role, cwd, nil
	}
	return t, "", cwd, nil
}

func (s *Service) listPRs(ctx context.Context) (any, error) {
	owned, err := s.Tasks.ListAllPRs(ctx)
	if err != nil {
		return nil, err
	}
	tracked, err := s.Tasks.ListAllTrackingPRs(ctx)
	if err != nil {
		return nil, err
	}
	a, err := s.Tasks.PresentPRs(ctx, owned, false)
	if err != nil {
		return nil, err
	}
	// A workflow-posted ask stores no link: find its thread in the feed, as the task's CI panel does.
	for i := range a {
		ask := &a[i].AskReview
		if !ask.Posted || ask.SlackURL != nil || s.ReviewThread == nil {
			continue
		}
		if href, channel, ok := s.ReviewThread(ctx, a[i].URL); ok {
			if href != "" {
				ask.SlackURL = &href
			}
			if ask.Channel == nil && channel != "" {
				ch := "#" + channel
				ask.Channel = &ch
			}
		}
	}
	b, err := s.Tasks.PresentPRs(ctx, tracked, true)
	if err != nil {
		return nil, err
	}
	return api.Items(append(a, b...)), nil
}

// mine is every PR the task owns or tracks, canonicalised.
func (s *Service) mine(ctx context.Context, taskID int64) ([]string, error) {
	owned, err := s.Tasks.TaskPRs(ctx, taskID)
	if err != nil {
		return nil, err
	}
	tracked, err := s.Tasks.TrackedPRs(ctx, taskID)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, p := range append(owned, tracked...) {
		out = append(out, canonical(p.URL))
	}
	return out, nil
}

// attachedPR is the `?url=` a task route reads, which must be one the task owns or tracks — the same
// rule the `pr` tool enforces, so these routes cannot read an arbitrary private repo through the
// board's gh credentials. No url: the first.
func (s *Service) attachedPR(r *http.Request, none string) (*tasks.Task, string, error) {
	t, err := outbound.RequireTask(r, s.Tasks)
	if err != nil {
		return nil, "", err
	}
	mine, err := s.mine(r.Context(), t.ID)
	if err != nil {
		return nil, "", err
	}
	url := ""
	if asked := r.URL.Query().Get("url"); asked != "" {
		url = prattach.CanonicalURL(asked)
	} else if len(mine) > 0 {
		url = mine[0]
	}
	if url == "" {
		return nil, "", api.Invalid(none, nil)
	}
	if !contains(mine, url) {
		return nil, "", api.Invalid(url+" is not attached to this task", nil)
	}
	return t, url, nil
}

// readyAfterLGTM: the user's own LGTM comment takes an OWNED draft PR out of draft in the same click
// (a draft is offered to nobody). Only the self-review words, only this route, only an owned draft;
// best-effort.
func (s *Service) readyAfterLGTM(ctx context.Context, t *tasks.Task, in Input, url string) {
	if in.Action != "comment" || url == "" || in.Body == nil || *in.Body == "" {
		return
	}
	var words []string
	if s.Settings != nil {
		if arr, ok := s.Settings().Lookup("slack", "self_review_words").([]any); ok {
			for _, w := range arr {
				if str, ok := w.(string); ok {
					words = append(words, str)
				}
			}
		}
	}
	re := github.SelfReviewRegex(words)
	if re == nil || !re.MatchString(*in.Body) {
		return
	}
	if owns, err := s.Tasks.OwnsDraftPR(ctx, t.ID, url); err != nil || !owns {
		return
	}
	_, _ = s.Perform(ctx, t, "user", Input{Action: "ready", URL: url})
}

// maxPatch cuts the diff: the client builds rows over the whole thing, and a vendored lockfile is
// tens of thousands of rows nobody reads.
const maxPatch = 400_000

var tooLarge = regexp.MustCompile(`(?i)406|exceeded the maximum number of lines|too_large`)

// prDiff is the PR's own diff (`gh pr diff`), falling back to the files API past GitHub's 20 000-line
// .diff limit (HTTP 406), headers reassembled so it parses as any other patch.
func prDiff(ctx context.Context, url string) (any, error) {
	owner := github.OwnerFromURL(url)
	tok := github.TokenForOwner(owner)
	out, err := github.Run(ctx, github.Opts{Token: tok, Timeout: 60 * time.Second, MaxOut: 8 << 20}, "pr", "diff", url)
	if err != nil {
		msg := err.Error()
		fallback, ok := "", false
		if tooLarge.MatchString(msg) {
			fallback, ok = patchFromFiles(ctx, url, tok)
		}
		if !ok {
			return nil, api.Invalid("gh pr diff failed: "+github.Clip(msg, 400), nil)
		}
		out = fallback
	}
	truncated := github.JSLen(out) > maxPatch
	if truncated {
		out = github.Clip(out, maxPatch)
	}
	return map[string]any{"url": url, "diff": out, "truncated": truncated}, nil
}
