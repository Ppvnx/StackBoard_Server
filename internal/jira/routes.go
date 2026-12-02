package jira

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/cron"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// Register mounts /api/v2/jira/*, /api/v2/jira-updates/* and the task-scoped jira-updates and
// jira-comments routes. Bodies are validated by the wire contract before these run; the handlers
// apply what zod's parse also did (.trim(), defaults). Every route is withdrawn (404) while the Jira
// extension is off — the extension system's route gate, not these handlers.
func Register(mux *http.ServeMux, s *Service) {
	h := api.Handle
	mux.HandleFunc("GET /api/v2/jira/issues", h(s.getIssueRoute))
	mux.HandleFunc("POST /api/v2/jira/issues", h(s.createIssueRoute))
	mux.HandleFunc("POST /api/v2/jira/sync", h(s.syncRoute))
	mux.HandleFunc("POST /api/v2/jira/connection-test", h(s.connectionTestRoute))
	mux.HandleFunc("GET /api/v2/jira/slack-link-backfill", h(func(r *http.Request) (any, error) {
		return api.Items(s.backfillCandidates(r.Context())), nil
	}))
	mux.HandleFunc("POST /api/v2/jira/slack-link-backfill", h(s.backfillRoute))
	mux.HandleFunc("GET /api/v2/jira/epics", h(func(r *http.Request) (any, error) {
		return api.Items(s.KnownEpics(r.Context())), nil
	}))
	mux.HandleFunc("POST /api/v2/jira/propose", h(s.proposeRoute))

	mux.HandleFunc("POST /api/v2/jira-updates/{id}/approve", h(func(r *http.Request) (any, error) {
		row, err := s.decidable(r)
		if err != nil {
			return nil, err
		}
		s.Approve(r.Context(), row.ID)
		return s.reread(r.Context(), *row), nil
	}))
	mux.HandleFunc("POST /api/v2/jira-updates/{id}/cancel", h(func(r *http.Request) (any, error) {
		row, err := s.decidable(r)
		if err != nil {
			return nil, err
		}
		s.Cancel(row.ID)
		return s.reread(r.Context(), *row), nil
	}))
	mux.HandleFunc("POST /api/v2/jira-updates/approve-closed", h(s.approveClosedRoute))

	mux.HandleFunc("GET /api/v2/tasks/{id}/jira-updates", h(func(r *http.Request) (any, error) {
		t, err := s.requireTask(r)
		if err != nil {
			return nil, err
		}
		return api.Items(PresentAll(s.TaskUpdates(r.Context(), t.ID))), nil
	}))
	mux.HandleFunc("POST /api/v2/tasks/{id}/jira-updates", h(s.taskProposeRoute))
	mux.HandleFunc("POST /api/v2/tasks/{id}/jira-updates/approve", h(func(r *http.Request) (any, error) {
		t, err := s.requireTask(r)
		if err != nil {
			return nil, err
		}
		applied, failed, rows := s.ApproveTask(r.Context(), t.ID)
		return bulk{applied, failed, 0, PresentAll(rows)}, nil
	}))
	mux.HandleFunc("POST /api/v2/tasks/{id}/jira-updates/cancel", h(func(r *http.Request) (any, error) {
		t, err := s.requireTask(r)
		if err != nil {
			return nil, err
		}
		n := s.CancelTask(r.Context(), t.ID)
		return bulk{0, 0, n, PresentAll(s.TaskUpdates(r.Context(), t.ID))}, nil
	}))
	mux.HandleFunc("GET /api/v2/tasks/{id}/jira-comments", h(s.commentsRoute))
	mux.HandleFunc("POST /api/v2/tasks/{id}/jira-comments", h(s.postCommentRoute))
}

type bulk struct {
	Applied   int    `json:"applied"`
	Failed    int    `json:"failed"`
	Cancelled int    `json:"cancelled"`
	Items     []Wire `json:"items"`
}

// requireTask is the task routes' requireTask: 400 for a non-integer id, 404 for an unknown one.
func (s *Service) requireTask(r *http.Request) (*tasks.Task, error) {
	id, err := tasks.TaskIDFrom(r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	t, err := s.Tasks.Get(r.Context(), id)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return nil, api.NotFound(fmt.Sprintf("task %d", id))
	}
	return t, nil
}

