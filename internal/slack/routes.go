package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/oneshot"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// Register mounts /api/v2/slack (the feed, the queue, the sent log, the connection) and the task
// page's /api/v2/tasks/{id}/slack-threads. Request bodies are checked by the contract (schema/v2)
// before a handler runs; the handlers do what zod's parse also did (trim, defaults).
func Register(mux *http.ServeMux, s *Service) {
	h := func(fn func(*http.Request) (any, error)) http.HandlerFunc { return api.Handle(fn) }
	mux.HandleFunc("GET /api/v2/slack/conversations", h(s.listRoute))
	mux.HandleFunc("GET /api/v2/slack/conversations/{id}", h(s.getRoute))
	mux.HandleFunc("PATCH /api/v2/slack/conversations/{id}", h(s.patchRoute))
	mux.HandleFunc("POST /api/v2/slack/conversations/read-all", h(s.readAllRoute))
	mux.HandleFunc("POST /api/v2/slack/conversations/refresh", h(s.refreshRoute))
	mux.HandleFunc("POST /api/v2/slack/conversations/{id}/refetch", h(s.refetchRoute))
	mux.HandleFunc("POST /api/v2/slack/conversations/{id}/replies", h(s.replyRoute))
	mux.HandleFunc("POST /api/v2/slack/conversations/{id}/reply-suggestion", h(s.replySuggestionRoute))
	mux.HandleFunc("POST /api/v2/slack/conversations/{id}/link-suggestion", h(s.linkSuggestionRoute))
	mux.HandleFunc("POST /api/v2/slack/conversations/{id}/title-suggestion", h(s.titleSuggestionRoute))
	mux.HandleFunc("POST /api/v2/slack/conversations/{id}/jira-issue", h(s.jiraIssueRoute))
	mux.HandleFunc("GET /api/v2/slack/queue", h(s.queueRoute))
	mux.HandleFunc("POST /api/v2/slack/queue/{id}/approve", h(s.approveRoute))
	mux.HandleFunc("POST /api/v2/slack/queue/{id}/cancel", h(s.cancelRoute))
	mux.HandleFunc("GET /api/v2/slack/sent", h(s.sentRoute))
	mux.HandleFunc("GET /api/v2/slack/connection", h(s.connectionRoute))
	mux.HandleFunc("POST /api/v2/slack/connection-test", h(s.connectionTestRoute))
	mux.HandleFunc("GET /api/v2/slack/users", h(s.usersRoute))
	mux.HandleFunc("GET /api/v2/slack/emoji", h(s.emojiRoute))
	mux.HandleFunc("GET /api/v2/tasks/{id}/slack-threads", h(s.taskThreadsRoute))
	mux.HandleFunc("POST /api/v2/tasks/{id}/slack-threads", h(s.addTaskThreadRoute))
}

// Conflict is slackConflict: a Slack rejection is a 409 — the request is fine, the CONNECTION is in
// a state that forbids the call.
func Conflict(err error) error {
	var e *APIError
	if errors.As(err, &e) {
		return api.Conflict("slack rejected the call: " + e.Code)
	}
	return api.Conflict(err.Error())
}

func (s *Service) mustGet(ctx context.Context, r *http.Request) (*Activity, error) {
	id, err := api.PathID(r, "id", "slack conversation")
	if err != nil {
		return nil, err
	}
	it, err := s.Store.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if it == nil {
		return nil, api.NotFound(fmt.Sprintf("slack conversation %d", id))
	}
	return it, nil
}

func (s *Service) page(ctx context.Context, rows []*Activity, limit int) api.PagedCollection[WireConversation] {
	p := api.Page(rows, limit, func(a *Activity) string { return cursorOf(a.CreatedAt, a.ID) })
	ids := s.taskIDs(ctx)
	items := make([]WireConversation, len(p.Items))
	for i, a := range p.Items {
		items[i] = PresentConversation(a, ids)
	}
	return api.PagedCollection[WireConversation]{Items: items, NextCursor: p.NextCursor}
}

