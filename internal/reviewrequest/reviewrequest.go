// Package reviewrequest is "Ask for review" in Slack (lib/review_request.ts, lib/review_cc.ts):
// POST /api/v2/tasks/{id}/review-request and its /cc. Only a PR already tracked on the task is
// accepted, so neither route is a generic "post anything to Slack" surface.
//
// The first ask is a top-level post in the PR repo's channel plus a PR comment linking back; every
// later ask is a threaded reply broadcast to the channel. A channel whose review request is a Workflow
// Builder form takes a webhook trigger instead (no thread to reply into).
package reviewrequest

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/github"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/slack"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// Service is the two review writes.
type Service struct {
	Tasks *tasks.Service
	Slack *slack.Service
	// PRTitle is `gh pr view <url> --json title` ("" on any failure); Comment is `gh pr comment <url>
	// --body <body>`. nil: the gh CLI.
	PRTitle func(ctx context.Context, url string) string
	Comment func(ctx context.Context, url, body string) error
	// Ready is pract's `ready` as the user — what takes an OWNED draft out of draft once the ask has
	// gone out. nil skips the flip.
	Ready func(ctx context.Context, t *tasks.Task, url string)
}

// Answer is what a post answers with (slackPostSchema).
type Answer struct {
	Channel   *string `json:"channel"`
	TS        *string `json:"ts"`
	Permalink *string `json:"permalink"`
}

// failure carries askReview's status vocabulary: 400 (the caller can fix it), 404, 502 (Slack refused).
type failure struct {
	status int
	msg    string
}

func (f *failure) Error() string { return f.msg }

func bad(msg string) error { return &failure{http.StatusBadRequest, msg} }