// requireJiraKey: a task whose key is a real Jira issue, not a local SB-<n>.
func requireJiraKey(t *tasks.Task) (string, error) {
	if isLocalKey(t.JiraKey) {
		return "", api.Invalid(t.JiraKey+" is a local key — it has no Jira issue", nil)
	}
	return t.JiraKey, nil
}

// decidable resolves {id} to a row the user can still decide: 404 unknown, 409 already resolved.
func (s *Service) decidable(r *http.Request) (*Update, error) {
	id, err := api.PathID(r, "id", "queued Jira update")
	if err != nil {
		return nil, err
	}
	row := s.UpdateRow(r.Context(), id)
	if row == nil {
		return nil, api.NotFound(fmt.Sprintf("queued Jira update %d", id))
	}
	if row.Status != "pending" && row.Status != "failed" {
		return nil, api.Conflict(fmt.Sprintf("queued Jira update %d is already %s", id, row.Status))
	}
	return row, nil
}

func (s *Service) reread(ctx context.Context, row Update) Wire {
	if now := s.UpdateRow(ctx, row.ID); now != nil {
		return now.Present()
	}
	return row.Present()
}

// ── /api/v2/jira ──────────────────────────────────────────────────────────

type issueResponse struct {
	Key               string  `json:"key"`
	Summary           string  `json:"summary"`
	Description       string  `json:"description"`
	StatusName        string  `json:"status_name"`
	StatusCategory    string  `json:"status_category"`
	IssueType         string  `json:"issue_type"`
	ParentKey         *string `json:"parent_key"`
	AssigneeAccountID *string `json:"assignee_account_id"`
	AssigneeName      *string `json:"assignee_name"`
	AssigneeEmail     *string `json:"assignee_email"`
}

// getIssueRoute: one issue read live. Every Jira error (unconfigured, unknown key, refused
// credentials) is the request's problem: 400.
func (s *Service) getIssueRoute(r *http.Request) (any, error) {
	key := jsTrim(r.URL.Query().Get("key"))
	if key == "" {
		return nil, api.Invalid("query parameter `key` is required", nil)
	}
	is, err := s.FetchIssue(r.Context(), key)
	if err != nil {
		return nil, api.Invalid(err.Error(), nil)
	}
	return issueResponse{is.Key, is.Summary, is.Description, is.StatusName, is.StatusCategory, is.IssueType,
		is.ParentKey, is.AssigneeAccountID, is.AssigneeName, is.AssigneeEmail}, nil
}

func (s *Service) createIssueRoute(r *http.Request) (any, error) {
	var b struct {
		Summary     string  `json:"summary"`
		Description string  `json:"description"`
		IssueType   *string `json:"issue_type"`
		ParentKey   *string `json:"parent_key"`
	}
	if err := api.ReadJSON(r, &b); err != nil {
		return nil, err
	}
	a := CreateArgs{Summary: jsTrim(b.Summary), Description: b.Description}
	if b.IssueType != nil {
		a.IssueType = jsTrim(*b.IssueType)
	}
	// An epic has no parent epic.
	if b.ParentKey != nil && a.IssueType != "Epic" {
		a.ParentKey = jsTrim(*b.ParentKey)
	}
	key, err := s.CreateIssue(r.Context(), a)
	if err != nil {
		return nil, api.Invalid(err.Error(), nil)
	}
	return map[string]string{"key": key}, nil
}

func (s *Service) syncRoute(r *http.Request) (any, error) {
	res, err := s.SyncPass(r.Context(), 0)
	if err != nil { // not configured, or the fetch failed: both the request's problem
		return nil, api.Invalid(err.Error(), nil)
	}
	return map[string]int{"total": res.Total, "created": res.Created, "updated": res.Updated, "archived": res.Removed}, nil
}