// listRoute: the feed, newest first, composite cursor; ?linked=1 narrows to rows linked to a task
// (NOT a prefix of the feed — they survive retention), cut in memory on the same cursor.
func (s *Service) listRoute(r *http.Request) (any, error) {
	q := api.NewQuery(r)
	pp, _ := q.PageParams()
	linkedRaw, hasLinked := q.String("linked", 0)
	var details []any
	for _, is := range q.Issues() {
		details = append(details, is)
	}
	if hasLinked && linkedRaw != "1" && linkedRaw != "true" && linkedRaw != "0" && linkedRaw != "false" {
		details = append(details, linkedIssue())
	}
	if len(details) > 0 {
		return nil, api.Invalid("bad query parameters", details)
	}
	before, err := ParseCursor(pp.Cursor)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	var rows []*Activity
	if linkedRaw == "1" || linkedRaw == "true" {
		all, err := s.ListLinked(ctx)
		if err != nil {
			return nil, err
		}
		for _, a := range all {
			if before == nil || a.CreatedAt < before.CreatedAt || (a.CreatedAt == before.CreatedAt && a.ID < before.ID) {
				rows = append(rows, a)
				if len(rows) == pp.Limit+1 {
					break
				}
			}
		}
	} else if rows, err = s.Store.List(ctx, pp.Limit+1, before); err != nil {
		return nil, err
	}
	return s.page(ctx, rows, pp.Limit), nil
}

// linkedIssue is zod's issue for a `linked` that is none of its four literals (an invalid_union).
func linkedIssue() *settings.Obj {
	var branches []any
	for _, lit := range []string{"1", "true", "0", "false"} {
		branches = append(branches, []any{settings.NewObj("code", "invalid_value", "values", []any{lit}, "path", []any{},
			"message", `Invalid input: expected "`+lit+`"`)})
	}
	return settings.NewObj("code", "invalid_union", "errors", branches, "path", []any{"linked"}, "message", "Invalid input")
}

func (s *Service) getRoute(r *http.Request) (any, error) {
	it, err := s.mustGet(r.Context(), r)
	if err != nil {
		return nil, err
	}
	return PresentConversation(it, s.taskIDs(r.Context())), nil
}

// patchRoute: read, resolved and the task link — only what is sent changes. Linking keeps the Jira
// ticket's link comment in step (best-effort; SB- keys never round-trip). action_item_id: the link
// was made for ONE item — only it closes, and a thread that already has a key keeps it.
func (s *Service) patchRoute(r *http.Request) (any, error) {
	ctx := r.Context()
	var body struct {
		Read         *bool           `json:"read"`
		Resolved     *bool           `json:"resolved"`
		TaskID       json.RawMessage `json:"task_id"`
		ActionItemID *int64          `json:"action_item_id"`
	}
	if err := api.ReadJSON(r, &body); err != nil {
		return nil, err
	}
	it, err := s.mustGet(ctx, r)
	if err != nil {
		return nil, err
	}
	if body.Read != nil {
		if err := s.Store.MarkRead(ctx, it.ID, *body.Read); err != nil {
			return nil, err
		}
	}
	if body.Resolved != nil {
		if err := s.Store.MarkResolved(ctx, it.ID, *body.Resolved); err != nil {
			return nil, err
		}
	}
	switch raw := strings.TrimSpace(string(body.TaskID)); {
	case raw == "null":
		if k := deref(it.JiraKey); k != "" && !strings.HasPrefix(k, "SB-") && it.Permalink != nil && s.Deps.Jira != nil {
			_ = s.Deps.Jira.RemoveSlackLinkComment(ctx, k, *it.Permalink) // the local unlink still proceeds
		}
		if err := s.Store.SetJiraKey(ctx, it.ID, nil); err != nil {
			return nil, err
		}
	case raw != "":
		var taskID int64
		_ = json.Unmarshal(body.TaskID, &taskID)
		t, err := s.Tasks.Get(ctx, taskID)
		if err != nil {
			return nil, err
		}
		if t == nil {
			return nil, api.NotFound(fmt.Sprintf("task %d", taskID))
		}
		if body.ActionItemID == nil || it.JiraKey == nil {
			if err := s.Store.SetJiraKey(ctx, it.ID, &t.JiraKey); err != nil {
				return nil, err
			}
		}
		s.closeItems(ctx, body.ActionItemID, it.ID, t.ID)
		if it.Permalink != nil {
			_ = s.Tasks.BackfillSlackPermalink(ctx, t.ID, *it.Permalink)
			if t.JiraKey != "" && !strings.HasPrefix(t.JiraKey, "SB-") && s.Deps.Jira != nil {
				_ = s.Deps.Jira.CommentSlackLink(ctx, t.JiraKey, *it.Permalink) // a nicety; the link succeeded
			}
		}
	}
	fresh, err := s.Store.Get(ctx, it.ID)
	if err != nil {
		return nil, err
	}
	if fresh == nil {
		return nil, api.NotFound(fmt.Sprintf("slack conversation %d", it.ID))
	}
	return PresentConversation(fresh, s.taskIDs(ctx)), nil
}

