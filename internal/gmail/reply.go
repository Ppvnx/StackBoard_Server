package gmail

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/actionitems"
	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/orchestrator"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// agent is the resolved builtin agent (nil when it cannot be read).
func agentFor(st settings.Settings, builtin string) *agents.Agent {
	as, err := agents.ParseSettings(settings.Stringify(st.Doc(), ""))
	if err != nil {
		return nil
	}
	for _, a := range agents.ResolveAgents(as) {
		if a.Builtin == builtin {
			return &a
		}
	}
	return nil
}

// KickoffTemplate is kickoffTemplateFor(builtin, fallback): the agent's own template when it has a
// non-blank one, else the builtin default prompt.
func KickoffTemplate(a *agents.Agent, fallback string) string {
	if a != nil && strings.TrimSpace(a.KickoffTemplate) != "" {
		return a.KickoffTemplate
	}
	return agents.Prompt(fallback)
}

// StartReply is startEmailReply — what accepting a Gmail `reply` item does: a worktree-LESS task in
// the chosen repo's root, the email_reply agent's kickoff naming the THREAD (email_post takes the
// thread id and the buffer resolves the recipients from the stored thread, so the agent can neither
// pick an address nor reach a thread it was not pointed at). No repo ⇒ the task and its kickoff are
// created and left for Start.
func (s *Service) StartReply(ctx context.Context, in actionitems.ReplyInput) (int64, error) {
	thread, err := s.Get(in.RowID)
	if err != nil {
		return 0, err
	}
	if thread == nil {
		return 0, errors.New("the email thread this replies to is gone")
	}
	msgs := Messages(thread.Messages)
	to := ReplyRecipients(Answering(msgs))
	if len(to) == 0 {
		return 0, errors.New("that email thread has no address to reply to")
	}
	var repoID *int64
	if in.RepoID != nil {
		if list, err := s.Repos.List(); err == nil {
			for _, r := range list {
				if r.ID == *in.RepoID {
					id := r.ID
					repoID = &id
				}
			}
		}
	}
	subject := thread.Subject
	if subject == "" {
		subject = "(no subject)"
	}
	ci := tasks.CreateInput{Title: in.Title, Description: "Email reply — " + subject}
	if repoID != nil {
		ci.RepoIDs, ci.NoWorktreeRepoIDs = []int64{*repoID}, []int64{*repoID}
	}
	t, err := s.Tasks.Create(ctx, ci)
	if err != nil {
		return 0, err
	}
	a := agentFor(s.settings(), "email_reply")
	kickoff := orchestrator.RenderKickoff(KickoffTemplate(a, "email_reply_kickoff_template"), map[string]any{
		"title":        in.Title,
		"detail":       strings.TrimSpace(in.Detail),
		"thread_id":    strconv.FormatInt(thread.ID, 10),
		"link":         thread.Link,
		"recipients":   JoinAddresses(to),
		"subject":      ReplySubject(thread.Subject),
		"conversation": ThreadContext(thread.Subject, msgs, true),
	})
	if _, err := s.Tasks.ClearQueued(ctx, t.ID); err != nil {
		return 0, err
	}
	if _, err := s.Tasks.Enqueue(ctx, t.ID, kickoff); err != nil {
		return 0, err
	}
	if err := s.Tasks.EnableGoogleDocsFor(ctx, t.ID, kickoff); err != nil {
		return 0, err
	}
	if repoID == nil || s.Start == nil {
		return t.ID, nil
	}
	if s.Tasks.Worktrees != nil {
		if err := s.Tasks.Worktrees.Provision(ctx, t.ID); err != nil {
			return 0, err
		}
	}
	if _, err := s.Tasks.Move(ctx, t.ID, "in_progress"); err != nil {
		return 0, err
	}
	o := pty.StartOpts{AutoTitle: tasks.SessionTitleFor(t), Role: "email_reply"}
	if a != nil {
		o.AppendSystemPrompt, o.LauncherName, o.ExtraMcpIDs = a.SystemPrompt, a.LauncherName, agents.AgentMcpIDs(a)
	}
	runID, err := s.Start(t.ID, o)
	if err != nil {
		return 0, err
	}
	if s.DeliverKickoffNow != nil {
		s.DeliverKickoffNow(t.ID, runID, true)
	}
	return t.ID, nil
}

// FinishReply is finishEmailReplyTask (outbound.Gmail.FinishTask): the reply went out, so close the
// email_reply task that queued it — never at queue time (a cancelled draft keeps the session open),
// and only a task whose latest run is that agent's.
func (s *Service) FinishReply(taskID *int64) {
	if taskID == nil || *taskID == 0 {
		return
	}
	ctx := context.Background()
	t, err := s.Tasks.Get(ctx, *taskID)
	if err != nil || t == nil || t.ColumnID == "done" || t.ColumnID == "obsolete" {
		return
	}
	if r, err := s.Runs.Latest(*taskID); err != nil || r == nil || r.Role == nil || *r.Role != "email_reply" {
		return
	}
	_, _ = s.Tasks.Move(ctx, *taskID, "done")
}