// connectionTestRoute tries the credentials in the BODY (never persisted). A refused connection is a
// 400; one that works but cannot read the project's statuses is a 200 carrying status_error.
func (s *Service) connectionTestRoute(r *http.Request) (any, error) {
	var b struct {
		Host       string  `json:"host"`
		Email      string  `json:"email"`
		APIToken   string  `json:"api_token"`
		ProjectKey *string `json:"project_key"`
	}
	if err := api.ReadJSON(r, &b); err != nil {
		return nil, err
	}
	c := Creds{jsTrim(b.Host), jsTrim(b.Email), b.APIToken}
	me, err := s.TestConnection(r.Context(), c)
	if err != nil {
		return nil, api.Invalid(err.Error(), nil)
	}
	statuses := []Status{}
	var statusErr *string
	if b.ProjectKey != nil && jsTrim(*b.ProjectKey) != "" {
		got, err := s.ProjectStatuses(r.Context(), jsTrim(*b.ProjectKey), c)
		if err != nil {
			msg := err.Error()
			statusErr = &msg
		} else {
			statuses = got
		}
	}
	return struct {
		AccountID   string   `json:"account_id"`
		Name        string   `json:"name"`
		Email       *string  `json:"email"`
		Statuses    []Status `json:"statuses"`
		StatusError *string  `json:"status_error"`
	}{me.AccountID, me.DisplayName, me.Email, statuses, statusErr}, nil
}

type backfillCandidate struct {
	TaskID         int64  `json:"task_id"`
	TaskTitle      string `json:"task_title"`
	JiraKey        string `json:"jira_key"`
	SlackPermalink string `json:"slack_permalink"`
}

// backfillCandidates: every board task carrying both a Jira key and a Slack permalink — a ticket
// already linked to a conversation. DB only.
func (s *Service) backfillCandidates(ctx context.Context) []backfillCandidate {
	out := []backfillCandidate{}
	ts, _ := s.Tasks.List(ctx)
	for _, t := range ts {
		if t.JiraKey != "" && t.SlackPermalink != nil && *t.SlackPermalink != "" {
			out = append(out, backfillCandidate{t.ID, t.Title, t.JiraKey, *t.SlackPermalink})
		}
	}
	return out
}

// backfillRoute appends the link to each candidate; one issue's failure is its own row, never the
// pass's (each append is idempotent, so re-running is safe).
func (s *Service) backfillRoute(r *http.Request) (any, error) {
	type result struct {
		JiraKey string  `json:"jira_key"`
		Outcome string  `json:"outcome"`
		Error   *string `json:"error"`
	}
	items := []result{}
	for _, c := range s.backfillCandidates(r.Context()) {
		outcome, err := s.AppendSlackLinkToIssue(r.Context(), c.JiraKey, c.SlackPermalink)
		if err != nil {
			msg := err.Error()
			items = append(items, result{c.JiraKey, "error", &msg})
			continue
		}
		items = append(items, result{c.JiraKey, outcome, nil})
	}
	return api.Items(items), nil
}

var issueKeyRe = regexp.MustCompile(`^[A-Z][A-Z0-9_]*-\d+$`)