// closeItems: the thread now has the task a pending `task` action item asked for — that one item
// when the click named it, otherwise every ask on the conversation.
func (s *Service) closeItems(ctx context.Context, itemID *int64, convID, taskID int64) {
	if s.Items == nil {
		return
	}
	if itemID != nil {
		s.Items.CloseTaskItem(ctx, *itemID, taskID)
	} else {
		s.Items.CloseTaskItemsForConversation(ctx, convID, taskID)
	}
}

func (s *Service) readAllRoute(r *http.Request) (any, error) {
	n, err := s.Store.MarkAllRead(r.Context())
	if err != nil {
		return nil, err
	}
	return map[string]int64{"marked_read": n}, nil
}

// cronErrorHint is the human-facing failure line of a cron run log: the trailing `[cron] error: …`,
// else the last non-empty line, else "refresh failed".
func cronErrorHint(logText string) string {
	var lines []string
	for _, l := range strings.Split(logText, "\n") {
		if t := api.JSTrim(l); t != "" {
			lines = append(lines, t)
		}
	}
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.HasPrefix(lines[i], "[cron] error:") {
			return api.JSTrim(strings.TrimPrefix(lines[i], "[cron] error:"))
		}
	}
	if len(lines) > 0 {
		return lines[len(lines)-1]
	}
	return "refresh failed"
}

// refreshRoute runs builtin:slack-activity THROUGH the cron engine (recorded on the Cron page, never
// stacked on a running tick — a running pass answers with the feed as it stands), then the first page.
func (s *Service) refreshRoute(r *http.Request) (any, error) {
	ctx := r.Context()
	if s.Deps.RunBuiltinsNow != nil {
		res := s.Deps.RunBuiltinsNow(context.WithoutCancel(ctx), []string{"builtin:slack-activity"})
		if len(res) > 0 && res[0].Status != nil && *res[0].Status == "failed" {
			return nil, &api.Error{Code: api.CodeInternal, Message: cronErrorHint(res[0].Log)}
		}
	}
	q := api.NewQuery(r)
	pp, _ := q.PageParams()
	if pp.Limit == 0 {
		pp.Limit = 100
	}
	rows, err := s.Store.List(ctx, pp.Limit+1, nil)
	if err != nil {
		return nil, err
	}
	return s.page(ctx, rows, pp.Limit), nil
}

func (s *Service) refetchRoute(r *http.Request) (any, error) {
	ctx := r.Context()
	id, err := api.PathID(r, "id", "slack conversation")
	if err != nil {
		return nil, err
	}
	it, err := s.Refetch(ctx, id)
	if err != nil {
		return nil, Conflict(err)
	}
	if it == nil {
		return nil, api.NotFound(fmt.Sprintf("slack conversation %d", id))
	}
	return PresentConversation(it, s.taskIDs(ctx)), nil
}

