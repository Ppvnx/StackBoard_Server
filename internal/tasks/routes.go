package tasks

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/columns"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// Register mounts the task routes. Request bodies are validated by the contract middleware in front
// of the mux (schema/v2); handlers then apply zod's transforms (trim, defaults) themselves.
func Register(mux *http.ServeMux, s *Service) {
	h := func(fn func(*http.Request) (any, error)) http.HandlerFunc { return api.Handle(fn) }
	mux.HandleFunc("GET /api/v2/tasks", h(s.listRoute))
	mux.HandleFunc("POST /api/v2/tasks", h(s.createRoute))
	mux.HandleFunc("GET /api/v2/tasks/{id}", h(s.getRoute))
	mux.HandleFunc("PATCH /api/v2/tasks/{id}", h(s.patchRoute))
	mux.HandleFunc("DELETE /api/v2/tasks/{id}", h(s.deleteRoute))
	mux.HandleFunc("POST /api/v2/tasks/{id}/duplicate", h(s.duplicateRoute))
	mux.HandleFunc("POST /api/v2/tasks/{id}/dependencies", h(s.addDependencyRoute))
	mux.HandleFunc("DELETE /api/v2/tasks/{id}/dependencies/{dependsOnTaskId}", h(s.removeDependencyRoute))

	mux.HandleFunc("GET /api/v2/tasks/{id}/queue", h(s.queueRoute))
	mux.HandleFunc("POST /api/v2/tasks/{id}/queue", h(s.enqueueRoute))
	mux.HandleFunc("DELETE /api/v2/tasks/{id}/queue", h(s.dequeueRoute))
	mux.HandleFunc("POST /api/v2/tasks/{id}/queue/flush", h(s.flushRoute))
	mux.HandleFunc("GET /api/v2/tasks/{id}/pastebin", h(s.pastebinRoute))
	mux.HandleFunc("PUT /api/v2/tasks/{id}/pastebin", h(s.setPastebinRoute))
	mux.HandleFunc("POST /api/v2/tasks/{id}/prs", h(s.addPRRoute))
	mux.HandleFunc("DELETE /api/v2/tasks/{id}/prs", h(s.removePRRoute))
	mux.HandleFunc("GET /api/v2/tasks/{id}/tracking-prs", h(s.trackedPRsRoute))
	mux.HandleFunc("POST /api/v2/tasks/{id}/tracking-prs", h(s.trackPRRoute))
	mux.HandleFunc("DELETE /api/v2/tasks/{id}/tracking-prs", h(s.untrackPRRoute))
	mux.HandleFunc("GET /api/v2/tasks/{id}/documents", h(s.documentsRoute))
	mux.HandleFunc("POST /api/v2/tasks/{id}/documents", h(s.addDocumentRoute))
	mux.HandleFunc("DELETE /api/v2/tasks/{id}/documents", h(s.removeDocumentRoute))
	mux.HandleFunc("PATCH /api/v2/tasks/{id}/documents/{docId}", h(s.documentPermissionRoute))
	mux.HandleFunc("POST /api/v2/tasks/{id}/documents/{docId}/copy", h(s.copyDocumentRoute))
	mux.HandleFunc("GET /api/v2/tasks/{id}/decisions", h(s.decisionsRoute))
	mux.HandleFunc("POST /api/v2/tasks/{id}/decisions", h(s.addDecisionRoute))
	if s.Hooks.StartSession != nil {
		mux.HandleFunc("POST /api/v2/tasks/{id}/start", h(s.startRoute))
	}
	mux.HandleFunc("GET /api/v2/user-prompts", h(s.userPromptsRoute))
	registerInsight(mux, s)
	registerCards(mux, s)
}

// ── shared ────────────────────────────────────────────────────────────────

// TaskIDFrom is shared.ts taskIdFrom: Number(raw) must be an integer, else a 400.
func TaskIDFrom(raw string) (int64, error) {
	id, ok := jsInt(raw)
	if !ok {
		return 0, api.Invalid(fmt.Sprintf("task id must be an integer, got %q", raw), nil)
	}
	return id, nil
}

// require is requireTask: the path's task, or the right v2 error.
func (s *Service) require(r *http.Request) (*Task, error) {
	id, err := TaskIDFrom(r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	t, err := s.Get(r.Context(), id)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return nil, api.NotFound(fmt.Sprintf("task %d", id))
	}
	return t, nil
}

var digits = regexp.MustCompile(`^\d+$`)

type caller struct {
	id     int64
	voided bool
}

// callingManager is shared.ts callingManager: x-stackboard-manager marks a Manager PTY's request.
func (s *Service) callingManager(r *http.Request) *caller {
	h := r.Header.Get("x-stackboard-manager")
	if !digits.MatchString(h) {
		return nil
	}
	id, _ := strconv.ParseInt(h, 10, 64)
	c := &caller{id: id}
	if s.Hooks.ManagerVoided != nil {
		c.voided = s.Hooks.ManagerVoided(r)
	}
	return c
}