// proposeRoute is POST /api/v2/jira/propose — the jira_propose MCP tool's door. It queues; it never
// writes. The calling task is resolved HERE from ?run or the cwd — never taken from the body — and the
// row always files under it; jira_key only retargets which issue it changes.
func (s *Service) proposeRoute(r *http.Request) (any, error) {
	var b struct {
		Cwd     *string `json:"cwd"`
		Kind    string  `json:"kind"`
		Body    string  `json:"body"`
		Parent  *string `json:"parent"`
		JiraKey *string `json:"jira_key"`
	}
	if err := api.ReadJSON(r, &b); err != nil {
		return nil, err
	}
	ctx := r.Context()
	var task *tasks.Task
	runTask := int64(0) // the ?run row's task; an unknown run falls through to the cwd, as in TS
	if run := r.URL.Query().Get("run"); isDigits(run) {
		if id, err := strconv.ParseInt(run, 10, 64); err == nil {
			_ = s.DB.QueryRowContext(ctx, `SELECT task_id FROM agent_run WHERE id = ?`, id).Scan(&runTask)
		}
	}
	if runTask != 0 {
		task, _ = s.Tasks.Get(ctx, runTask)
	} else {
		cwd := r.URL.Query().Get("cwd")
		if b.Cwd != nil {
			cwd = *b.Cwd
		}
		if cwd != "" {
			task, _ = s.Tasks.GetByCwd(ctx, cwd)
		}
	}
	if task == nil {
		return nil, api.Invalid("no calling task — this tool runs inside a task session", nil)
	}
	named := ""
	if b.JiraKey != nil {
		named = jsTrim(*b.JiraKey)
	}
	if named != "" && !issueKeyRe.MatchString(named) {
		return nil, api.Invalid(named+" is not a Jira issue key", nil)
	}
	var key string
	switch b.Kind {
	case "create":
		if b.Parent != nil {
			key = jsTrim(*b.Parent)
		}
	case "bulk_approve": // writes nothing to Jira: the key is only the label its rows group under
		key = task.JiraKey
		if key == "" {
			key = fmt.Sprintf("task-%d", task.ID)
		}
	default:
		key = named
		if key == "" {
			key = task.JiraKey
		}
	}
	if key == "" {
		if b.Kind == "create" {
			return nil, api.Invalid("a new issue needs `parent` — the epic key to file it under", nil)
		}
		return nil, api.Invalid("this task is not attached to a Jira issue — name one in `jira_key`", nil)
	}
	if b.Kind != "create" && b.Kind != "bulk_approve" && isLocalKey(key) {
		return nil, api.Invalid(key+" is a local SB- key, not a real Jira issue", nil)
	}
	row, dup, err := s.Queue(ctx, task.ID, key, b.Kind, b.Body)
	if err != nil {
		return nil, api.Invalid(err.Error(), nil)
	}
	return struct {
		Queued    bool   `json:"queued"`
		Duplicate bool   `json:"duplicate"`
		ID        int64  `json:"id"`
		Kind      string `json:"kind"`
		JiraKey   string `json:"jira_key"`
	}{true, dup, row.ID, row.Kind, row.JiraKey}, nil
}