// replyRoute: the target is ALWAYS the conversation's own channel and thread. queued parks it behind
// the review buffer; otherwise it posts now, lands in the stored transcript and the sent log.
func (s *Service) replyRoute(r *http.Request) (any, error) {
	ctx := r.Context()
	var body struct {
		Text   string `json:"text"`
		Queued bool   `json:"queued"`
	}
	if err := api.ReadJSON(r, &body); err != nil {
		return nil, err
	}
	text := api.JSTrim(body.Text)
	it, err := s.mustGet(ctx, r)
	if err != nil {
		return nil, err
	}
	type result struct {
		Queued     bool         `json:"queued"`
		QueuedSend *WireSent    `json:"queued_send"`
		Message    *WireMessage `json:"message"`
		Permalink  *string      `json:"permalink"`
	}
	if body.Queued {
		id, _, err := s.Enqueue(ctx, Send{TaskKey: it.JiraKey, Channel: it.Channel, ChannelName: it.ChannelName, Text: text, ThreadTS: it.ThreadTS})
		if err != nil {
			return nil, err
		}
		out := result{Queued: true}
		if row := s.Store.GetSent(ctx, id); row != nil {
			w := PresentSent(row, s.taskIDs(ctx))
			out.QueuedSend = &w
		}
		return out, nil
	}
	res := s.Client.PostMessage(ctx, it.Channel, text, deref(it.ThreadTS), false)
	if !res.OK {
		return nil, Conflict(errors.New(res.Error))
	}
	uid := s.Client.UserID(ctx)
	var me UserInfo
	if uid != "" {
		me = s.Client.UserInfo(ctx, uid)
	}
	msg := ThreadMessage{Author: strPtr(uid), AuthorName: me.Name, AuthorAvatar: me.Avatar, Text: text, TS: res.TS}
	if err := s.Store.AppendMessage(ctx, it.ID, msg); err != nil {
		return nil, err
	}
	ts := res.TS
	s.RecordSent(ctx, Record{TaskKey: it.JiraKey, Channel: res.Channel, ChannelName: it.ChannelName, Text: text,
		ThreadTS: it.ThreadTS, TS: &ts, Permalink: res.Permalink})
	wm := PresentMessage(msg)
	return result{Message: &wm, Permalink: res.Permalink}, nil
}

func (s *Service) agentByID(id string) *agents.Agent {
	return s.agent(func(a agents.Agent) bool { return a.ID == id })
}

// suggestCwd is an empty scratch dir — a filesystem namespace for the agent without a real repo.
func suggestCwd() string {
	dir := filepath.Join(paths.Root(), "slack-suggest-cwd")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		wd, _ := os.Getwd()
		return wd
	}
	return dir
}

// replySuggestionRoute drafts a reply with the slack_suggest agent (a full headless turn, killed when
// the client disconnects) and caches it as {"reply": …}.
func (s *Service) replySuggestionRoute(r *http.Request) (any, error) {
	ctx := r.Context()
	it, err := s.mustGet(ctx, r)
	if err != nil {
		return nil, err
	}
	a := s.agentByID("slack_suggest")
	run := oneshot.Default()
	if a == nil || run == nil {
		return nil, &api.Error{Code: api.CodeInternal, Message: "the slack_suggest agent is missing"}
	}
	timeout := a.TimeoutSec
	if timeout == 0 {
		timeout = 120
	}
	text, err := run.StreamAgent(ctx, strings.ReplaceAll(a.UserTemplate, "{slack_context}", BuildItemContext(it, false, "")),
		oneshot.StreamOpts{AgentID: a.ID, System: a.SystemPrompt, Cwd: suggestCwd(), Launcher: a.LauncherName,
			Timeout: time.Duration(timeout) * time.Second})
	if err != nil {
		return nil, &api.Error{Code: api.CodeInternal, Message: err.Error()}
	}
	if err := s.Store.SetSuggestion(ctx, it.ID, string(marshal(map[string]string{"reply": text}))); err != nil {
		return nil, err
	}
	return map[string]string{"reply": text}, nil
}