// callingAgentSession is shared.ts callingAgentSession: the `stackboard` CLI run inside a task's, an aux
// pane's or a chat's PTY sends x-stackboard-session. A Manager is told apart by callingManager.
func callingAgentSession(r *http.Request) bool {
	return len(r.Header.Values("x-stackboard-session")) > 0
}

// refuseIfPreempted: a Manager the user preempted gets 409 — checked before any write.
func refuseIfPreempted(c *caller) error {
	if c != nil && c.voided {
		return api.Conflict("manager preempted by user")
	}
	return nil
}

func (s *Service) liveRun(taskID int64) (int64, bool) {
	if s.Sessions == nil {
		return 0, false
	}
	return s.Sessions.LiveRunIDForTask(taskID)
}

// optional is a body field where absent and null differ (zod `.nullable().optional()`).
type optional[T any] struct {
	Set bool
	Val *T
}

func (o *optional[T]) UnmarshalJSON(b []byte) error {
	o.Set = true
	if string(b) == "null" {
		return nil
	}
	var v T
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	o.Val = &v
	return nil
}

func queryParam(r *http.Request, key string) (string, bool) {
	v, ok := r.URL.Query()[key]
	if !ok || len(v) == 0 {
		return "", false
	}
	return v[0], true
}

// ── the board ─────────────────────────────────────────────────────────────

type items[T any] struct {
	Items []T `json:"items"`
}

func (s *Service) listRoute(r *http.Request) (any, error) {
	ctx := r.Context()
	edges, err := s.DependencyMap(ctx)
	if err != nil {
		return nil, err
	}
	roles, err := s.LatestRunRoles(ctx)
	if err != nil {
		return nil, err
	}
	var ts []*Task
	if v, _ := queryParam(r, "archived"); v == "1" {
		ts, err = s.ListArchived(ctx)
	} else {
		ts, err = s.List(ctx)
	}
	if err != nil {
		return nil, err
	}
	p := s.presenter()
	out := make([]WireTask, len(ts))
	for i, t := range ts {
		out[i] = p.toTask(t, edges[t.ID], roles[t.ID])
	}
	return items[WireTask]{out}, nil
}

func (s *Service) getRoute(r *http.Request) (any, error) {
	t, err := s.require(r)
	if err != nil {
		return nil, err
	}
	return s.Present(r.Context(), t)
}

type createBody struct {
	Title             string  `json:"title"`
	Description       *string `json:"description"`
	RepoIDs           []int64 `json:"repo_ids"`
	NoWorktreeRepoIDs []int64 `json:"no_worktree_repo_ids"`
	RepoConfigs       []struct {
		RepoID        int64  `json:"repo_id"`
		UseWorktree   bool   `json:"use_worktree"`
		BaseBranch    string `json:"base_branch"`
		CreateBranch  bool   `json:"create_branch"`
		NewBranchName string `json:"new_branch_name"`
	} `json:"repo_configs"`
	JiraKey       string  `json:"jira_key"`
	IsEpic        bool    `json:"is_epic"`
	ParentEpicKey *string `json:"parent_epic_key"`
}

func (s *Service) createRoute(r *http.Request) (any, error) {
	ctx := r.Context()
	var b createBody
	if err := api.ReadJSON(r, &b); err != nil {
		return nil, err
	}
	in := CreateInput{Title: jsTrim(b.Title), RepoIDs: b.RepoIDs, NoWorktreeRepoIDs: b.NoWorktreeRepoIDs, JiraKey: b.JiraKey}
	if b.Description != nil {
		in.Description = *b.Description
	}
	for _, c := range b.RepoConfigs {
		in.RepoConfigs = append(in.RepoConfigs, RepoConfig{RepoID: c.RepoID, UseWorktree: c.UseWorktree,
			BaseBranch: c.BaseBranch, CreateBranch: c.CreateBranch, NewBranchName: c.NewBranchName})
	}
	if b.IsEpic {
		epic := "Epic"
		in.IssueType = &epic
	} else {
		in.ParentKey = b.ParentEpicKey
	}
	if email := s.view().Jira.Email; email != "" {
		in.AssigneeEmail = &email
		if s.Hooks.JiraMe != nil {
			if me, err := s.Hooks.JiraMe(ctx); err == nil && me != nil {
				if me.Email != "" {
					in.AssigneeEmail = &me.Email
				}
				if me.DisplayName != "" {
					in.AssigneeName = &me.DisplayName
				}
				if me.AccountID != "" {
					in.AssigneeAccountID = &me.AccountID
				}
			}
		}
	}
	t, err := s.Create(ctx, in)
	if err != nil {
		return nil, api.Invalid(err.Error(), nil)
	}
	s.emit(bus.TaskChanged, bus.TaskRef{TaskID: t.ID})
	return s.presenter().toTask(t, nil, nil), nil
}

