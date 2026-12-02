package github

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// CI is a task's CI status (lib/ci-status.ts) and the epic label backfill — snapshot reads only,
// never gh for the status: the poller owns every fetch. A PR or run attached seconds ago comes back
// with every field null until the next tick fills it.
type CI struct {
	DB       *sql.DB
	Tasks    *tasks.Service
	Settings func() settings.Settings
	// AskLink is slackAppLink(slackUrl, slackTeamId()): the stored ask permalink as the client opens
	// it (a slack:// deep link when the team resolves), "" to keep it as stored. nil: as stored.
	AskLink func(ctx context.Context, slackURL string) string
	// ReviewThread finds a workflow-posted ask for prURL in the Slack activity feed (prReviewThread +
	// toSlackLink): its link and channel name. nil: none.
	ReviewThread func(ctx context.Context, prURL string) (href, channel string, ok bool)
}

type ciChecks struct {
	Passed  int64 `json:"passed"`
	Failed  int64 `json:"failed"`
	Pending int64 `json:"pending"`
}

type ciPR struct {
	URL              string   `json:"url"`
	Number           *int64   `json:"number"`
	Title            *string  `json:"title"`
	State            *string  `json:"state"`
	ReviewDecision   *string  `json:"review_decision"`
	Mergeable        *string  `json:"mergeable"`
	Checks           ciChecks `json:"checks"`
	AskReviewPosted  bool     `json:"ask_review_posted"`
	AskReviewURL     *string  `json:"ask_review_slack_url"`
	AskReviewChannel *string  `json:"ask_review_channel"`
}

type ciRun struct {
	URL          string  `json:"url"`
	Status       *string `json:"status"`
	Conclusion   *string `json:"conclusion"`
	Name         *string `json:"name"`
	WorkflowName *string `json:"workflow_name"`
	CreatedAt    *int64  `json:"created_at"`
}

// TaskCI is taskCiSchema.
type TaskCI struct {
	PRs  []ciPR  `json:"prs"`
	Runs []ciRun `json:"runs"`
}

func (c *CI) slackOn() bool { return c.Settings == nil || c.Settings().ExtensionEnabled("slack") }

// Build is buildCiStatus as the route presents it: ask-review facts only while Slack is on, and only
// noteworthy runs — a run that SUCCEEDED and was triggered automatically is CI noise; a failure, an
// in-flight run, or anything agent-dispatched (workflow_dispatch / repository_dispatch) stays.
func (c *CI) Build(ctx context.Context, taskID int64) (TaskCI, error) {
	out := TaskCI{PRs: []ciPR{}, Runs: []ciRun{}}
	prs, err := c.Tasks.TaskPRs(ctx, taskID)
	if err != nil {
		return out, err
	}
	slack := c.slackOn()
	for _, p := range prs {
		row := ciPR{URL: p.URL}
		if slack {
			c.askFields(ctx, &row)
		}
		var passed, failed, pending sql.NullInt64
		err := c.DB.QueryRowContext(ctx, `SELECT pr_number, title, state, review_decision, mergeable, checks_passed, checks_failed, checks_pending
           FROM pr_snapshot WHERE url = ?`, p.URL).Scan(&row.Number, &row.Title, &row.State, &row.ReviewDecision, &row.Mergeable, &passed, &failed, &pending)
		if err == nil {
			row.Checks = ciChecks{passed.Int64, failed.Int64, pending.Int64}
		}
		out.PRs = append(out.PRs, row)
	}
	runs, err := c.Tasks.TaskWorkflowRuns(ctx, taskID)
	if err != nil {
		return out, err
	}
	for _, r := range runs {
		row := ciRun{URL: r.URL}
		var created, event *string
		_ = c.DB.QueryRowContext(ctx, `SELECT status, conclusion, name, workflow_name, created_at_iso, event FROM run_snapshot WHERE url = ?`, r.URL).
			Scan(&row.Status, &row.Conclusion, &row.Name, &row.WorkflowName, &created, &event)
		ev := deref(event)
		if ev != "workflow_dispatch" && ev != "repository_dispatch" && deref(row.Conclusion) == "success" {
			continue
		}
		row.CreatedAt = api.IsoMs(deref(created))
		out.Runs = append(out.Runs, row)
	}
	return out, nil
}

// askFields fills the "Ask for review" facts: the stored ask (its link app-opened when possible),
// else a workflow-posted ask found in the activity feed by the PR url.
func (c *CI) askFields(ctx context.Context, row *ciPR) {
	ask, _ := c.Tasks.GetAskReview(ctx, row.URL)
	var stored string
	if ask != nil {
		row.AskReviewPosted = ask.At != nil
		stored = deref(ask.SlackURL)
		row.AskReviewChannel = ask.Channel
	}
	if stored != "" {
		link := ""
		if c.AskLink != nil {
			link = c.AskLink(ctx, stored)
		}
		if link == "" {
			link = stored
		}
		row.AskReviewURL = &link
		return
	}
	if c.ReviewThread == nil {
		return
	}
	if href, channel, ok := c.ReviewThread(ctx, row.URL); ok {
		if href != "" {
			row.AskReviewURL = &href
		}
		if row.AskReviewChannel == nil && channel != "" {
			ch := "#" + channel
			row.AskReviewChannel = &ch
		}
	}
}

// Register mounts GET /api/v2/github/viewer, GET /api/v2/tasks/{id}/ci and
// POST /api/v2/tasks/{id}/github-label/backfill (an epic's label onto every PR its children own, deduped).
func (c *CI) Register(mux *http.ServeMux) {
	RegisterViewer(mux)
	mux.HandleFunc("GET /api/v2/tasks/{id}/ci", api.Handle(func(r *http.Request) (any, error) {
		t, err := c.require(r)
		if err != nil {
			return nil, err
		}
		return c.Build(r.Context(), t.ID)
	}))
	mux.HandleFunc("POST /api/v2/tasks/{id}/github-label/backfill", api.Handle(func(r *http.Request) (any, error) {
		epic, err := c.require(r)
		if err != nil {
			return nil, err
		}
		label := ""
		if epic.GithubLabel != nil {
			label = api.JSTrim(*epic.GithubLabel)
		}
		if label == "" {
			return nil, api.Invalid("no github label is set on "+epic.JiraKey, nil)
		}
		children, err := c.Tasks.ListByParentKey(r.Context(), epic.JiraKey)
		if err != nil {
			return nil, err
		}
		seen := map[string]bool{}
		var urls []string
		for _, ch := range children {
			prs, err := c.Tasks.TaskPRs(r.Context(), ch.ID)
			if err != nil {
				return nil, err
			}
			for _, p := range prs {
				if !seen[p.URL] {
					seen[p.URL] = true
					urls = append(urls, p.URL)
				}
			}
		}
		res := EnsureLabels(urls, label)
		return map[string]any{"label": label, "total": len(urls), "already": res.Already, "labeled": res.Labeled, "failed": res.Failed}, nil
	}))
}

func (c *CI) require(r *http.Request) (*tasks.Task, error) {
	id, err := tasks.TaskIDFrom(r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	t, err := c.Tasks.Get(r.Context(), id)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return nil, api.NotFound(fmt.Sprintf("task %d", id))
	}
	return t, nil
}
