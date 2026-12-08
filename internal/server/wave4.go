package server

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/alerts"
	"github.com/Ppvnx/StackBoard_Server/internal/colab"
	"github.com/Ppvnx/StackBoard_Server/internal/ext"
	"github.com/Ppvnx/StackBoard_Server/internal/gmail"
	"github.com/Ppvnx/StackBoard_Server/internal/grafana"
	"github.com/Ppvnx/StackBoard_Server/internal/jira"
	"github.com/Ppvnx/StackBoard_Server/internal/people"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/pwlogin"
	"github.com/Ppvnx/StackBoard_Server/internal/repos"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/slack"
	"github.com/Ppvnx/StackBoard_Server/internal/ssobrowser"
	"github.com/Ppvnx/StackBoard_Server/internal/status"
)

// The adapters between Wave-4 packages whose signatures differ. Behaviour is each package's own.

// slackJira is the slice of the Jira mirror the Slack routes call (slack.Jira).
type slackJira struct{ s *jira.Service }

func (j slackJira) CreateIssue(ctx context.Context, summary, description, parentKey, permalink string) (string, error) {
	return j.s.CreateIssue(ctx, jira.CreateArgs{Summary: summary, Description: description, ParentKey: parentKey,
		SlackPermalink: permalink})
}

func (j slackJira) CommentSlackLink(ctx context.Context, key, permalink string) error {
	_, err := j.s.CommentSlackLinkOnIssue(ctx, key, permalink)
	return err
}

func (j slackJira) RemoveSlackLinkComment(ctx context.Context, key, permalink string) error {
	_, err := j.s.RemoveSlackLinkCommentFromIssue(ctx, key, permalink)
	return err
}

// linkedSlackContext is the Update Jira context's Slack half (lib/jira_update_queue taskContext): the
// linked conversations for this key, each through buildItemContext, a blank line apart.
func linkedSlackContext(ctx context.Context, s *slack.Service, key string) string {
	rows, _ := s.ListLinked(ctx)
	var parts []string
	for _, r := range rows {
		if r.JiraKey != nil && *r.JiraKey == key {
			parts = append(parts, slack.BuildItemContext(r, false, ""))
		}
	}
	return strings.Join(parts, "\n\n")
}

// peopleSlack is the Slack client as the People view asks it.
type peopleSlack struct{ c *slack.Client }

func (p peopleSlack) UserID(ctx context.Context) (string, error) { return p.c.UserID(ctx), nil }

func (p peopleSlack) UserInfo(ctx context.Context, id string) people.SlackUser {
	u := p.c.UserInfo(ctx, id)
	return people.SlackUser{Name: u.Name, Avatar: u.Avatar, Email: u.Email, IsBot: u.IsBot != nil && *u.IsBot}
}

func (p peopleSlack) Statuses(ctx context.Context) map[string]people.Status {
	all := p.c.Statuses(ctx)
	if all == nil {
		return nil
	}
	out := make(map[string]people.Status, len(all))
	for id, s := range all {
		st := people.Status{Text: s.Text, Emoji: s.Emoji}
		if s.Until > 0 {
			st.Until = &s.Until
		}
		out[id] = st
	}
	return out
}

func (p peopleSlack) GroupTeammateIDs(ctx context.Context) ([]string, error) {
	return p.c.GroupTeammateIDs(ctx)
}

// grafanaSignIn is the headless-approval browser's evaluateAfterSignIn (headful: a human signs in).
func grafanaSignIn(_ context.Context, r grafana.SignInRequest) grafana.SignInResult {
	out := ssobrowser.EvaluateAfterSignIn(ssobrowser.Options{URL: r.URL, ProfileDir: r.ProfileDir, Expression: r.Expression,
		CookiesFor: r.CookiesFor})
	res := grafana.SignInResult{OK: out.OK, Detail: out.Detail}
	res.Value, _ = json.Marshal(out.Value)
	for _, c := range out.Cookies {
		name, _ := c["name"].(string)
		value, _ := c["value"].(string)
		res.Cookies = append(res.Cookies, grafana.Cookie{Name: name, Value: value})
	}
	return res
}

