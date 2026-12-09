// Package pract is `pr` — the one door an agent has to a pull request (lib/pr_act.ts). Every action in
// internal/prclassify lands here, whichever way it was spelled (the `pr` MCP tool, its deprecated
// aliases, the task page), and this decides only HOW it happens:
//
//   - "queue":  a pr_comment row for the user to approve (internal/prcomments);
//   - "direct": the host runs gh right now and answers with the result.
//
// Both halves attach the PR to the calling task as a PRECONDITION, never an observation: a queued row
// attaches before it is written, a direct action attaches in the same request that runs gh, and a
// create whose output carries no PR url is an ERROR (never a success the board has no record of).
package pract

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/git"
	"github.com/Ppvnx/StackBoard_Server/internal/github"
	"github.com/Ppvnx/StackBoard_Server/internal/orchestrator"
	"github.com/Ppvnx/StackBoard_Server/internal/prattach"
	"github.com/Ppvnx/StackBoard_Server/internal/prclassify"
	"github.com/Ppvnx/StackBoard_Server/internal/prcomments"
	"github.com/Ppvnx/StackBoard_Server/internal/repos"
	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// ghTimeout bounds one gh call: `gh pr merge` on a busy repo and `gh pr create` pushing a large branch
// are the slow ones.
const ghTimeout = 60 * time.Second

// Error is a refusal (PrActError): its message goes back to the agent verbatim as a 400.
type Error struct{ Msg string }

func (e *Error) Error() string { return e.Msg }

func refuse(format string, a ...any) *Error { return &Error{fmt.Sprintf(format, a...)} }

// Input is prActRequestSchema plus the legacy alias's field name. Body is a pointer because an edit
// sets the description on presence alone (an empty string clears it).
type Input struct {
	Action      string   `json:"action"`
	URL         string   `json:"url"`
	Body        *string  `json:"body"`
	Title       string   `json:"title"`
	Base        string   `json:"base"`
	Head        string   `json:"head"`
	Draft       bool     `json:"draft"`
	Path        string   `json:"path"`
	Line        *int64   `json:"line"`
	Side        string   `json:"side"`
	Method      string   `json:"method"`
	Thread      string   `json:"thread"`
	AddLabel    string   `json:"add_label"`
	AddReviewer []string `json:"add_reviewer"`
	Cwd         string   `json:"cwd"`
	Repo        string   `json:"repo"`
	// URLFieldName is what an error calls the url field (the queue_pr_comment alias spells it pr_url).
	URLFieldName string `json:"-"`
}

func (in Input) body() string {
	if in.Body == nil {
		return ""
	}
	return *in.Body
}

// Result is prActResultSchema.
type Result struct {
	Mode    string `json:"mode"` // queued | done
	ID      *int64 `json:"id,omitempty"`
	URL     string `json:"url,omitempty"`
	Message string `json:"message"`
}

// Hooks are the side effects owned elsewhere; each is nil-safe.
type Hooks struct {
	// LaunchReviewer is the orchestrator's reviewer trigger for a child card whose PR now exists
	// (self-guards to a no-op for any other task).
	LaunchReviewer func(taskID int64)
	// SettleApproved is settleApprovedPr after the user's own direct approve.
	SettleApproved func(url string)
	// NoteMergedHere suppresses the poller's duplicate "PR Merged" bell after a direct merge.
	NoteMergedHere func(url string)
}

// Service performs PR actions.
type Service struct {
	Tasks    *tasks.Service
	Runs     *runs.Store
	Repos    *repos.Store
	Queue    *prcomments.Queue
	Settings func() settings.Settings
	Hooks    Hooks
	// ReviewThread finds a workflow-posted ask in the Slack feed (github.CI.ReviewThread). nil: none.
	ReviewThread func(ctx context.Context, prURL string) (href, channel string, ok bool)
}

func strp(s string) *string { return &s }

// attach is attachPr (the single writer of task_pr / task_tracking_pr).
func (s *Service) attach(ctx context.Context, taskID int64, url, intent, role string) (bool, error) {
	var r *string
	if role != "" {
		r = &role
	}
	return s.Tasks.AttachPR(ctx, taskID, url, intent, r)
}

func canonical(u string) string {
	if c := prattach.CanonicalURL(u); c != "" {
		return c
	}
	return u
}

