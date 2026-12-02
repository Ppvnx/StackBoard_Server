package github

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/prattach"
	"github.com/Ppvnx/StackBoard_Server/internal/repos"
	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// ReviewTasks is the read-only reviewer's lifecycle (lib/pr_review_task.ts). Only a task whose LATEST
// run role is `pr_review` is ever touched — any other task tracking the same url is a watcher — which
// is why the PTY layer re-stamps a standing role on resume. The PR is TRACKED, never owned, so the
// poller never drives the reviewer's column; closing it on a settled PR is the one role-scoped
// exception.
type ReviewTasks struct {
	DB       *sql.DB
	Tasks    *tasks.Service
	Runs     *runs.Store
	Repos    *repos.Store
	Settings func() settings.Settings

	// StartSession starts the reviewer's session (ptyManager.start with the agent's system prompt,
	// MCP ids, launcher and role "pr_review"); answers the run id.
	StartSession func(taskID int64, o SessionOpts) (int64, error)
	// DeliverKickoffNow flushes the staged kickoff into the live session.
	DeliverKickoffNow func(taskID, runID int64)
	// LiveRun / StopRun close a reviewer's session (a silent stop).
	LiveRun func(taskID int64) (int64, bool)
	StopRun func(runID int64)
	// Wake is auto_start wake (rule action_item, autoRestartPty, not inject-only, no notification).
	Wake func(ctx context.Context, taskID int64, prompt, reason string) error
	// ReactToAsks marks the Slack asks for this PR (eyes when picked up, white_check_mark when settled).
	ReactToAsks func(url, emoji string)
	// ResolveItems answers the action item that asked for the review (resolveReviewItemsForPr).
	ResolveItems func(url string)
}

// SessionOpts are the reviewer spawn's knobs.
type SessionOpts struct {
	AutoTitle, AppendSystemPrompt, LauncherName string
	ExtraMcpIDs                                 []string
}

var reviewPRRe = regexp.MustCompile(`(?i)github\.com[:/]([^/]+)/([^/]+)/pull/(\d+)`)

func (rt *ReviewTasks) agent() *agents.Agent {
	if rt.Settings == nil {
		return nil
	}
	as, err := agents.ParseSettings(settings.Stringify(rt.Settings().Doc(), ""))
	if err != nil {
		return nil
	}
	for _, a := range agents.ResolveAgents(as) {
		if a.Builtin == "pr_review" {
			return &a
		}
	}
	return nil
}

// role is the task's latest run role ("" when none).
func (rt *ReviewTasks) role(taskID int64) string {
	r, err := rt.Runs.Latest(taskID)
	if err != nil || r == nil || r.Role == nil {
		return ""
	}
	return *r.Role
}

// Start is startPrReview: a task on the PR's configured repo whose worktree is DETACHED at
// pull/<n>/head (re-fetched on every provision), the PR tracked against it, and the read-only
// `pr_review` agent launched with the PR as its kickoff. A plain error is the caller's fault to read
// (not a PR url; a repo StackBoard does not have).
func (rt *ReviewTasks) Start(ctx context.Context, url, context_ string) (*tasks.Task, error) {
	m := reviewPRRe.FindStringSubmatch(url)
	if m == nil {
		return nil, errors.New("not a GitHub PR url: " + string(settings.Stringify(url, "")))
	}
	owner, name, number := m[1], m[2], m[3]
	slug := strings.ToLower(owner + "/" + name)
	list, err := rt.Repos.List()
	if err != nil {
		return nil, err
	}
	var repo *repos.Repo
	for i := range list {
		if list[i].RemoteURL != nil && repos.OwnerRepoFromRemote(*list[i].RemoteURL) == slug {
			repo = &list[i]
			break
		}
	}
	if repo == nil {
		return nil, fmt.Errorf("%s isn't a repo configured in StackBoard — add it in Settings → Repos to review its PRs", slug)
	}
	ref := "pull/" + number + "/head"
	t, err := rt.Tasks.Create(ctx, tasks.CreateInput{
		Title:       fmt.Sprintf("Review: %s/%s#%s", owner, name, number),
		Description: "Read-only review of " + url,
		RepoIDs:     []int64{repo.ID},
		RepoConfigs: []tasks.RepoConfig{{RepoID: repo.ID, UseWorktree: true, DetachedRef: &ref}},
	})
	if err != nil {
		return nil, err
	}
	if err := rt.Tasks.TrackPR(ctx, t.ID, url); err != nil {
		return nil, err
	}
	if rt.Tasks.Worktrees != nil {
		if err := rt.Tasks.Worktrees.Provision(ctx, t.ID); err != nil {
			return nil, err
		}
	}
	if _, err := rt.Tasks.Move(ctx, t.ID, "in_progress"); err != nil {
		return nil, err
	}
	a := rt.agent()
	tmpl := agents.Prompt("pr_review_ro_kickoff_template")
	if a != nil && strings.TrimSpace(a.KickoffTemplate) != "" {
		tmpl = a.KickoffTemplate
	}
	kickoff := RenderKickoff(tmpl, map[string]string{"pr_url": url, "pr_number": number})
	if context_ != "" {
		kickoff += "\n\nContext — the request this review came from:\n\n" + context_
	}
	if _, err := rt.Tasks.ClearQueued(ctx, t.ID); err != nil {
		return nil, err
	}
	if _, err := rt.Tasks.Enqueue(ctx, t.ID, kickoff); err != nil {
		return nil, err
	}
	if rt.StartSession != nil {
		o := SessionOpts{AutoTitle: tasks.SessionTitleFor(t)}
		if a != nil {
			o.AppendSystemPrompt, o.LauncherName = a.SystemPrompt, a.LauncherName
			o.ExtraMcpIDs = agents.AgentMcpIDs(a)
		}
		runID, err := rt.StartSession(t.ID, o)
		if err != nil {
			return nil, err
		}
		if rt.DeliverKickoffNow != nil {
			rt.DeliverKickoffNow(t.ID, runID)
		}
	}
	if rt.ReactToAsks != nil {
		go rt.ReactToAsks(url, "eyes")
	}
	return rt.Tasks.Get(ctx, t.ID)
}