// extensionAlertSources are the live installed extensions' host.alerts, their rows parsed with key
// order kept (the labels render in the order the extension sent them).
func extensionAlertSources(h *ext.Host) []alerts.Source {
	var out []alerts.Source
	for _, src := range h.AlertSources() {
		out = append(out, alerts.Source{ID: src.ID, Name: src.Name, List: func(ctx context.Context) (any, error) {
			raw, err := src.List(ctx)
			if err != nil || len(raw) == 0 {
				return nil, err
			}
			return settings.Parse(raw)
		}})
	}
	return out
}

// extensionProbes are the live installed extensions' probes, `<extension>:<probe>`.
func extensionProbes(h *ext.Host) []status.ExtProbe {
	var out []status.ExtProbe
	for _, c := range h.Checks() {
		out = append(out, status.ExtProbe{ID: c.ID, Run: func(ctx context.Context) status.Check {
			r := c.Run(ctx)
			hint := ""
			if r.Hint != nil {
				hint = *r.Hint
			}
			return status.Check{ID: c.ID, Label: c.Label, OK: r.OK, Detail: r.Detail, Hint: hint}
		}})
	}
	return out
}

// sshHosts are the distinct repo ssh hosts (each a remote Claude seat in the usage snapshot).
func sshHosts(rs *repos.Store) []string {
	list, _ := rs.List()
	var out []string
	seen := map[string]bool{}
	for _, r := range list {
		if r.SSHHost != nil && *r.SSHHost != "" && !seen[*r.SSHHost] {
			seen[*r.SSHHost] = true
			out = append(out, *r.SSHHost)
		}
	}
	return out
}

// ResolveMcp is toResolvedMcpServer's per-server launch adjustments (lib/tasks.ts): the `colab` row
// launches the bridge, a stdio `playwright` row gets the shared-login env, a stdio `google-docs` row
// gets the one Google OAuth client wherever its own env leaves the credentials blank.
func ResolveMcp(st settings.Settings, s pty.McpServer) pty.McpServer {
	if s.ID == "colab" {
		return colab.MCPServer()
	}
	if s.Transport == "http" {
		return s
	}
	var extra map[string]string
	switch s.ID {
	case "playwright":
		extra = pwlogin.Env(s.Args, s.Env)
	case "google-docs":
		extra = gmail.DocsMCPEnv(s.Env, st)
	}
	if len(extra) == 0 {
		return s
	}
	env := map[string]string{}
	for k, v := range s.Env {
		env[k] = v
	}
	for k, v := range extra {
		env[k] = v
	}
	s.Env = env
	return s
}

// mcpByID is toResolvedMcpServer by Settings → MCP id, for the launches that name servers by id (chats,
// panes, the Manager pool, codex/agy/pi): off while the extension of the same id is off, or when the row
// cannot launch (an http row with no url, a stdio row with no command).
func mcpByID(get func() settings.Settings) func(id string) (pty.McpServer, bool) {
	return func(id string) (pty.McpServer, bool) {
		st := get()
		var doc struct {
			MCP struct {
				Servers []struct {
					ID        string            `json:"id"`
					Transport string            `json:"transport"`
					URL       string            `json:"url"`
					Command   string            `json:"command"`
					Args      []string          `json:"args"`
					Env       map[string]string `json:"env"`
					Headers   map[string]string `json:"headers"`
					OAuth     json.RawMessage   `json:"oauth"`
				} `json:"servers"`
			} `json:"mcp"`
		}
		_ = st.Decode(&doc)
		for _, r := range doc.MCP.Servers {
			if r.ID != id {
				continue
			}
			if !st.ExtensionEnabled(id) {
				return pty.McpServer{}, false
			}
			if id != "colab" && ((r.Transport == "http" && r.URL == "") || (r.Transport != "http" && r.Command == "")) {
				return pty.McpServer{}, false
			}
			s := pty.McpServer{ID: r.ID, Transport: r.Transport, URL: r.URL, Command: r.Command, Args: r.Args, Env: r.Env,
				Headers: r.Headers}
			if r.Transport == "http" && len(r.OAuth) > 0 && string(r.OAuth) != "null" {
				s.OAuth = r.OAuth
			}
			return ResolveMcp(st, s), true
		}
		return pty.McpServer{}, false
	}
}