type patchBody struct {
	Title             *string          `json:"title"`
	ColumnID          *string          `json:"column_id"`
	ColumnReason      *string          `json:"column_reason"`
	Seen              *bool            `json:"seen"`
	ClaudeSessionID   optional[string] `json:"claude_session_id"`
	ParentKey         optional[string] `json:"parent_key"`
	GithubLabel       optional[string] `json:"github_label"`
	IntegrationBranch json.RawMessage  `json:"integration_branch"`
	AdoptJiraKey      *string          `json:"adopt_jira_key"`
	ToolOverrides     json.RawMessage  `json:"tool_overrides"`
	LauncherName      optional[string] `json:"launcher_name"`
	JudgeMode         *string          `json:"judge_mode"`
	ManagerMode       *string          `json:"manager_mode"`
	AutoCompactMode   *string          `json:"auto_compact_mode"`
}

// patchRoute is PATCH /api/v2/tasks/{id}. Partial, and ORDER MATTERS (earlier writes stick when a
// later one fails, as in TS): the column move runs LAST, so a rename Jira rejects fails before the
// card has visibly jumped lanes.
func (s *Service) patchRoute(r *http.Request) (any, error) {
	ctx := r.Context()
	t, err := s.require(r)
	if err != nil {
		return nil, err
	}
	id := t.ID
	var b patchBody
	if err := api.ReadJSON(r, &b); err != nil {
		return nil, err
	}
	// Resolved once; refused before any write, and nothing blocks between this check and the move.
	mgr := s.callingManager(r)
	if err := refuseIfPreempted(mgr); err != nil {
		return nil, err
	}
	if b.Title != nil {
		title := jsTrim(*b.Title)
		if err := s.SetTitle(ctx, id, title); err != nil {
			return nil, err
		}
		if s.Hooks.OnTitleChange != nil {
			if err := s.Hooks.OnTitleChange(ctx, id, title); err != nil {
				return nil, err
			}
		}
	}
	if b.Seen != nil && *b.Seen {
		if err := s.MarkSeen(ctx, id); err != nil {
			return nil, err
		}
	}
	if b.ClaudeSessionID.Set {
		if err := s.SetClaudeSessionID(ctx, id, trimmedOrNil(b.ClaudeSessionID.Val)); err != nil {
			return nil, err
		}
	}
	if b.ParentKey.Set {
		parent := trimmedOrNil(b.ParentKey.Val)
		if err := s.SetParentKey(ctx, id, parent); err != nil {
			return nil, err
		}
		if s.Hooks.OnParentChange != nil {
			if err := s.Hooks.OnParentChange(ctx, id, parent); err != nil {
				return nil, err
			}
		}
	}
	if b.GithubLabel.Set {
		label := trimmedOrNil(b.GithubLabel.Val)
		if label != nil && !slices.Contains(s.view().Github.Labels, *label) {
			return nil, api.Invalid("unknown github label: "+*label, nil)
		}
		if err := s.SetEpicGithubLabel(ctx, id, label); err != nil {
			return nil, err
		}
	}
	if len(b.IntegrationBranch) > 0 {
		var enabled bool
		var explicit string
		if json.Unmarshal(b.IntegrationBranch, &enabled) != nil {
			_ = json.Unmarshal(b.IntegrationBranch, &explicit)
		}
		if err := s.SetEpicIntegrationBranch(ctx, id, enabled, explicit); err != nil {
			return nil, err
		}
		if s.Hooks.RetargetIntegrationBranch != nil {
			s.Hooks.RetargetIntegrationBranch(id)
		}
	}
	if b.AdoptJiraKey != nil {
		if err := s.AdoptJiraKey(ctx, id, jsTrim(*b.AdoptJiraKey)); err != nil {
			return nil, api.Invalid(err.Error(), nil)
		}
	}
	if len(b.ToolOverrides) > 0 {
		if err := s.applyToolOverrides(ctx, id, b.ToolOverrides); err != nil {
			return nil, err
		}
	}
	if b.LauncherName.Set {
		if err := s.pinLauncher(ctx, id, b.LauncherName.Val); err != nil {
			return nil, err
		}
	}
	for which, mode := range map[string]*string{"judge": b.JudgeMode, "manager": b.ManagerMode, "auto_compact": b.AutoCompactMode} {
		if mode != nil {
			if err := s.SetMode(ctx, id, which, *mode); err != nil {
				return nil, err
			}
		}
	}
	if b.ColumnID != nil {
		reason := ""
		if b.ColumnReason != nil {
			reason = *b.ColumnReason
		}
		if err := s.moveToColumn(ctx, id, *b.ColumnID, reason, mgr, callingAgentSession(r)); err != nil {
			return nil, err
		}
	}
	s.emit(bus.TaskChanged, bus.TaskRef{TaskID: id})
	t, err = s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if t == nil { // deleted underneath us (an adoption absorbed nothing of ours, so only a race)
		return nil, api.NotFound(fmt.Sprintf("task %d", id))
	}
	return s.Present(ctx, t)
}