// linkSuggestionRoute asks the slack_link agent which board task this belongs to. It links nothing.
func (s *Service) linkSuggestionRoute(r *http.Request) (any, error) {
	ctx := r.Context()
	it, err := s.mustGet(ctx, r)
	if err != nil {
		return nil, err
	}
	if s.Items == nil {
		return nil, &api.Error{Code: api.CodeInternal, Message: "the agent did not answer"}
	}
	got, err := s.Items.SuggestTaskLink(ctx, BuildItemContext(it, false, ""))
	if err != nil {
		return nil, &api.Error{Code: api.CodeInternal, Message: err.Error()}
	}
	return got, nil
}

// SuggestTitle is suggestSlackTitle: the summary slack_title files this conversation under, falling
// back to the first 80 characters of its preview (or "Slack <kind> in <channel>").
func (s *Service) SuggestTitle(ctx context.Context, it *Activity, description string) string {
	text := ""
	if a, run := s.agentByID("slack_title"), oneshot.Default(); a != nil && run != nil {
		maxTokens, timeout := a.MaxTokens, a.TimeoutSec
		if maxTokens == 0 {
			maxTokens = 64
		}
		if timeout == 0 {
			timeout = 30
		}
		text, _ = run.RunText(ctx, strings.ReplaceAll(a.UserTemplate, "{slack_context}", description),
			oneshot.Opts{AgentID: a.ID, System: a.SystemPrompt, MaxTokens: maxTokens, Launcher: a.LauncherName,
				Timeout: time.Duration(timeout) * time.Second})
	}
	if t := api.JSTrim(text); t != "" {
		return t
	}
	if fb := sliceUTF16(api.JSTrim(it.Text), 80); fb != "" {
		return fb
	}
	where := it.Channel
	if it.ChannelName != nil && *it.ChannelName != "" {
		where = "#" + *it.ChannelName
	}
	return "Slack " + it.Kind + " in " + where
}

// sliceUTF16 is s.slice(0, n) in UTF-16 units (a split surrogate pair is dropped, not kept half).
func sliceUTF16(s string, n int) string {
	units := 0
	for i, r := range s {
		w := 1
		if r > 0xFFFF {
			w = 2
		}
		if units+w > n {
			return s[:i]
		}
		units += w
	}
	return s
}

func (s *Service) titleSuggestionRoute(r *http.Request) (any, error) {
	ctx := r.Context()
	it, err := s.mustGet(ctx, r)
	if err != nil {
		return nil, err
	}
	return map[string]string{"title": s.SuggestTitle(ctx, it, BuildItemContext(it, false, ""))}, nil
}

