package slack

import (
	"context"
	"errors"
	"log"
	"strconv"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/actionitems"
	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/orchestrator"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// lib/slack_reply_task.ts: a `reply` action item, accepted, is a real SESSION — its own task, the
// standing slack_reply role, the thread and the ask as its kickoff — whose only way out is slack_post,
// i.e. the send queue. Worktree-less, in the repo ROOT; no repo is a real answer (the task is created
// and left for Start).

// StartReply is startSlackReply. A plain error the user can read when the conversation is gone.
func (s *Service) StartReply(ctx context.Context, in actionitems.ReplyInput) (int64, error) {
	it, err := s.Store.Get(ctx, in.RowID)
	if err != nil {
		return 0, err
	}
	if it == nil {
		return 0, errors.New("the Slack conversation this replies to is gone")
	}
	var where string
	switch {
	case it.Kind == "dm":
		where = "DM with " + firstOf(it.AuthorName, it.Author, "someone")
	case it.ChannelName != nil && *it.ChannelName != "":
		where = "#" + *it.ChannelName
	default:
		where = it.Channel
	}
	var repoIDs []int64
	if in.RepoID != nil {
		var known bool
		_ = s.DB.QueryRowContext(ctx, `SELECT 1 FROM repo WHERE id = ?`, *in.RepoID).Scan(&known)
		if known {
			repoIDs = []int64{*in.RepoID}
		}
	}
	t, err := s.Tasks.Create(ctx, tasks.CreateInput{Title: in.Title, Description: "Slack reply — " + where,
		RepoIDs: repoIDs, NoWorktreeRepoIDs: repoIDs, SlackPermalink: it.Permalink})
	if err != nil {
		return 0, err
	}
	a := s.agent(func(a agents.Agent) bool { return a.Builtin == "slack_reply" })
	tmpl := agents.Prompt("slack_reply_kickoff_template")
	if a != nil && strings.TrimSpace(a.KickoffTemplate) != "" {
		tmpl = a.KickoffTemplate
	}
	kickoff := orchestrator.RenderKickoff(tmpl, map[string]any{
		"title": in.Title, "detail": strings.TrimSpace(in.Detail), "channel": it.Channel,
		"thread_ts": deref(it.ThreadTS), "permalink": deref(it.Permalink), "conversation": BuildItemContext(it, false, ""),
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
	if len(repoIDs) == 0 {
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
	if s.Deps.StartSession != nil {
		o := SessionOpts{AutoTitle: tasks.SessionTitleFor(t), Role: "slack_reply"}
		if a != nil {
			o.AppendSystemPrompt, o.LauncherName, o.ExtraMcpIDs = a.SystemPrompt, a.LauncherName, agents.AgentMcpIDs(a)
		}
		runID, err := s.Deps.StartSession(t.ID, o)
		if err != nil {
			return 0, err
		}
		if s.Deps.DeliverKickoffNow != nil {
			s.Deps.DeliverKickoffNow(t.ID, runID)
		}
	}
	return t.ID, nil
}

// IsReplyTask is isSlackReplyTask: the task's LATEST run is a slack_reply session — its message goes
// out bare (written AS the user), and it is closed once that message is out.
func (s *Service) IsReplyTask(_ context.Context, taskID *int64) bool {
	if taskID == nil || *taskID == 0 || s.Runs == nil {
		return false
	}
	r, err := s.Runs.Latest(*taskID)
	return err == nil && r != nil && r.Role != nil && *r.Role == "slack_reply"
}

// FinishReplyTask is finishSlackReplyTask: the reply went out, so its agent's task is done — called
// at SEND time only (a cancelled draft keeps the session open for "no, say this instead").
func (s *Service) FinishReplyTask(ctx context.Context, taskID *int64) {
	if taskID == nil || *taskID == 0 || s.Tasks == nil {
		return
	}
	t, err := s.Tasks.Get(ctx, *taskID)
	if err != nil || t == nil || t.ColumnID == "done" || t.ColumnID == "obsolete" || !s.IsReplyTask(ctx, taskID) {
		return
	}
	if _, err := s.Tasks.Move(ctx, *taskID, "done"); err != nil {
		log.Printf("[slack] finish reply task %d: %v", *taskID, err)
	}
}

// convID is slackConvId: a ref `<conversation>:<message ts>` (or a legacy bare id) → the conversation.
func convID(ref string) int64 {
	head, _, _ := strings.Cut(ref, ":")
	n, _ := strconv.ParseInt(strings.TrimSpace(head), 10, 64)
	return n
}

// SweepRepliedItems is sweepRepliedSlackItems: a pending `reply` the user answered in Slack
// THEMSELVES is done — a message of theirs newer than the asking message (the ref names it; a legacy
// ref falls back to the item's created_at), or their own reaction on or after it (an emoji IS an
// answer). Reads the STORED transcripts the pass just rewrote; answers how many it closed.
func (s *Service) SweepRepliedItems(ctx context.Context) int {
	if s.Items == nil {
		return 0
	}
	type pending struct {
		id, created int64
		ref         string
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT id, source_ref, created_at FROM action_item
        WHERE status = 'pending' AND kind = 'reply' AND source = 'slack'`)
	if err != nil {
		return 0
	}
	var list []pending
	for rows.Next() {
		var p pending
		if rows.Scan(&p.id, &p.ref, &p.created) == nil {
			list = append(list, p)
		}
	}
	rows.Close()
	if len(list) == 0 {
		return 0
	}
	self := s.Client.UserID(ctx)
	if self == "" {
		return 0
	}
	closed := 0
	for _, p := range list {
		it, _ := s.Store.Get(ctx, convID(p.ref))
		if it == nil {
			continue
		}
		since := float64(p.created)
		if _, ts, ok := strings.Cut(p.ref, ":"); ok {
			if f := tsFloat(ts); f != 0 {
				since = f
			}
		}
		answered := false
		for _, m := range ParseMessages(it.Messages) {
			if (m.Author != nil && *m.Author == self && tsFloat(m.TS) > since) || (m.Reacted && tsFloat(m.TS) >= since) {
				answered = true
				break
			}
		}
		if answered && s.Items.Resolve(ctx, p.id, "done") {
			closed++
		}
	}
	return closed
}

// ReactToAsks is reactToPrReviewAsks: acknowledge a PR review IN SLACK on every message that asked
// for it (eyes when picked up, white_check_mark when approved) — keyed by the canonical PR url, every
// status counted. Fire-and-forget: AddReaction swallows its own failures.
func (s *Service) ReactToAsks(url, name string) {
	ctx := context.Background()
	want := tasks.CanonicalPRURL(url)
	if want == "" {
		want = strings.TrimSpace(url)
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT source_ref, pr_url FROM action_item
        WHERE kind = 'review_pr' AND source = 'slack' AND pr_url IS NOT NULL`)
	if err != nil {
		return
	}
	type ask struct{ ref, pr string }
	var asks []ask
	for rows.Next() {
		var a ask
		if rows.Scan(&a.ref, &a.pr) == nil {
			asks = append(asks, a)
		}
	}
	rows.Close()
	for _, a := range asks {
		got := tasks.CanonicalPRURL(a.pr)
		if got == "" {
			got = a.pr
		}
		if got != want {
			continue
		}
		it, _ := s.Store.Get(ctx, convID(a.ref))
		if it == nil {
			continue
		}
		ts := it.TS
		if _, t, ok := strings.Cut(a.ref, ":"); ok && t != "" {
			ts = t
		}
		s.Client.AddReaction(ctx, it.Channel, ts, name)
	}
}