// v2 is delegateSlackPost: 404 → not_found `task <id>`, 400 → invalid_request, anything else →
// internal (v2 has no 502: the request was fine, the server could not complete it).
func v2(taskID int64, err error) error {
	var f *failure
	if !errors.As(err, &f) {
		return err
	}
	switch f.status {
	case http.StatusNotFound:
		return api.NotFound("task " + itoa(taskID))
	case http.StatusBadRequest:
		return api.Invalid(f.msg, nil)
	}
	return &api.Error{Code: api.CodeInternal, Message: f.msg}
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func (s *Service) settings() settings.Settings { return s.Slack.Client.Settings() }

func (s *Service) prTitle(ctx context.Context, url string) string {
	if s.PRTitle != nil {
		return s.PRTitle(ctx, url)
	}
	out, err := github.Run(ctx, ghOpts(url, 8*time.Second), "pr", "view", url, "--json", "title")
	if err != nil {
		return ""
	}
	var j struct {
		Title string `json:"title"`
	}
	_ = json.Unmarshal([]byte(out), &j)
	return j.Title
}

func (s *Service) comment(ctx context.Context, url, body string) error {
	if s.Comment != nil {
		return s.Comment(ctx, url, body)
	}
	_, err := github.Run(ctx, ghOpts(url, 10*time.Second), "pr", "comment", url, "--body", body)
	return err
}

// ghOpts runs gh as the account that owns the PR's org, like every other gh call in the host — bare
// `gh` is whichever account is active, which may not see the repo (title "", no comment).
func ghOpts(url string, timeout time.Duration) github.Opts {
	return github.Opts{Token: github.TokenForOwner(github.OwnerFromURL(url)), Timeout: timeout}
}

// prRepo is the repo segment of a github.com PR url (`…/acme/infra/pull/123` → "infra"); "" otherwise.
func prRepo(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || !strings.HasSuffix(u.Hostname(), "github.com") {
		return ""
	}
	var parts []string
	for _, p := range strings.Split(u.Path, "/") {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if len(parts) < 4 || parts[2] != "pull" {
		return ""
	}
	return parts[1]
}

// tracked loads the task and refuses a PR it neither owns nor tracks.
func (s *Service) tracked(ctx context.Context, taskID int64, url string) (*tasks.Task, error) {
	t, err := s.Tasks.Get(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return nil, &failure{http.StatusNotFound, "task not found"}
	}
	// Owned (task_pr) or tracked (task_tracking_pr — a review task's PR): both are the task's.
	prs, err := s.Tasks.TaskPRs(ctx, taskID)
	if err != nil {
		return nil, err
	}
	watched, err := s.Tasks.TrackedPRs(ctx, taskID)
	if err != nil {
		return nil, err
	}
	for _, p := range append(prs, watched...) {
		if p.URL == url {
			return t, nil
		}
	}
	return nil, bad("pr not tracked for this task")
}

// commentOnPr leaves the "review was requested here" PR comment — FIRST ask only, only with a
// template; a failure never fails the ask.
func (s *Service) commentOnPr(ctx context.Context, url, prTitle, repo, jiraKey, channel string, permalink *string) {
	tmpl, _ := s.settings().Lookup("slack", "ask_review_comment_template").(string)
	if api.JSTrim(tmpl) == "" {
		return
	}
	body := "<!-- stackboard:ask-review -->\n" + slack.RenderAskReviewComment(tmpl, url, prTitle, repo, jiraKey, channel, permalink)
	_ = s.comment(ctx, url, body)
}

// readyForReview takes an OWNED draft out of draft: a draft is offered to nobody, so asking for review
// is the moment it stops being one (pract's readyAfterLGTM, the same rule). Best-effort, and only once
// the ask is posted — a PR nothing was said about stays a draft.
func (s *Service) readyForReview(ctx context.Context, t *tasks.Task, url string) {
	if s.Ready == nil {
		return
	}
	if draft, err := s.Tasks.OwnsDraftPR(ctx, t.ID, url); err != nil || !draft {
		return
	}
	s.Ready(ctx, t, url)
}

// Ask is askReview.
func (s *Service) Ask(ctx context.Context, taskID int64, rawURL, channelOverride string) (Answer, error) {
	url := api.JSTrim(rawURL)
	if url == "" {
		return Answer{}, bad("url required")
	}
	t, err := s.tracked(ctx, taskID, url)
	if err != nil {
		return Answer{}, err
	}
	// The PR's OWN repo picks the channel (a task can span repos), else the primary workspace's.
	repo := prRepo(url)
	if repo == "" && len(t.Workspaces) > 0 {
		repo = t.Workspaces[0].RepoName
		for _, w := range t.Workspaces {
			if w.IsPrimary {
				repo = w.RepoName
				break
			}
		}
	}
	channel := api.JSTrim(channelOverride)
	if channel == "" {
		channel = s.Slack.Client.ChannelForRepo(repo)
	}
	if channel == "" {
		return Answer{}, bad("no slack channel configured (set default_channel or a repo override)")
	}
	display := channel
	if !strings.HasPrefix(display, "#") {
		display = "#" + display
	}
	if strings.HasPrefix(display, "#@") {
		display = display[1:] // a user DM stays @user
	}
	existing, _ := s.Tasks.GetAskReview(ctx, url)
	asked := existing != nil && existing.At != nil
	canThread := existing != nil && deref(existing.TS) != "" && deref(existing.ChannelID) != ""
	v := slack.ViewOf(s.settings())

	if wf := WorkflowFor(v.ReviewWorkflows, channel); wf != nil {
		title := s.prTitle(ctx, url)
		host, _ := s.settings().Lookup("jira", "host").(string)
		host = strings.TrimSuffix(host, "/")
		link := ""
		if t.JiraKey != "" && !strings.HasPrefix(t.JiraKey, "SB-") && host != "" {
			link = host + "/browse/" + t.JiraKey
		}
		payload, err := WorkflowPayload(wf.Body, Values{PRLink: url, PRTitle: title, Repo: repo, JiraKey: t.JiraKey, JiraLink: link})
		if err != nil {
			return Answer{}, bad(err.Error())
		}
		if err := s.Slack.Client.TriggerWorkflow(ctx, api.JSTrim(wf.URL), payload); err != nil {
			return Answer{}, &failure{http.StatusBadGateway, err.Error()}
		}
		// Stamp the ask ("Ask again"); an older thread's ts and link are kept, never wiped.
		keep := tasks.AskReview{Channel: &display}
		if existing != nil {
			keep.SlackURL, keep.TS, keep.ChannelID = existing.SlackURL, existing.TS, existing.ChannelID
		}
		if err := s.Tasks.RecordAskReview(ctx, url, keep); err != nil {
			return Answer{}, err
		}
		s.readyForReview(ctx, t, url)
		if !asked {
			s.commentOnPr(ctx, url, title, repo, t.JiraKey, display, nil)
		}
		return Answer{Channel: &display}, nil
	}

	tmpl := v.MessageTemplate
	if asked {
		tmpl = v.ReaskMessageTemplate
	}
	if api.JSTrim(tmpl) == "" {
		if asked {
			return Answer{}, bad("re-ask message template is empty — nothing posted")
		}
		return Answer{}, bad("review message template is empty — nothing posted")
	}
	title := s.prTitle(ctx, url)
	text := slack.RenderMessage(tmpl, url, title, repo, t.JiraKey)
	target, threadTS := channel, ""
	if canThread {
		target, threadTS = *existing.ChannelID, *existing.TS
	}
	res := s.Slack.Client.PostMessage(ctx, target, text, threadTS, canThread)
	if !res.OK {
		return Answer{}, &failure{http.StatusBadGateway, res.Error}
	}
	rec := tasks.AskReview{SlackURL: res.Permalink, Channel: &display, TS: &res.TS, ChannelID: &res.Channel}
	if res.Permalink == nil && existing != nil {
		rec.SlackURL = existing.SlackURL
	}
	if canThread {
		rec.TS, rec.ChannelID = existing.TS, existing.ChannelID
	}
	if err := s.Tasks.RecordAskReview(ctx, url, rec); err != nil {
		return Answer{}, err
	}
	s.readyForReview(ctx, t, url)
	var name *string
	if strings.HasPrefix(display, "#") {
		name = strPtr(display[1:])
	}
	id, key := t.ID, t.JiraKey
	ts := res.TS
	s.Slack.RecordSent(ctx, slack.Record{TaskID: &id, TaskKey: &key, Channel: res.Channel, ChannelName: name, Text: text,
		ThreadTS: strPtr(threadTS), TS: &ts, Permalink: res.Permalink})
	if !asked {
		s.commentOnPr(ctx, url, title, repo, t.JiraKey, display, res.Permalink)
	}
	// slack:// so "See review" opens the desktop app; the stored link and the PR comment stay https.
	link := slack.AppLink(deref(res.Permalink), s.Slack.Client.TeamID(ctx))
	out := Answer{Channel: &res.Channel, TS: &ts, Permalink: res.Permalink}
	if link != "" {
		out.Permalink = &link
	}
	return out, nil
}

var slackUser = regexp.MustCompile(`^[UW][A-Z0-9]+$`)

// CC is ccReview: `cc: <@user>` as a threaded reply broadcast back to the channel of this PR's
// existing review thread (asked for review first, or there is no thread to reply into).
func (s *Service) CC(ctx context.Context, taskID int64, rawURL, rawUser string) (Answer, error) {
	url, user := api.JSTrim(rawURL), api.JSTrim(rawUser)
	if url == "" {
		return Answer{}, bad("url required")
	}
	if user == "" {
		return Answer{}, bad("userId required")
	}
	if !slackUser.MatchString(user) { // anything else could inject mention markup
		return Answer{}, bad("bad user id")
	}
	t, err := s.tracked(ctx, taskID, url)
	if err != nil {
		return Answer{}, err
	}
	existing, _ := s.Tasks.GetAskReview(ctx, url)
	if existing == nil || deref(existing.TS) == "" || deref(existing.ChannelID) == "" {
		return Answer{}, bad("no review thread yet — ask for review first")
	}
	text := "cc: <@" + user + ">"
	res := s.Slack.Client.PostMessage(ctx, *existing.ChannelID, text, *existing.TS, true)
	if !res.OK {
		return Answer{}, &failure{http.StatusBadGateway, res.Error}
	}
	var name *string
	if existing.Channel != nil {
		n := *existing.Channel
		if strings.HasPrefix(n, "#") || strings.HasPrefix(n, "@") {
			n = n[1:]
		}
		name = &n
	}
	id, key := t.ID, t.JiraKey
	ts := res.TS
	s.Slack.RecordSent(ctx, slack.Record{TaskID: &id, TaskKey: &key, Channel: *existing.ChannelID, ChannelName: name, Text: text,
		ThreadTS: existing.TS, TS: &ts, Permalink: res.Permalink})
	out := Answer{Permalink: res.Permalink}
	if link := slack.AppLink(deref(res.Permalink), s.Slack.Client.TeamID(ctx)); link != "" {
		out.Permalink = &link
	}
	return out, nil
}

// CCPosted is CC for pract's reviewers route: whether the cc went out.
func (s *Service) CCPosted(ctx context.Context, taskID int64, url, userID string) bool {
	_, err := s.CC(ctx, taskID, url, userID)
	return err == nil
}

// Register mounts the two routes.
func Register(mux *http.ServeMux, s *Service) {
	mux.HandleFunc("POST /api/v2/tasks/{id}/review-request", api.Handle(func(r *http.Request) (any, error) {
		var body struct {
			URL     string `json:"url"`
			Channel string `json:"channel"`
		}
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		id, err := tasks.TaskIDFrom(r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		a, err := s.Ask(context.WithoutCancel(r.Context()), id, body.URL, body.Channel)
		if err != nil {
			return nil, v2(id, err)
		}
		return a, nil
	}))
	mux.HandleFunc("POST /api/v2/tasks/{id}/review-request/cc", api.Handle(func(r *http.Request) (any, error) {
		var body struct {
			URL    string `json:"url"`
			UserID string `json:"user_id"`
		}
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		if !slackUser.MatchString(body.UserID) {
			return nil, api.Invalid("not a Slack user id: "+body.UserID, nil)
		}
		id, err := tasks.TaskIDFrom(r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		a, err := s.CC(context.WithoutCancel(r.Context()), id, body.URL, body.UserID)
		if err != nil {
			return nil, v2(id, err)
		}
		return Answer{Permalink: a.Permalink}, nil
	}))
}