// jiraIssueRoute is "Create task": file the conversation (or ONE action item off it) as a ticket and
// mirror it onto the board now; link_jira:false files nothing in Jira (a local SB-<n>).
func (s *Service) jiraIssueRoute(r *http.Request) (any, error) {
	ctx := r.Context()
	var body struct {
		RepoID       *int64  `json:"repo_id"`
		ParentKey    *string `json:"parent_key"`
		AutoStart    bool    `json:"auto_start"`
		Title        *string `json:"title"`
		ActionItemID *int64  `json:"action_item_id"`
		LinkJira     *bool   `json:"link_jira"`
	}
	if err := api.ReadJSON(r, &body); err != nil {
		return nil, err
	}
	it, err := s.mustGet(ctx, r)
	if err != nil {
		return nil, err
	}
	var repoIDs []int64
	if body.RepoID != nil {
		repoIDs = []int64{*body.RepoID}
	}
	epic := ""
	if body.ParentKey != nil {
		epic = api.JSTrim(*body.ParentKey)
	}
	var forItem *itemRef
	if body.ActionItemID != nil && s.Items != nil {
		if got := s.Items.Get(ctx, *body.ActionItemID); got != nil {
			forItem = &itemRef{got.ID, got.Title, s.Items.BriefFor(got)}
		}
	}
	description := BuildItemContext(it, false, "")
	if forItem != nil {
		description = forItem.brief
	}
	title := ""
	if body.Title != nil {
		title = api.JSTrim(*body.Title)
	}
	if title == "" && forItem != nil {
		title = forItem.title
	}
	if title == "" {
		title = s.SuggestTitle(ctx, it, description)
	}
	jv := jiraView(s.settings().Lookup("jira"))
	jiraDescription := strings.ReplaceAll(jv.CreatedTaskDescriptionTemplate, "{slack_conversation}", description)

	key := ""
	if body.LinkJira == nil || *body.LinkJira {
		if s.Deps.Jira == nil {
			return nil, api.Conflict("jira not configured")
		}
		k, err := s.Deps.Jira.CreateIssue(ctx, title, jiraDescription, epic, deref(it.Permalink))
		if err != nil {
			return nil, Conflict(err)
		}
		key = k
	}

	// Mirror onto the board now (createIssue self-assigned, so the card is assigned to the same user).
	var taskID *int64
	if err := func() error {
		me := strPtr(jv.Email)
		in := tasks.CreateInput{Title: title, Description: description, RepoIDs: repoIDs, JiraKey: key,
			AssigneeEmail: me, ParentKey: strPtr(epic), SlackPermalink: it.Permalink}
		if key != "" && s.Tasks.Hooks.FetchJiraIssue != nil {
			if iss, err := s.Tasks.Hooks.FetchJiraIssue(ctx, key); err == nil {
				in.AssigneeAccountID, in.AssigneeName = iss.AssigneeAccountID, iss.AssigneeName
				in.AssigneeEmail = iss.AssigneeEmail
				if in.AssigneeEmail == nil {
					in.AssigneeEmail = me
				}
				in.IssueType, in.ParentKey = strPtr(iss.IssueType), iss.ParentKey
				if iss.Summary != "" {
					in.Title = iss.Summary
				}
				if iss.Description != "" {
					in.Description = iss.Description
				}
			}
		}
		t, err := s.Tasks.Create(ctx, in)
		if err != nil {
			return err
		}
		key, taskID = t.JiraKey, &t.ID
		if api.JSTrim(in.Description) != "" {
			_, _ = s.Tasks.SetPastebin(ctx, t.ID, in.Description)
		}
		var item *int64
		if forItem != nil {
			item = &forItem.id
		}
		s.closeItems(ctx, item, it.ID, t.ID)
		return nil
	}(); err != nil && key == "" {
		return nil, api.Invalid(err.Error(), nil) // a local-only task has no issue to fall back on
	}
	if forItem == nil || it.JiraKey == nil {
		k := key
		if err := s.Store.SetJiraKey(ctx, it.ID, &k); err != nil {
			return nil, err
		}
	}

	autoStarted := false
	if body.AutoStart && taskID != nil && len(repoIDs) > 0 {
		autoStarted = true // optimistic: provisioning and the TUI take seconds
		go s.autoStart(*taskID, description)
	}
	return map[string]any{"task_key": key, "title": title, "task_id": taskID, "auto_started": autoStarted}, nil
}

type itemRef struct {
	id           int64
	title, brief string
}

type jiraSettings struct {
	Email                          string `json:"email"`
	CreatedTaskDescriptionTemplate string `json:"created_task_description_template"`
}

func jiraView(raw any) jiraSettings {
	var v jiraSettings
	if raw != nil {
		_ = json.Unmarshal(settings.Stringify(raw, ""), &v)
	}
	return v
}