// Recheck is recheckPrReview: send the reviewer already on this PR back for another pass — back to
// In Progress, its detached worktree brought to the PR's tip, its check_template woken in. ok false
// when no open reviewer is left (the caller then spawns one with Start).
func (rt *ReviewTasks) Recheck(ctx context.Context, url, context_ string) (int64, bool) {
	taskID, ok := rt.OpenTask(ctx, url)
	if !ok {
		return 0, false
	}
	if _, err := rt.Tasks.Move(ctx, taskID, "in_progress"); err != nil {
		log.Printf("[pr-review] move task %d: %v", taskID, err)
	}
	if rt.Tasks.Worktrees != nil {
		if err := rt.Tasks.Worktrees.Provision(ctx, taskID); err != nil {
			log.Printf("[pr-review] could not refresh task %d's worktree: %v", taskID, err)
		}
	}
	msg := agents.Prompt("pr_review_ro_check_template")
	if a := rt.agent(); a != nil && strings.TrimSpace(a.CheckTemplate) != "" {
		msg = strings.TrimSpace(a.CheckTemplate)
	}
	if context_ != "" {
		msg += "\n\nThe re-review was asked for here:\n\n" + context_
	}
	if rt.Wake != nil {
		go func() {
			if err := rt.Wake(context.Background(), taskID, msg, "re-review requested"); err != nil {
				log.Printf("[pr-review] could not nudge task %d: %v", taskID, err)
			}
		}()
	}
	if rt.ReactToAsks != nil {
		go rt.ReactToAsks(url, "eyes")
	}
	return taskID, true
}

// OpenTask is openPrReviewTask: the reviewer still OPEN on url (not archived, not done/obsolete,
// latest run role pr_review), newest task first.
func (rt *ReviewTasks) OpenTask(ctx context.Context, url string) (int64, bool) {
	rows, err := rt.DB.QueryContext(ctx, `SELECT tp.task_id FROM task_tracking_pr tp JOIN task t ON t.id = tp.task_id
	  WHERE tp.url = ? AND t.archived = 0 AND t.column_id NOT IN ('done', 'obsolete') ORDER BY tp.task_id DESC`, canonicalOr(url))
	if err != nil {
		return 0, false
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		if rt.role(id) == "pr_review" {
			return id, true
		}
	}
	return 0, false
}

func canonicalOr(u string) string {
	if c := prattach.CanonicalURL(u); c != "" {
		return c
	}
	return u
}