// isDigits is /^\d+$/ (ASCII digits only).
func isDigits(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

// ── /api/v2/jira-updates ──────────────────────────────────────────────────

// approveClosedRoute approves every queued change on every ticket closed ≥ days — the user's door
// (an agent session is refused it by the outbound guard). preview counts and writes nothing; a real
// run REQUIRES a reason. rows is counted BEFORE applying.
func (s *Service) approveClosedRoute(r *http.Request) (any, error) {
	var b struct {
		Days    float64 `json:"days"`
		Reason  *string `json:"reason"`
		Preview bool    `json:"preview"`
	}
	if err := api.ReadJSON(r, &b); err != nil {
		return nil, err
	}
	type answer struct {
		Tickets int  `json:"tickets"`
		Rows    int  `json:"rows"`
		Applied int  `json:"applied"`
		Failed  int  `json:"failed"`
		Preview bool `json:"preview"`
	}
	ids, rows := s.ClosedCandidates(r.Context(), b.Days)
	if b.Preview {
		return answer{len(ids), rows, 0, 0, true}, nil
	}
	reason := ""
	if b.Reason != nil {
		reason = jsTrim(*b.Reason)
	}
	if reason == "" {
		return nil, api.Invalid("a bulk approval needs a reason — it is the only record behind it", nil)
	}
	tickets, applied, failed, err := s.ApproveClosed(r.Context(), b.Days, reason)
	if err != nil {
		return nil, err
	}
	return answer{tickets, rows, applied, failed, false}, nil
}

// ── the task-scoped routes ────────────────────────────────────────────────

// taskProposeRoute is "Update Jira": a caller that already knows the answer queues it verbatim (the
// USER's door — the agent's is /jira/propose); otherwise the jira_update one-shot proposes from the
// task's context. A local key (400) and an unconfigured Jira (400) are refused BEFORE any model call.
func (s *Service) taskProposeRoute(r *http.Request) (any, error) {
	var b struct {
		Kind   *string `json:"kind"`
		Body   *string `json:"body"`
		Parent *string `json:"parent"`
	}
	if err := api.ReadJSON(r, &b); err != nil {
		return nil, err
	}
	t, err := s.requireTask(r)
	if err != nil {
		return nil, err
	}
	if _, err := requireJiraKey(t); err != nil {
		return nil, err
	}
	if !s.Configured() {
		return nil, api.Invalid("Jira is not configured", nil)
	}
	type answer struct {
		Items     []Wire `json:"items"`
		Unchanged bool   `json:"unchanged"`
		Proposed  int    `json:"proposed"`
	}
	ctx := r.Context()
	if b.Kind != nil && *b.Kind != "" && b.Body != nil && *b.Body != "" {
		key := t.JiraKey
		if *b.Kind == "create" {
			key = ""
			if b.Parent != nil {
				key = jsTrim(*b.Parent)
			}
			if key == "" {
				return nil, api.Invalid("a new issue needs `parent` — the epic key to file it under", nil)
			}
		}
		_, dup, err := s.Queue(ctx, t.ID, key, *b.Kind, *b.Body)
		if err != nil {
			return nil, api.Invalid(err.Error(), nil)
		}
		proposed := 1
		if dup {
			proposed = 0
		}
		return answer{PresentAll(s.TaskUpdates(ctx, t.ID)), dup, proposed}, nil
	}
	p, err := s.Propose(ctx, t)
	if err != nil {
		return nil, &api.Error{Code: api.CodeInternal, Message: err.Error()}
	}
	return answer{PresentAll(p.Items), p.Unchanged, p.Proposed}, nil
}

// commentsRoute: the issue's comments read live (nothing is mirrored); empty when Jira is not
// configured. A local key has no issue at all: 400, not an empty list.
func (s *Service) commentsRoute(r *http.Request) (any, error) {
	t, err := s.requireTask(r)
	if err != nil {
		return nil, err
	}
	key, err := requireJiraKey(t)
	if err != nil {
		return nil, err
	}
	cs, err := s.FetchComments(r.Context(), key)
	if err != nil {
		return nil, &api.Error{Code: api.CodeInternal, Message: err.Error()}
	}
	type comment struct {
		ID        string `json:"id"`
		Author    string `json:"author"`
		CreatedAt *int64 `json:"created_at"`
		Body      string `json:"body"`
	}
	items := make([]comment, len(cs))
	for i, c := range cs {
		items[i] = comment{c.ID, c.Author, api.IsoMs(c.Created), c.Body}
	}
	return api.Items(items), nil
}

// postCommentRoute comments Markdown on the task's issue as ADF. Unconfigured is the caller's
// problem (400); a Jira that rejected the write is ours to report (500).
func (s *Service) postCommentRoute(r *http.Request) (any, error) {
	var b struct {
		Comment string `json:"comment"`
	}
	if err := api.ReadJSON(r, &b); err != nil {
		return nil, err
	}
	t, err := s.requireTask(r)
	if err != nil {
		return nil, err
	}
	key, err := requireJiraKey(t)
	if err != nil {
		return nil, err
	}
	ok, err := s.PostMarkdownComment(r.Context(), key, jsTrim(b.Comment))
	if err != nil {
		return nil, &api.Error{Code: api.CodeInternal, Message: err.Error()}
	}
	if !ok {
		return nil, api.Invalid("Jira is not configured", nil)
	}
	return struct {
		JiraKey string  `json:"jira_key"`
		URL     *string `json:"url"`
	}{key, s.BrowseURL(key)}, nil
}

// BrowseURL is the issue's browse link, nil when no Jira host is configured.
func (s *Service) BrowseURL(key string) *string {
	host := strings.TrimSuffix(s.view().Host, "/")
	if host == "" {
		return nil
	}
	u := host + "/browse/" + key
	return &u
}

// RegisterJobs registers the Jira extension's two builtin cron bodies: the mirror (every 5 minutes)
// and the update queue's sweep (every minute).
func RegisterJobs(s *Service) {
	cron.Register("builtin:jira-sync", "*/5 * * * *", s.SyncCron)
	cron.Register("builtin:jira-update-queue-sweep", "* * * * *", s.Sweep)
}