// autoStart kicks the new task's agent off with the conversation as its brief, in the background.
func (s *Service) autoStart(taskID int64, description string) {
	ctx := context.Background()
	if s.Tasks.Worktrees != nil {
		if err := s.Tasks.Worktrees.Provision(ctx, taskID); err != nil {
			log.Printf("[api/v2/slack] auto-start failed for task %d: %v", taskID, err)
			return
		}
	}
	if _, err := s.Tasks.Move(ctx, taskID, "in_progress"); err != nil {
		log.Printf("[api/v2/slack] auto-start failed for task %d: %v", taskID, err)
		return
	}
	if s.Tasks.Hooks.OnColumnChange != nil {
		go s.Tasks.Hooks.OnColumnChange(taskID, "in_progress", "")
	}
	if s.Deps.Wake == nil {
		return
	}
	var cfg struct {
		InjectOnly     bool   `json:"inject_only"`
		Notification   bool   `json:"notification"`
		PromptTemplate string `json:"prompt_template"`
	}
	if raw := s.settings().Lookup("slack_conversation"); raw != nil {
		_ = json.Unmarshal(settings.Stringify(raw, ""), &cfg)
	}
	s.Deps.Wake(ctx, WakeOpts{Rule: "slack_conversation", TaskID: taskID, AutoRestartPty: true,
		Prompt: strings.ReplaceAll(cfg.PromptTemplate, "{slack_conversation}", description),
		Reason: "investigate Slack conversation", InjectOnly: cfg.InjectOnly, Notify: cfg.Notification})
}

func (s *Service) queueRoute(r *http.Request) (any, error) {
	ctx := r.Context()
	ids := s.taskIDs(ctx)
	rows := s.Store.Pending(ctx)
	out := make([]WireSent, len(rows))
	for i, row := range rows {
		out[i] = PresentSent(row, ids)
	}
	return api.Items(out), nil
}

func (s *Service) pendingRow(r *http.Request) (*Sent, error) {
	id, err := api.PathID(r, "id", "queued send")
	if err != nil {
		return nil, err
	}
	row := s.Store.GetSent(r.Context(), id)
	if row == nil {
		return nil, api.NotFound(fmt.Sprintf("queued send %d", id))
	}
	if row.Status != "pending" {
		return nil, api.Conflict(fmt.Sprintf("queued send %d is already %s", id, row.Status))
	}
	return row, nil
}

func (s *Service) settled(ctx context.Context, row *Sent) WireSent {
	if fresh := s.Store.GetSent(ctx, row.ID); fresh != nil {
		row = fresh
	}
	return PresentSent(row, s.taskIDs(ctx))
}

// approveRoute answers the row as it now stands — `sent`, or `failed` with Slack's reason.
func (s *Service) approveRoute(r *http.Request) (any, error) {
	row, err := s.pendingRow(r)
	if err != nil {
		return nil, err
	}
	s.Approve(context.WithoutCancel(r.Context()), row.ID)
	return s.settled(r.Context(), row), nil
}

func (s *Service) cancelRoute(r *http.Request) (any, error) {
	row, err := s.pendingRow(r)
	if err != nil {
		return nil, err
	}
	s.Cancel(r.Context(), row.ID)
	return s.settled(r.Context(), row), nil
}

func (s *Service) sentRoute(r *http.Request) (any, error) {
	pp, err := api.ParsePageParams(r)
	if err != nil {
		return nil, err
	}
	before, err := ParseCursor(pp.Cursor)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	p := api.Page(s.Store.SentLog(ctx, pp.Limit+1, before), pp.Limit, func(x *Sent) string { return cursorOf(x.CreatedAt, x.ID) })
	ids := s.taskIDs(ctx)
	items := make([]WireSent, len(p.Items))
	for i, row := range p.Items {
		items[i] = PresentSent(row, ids)
	}
	return api.PagedCollection[WireSent]{Items: items, NextCursor: p.NextCursor}, nil
}

// connectionRoute: whether StackBoard can talk to Slack, as a fact — never the tokens.
func (s *Service) connectionRoute(r *http.Request) (any, error) {
	v := s.Client.View()
	return map[string]any{
		"user_token_configured": api.JSTrim(v.UserToken) != "",
		"bot_token_configured":  api.JSTrim(v.BotToken) != "",
		"team_id":               strPtr(s.Client.TeamID(r.Context())),
		"user_id":               strPtr(s.Client.UserID(r.Context())),
	}, nil
}

