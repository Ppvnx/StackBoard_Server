package slack

import (
	"context"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/mcp"
	"github.com/Ppvnx/StackBoard_Server/internal/pract"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// The halves other packages' seams take, shaped as they ask for them.

// MCP is POST /api/mcp/slack's seam (mcp.RouteDeps.Slack).
func (s *Service) MCP() mcp.Slack { return mcpSlack{s} }

type mcpSlack struct{ s *Service }

func (m mcpSlack) Available() bool { return m.s.Available() }

func (m mcpSlack) LinkedConversations(ctx context.Context, jiraKey string) []mcp.SlackConversation {
	rows, _ := m.s.Store.LinkedForKey(ctx, jiraKey)
	out := make([]mcp.SlackConversation, len(rows))
	for i, a := range rows {
		out[i] = mcp.SlackConversation{Kind: a.Kind, Channel: a.Channel, ChannelName: deref(a.ChannelName), Author: deref(a.Author),
			AuthorName: deref(a.AuthorName), Ts: a.TS, ThreadTs: deref(a.ThreadTS), Permalink: deref(a.Permalink)}
	}
	return out
}

func (m mcpSlack) ChannelForRepo(repo string) string { return m.s.Client.ChannelForRepo(repo) }

func (m mcpSlack) OpenIM(ctx context.Context, userID string) (string, bool) {
	return m.s.Client.OpenIM(ctx, userID)
}

func (m mcpSlack) Enqueue(ctx context.Context, in mcp.SlackSend) (int64, *int64, error) {
	return m.s.Enqueue(ctx, Send{TaskID: in.TaskID, TaskKey: in.TaskKey, Channel: in.Channel, ChannelName: in.ChannelName,
		Text: in.Text, ThreadTS: in.ThreadTs})
}

// AskLink is github.CI.AskLink: a stored ask permalink as a slack:// deep link ("" = keep it).
func (s *Service) AskLink(ctx context.Context, permalink string) string {
	return AppLink(permalink, s.Client.TeamID(ctx))
}

// CIReviewThread is github.CI.ReviewThread: a workflow-posted ask found in the feed by the PR url —
// its link (deep when the team resolves) and its bare channel name.
func (s *Service) CIReviewThread(ctx context.Context, prURL string) (href, channel string, ok bool) {
	t := s.ReviewThread(ctx, prURL)
	if t == nil {
		return "", "", false
	}
	if l := ToLink(t, s.Client.TeamID(ctx)); l != nil {
		href = l.Href
	}
	return href, deref(t.ChannelName), true
}

// IRESlackThreads is orchestrator.Deps.SlackThreads: per child key, its first linked thread's WEB
// link (the summary leaves the app) and the transcripts of every linked conversation.
func (s *Service) IRESlackThreads(ctx context.Context, children []*tasks.Task) (links, convo map[string]string) {
	links, convo = map[string]string{}, map[string]string{}
	keys := make([]string, len(children))
	perm := map[string]string{}
	for i, t := range children {
		keys[i] = t.JiraKey
		if t.SlackPermalink != nil && *t.SlackPermalink != "" {
			perm[t.JiraKey] = *t.SlackPermalink
		}
	}
	for k, ls := range s.LinksByJiraKey(ctx, keys, perm, true) {
		if len(ls) > 0 {
			links[k] = ls[0].Href
		}
	}
	want := map[string]bool{}
	for _, k := range keys {
		want[k] = true
	}
	rows, _ := s.ListLinked(ctx)
	for _, r := range rows {
		if r.JiraKey == nil || !want[*r.JiraKey] {
			continue
		}
		c := BuildItemContext(r, false, "")
		if prev := convo[*r.JiraKey]; prev != "" {
			c = prev + "\n\n" + c
		}
		convo[*r.JiraKey] = c
	}
	return links, convo
}

// Teammates is pract.Reviewers.Teammates: the Slack roster (nil when it cannot be read).
func (s *Service) Teammates(ctx context.Context) []pract.Teammate {
	ms, err := s.Client.Teammates(ctx)
	if err != nil {
		return nil
	}
	out := make([]pract.Teammate, len(ms))
	for i, m := range ms {
		out[i] = pract.Teammate{ID: m.ID, Name: m.Name}
	}
	return out
}

// ItemContext is actionitems.Deps.SlackContext: a conversation's brief context.
func (s *Service) ItemContext(id int64) (string, bool) {
	it, _ := s.Store.Get(context.Background(), id)
	if it == nil {
		return "", false
	}
	return BuildItemContext(it, false, ""), true
}

// LinkAgent is actionitems.Deps.SlackLinkAgent: the resolved slack_link agent's prompts.
func (s *Service) LinkAgent() (system, userTemplate string, ok bool) {
	a := s.agent(func(a agents.Agent) bool { return a.ID == "slack_link" })
	if a == nil {
		return "", "", false
	}
	return a.SystemPrompt, a.UserTemplate, true
}