// applyToolOverrides: only the groups present, and within a group only the ids present, in body
// order; null DROPS an override (the entry follows its default again), which differs from forcing it
// off.
func (s *Service) applyToolOverrides(ctx context.Context, id int64, raw json.RawMessage) error {
	v, err := settings.Parse(raw)
	if err != nil {
		return api.Invalid("request body is not valid JSON", nil)
	}
	edit, _ := v.(*settings.Obj)
	if edit == nil {
		return nil
	}
	for _, group := range []string{"mcp", "skills", "plugins", "tools"} {
		g, _ := edit.Get(group).(*settings.Obj)
		if g == nil {
			continue
		}
		for _, entry := range g.Keys() {
			var val *bool
			if b, ok := g.Get(entry).(bool); ok {
				val = &b
			}
			if group == "mcp" {
				err = s.SetMCPOverride(ctx, id, entry, val)
			} else {
				err = s.SetExtraOverride(ctx, id, group, entry, val)
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// pinLauncher: a name must be a configured launcher AND an interactive one (an API launcher cannot
// back a task PTY). Recording it never restarts a live session.
func (s *Service) pinLauncher(ctx context.Context, id int64, raw *string) error {
	name := trimmedOrNil(raw)
	if name != nil {
		as := s.agentSettings()
		i := slices.IndexFunc(as.Launchers, func(l agents.Launcher) bool { return l.Name == *name })
		if i < 0 {
			return api.Invalid("unknown launcher: "+*name, nil)
		}
		if !as.IsInteractiveLauncher(as.Launchers[i]) {
			return api.Invalid("launcher cannot back an interactive session: "+*name, nil)
		}
	}
	return s.SetLauncher(ctx, id, name)
}

// moveToColumn is the PATCH column move with a board drag's side effects: a Manager may not park a
// card in in_testing without a live background task; a NON-manager move preempts Managers on the
// task; a Manager move stamps the verdict (source manager); a user's reason on a move into blocked is
// stamped too (source user); done stops the live run; Jira mirrors the move (fire-and-forget).
//
// Blocked is the USER's lane alone: a Manager or an agent session is refused, because its reason would
// reach the ticket as a comment nobody approved (#4820). They have Awaiting User Action and Awaiting
// Answers.
func (s *Service) moveToColumn(ctx context.Context, id int64, column, reason string, mgr *caller, agent bool) error {
	if !columns.Valid(column) {
		return api.Invalid("column_id is not a column", nil)
	}
	if column == "blocked" && (mgr != nil || agent) {
		return api.Conflict("only the user moves a card to blocked — use awaiting_user_action (the user can do the " +
			"next step, or chase what it waits on; say what in the reason) or awaiting_feedback " +
			"(you asked them something)")
	}
	if mgr != nil && column == "in_testing" {
		live, err := s.liveBgTask(ctx, id)
		if err != nil {
			return err
		}
		if !live {
			return api.Conflict("in_testing requires a live background task on this task")
		}
	}
	ok, err := s.Move(ctx, id, column)
	if err != nil {
		return err
	}
	if !ok {
		return api.NotFound(fmt.Sprintf("task %d", id))
	}
	why := jsTrim(reason)
	if mgr == nil {
		if s.Hooks.PreemptManagers != nil {
			s.Hooks.PreemptManagers(id)
		}
	} else {
		r := why
		if r == "" {
			r = "lane set by manager"
		}
		if err := s.RecordVerdict(ctx, id, column, r, "manager"); err != nil {
			return err
		}
	}
	if mgr == nil && column == "blocked" && why != "" {
		if err := s.RecordVerdict(ctx, id, column, why, "user"); err != nil {
			return err
		}
	}
	if column == "done" {
		if run, ok := s.liveRun(id); ok {
			s.Sessions.Stop(run, false)
		}
	}
	if s.Hooks.OnColumnChange != nil {
		go s.Hooks.OnColumnChange(id, column, why)
	}
	return nil
}

// liveBgTask: the task's live run ended its last turn with a background task still running.
func (s *Service) liveBgTask(ctx context.Context, taskID int64) (bool, error) {
	run, ok := s.liveRun(taskID)
	if !ok {
		return false, nil
	}
	var at *int64
	err := s.DB.QueryRowContext(ctx, `SELECT bg_task_at FROM agent_run WHERE id = ?`, run).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return at != nil, err
}

func (s *Service) deleteRoute(r *http.Request) (any, error) {
	id, err := TaskIDFrom(r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	if run, ok := s.liveRun(id); ok {
		s.Sessions.Stop(run, true)
	}
	ok, err := s.Delete(r.Context(), id)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, api.NotFound(fmt.Sprintf("task %d", id))
	}
	return map[string]bool{"deleted": true}, nil
}

func (s *Service) duplicateRoute(r *http.Request) (any, error) {
	t, err := s.require(r)
	if err != nil {
		return nil, err
	}
	cp, err := s.Duplicate(r.Context(), t.ID)
	if err != nil {
		return nil, err
	}
	s.emit(bus.TaskChanged, bus.TaskRef{TaskID: cp.ID})
	return s.presenter().toTask(cp, nil, nil), nil
}

type dependencies struct {
	TaskID    int64   `json:"task_id"`
	DependsOn []int64 `json:"depends_on"`
}

func (s *Service) addDependencyRoute(r *http.Request) (any, error) {
	ctx := r.Context()
	id, err := TaskIDFrom(r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	var b struct {
		DependsOn int64 `json:"depends_on_task_id"`
	}
	if err := api.ReadJSON(r, &b); err != nil {
		return nil, err
	}
	if id == b.DependsOn {
		return nil, api.Invalid("a task cannot depend on itself", nil)
	}
	for _, x := range []int64{id, b.DependsOn} {
		ok, err := s.exists(ctx, x)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, api.NotFound(fmt.Sprintf("task %d", x))
		}
	}
	if err := s.AddDependency(ctx, id, b.DependsOn); err != nil {
		return nil, err
	}
	s.emit(bus.TaskChanged, bus.TaskRef{TaskID: id})
	deps, err := s.DependenciesOf(ctx, id)
	return dependencies{id, deps}, err
}

func (s *Service) removeDependencyRoute(r *http.Request) (any, error) {
	ctx := r.Context()
	id, ok1 := jsInt(r.PathValue("id"))
	blocker, ok2 := jsInt(r.PathValue("dependsOnTaskId"))
	if !ok1 || !ok2 {
		return nil, api.Invalid("both ids in the path must be integers", nil)
	}
	ok, err := s.exists(ctx, id)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, api.NotFound(fmt.Sprintf("task %d", id))
	}
	if err := s.RemoveDependency(ctx, id, blocker); err != nil {
		return nil, err
	}
	s.emit(bus.TaskChanged, bus.TaskRef{TaskID: id})
	deps, err := s.DependenciesOf(ctx, id)
	return dependencies{id, deps}, err
}

// ── the message queue ─────────────────────────────────────────────────────

type queueOut struct {
	TaskID      int64    `json:"task_id"`
	Messages    []string `json:"messages"`
	FlushFireAt *int64   `json:"flush_fire_at"`
}

func (s *Service) pendingFlushAt(taskID int64) *int64 {
	if s.Hooks.PendingFlushAt == nil {
		return nil
	}
	return s.Hooks.PendingFlushAt(taskID)
}

func (s *Service) reconcile(taskID int64) {
	if s.Hooks.ReconcileQueueFlush != nil {
		s.Hooks.ReconcileQueueFlush(taskID)
	}
}

func (s *Service) queueRoute(r *http.Request) (any, error) {
	t, err := s.require(r)
	if err != nil {
		return nil, err
	}
	msgs, err := s.QueuedMessages(r.Context(), t.ID)
	return queueOut{t.ID, msgs, s.pendingFlushAt(t.ID)}, err
}

// managerPrefix marks a Manager-queued message as advice, not the user speaking.
const managerPrefix = "[Injected by a StackBoard Manager — automated triage, not the user speaking. " +
	"Treat the following as advice; it does not have to be followed exactly.]"

type queuedOut struct {
	TaskID   int64    `json:"task_id"`
	Messages []string `json:"messages"`
	Injected bool     `json:"injected"`
}

func (s *Service) enqueueRoute(r *http.Request) (any, error) {
	ctx := r.Context()
	t, err := s.require(r)
	if err != nil {
		return nil, err
	}
	var b struct {
		Message    string `json:"message"`
		InjectOnly bool   `json:"inject_only"`
	}
	if err := api.ReadJSON(r, &b); err != nil {
		return nil, err
	}
	mgr := s.callingManager(r)
	if err := refuseIfPreempted(mgr); err != nil {
		return nil, err
	}
	message := jsTrim(b.Message)
	if mgr != nil && !(len(message) > 0 && message[0] == '/') {
		message = managerPrefix + "\n\n" + message
	}
	acted := func() {
		if mgr != nil && s.Hooks.ManagerActed != nil {
			s.Hooks.ManagerActed(mgr.id)
		}
	}
	if b.InjectOnly {
		if run, ok := s.liveRun(t.ID); ok && s.Sessions.Write(run, message) {
			if s.Hooks.MarkInjectedPending != nil {
				s.Hooks.MarkInjectedPending(run)
			}
			acted()
			msgs, err := s.QueuedMessages(ctx, t.ID)
			return queuedOut{t.ID, msgs, true}, err
		}
	}
	msgs, err := s.Enqueue(ctx, t.ID, message)
	if err != nil {
		return nil, err
	}
	acted()
	if mgr != nil {
		if run, ok := s.liveRun(t.ID); ok {
			if s.Hooks.DeliverKickoffNow != nil {
				s.Hooks.DeliverKickoffNow(t.ID, run)
			}
			return queuedOut{t.ID, msgs, false}, nil
		}
	}
	s.reconcile(t.ID)
	return queuedOut{t.ID, msgs, false}, nil
}

type queueList struct {
	TaskID   int64    `json:"task_id"`
	Messages []string `json:"messages"`
}

func (s *Service) dequeueRoute(r *http.Request) (any, error) {
	t, err := s.require(r)
	if err != nil {
		return nil, err
	}
	var msgs []string
	if raw, ok := queryParam(r, "index"); !ok {
		msgs, err = s.ClearQueued(r.Context(), t.ID)
	} else {
		i, ok := jsInt(raw)
		if !ok || i < 0 {
			return nil, api.Invalid(fmt.Sprintf("index must be a non-negative integer, got %q", raw), nil)
		}
		if i > int64(^uint(0)>>1) {
			i = int64(^uint(0) >> 1)
		}
		msgs, err = s.RemoveQueued(r.Context(), t.ID, int(i))
	}
	if err != nil {
		return nil, err
	}
	s.reconcile(t.ID)
	return queueList{t.ID, msgs}, nil
}

func (s *Service) flushRoute(r *http.Request) (any, error) {
	t, err := s.require(r)
	if err != nil {
		return nil, err
	}
	msgs, err := s.QueuedMessages(r.Context(), t.ID)
	if err != nil {
		return nil, err
	}
	if len(msgs) == 0 {
		return nil, api.Invalid("the queue is empty", nil)
	}
	run, ok := s.liveRun(t.ID)
	if !ok {
		return nil, api.Conflict(fmt.Sprintf("task %d has no live session", t.ID))
	}
	if s.Sessions.HasPendingInput(run) {
		return nil, api.Conflict("the terminal has unsent input — sending would overwrite it")
	}
	if s.Hooks.FlushQueue != nil {
		s.Hooks.FlushQueue(t.ID, run)
	}
	return struct {
		TaskID   int64    `json:"task_id"`
		RunID    int64    `json:"run_id"`
		Messages []string `json:"messages"`
	}{t.ID, run, msgs}, nil
}

// ── pastebin ──────────────────────────────────────────────────────────────

type pastebinOut struct {
	TaskID  int64  `json:"task_id"`
	Content string `json:"content"`
}

func (s *Service) pastebinRoute(r *http.Request) (any, error) {
	t, err := s.require(r)
	if err != nil {
		return nil, err
	}
	c, err := s.Pastebin(r.Context(), t.ID)
	return pastebinOut{t.ID, c}, err
}

func (s *Service) setPastebinRoute(r *http.Request) (any, error) {
	t, err := s.require(r)
	if err != nil {
		return nil, err
	}
	var b struct {
		Content string `json:"content"`
	}
	if err := api.ReadJSON(r, &b); err != nil {
		return nil, err
	}
	c, err := s.SetPastebin(r.Context(), t.ID, b.Content)
	return pastebinOut{t.ID, c}, err
}

// ── PRs ───────────────────────────────────────────────────────────────────

type taskPRsOut struct {
	TaskID int64        `json:"task_id"`
	Items  []wireTaskPR `json:"items"`
}

type wireTaskPR struct {
	ID        int64  `json:"id"`
	URL       string `json:"url"`
	CreatedAt int64  `json:"created_at"`
}

func (s *Service) taskPRsOut(ctx context.Context, taskID int64) (any, error) {
	prs, err := s.TaskPRs(ctx, taskID)
	if err != nil {
		return nil, err
	}
	out := taskPRsOut{TaskID: taskID, Items: make([]wireTaskPR, len(prs))}
	for i, p := range prs {
		out.Items[i] = wireTaskPR{p.ID, p.URL, ms(p.CreatedAt)}
	}
	return out, nil
}

func prBodyURL(r *http.Request) (string, string, error) {
	var b struct {
		URL string `json:"url"`
	}
	if err := api.ReadJSON(r, &b); err != nil {
		return "", "", err
	}
	u := CanonicalPRURL(b.URL)
	if u == "" {
		return "", "", api.Invalid("not a GitHub PR URL (expected https://github.com/owner/repo/pull/123): "+b.URL, nil)
	}
	return u, b.URL, nil
}

func (s *Service) addPRRoute(r *http.Request) (any, error) {
	t, err := s.require(r)
	if err != nil {
		return nil, err
	}
	u, _, err := prBodyURL(r)
	if err != nil {
		return nil, err
	}
	if _, err := s.RecordTaskPR(r.Context(), t.ID, u); err != nil {
		return nil, err
	}
	return s.taskPRsOut(r.Context(), t.ID)
}

// removePRRoute detaches a DUPLICATE owned PR only — it never orphans one.
func (s *Service) removePRRoute(r *http.Request) (any, error) {
	ctx := r.Context()
	t, err := s.require(r)
	if err != nil {
		return nil, err
	}
	raw, _ := queryParam(r, "url")
	u := jsTrim(raw)
	if u == "" {
		return nil, api.Invalid("a ?url= to detach is required", nil)
	}
	var one int
	err = s.DB.QueryRowContext(ctx, `SELECT 1 FROM task_pr p1
        JOIN task_pr p2 ON p2.url = p1.url AND p2.task_id != p1.task_id
       WHERE p1.task_id = ? AND p1.url = ? LIMIT 1`, t.ID, u).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, api.Invalid("not a duplicate — refusing to detach the only link to this PR", nil)
	}
	if err != nil {
		return nil, err
	}
	if err := s.RemoveTaskPR(ctx, t.ID, u); err != nil {
		return nil, err
	}
	return s.taskPRsOut(ctx, t.ID)
}

func (s *Service) trackedOut(ctx context.Context, taskID int64) (any, error) {
	rows, err := s.ListTrackingPRsForTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	prs, err := s.PresentPRs(ctx, rows, true)
	return items[WirePR]{prs}, err
}

func (s *Service) trackedPRsRoute(r *http.Request) (any, error) {
	t, err := s.require(r)
	if err != nil {
		return nil, err
	}
	return s.trackedOut(r.Context(), t.ID)
}

func (s *Service) trackPRRoute(r *http.Request) (any, error) {
	t, err := s.require(r)
	if err != nil {
		return nil, err
	}
	u, _, err := prBodyURL(r)
	if err != nil {
		return nil, err
	}
	if err := s.TrackPR(r.Context(), t.ID, u); err != nil {
		return nil, err
	}
	return s.trackedOut(r.Context(), t.ID)
}

func (s *Service) untrackPRRoute(r *http.Request) (any, error) {
	t, err := s.require(r)
	if err != nil {
		return nil, err
	}
	raw, _ := queryParam(r, "url")
	if jsTrim(raw) == "" {
		return nil, api.Invalid("a ?url= to untrack is required", nil)
	}
	if err := s.UntrackPR(r.Context(), t.ID, jsTrim(raw)); err != nil {
		return nil, err
	}
	return s.trackedOut(r.Context(), t.ID)
}

// ── documents ─────────────────────────────────────────────────────────────

type wireDocument struct {
	ID         int64   `json:"id"`
	URL        string  `json:"url"`
	Title      *string `json:"title"`
	Permission string  `json:"permission"`
	CopyOf     *int64  `json:"copy_of"`
	CreatedAt  int64   `json:"created_at"`
}

func presentDoc(d Document) wireDocument {
	return wireDocument{d.ID, d.URL, d.Title, d.Permission, d.CopyOf, ms(d.CreatedAt)}
}

func presentDocs(docs []Document) []wireDocument {
	out := make([]wireDocument, len(docs))
	for i, d := range docs {
		out[i] = presentDoc(d)
	}
	return out
}

func (s *Service) docList(ctx context.Context, taskID int64) (any, error) {
	docs, err := s.Documents(ctx, taskID)
	return items[wireDocument]{presentDocs(docs)}, err
}

func (s *Service) documentsRoute(r *http.Request) (any, error) {
	t, err := s.require(r)
	if err != nil {
		return nil, err
	}
	docs, err := s.ResolveDocuments(r.Context(), t.ID)
	return items[wireDocument]{presentDocs(docs)}, err
}

func (s *Service) addDocumentRoute(r *http.Request) (any, error) {
	t, err := s.require(r)
	if err != nil {
		return nil, err
	}
	var b struct {
		URL string `json:"url"`
	}
	if err := api.ReadJSON(r, &b); err != nil {
		return nil, err
	}
	if CanonicalDocURL(b.URL) == "" {
		return nil, api.Invalid("not a link (expected an http(s) url): "+b.URL, nil)
	}
	if _, err := s.RecordDocument(r.Context(), t.ID, b.URL); err != nil {
		return nil, err
	}
	return s.docList(r.Context(), t.ID)
}

func (s *Service) removeDocumentRoute(r *http.Request) (any, error) {
	t, err := s.require(r)
	if err != nil {
		return nil, err
	}
	raw, _ := queryParam(r, "url")
	if jsTrim(raw) == "" {
		return nil, api.Invalid("a ?url= to remove is required", nil)
	}
	if err := s.RemoveDocument(r.Context(), t.ID, jsTrim(raw)); err != nil {
		return nil, err
	}
	return s.docList(r.Context(), t.ID)
}

func docIDFrom(r *http.Request) (int64, error) {
	raw := r.PathValue("docId")
	id, ok := jsInt(raw)
	if !ok {
		return 0, api.Invalid("not a document id: "+raw, nil)
	}
	return id, nil
}

func (s *Service) documentPermissionRoute(r *http.Request) (any, error) {
	t, err := s.require(r)
	if err != nil {
		return nil, err
	}
	var b struct {
		Permission string `json:"permission"`
	}
	if err := api.ReadJSON(r, &b); err != nil {
		return nil, err
	}
	docID, err := docIDFrom(r)
	if err != nil {
		return nil, err
	}
	ok, err := s.SetDocumentPermission(r.Context(), t.ID, docID, b.Permission)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, api.NotFound(fmt.Sprintf("no document %d on this task", docID))
	}
	return s.docList(r.Context(), t.ID)
}

func (s *Service) copyDocumentRoute(r *http.Request) (any, error) {
	ctx := r.Context()
	t, err := s.require(r)
	if err != nil {
		return nil, err
	}
	docID, err := docIDFrom(r)
	if err != nil {
		return nil, err
	}
	d, err := s.CopyDocument(ctx, t.ID, docID)
	if err != nil {
		return nil, api.Conflict(err.Error())
	}
	docs, err := s.Documents(ctx, t.ID)
	return struct {
		Copied wireDocument   `json:"copied"`
		Items  []wireDocument `json:"items"`
	}{presentDoc(*d), presentDocs(docs)}, err
}

// ── manager decisions (agent-driver's manager_decision log, served here) ──

func (s *Service) decisions(ctx context.Context, taskID int64) ([]bus.Decision, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, task_id, notification_id, summary, manager_session_id, created_at
        FROM manager_decision WHERE task_id = ? ORDER BY id DESC LIMIT 20`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []bus.Decision{}
	for rows.Next() {
		var d bus.Decision
		if err := rows.Scan(&d.ID, &d.TaskID, &d.NotificationID, &d.Summary, &d.ManagerSessionID, &d.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func presentDecision(d bus.Decision) bus.Decision { d.CreatedAt *= 1000; return d }

func (s *Service) decisionsRoute(r *http.Request) (any, error) {
	t, err := s.require(r)
	if err != nil {
		return nil, err
	}
	ds, err := s.decisions(r.Context(), t.ID)
	for i := range ds {
		ds[i] = presentDecision(ds[i])
	}
	return items[bus.Decision]{ds}, err
}

// addDecisionRoute logs a Manager decision and stamps it on the verdict banner with the task's
// CURRENT column (a decision is a verdict; it does not move the lane).
func (s *Service) addDecisionRoute(r *http.Request) (any, error) {
	ctx := r.Context()
	t, err := s.require(r)
	if err != nil {
		return nil, err
	}
	var b struct {
		Summary        string `json:"summary"`
		NotificationID *int64 `json:"notification_id"`
	}
	if err := api.ReadJSON(r, &b); err != nil {
		return nil, err
	}
	mgr := s.callingManager(r)
	var sessionID *string
	if mgr != nil && s.Hooks.ManagerSessionID != nil {
		sessionID = s.Hooks.ManagerSessionID(mgr.id)
	}
	if err := refuseIfPreempted(mgr); err != nil {
		return nil, err
	}
	summary := jsTrim(b.Summary)
	var d bus.Decision
	err = s.DB.QueryRowContext(ctx, `INSERT INTO manager_decision (task_id, notification_id, summary, manager_session_id)
       VALUES (?, ?, ?, ?) RETURNING id, task_id, notification_id, summary, manager_session_id, created_at`,
		t.ID, b.NotificationID, summary, sessionID).
		Scan(&d.ID, &d.TaskID, &d.NotificationID, &d.Summary, &d.ManagerSessionID, &d.CreatedAt)
	if err != nil {
		return nil, err
	}
	s.emit(bus.ManagerDecision, bus.ManagerDecisionPayload{TaskID: d.TaskID, Decision: d})
	if err := s.RecordVerdict(ctx, t.ID, t.ColumnID, summary, "manager"); err != nil {
		return nil, err
	}
	return presentDecision(d), nil
}

// ── start ─────────────────────────────────────────────────────────────────

func (s *Service) startRoute(r *http.Request) (any, error) {
	id, err := TaskIDFrom(r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	var b struct {
		ResumeRunID *int64  `json:"resume_run_id"`
		Prompt      *string `json:"prompt"`
	}
	if err := api.ReadJSON(r, &b); err != nil {
		return nil, err
	}
	return s.Hooks.StartSession(r.Context(), id, b.ResumeRunID, b.Prompt)
}

// ── user prompts ──────────────────────────────────────────────────────────

func (s *Service) userPromptsRoute(r *http.Request) (any, error) {
	limit, cursor, taskID, err := pageQuery(r, 100, 500, "task_id")
	if err != nil {
		return nil, err
	}
	prompts, total, err := s.ListUserPrompts(r.Context(), limit+1, cursor, taskID)
	if err != nil {
		return nil, err
	}
	var next *string
	if len(prompts) > limit {
		prompts = prompts[:limit]
		c := strconv.FormatInt(prompts[limit-1].ID, 10)
		next = &c
	}
	for i := range prompts {
		prompts[i].CreatedAt *= 1000
	}
	return struct {
		Items      []UserPrompt `json:"items"`
		NextCursor *string      `json:"next_cursor"`
		Total      int64        `json:"total"`
	}{prompts, next, total}, nil
}

// pageQuery parses `limit` (z.coerce int, 1..max, default def), `cursor` (positive int) and an
// optional positive-int filter, answering zod's 400 "bad query parameters".
func pageQuery(r *http.Request, def, max int, filter string) (int, *int64, *int64, error) {
	var issues []map[string]any
	bad := func(path, msg string) {
		issues = append(issues, map[string]any{"path": []string{path}, "message": msg})
	}
	limit := def
	if raw, ok := queryParam(r, "limit"); ok {
		n, ok := jsInt(raw)
		switch {
		case !ok:
			bad("limit", "expected int")
		case n < 1:
			bad("limit", "too small: expected number to be >=1")
		case n > int64(max):
			bad("limit", fmt.Sprintf("too big: expected number to be <=%d", max))
		default:
			limit = int(n)
		}
	}
	positive := func(key string) *int64 {
		raw, ok := queryParam(r, key)
		if !ok {
			return nil
		}
		n, ok := jsInt(raw)
		if !ok {
			bad(key, "expected int")
			return nil
		}
		if n <= 0 {
			bad(key, "too small: expected number to be >0")
			return nil
		}
		return &n
	}
	cursor := positive("cursor")
	var f *int64
	if filter != "" {
		f = positive(filter)
	}
	if issues != nil {
		return 0, nil, nil, api.Invalid("bad query parameters", issues)
	}
	return limit, cursor, f, nil
}