// connectionTestRoute checks a CANDIDATE token against auth.test (unpaced, never stored): refused is
// a 409 with Slack's code, unreachable a 500.
func (s *Service) connectionTestRoute(r *http.Request) (any, error) {
	var body struct {
		UserToken string `json:"user_token"`
	}
	if err := api.ReadJSON(r, &body); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, s.Client.base()+"auth.test", nil)
	if err != nil {
		return nil, &api.Error{Code: api.CodeInternal, Message: err.Error()}
	}
	req.Header.Set("Authorization", "Bearer "+api.JSTrim(body.UserToken))
	res, err := s.Client.http().Do(req)
	if err != nil {
		return nil, &api.Error{Code: api.CodeInternal, Message: err.Error()}
	}
	defer res.Body.Close()
	var j struct {
		OK     bool    `json:"ok"`
		Error  *string `json:"error"`
		User   *string `json:"user"`
		UserID *string `json:"user_id"`
		Team   *string `json:"team"`
		TeamID *string `json:"team_id"`
		URL    *string `json:"url"`
	}
	if err := json.NewDecoder(res.Body).Decode(&j); err != nil {
		return nil, &api.Error{Code: api.CodeInternal, Message: fmt.Sprintf("slack: non-json response (status %d)", res.StatusCode)}
	}
	if !j.OK {
		return nil, api.Conflict("slack rejected the token: " + or(j.Error, "unknown"))
	}
	return map[string]*string{"user_name": j.User, "user_id": j.UserID, "team_name": j.Team, "team_id": j.TeamID, "url": j.URL}, nil
}

func (s *Service) usersRoute(r *http.Request) (any, error) {
	ms, err := s.Client.Teammates(r.Context())
	if err != nil {
		return nil, Conflict(err)
	}
	return api.Items(ms), nil
}

func (s *Service) emojiRoute(r *http.Request) (any, error) {
	return api.Items(s.Client.CustomEmoji(r.Context())), nil
}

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

// taskThreadsRoute: the threads linked to ONE task, oldest first (slack_post's default target order).
func (s *Service) taskThreadsRoute(r *http.Request) (any, error) {
	t, err := s.requireTask(r)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	rows, err := s.Store.LinkedForKey(ctx, t.JiraKey)
	if err != nil {
		return nil, err
	}
	ids := s.taskIDs(ctx)
	out := make([]WireConversation, len(rows))
	for i, a := range rows {
		out[i] = PresentConversation(a, ids)
	}
	return api.Items(out), nil
}

// addTaskThreadRoute attaches a thread from a pasted archive link — parsed HERE, so a bad link is a
// 400 at the boundary — then backfills the task's permalink and the Jira cross-link (best-effort).
func (s *Service) addTaskThreadRoute(r *http.Request) (any, error) {
	var body struct {
		Link string `json:"link"`
	}
	if err := api.ReadJSON(r, &body); err != nil {
		return nil, err
	}
	t, err := s.requireTask(r)
	if err != nil {
		return nil, err
	}
	if _, _, ok := ParseArchiveLink(body.Link); !ok {
		return nil, api.Invalid("not a Slack message link: "+body.Link, nil)
	}
	ctx := r.Context()
	it, err := s.AddThreadByLink(ctx, t.JiraKey, body.Link)
	if err != nil {
		var se *APIError
		if errors.As(err, &se) {
			return nil, api.Invalid("Slack: "+se.Code, nil)
		}
		return nil, &api.Error{Code: api.CodeInternal, Message: err.Error()}
	}
	if it.Permalink != nil {
		_ = s.Tasks.BackfillSlackPermalink(ctx, t.ID, *it.Permalink)
		if t.JiraKey != "" && !strings.HasPrefix(t.JiraKey, "SB-") && s.Deps.Jira != nil {
			_ = s.Deps.Jira.CommentSlackLink(ctx, t.JiraKey, *it.Permalink)
		}
	}
	return map[string]any{"id": it.ID, "task_id": t.ID, "permalink": it.Permalink}, nil
}