// Park is parkReviewerAfterComment: a posted comment hands the PR back to its author, so the reviewer
// waits in BLOCKED (not an Awaiting lane: the one person who can act is not on this board) — or goes
// to Done when the PR already merged/closed (nothing would ever move it out of Blocked). Only out of
// in_progress, only a pr_review task.
func (rt *ReviewTasks) Park(taskID int64, url string) {
	ctx := context.Background()
	t, err := rt.Tasks.Get(ctx, taskID)
	if err != nil || t == nil || t.ColumnID != "in_progress" || rt.role(taskID) != "pr_review" {
		return
	}
	var state sql.NullString
	_ = rt.DB.QueryRow(`SELECT state FROM pr_snapshot WHERE url = ?`, canonicalOr(url)).Scan(&state)
	col := "blocked"
	if state.String == "MERGED" || state.String == "CLOSED" {
		col = "done"
	}
	if _, err := rt.Tasks.Move(ctx, taskID, col); err != nil {
		log.Printf("[pr-review] park task %d: %v", taskID, err)
	}
}

// Finish is finishReviewTasksForPr: close every pr_review task among taskIDs (its session stopped,
// silently; the task to Done) once its PR settled. Answers the ids it closed.
func (rt *ReviewTasks) Finish(url string, taskIDs []int64, reason string) []int64 {
	ctx := context.Background()
	seen := map[int64]bool{}
	var closed []int64
	for _, id := range taskIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		t, err := rt.Tasks.Get(ctx, id)
		if err != nil || t == nil || t.ColumnID == "done" || t.ColumnID == "obsolete" || rt.role(id) != "pr_review" {
			continue
		}
		if rt.LiveRun != nil && rt.StopRun != nil {
			if run, ok := rt.LiveRun(id); ok {
				rt.StopRun(run)
			}
		}
		if _, err := rt.Tasks.Move(ctx, id, "done"); err != nil {
			log.Printf("[pr-review] close task %d: %v", id, err)
			continue
		}
		closed = append(closed, id)
	}
	if len(closed) > 0 {
		log.Printf("[pr-review] %s %s — closed review task(s) %v", url, reason, closed)
	}
	return closed
}

// Settle is settleApprovedPr: an approval reached GitHub FROM THE HOST, so do now what the poller
// would do a pass later — close the reviewer and answer the item that asked. Idempotent with the
// poller's later transition.
func (rt *ReviewTasks) Settle(url string) {
	if id, ok := rt.OpenTask(context.Background(), url); ok {
		rt.Finish(url, []int64{id}, "approved")
	}
	if rt.ResolveItems != nil {
		rt.ResolveItems(url)
	}
	if rt.ReactToAsks != nil {
		go rt.ReactToAsks(url, "white_check_mark")
	}
}

// RenderKickoff fills a kickoff template (lib/orchestrator.ts renderKickoff): `{var}` substitutes,
// `{#flag}…{/flag}` is kept only when vars[flag] is non-blank, `{^flag}…{/flag}` only when it is blank;
// nested blocks resolve in passes; blank-line runs collapse; trimmed. (RE2 has no backreference, so the
// block scan is by hand: leftmost opening, lazily to its first matching close — the JS regex's order.)
func RenderKickoff(tmpl string, vars map[string]string) string {
	truthy := func(k string) bool { return strings.TrimSpace(vars[k]) != "" }
	out := tmpl
	for pass := 0; pass < 10; pass++ {
		next := replaceBlocks(out, truthy)
		if next == out {
			break
		}
		out = next
	}
	out = kickoffVar.ReplaceAllStringFunc(out, func(m string) string {
		if v, ok := vars[m[1:len(m)-1]]; ok {
			return v
		}
		return m
	})
	return strings.TrimSpace(blankRuns.ReplaceAllString(out, "\n\n"))
}

var (
	blockOpen  = regexp.MustCompile(`\{([#^])([a-z0-9_]+)\}`)
	kickoffVar = regexp.MustCompile(`\{[a-z0-9_]+\}`)
	blankRuns  = regexp.MustCompile(`\n{3,}`)
)

func replaceBlocks(s string, truthy func(string) bool) string {
	var b strings.Builder
	i := 0
	for i < len(s) {
		loc := blockOpen.FindStringSubmatchIndex(s[i:])
		if loc == nil {
			break
		}
		start, end := i+loc[0], i+loc[1]
		op, key := s[i+loc[2]:i+loc[3]], s[i+loc[4]:i+loc[5]]
		closeTag := "{/" + key + "}"
		j := strings.Index(s[end:], closeTag)
		if j < 0 {
			// No close for this opening: the regex moves on one character.
			b.WriteString(s[i : start+1])
			i = start + 1
			continue
		}
		b.WriteString(s[i:start])
		if (op == "#") == truthy(key) {
			b.WriteString(s[end : end+j])
		}
		i = end + j + len(closeTag)
	}
	b.WriteString(s[i:])
	return b.String()
}