// resolveTarget is the PR an action targets. A named url must canonicalise; if the task TRACKS
// anything, a url it neither tracks nor owns is refused (a reviewer redirected onto a stranger's PR)
// unless the action is `track`. A task that only OWNS PRs may name an unrelated one. No url: the newest
// owned, else the newest tracked, else an error naming the field.
func (s *Service) resolveTarget(ctx context.Context, t *tasks.Task, in Input) (string, error) {
	trackedRows, err := s.Tasks.TrackedPRs(ctx, t.ID) // newest first
	if err != nil {
		return "", err
	}
	ownedRows, err := s.Tasks.TaskPRs(ctx, t.ID) // oldest first
	if err != nil {
		return "", err
	}
	var tracked, owned []string
	for _, p := range trackedRows {
		tracked = append(tracked, canonical(p.URL))
	}
	for _, p := range ownedRows {
		owned = append(owned, canonical(p.URL))
	}
	field := in.URLFieldName
	if field == "" {
		field = "url"
	}
	if api.JSTrim(in.URL) != "" {
		named := prattach.CanonicalURL(in.URL)
		if named == "" {
			return "", refuse("%s isn't a GitHub PR url (expected https://github.com/owner/repo/pull/123): %s", field, in.URL)
		}
		known := contains(tracked, named) || contains(owned, named)
		if !known && in.Action != "track" && len(tracked) > 0 {
			return "", refuse("this task reviews %s — it can't target another PR. "+
				`Use action: "track" first if this PR genuinely belongs to this work.`, tracked[0])
		}
		return named, nil
	}
	if len(owned) > 0 {
		return owned[len(owned)-1], nil
	}
	if len(tracked) > 0 {
		return tracked[0], nil
	}
	return "", refuse("this task tracks no PR — pass %s (the PR's GitHub url, https://github.com/owner/repo/pull/123).", field)
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

type place struct {
	repo repos.Repo
	dir  string
}

// createDir is where `gh pr create` runs. A task spans N repos and the agent's cwd is only the
// primary worktree (the MCP server's cwd never moves), so: `repo` names one of the task's repos
// (name case-insensitive, path, or checkout dir); failing that, a `head` exactly ONE checkout has as a
// branch; failing that, cwd.
func (s *Service) createDir(t *tasks.Task, in Input) (string, *repos.Repo, error) {
	var places []place
	for _, w := range t.Workspaces {
		r, err := s.Repos.Row(w.RepoID)
		if err != nil || r == nil {
			continue
		}
		dir := r.Path
		if w.UseWorktree && w.WorktreePath != nil && *w.WorktreePath != "" {
			dir = *w.WorktreePath
		}
		if dir != "" {
			places = append(places, place{*r, dir})
		}
	}
	if want := api.JSTrim(in.Repo); want != "" {
		for _, p := range places {
			if strings.EqualFold(p.repo.Name, want) || p.repo.Path == want || p.dir == want {
				r := p.repo
				return p.dir, &r, nil
			}
		}
		names := "it has none"
		if len(places) > 0 {
			var n []string
			for _, p := range places {
				n = append(n, p.repo.Name)
			}
			names = strings.Join(n, ", ")
		}
		return "", nil, refuse(`"%s" isn't one of this task's repos — %s`, want, names)
	}
	if head := api.JSTrim(in.Head); head != "" {
		var has []place
		for _, p := range places {
			if contains(git.ListBranches(p.dir, p.repo.Host()), head) {
				has = append(has, p)
			}
		}
		if len(has) == 1 {
			r := has[0].repo
			return has[0].dir, &r, nil
		}
	}
	cwd := api.JSTrim(in.Cwd)
	if cwd == "" {
		return "", nil, refuse("create needs `cwd` — the repo directory to open the PR from")
	}
	for _, p := range places {
		if p.dir == cwd {
			r := p.repo
			return cwd, &r, nil
		}
	}
	return cwd, nil, nil
}

var createdURL = regexp.MustCompile(`https?://github\.com/\S+/pull/\d+`)

// create is `gh pr create` in the checkout createDir picks, attached before answering. A NEW PR also
// gets its epic's label, is retargeted onto the epic integration branch, and triggers the
// orchestrator's reviewer — the one-shot side effects that used to ride a fire-and-forget hook.
func (s *Service) create(ctx context.Context, t *tasks.Task, role string, in Input) (Result, error) {
	cwd, repo, err := s.createDir(t, in)
	if err != nil {
		return Result{}, err
	}
	title := api.JSTrim(in.Title)
	if title == "" {
		return Result{}, refuse("create needs a `title`")
	}
	args := []string{"pr", "create", "--title", title, "--body", in.body()}
	if b := api.JSTrim(in.Base); b != "" {
		args = append(args, "--base", b)
	}
	if h := api.JSTrim(in.Head); h != "" {
		args = append(args, "--head", h)
	}
	if in.Draft {
		args = append(args, "--draft")
	}
	owner := ""
	if repo != nil && repo.RemoteURL != nil {
		owner, _, _ = strings.Cut(repos.OwnerRepoFromRemote(*repo.RemoteURL), "/")
	}
	out, err := github.Run(ctx, github.Opts{Dir: cwd, Token: github.TokenForOwner(owner), Timeout: ghTimeout, MaxOut: 4 << 20}, args...)
	if err != nil {
		hint := ""
		var names []string
		for _, w := range t.Workspaces {
			if w.RepoName != "" {
				names = append(names, w.RepoName)
			}
		}
		if len(names) > 1 {
			hint = fmt.Sprintf(" — this ran in %s; the task spans %s, and `repo` picks which one.", cwd, strings.Join(names, ", "))
		}
		return Result{}, refuse("gh pr create failed: %s%s", github.Clip(err.Error(), 600), hint)
	}
	url := prattach.CanonicalURL(createdURL.FindString(out))
	if url == "" {
		return Result{}, refuse("gh pr create printed no PR url, so nothing could be attached to this task. Output: %s", github.Clip(out, 400))
	}
	isNew, err := s.attach(ctx, t.ID, url, prclassify.Attach("create"), role)
	if err != nil {
		return Result{}, err
	}
	if isNew {
		if label, _ := s.Tasks.EpicLabelFor(ctx, t.JiraParentKey); label != "" {
			go github.ApplyLabel(url, label)
		}
		if branch, _ := s.Tasks.IntegrationBranchFor(ctx, t.JiraParentKey); branch != "" {
			target := repo
			if target == nil {
				if ws := primary(t); ws != nil {
					target, _ = s.Repos.Row(ws.RepoID)
				}
			}
			if target != nil {
				go orchestrator.RetargetChildPR(url, target.Path, branch, target.DefaultBase)
			}
		}
		if s.Hooks.LaunchReviewer != nil {
			s.Hooks.LaunchReviewer(t.ID)
		}
	}
	return Result{Mode: "done", URL: url, Message: "Opened " + url + " — attached to this task as an owned PR."}, nil
}

func primary(t *tasks.Task) *tasks.Workspace {
	for i := range t.Workspaces {
		if t.Workspaces[i].IsPrimary {
			return &t.Workspaces[i]
		}
	}
	if len(t.Workspaces) > 0 {
		return &t.Workspaces[0]
	}
	return nil
}

func reviewers(in []string) []string {
	var out []string
	for _, r := range in {
		if r = strings.TrimPrefix(api.JSTrim(r), "@"); r != "" {
			out = append(out, r)
		}
	}
	return out
}

// editPayload is the JSON a queued `edit` row stores — the same fields directArgs turns into flags,
// in JSON.stringify's key order and without HTML escaping.
func editPayload(in Input) string {
	f := prcomments.EditFields{Title: api.JSTrim(in.Title), Body: in.Body, Base: api.JSTrim(in.Base),
		AddLabel: api.JSTrim(in.AddLabel), AddReviewer: reviewers(in.AddReviewer)}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(f)
	return strings.TrimSuffix(b.String(), "\n")
}

// directArgs is the gh argv for a direct action on an existing PR. Every action Policy can answer
// "direct" for has a case (create/track/threads are answered before this; reply/resolve address a
// THREAD and only ever go out through the queue's sender).
func directArgs(action, url string, in Input) ([]string, error) {
	body := api.JSTrim(in.body())
	switch action {
	case "comment":
		if body == "" {
			return nil, refuse("a comment needs a body")
		}
		if api.JSTrim(in.Path) != "" {
			return nil, refuse("an inline comment (path + line) goes through the review queue, not a direct post")
		}
		return []string{"pr", "comment", url, "--body", body}, nil
	case "approve":
		a := []string{"pr", "review", url, "--approve"}
		if body != "" {
			a = append(a, "--body", body)
		}
		return a, nil
	case "request_changes":
		if body == "" {
			return nil, refuse("requesting changes needs a body saying what to change")
		}
		return []string{"pr", "review", url, "--request-changes", "--body", body}, nil
	case "edit":
		a := []string{"pr", "edit", url}
		if v := api.JSTrim(in.Title); v != "" {
			a = append(a, "--title", v)
		}
		if in.Body != nil {
			a = append(a, "--body", *in.Body)
		}
		if v := api.JSTrim(in.Base); v != "" {
			a = append(a, "--base", v)
		}
		if v := api.JSTrim(in.AddLabel); v != "" {
			a = append(a, "--add-label", v)
		}
		if r := reviewers(in.AddReviewer); len(r) > 0 {
			a = append(a, "--add-reviewer", strings.Join(r, ","))
		}
		if len(a) == 3 {
			return nil, refuse("edit needs at least one of: title, body, base, add_label, add_reviewer")
		}
		return a, nil
	case "ready":
		return []string{"pr", "ready", url}, nil
	case "draft":
		return []string{"pr", "ready", url, "--undo"}, nil
	case "reopen":
		return []string{"pr", "reopen", url}, nil
	case "merge":
		m := in.Method
		if m == "" {
			m = "squash"
		}
		return []string{"pr", "merge", url, "--" + m}, nil
	case "close":
		return []string{"pr", "close", url}, nil
	}
	return nil, refuse(`"%s" has no direct form`, action)
}

func spaced(action string) string { return strings.Replace(action, "_", " ", 1) }

const reviewQueueTail = "check_outbound_status says whether it was approved, cancelled or failed."

// Perform is performPrAction — the ONE implementation; role is the CALLING run's stamped role ("" for
// none, "user" for the human's own click), never anything the agent passes.
func (s *Service) Perform(ctx context.Context, t *tasks.Task, role string, in Input) (Result, error) {
	action := in.Action
	if !prclassify.Known(action) {
		return Result{}, refuse(`unknown action "%s" — one of: %s`, action, strings.Join(prclassify.Actions, ", "))
	}
	policy := prclassify.Policy(action, role)
	if policy == "deny" {
		return Result{}, &Error{prclassify.PolicyDenyReason(action, role)}
	}
	if action == "create" {
		return s.create(ctx, t, role, in)
	}
	url, err := s.resolveTarget(ctx, t, in)
	if err != nil {
		return Result{}, err
	}
	intent := prclassify.Attach(action)

	// A read attaches nothing — a listing is not a claim on the PR.
	if action == "threads" {
		threads, err := fetchThreads(ctx, url)
		if err != nil {
			return Result{}, err
		}
		return Result{Mode: "done", URL: url, Message: threadsMessage(url, threads)}, nil
	}
	if action == "track" {
		added, err := s.attach(ctx, t.ID, url, intent, role)
		if err != nil {
			return Result{}, err
		}
		msg := url + " is already attached to this task."
		if added {
			msg = "Tracking " + url + " on this task."
		}
		return Result{Mode: "done", URL: url, Message: msg}, nil
	}

	if policy == "queue" {
		// Attach FIRST: a queued action the user never approves still leaves the PR on the task.
		if _, err := s.attach(ctx, t.ID, url, intent, role); err != nil {
			return Result{}, err
		}
		return s.enqueue(ctx, t, url, in)
	}

	args, err := directArgs(action, url, in)
	if err != nil {
		return Result{}, err
	}
	owner, _, _ := strings.Cut(github.RepoFromPR(url), "/")
	if _, err := github.Run(ctx, github.Opts{Token: github.TokenForOwner(owner), Timeout: ghTimeout, MaxOut: 4 << 20}, args...); err != nil {
		return Result{}, refuse("gh %s failed: %s", strings.Join(args[:2], " "), github.Clip(err.Error(), 600))
	}
	if _, err := s.attach(ctx, t.ID, url, intent, role); err != nil {
		return Result{}, err
	}
	if action == "approve" && s.Hooks.SettleApproved != nil {
		s.Hooks.SettleApproved(url)
	}
	if action == "merge" && s.Hooks.NoteMergedHere != nil {
		s.Hooks.NoteMergedHere(url)
	}
	return Result{Mode: "done", URL: url, Message: "Done — " + spaced(action) + " on " + url + "."}, nil
}

func (s *Service) enqueue(ctx context.Context, t *tasks.Task, url string, in Input) (Result, error) {
	action := in.Action
	key := strp(t.JiraKey)
	if action == "reply" || action == "resolve" {
		// The anchor and the quote come off the thread itself — nothing the agent passes shapes the row.
		th, err := resolveThread(ctx, url, in, action)
		if err != nil {
			return Result{}, err
		}
		row := prcomments.EnqueueInput{TaskID: &t.ID, TaskKey: key, PRURL: url, Path: th.Path, Line: th.Line, Action: action}
		anchored := th.Path != nil && *th.Path != ""
		if anchored {
			row.Side = strp("RIGHT")
		}
		if th.Body != "" {
			q := th.Body
			if th.Author != nil && *th.Author != "" {
				q = "@" + *th.Author + ": " + th.Body
			}
			row.Quote = &q
		}
		where := "the top-level thread"
		if anchored {
			where = *th.Path
			if th.Line != nil && *th.Line != 0 {
				where += fmt.Sprintf(":%d", *th.Line)
			}
		}
		if action == "reply" {
			text := api.JSTrim(in.body())
			if e := prcomments.ShapeError("reply", nil, text); e != "" {
				return Result{}, &Error{e}
			}
			row.Body, row.ThreadID = text, &th.ID
			id, _, err := s.Queue.Enqueue(row)
			if err != nil {
				return Result{}, err
			}
			return Result{Mode: "queued", ID: &id, URL: url, Message: fmt.Sprintf("Queued a reply (id %d) in the thread at %s on %s — it lands in that thread, "+
				"under the comment it answers, once the user approves it in StackBoard's review queue. "+reviewQueueTail, id, where, url)}, nil
		}
		row.Body = th.ID
		id, _, err := s.Queue.Enqueue(row)
		if err != nil {
			return Result{}, err
		}
		return Result{Mode: "queued", ID: &id, URL: url, Message: fmt.Sprintf("Queued a resolve (id %d) of %s on %s — the thread is marked resolved once "+
			"the user approves it in StackBoard's review queue. check_outbound_status says whether it "+
			"was approved, cancelled or failed.", id, where, url)}, nil
	}

	var path *string
	if p := api.JSTrim(in.Path); p != "" {
		path = &p
	}
	if (path == nil) != (in.Line == nil) {
		return Result{}, refuse("inline comments need both path and line (omit both for a top-level comment)")
	}
	var side *string
	if in.Side == "LEFT" {
		side = strp("LEFT")
	} else if path != nil {
		side = strp("RIGHT")
	}
	text := in.body()
	if action == "edit" {
		text = editPayload(in)
	}
	if e := prcomments.ShapeError(action, path, text); e != "" {
		return Result{}, &Error{e}
	}
	id, _, err := s.Queue.Enqueue(prcomments.EnqueueInput{TaskID: &t.ID, TaskKey: key, PRURL: url, Body: text,
		Path: path, Line: in.Line, Side: side, Action: action})
	if err != nil {
		return Result{}, err
	}
	return Result{Mode: "queued", ID: &id, URL: url, Message: fmt.Sprintf("Queued a PR %s (id %d) on %s — it reaches GitHub once the user "+
		"approves it in StackBoard's review queue. "+reviewQueueTail, spaced(action), id, url)}, nil
}

// Thread is one review thread, as `threads` reports it and `reply`/`resolve` name it.
type Thread struct {
	ID         string
	IsResolved bool
	IsOutdated bool
	Path       *string
	Line       *int64
	Author     *string
	Body       string
}

const threadsQuery = `query($owner:String!,$repo:String!,$number:Int!){
    repository(owner:$owner,name:$repo){ pullRequest(number:$number){
      reviewThreads(first:100){ nodes{
        id isResolved isOutdated path line
        comments(first:1){ nodes{ author{ login } body } }
      } }
    } }
  }`

var threadsPR = regexp.MustCompile(`github\.com/([^/]+)/([^/]+)/pull/(\d+)`)

// fetchThreads is this PR's review threads — GraphQL, because REST has no review-thread resource.
func fetchThreads(ctx context.Context, url string) ([]Thread, error) {
	m := threadsPR.FindStringSubmatch(url)
	if m == nil {
		return nil, refuse("not a GitHub PR url: %s", url)
	}
	out, err := github.Run(ctx, github.Opts{Token: github.TokenForOwner(m[1]), Timeout: ghTimeout, MaxOut: 4 << 20},
		"api", "graphql", "-f", "query="+threadsQuery, "-F", "owner="+m[1], "-F", "repo="+m[2], "-F", "number="+m[3])
	if err != nil {
		return nil, refuse("gh api graphql (review threads) failed: %s", github.Clip(err.Error(), 600))
	}
	var parsed struct {
		Data struct {
			Repository struct {
				PullRequest struct {
					ReviewThreads struct {
						Nodes []struct {
							ID         string  `json:"id"`
							IsResolved bool    `json:"isResolved"`
							IsOutdated bool    `json:"isOutdated"`
							Path       *string `json:"path"`
							Line       *int64  `json:"line"`
							Comments   struct {
								Nodes []struct {
									Author *struct {
										Login *string `json:"login"`
									} `json:"author"`
									Body *string `json:"body"`
								} `json:"nodes"`
							} `json:"comments"`
						} `json:"nodes"`
					} `json:"reviewThreads"`
				} `json:"pullRequest"`
			} `json:"repository"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		return nil, err
	}
	var threads []Thread
	for _, n := range parsed.Data.Repository.PullRequest.ReviewThreads.Nodes {
		if n.ID == "" {
			continue
		}
		th := Thread{ID: n.ID, IsResolved: n.IsResolved, IsOutdated: n.IsOutdated, Path: n.Path, Line: n.Line}
		if len(n.Comments.Nodes) > 0 {
			c := n.Comments.Nodes[0]
			if c.Author != nil {
				th.Author = c.Author.Login
			}
			if c.Body != nil {
				th.Body = api.JSTrim(*c.Body)
			}
		}
		threads = append(threads, th)
	}
	return threads, nil
}

// threadsMessage is one line per unresolved thread — the agent fixes, replies IN the thread, then
// resolves the ones it dealt with.
func threadsMessage(url string, threads []Thread) string {
	var open []Thread
	for _, t := range threads {
		if !t.IsResolved {
			open = append(open, t)
		}
	}
	if len(threads) == 0 {
		return url + " has no review threads."
	}
	if len(open) == 0 {
		return fmt.Sprintf("All %d review thread(s) on %s are already resolved.", len(threads), url)
	}
	lines := make([]string, len(open))
	for i, t := range open {
		where := "(top level)"
		if t.Path != nil && *t.Path != "" {
			where = *t.Path
			if t.Line != nil && *t.Line != 0 {
				where += fmt.Sprintf(":%d", *t.Line)
			}
		}
		outdated := ""
		if t.IsOutdated {
			outdated = " (outdated)"
		}
		author := "?"
		if t.Author != nil {
			author = *t.Author
		}
		body := t.Body
		if github.JSLen(body) > 400 {
			body = github.Clip(body, 400) + "…"
		}
		lines[i] = fmt.Sprintf("- %s — %s%s by %s\n  %s", t.ID, where, outdated, author, strings.ReplaceAll(body, "\n", "\n  "))
	}
	return fmt.Sprintf("%d unresolved review thread(s) on %s (%d already resolved):\n%s\n\n", len(open), url, len(threads)-len(open), strings.Join(lines, "\n")) +
		`Fix what each one asks for, then call pr(action: "reply", thread: "<id>", body: "…") to say what you did ` +
		`IN that thread, and pr(action: "resolve", thread: "<id>") for the ones you addressed. ` +
		`Never answer a thread with pr(action: "comment") — an inline comment on a line somebody already ` +
		`commented on opens a SECOND conversation beside theirs instead of answering it. ` +
		`Resolving a thread tells its author the point was dealt with — leave it open and reply if you disagree.`
}

// resolveThread is the thread a reply/resolve names, checked against THIS PR first: a node id names no
// repo, so without the check an agent could resolve any thread in the org. A resolved thread may still
// be answered, never resolved again.
func resolveThread(ctx context.Context, url string, in Input, action string) (Thread, error) {
	want := api.JSTrim(in.Thread)
	if want == "" {
		return Thread{}, refuse(`%s needs `+"`thread`"+` — the review thread's id. Call pr(action: "threads") to list them.`, action)
	}
	threads, err := fetchThreads(ctx, url)
	if err != nil {
		return Thread{}, err
	}
	for _, t := range threads {
		if t.ID == want {
			if t.IsResolved && action == "resolve" {
				return Thread{}, refuse("that thread on %s is already resolved — nothing to queue.", url)
			}
			return t, nil
		}
	}
	return Thread{}, refuse(`%s isn't a review thread on %s. Call pr(action: "threads") for the ids on this PR.`, want, url)
}

// AsAPI maps a refusal to the route's 400 and passes anything else through.
func AsAPI(err error) error {
	var e *Error
	if errors.As(err, &e) {
		return api.Invalid(e.Msg, nil)
	}
	return err
}
