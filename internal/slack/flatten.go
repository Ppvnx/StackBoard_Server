package slack

import (
	"context"
	"regexp"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
)

// Block Kit / rich_text / attachment flattening (lib/slack_activity.ts): what the feed stores and the
// flows match is the body a person reads, not Slack's one-line `text` fallback.

func trimmed(s string) string { return api.JSTrim(s) }

// blocksText flattens the text-bearing fields of blocks (section text, fields, context elements).
func blocksText(blocks []Block) string {
	var out []string
	for _, b := range blocks {
		if b.Text != nil && trimmed(b.Text.Text) != "" {
			out = append(out, trimmed(b.Text.Text))
		}
		for _, f := range b.Fields {
			if trimmed(f.Text) != "" {
				out = append(out, trimmed(f.Text))
			}
		}
		for _, e := range b.Elements {
			if trimmed(e.Text.S) != "" {
				out = append(out, trimmed(e.Text.S))
			}
		}
	}
	return strings.Join(out, "\n")
}

// messageBlocksText flattens a message's OWN content blocks (section/header text + section fields):
// alert and support bots carry their real body here while `text` is a summary.
func messageBlocksText(blocks []Block) string {
	var out []string
	for _, b := range blocks {
		if b.Type != "section" && b.Type != "header" {
			continue
		}
		if b.Text != nil && trimmed(b.Text.Text) != "" {
			out = append(out, trimmed(b.Text.Text))
		}
		for _, f := range b.Fields {
			if trimmed(f.Text) != "" {
				out = append(out, trimmed(f.Text))
			}
		}
	}
	return strings.Join(out, "\n")
}

var blankRuns = regexp.MustCompile(`\n{3,}`)

func richRuns(els []RichEl) string {
	var b strings.Builder
	for _, e := range els {
		raw := e.Text.S
		switch {
		case e.Type == "link":
			if e.URL == "" {
				b.WriteString(raw)
			} else if raw != "" {
				b.WriteString("<" + e.URL + "|" + raw + ">")
			} else {
				b.WriteString("<" + e.URL + "|" + e.URL + ">")
			}
			continue
		// Mention/entity runs carry no `text`: the raw token, so resolveMentions names it.
		case e.Type == "user" && e.UserID != "":
			b.WriteString("<@" + e.UserID + ">")
			continue
		case e.Type == "usergroup" && e.UsergroupID != "":
			b.WriteString("<!subteam^" + e.UsergroupID + ">")
			continue
		case e.Type == "channel" && e.ChannelID != "":
			b.WriteString("<#" + e.ChannelID + ">")
			continue
		case e.Type == "broadcast" && e.Range != "":
			b.WriteString("@" + e.Range)
			continue
		case e.Type == "emoji" && e.Name != "":
			b.WriteString(":" + e.Name + ":")
			continue
		}
		if raw == "" {
			continue
		}
		t := raw
		if st := e.Style; st != nil {
			if st.Code {
				t = "`" + t + "`"
			}
			if st.Bold {
				t = "*" + t + "*"
			}
			if st.Italic {
				t = "_" + t + "_"
			}
			if st.Strike {
				t = "~" + t + "~"
			}
		}
		b.WriteString(t)
	}
	return b.String()
}

// richTextToMrkdwn flattens a rich_text block: sections, bulleted lists, code and quotes.
func richTextToMrkdwn(block Block) string {
	var lines []string
	for _, sec := range block.Elements {
		switch sec.Type {
		case "rich_text_list":
			for _, item := range sec.Elements {
				if line := richRuns(item.Elements); trimmed(line) != "" {
					lines = append(lines, "• "+line)
				}
			}
		case "rich_text_preformatted":
			if code := richRuns(sec.Elements); trimmed(code) != "" {
				lines = append(lines, "```\n"+code+"\n```")
			}
		case "rich_text_quote":
			if q := richRuns(sec.Elements); trimmed(q) != "" {
				lines = append(lines, "> "+q)
			}
		default:
			lines = append(lines, richRuns(sec.Elements)) // rich_text_section (empty = paragraph break)
		}
	}
	return trimmed(blankRuns.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"))
}

// richTextBlocks is the full body a BOT put in rich_text blocks (its `text` is a truncated preview).
// Only for bot messages: a human's rich_text mirrors its `text` and would double it.
func richTextBlocks(blocks []Block) string {
	var out []string
	for _, b := range blocks {
		if b.Type != "rich_text" {
			continue
		}
		if s := richTextToMrkdwn(b); s != "" {
			out = append(out, s)
		}
	}
	return strings.Join(out, "\n\n")
}

var (
	userMention    = regexp.MustCompile(`<@([UW][A-Z0-9]+)>`)
	subteamMention = regexp.MustCompile(`<!subteam\^([A-Z0-9]+)>`)
)

// resolveMentions rewrites bare `<@U…>` to `<@U…|Name>` and `<!subteam^S…>` to
// `<!subteam^S…|@handle>` (names cached, best-effort; an unresolvable id is left as is).
func (c *Client) resolveMentions(ctx context.Context, text string) string {
	users := userMention.FindAllStringSubmatch(text, -1)
	teams := subteamMention.FindAllStringSubmatch(text, -1)
	if len(users) == 0 && len(teams) == 0 {
		return text
	}
	names := map[string]string{}
	for _, m := range users {
		if _, ok := names[m[1]]; !ok {
			names[m[1]] = c.UserName(ctx, m[1])
		}
	}
	handles := map[string]string{}
	for _, m := range teams {
		if _, ok := handles[m[1]]; !ok {
			handles[m[1]] = c.SubteamHandle(ctx, m[1])
		}
	}
	text = userMention.ReplaceAllStringFunc(text, func(full string) string {
		id := userMention.FindStringSubmatch(full)[1]
		if n := names[id]; n != "" {
			return "<@" + id + "|" + n + ">"
		}
		return full
	})
	return subteamMention.ReplaceAllStringFunc(text, func(full string) string {
		id := subteamMention.FindStringSubmatch(full)[1]
		if h := handles[id]; h != "" {
			return "<!subteam^" + id + "|@" + h + ">"
		}
		return full
	})
}

// toAttachments flattens attachments to one mrkdwn body each (pretext / linked title / text / Block
// Kit detail / legacy fields, falling back to `fallback`), mentions resolved; empty ones dropped.
func (c *Client) toAttachments(ctx context.Context, atts []Attachment) []ThreadAttachment {
	var out []ThreadAttachment
	for _, a := range atts {
		var parts []string
		if p := trimmed(a.Pretext); p != "" {
			parts = append(parts, p)
		}
		if trimmed(a.Title) != "" {
			if a.TitleLink != "" {
				parts = append(parts, "*<"+a.TitleLink+"|"+a.Title+">*")
			} else {
				parts = append(parts, "*"+a.Title+"*")
			}
		}
		if t := trimmed(a.Text); t != "" {
			parts = append(parts, t)
		}
		if bt := blocksText(a.Blocks); bt != "" {
			parts = append(parts, bt)
		}
		for _, f := range a.Fields {
			if trimmed(f.Title) != "" || trimmed(f.Value) != "" {
				parts = append(parts, trimmed("*"+f.Title+"*\n"+f.Value))
			}
		}
		text := trimmed(strings.Join(parts, "\n"))
		if text == "" {
			text = trimmed(a.Fallback)
		}
		if text == "" {
			continue
		}
		var color *string
		if col := trimmed(a.Color); col != "" {
			color = &col
		}
		out = append(out, ThreadAttachment{color, c.resolveMentions(ctx, text)})
	}
	return out
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// toThreadMessages maps raw Slack messages to the stored shape: author names and avatars resolved
// (cached), a bot's rich_text body REPLACING its preview, content blocks appended, attachments
// flattened, and `reacted` where the user's own id is among any reaction's users.
func (c *Client) toThreadMessages(ctx context.Context, replies []Reply) []ThreadMessage {
	me := c.UserID(ctx) // cached by token, no call
	out := make([]ThreadMessage, 0, len(replies))
	for _, r := range replies {
		var info UserInfo
		if r.User != "" {
			info = c.UserInfo(ctx, r.User)
		}
		atts := c.toAttachments(ctx, r.Attachments)
		rich := ""
		if r.BotID != "" {
			rich = richTextBlocks(r.Blocks)
		}
		var body []string
		if first := rich; first != "" {
			body = append(body, first)
		} else if t := trimmed(r.Text); t != "" {
			body = append(body, t)
		}
		if mb := messageBlocksText(r.Blocks); mb != "" {
			body = append(body, mb)
		}
		m := ThreadMessage{Author: strPtr(r.User), AuthorName: info.Name, AuthorAvatar: info.Avatar,
			Text: c.resolveMentions(ctx, strings.Join(body, "\n\n")), TS: r.TS, Attachments: atts}
		if u := trimmed(r.Username); u != "" {
			m.AuthorName = &u
		}
		if me != "" {
			for _, x := range r.Reactions {
				for _, u := range x.Users {
					if u == me {
						m.Reacted = true
					}
				}
			}
		}
		out = append(out, m)
	}
	return out
}

// matchableText flattens every text-bearing field of a message — own text, content blocks and each
// attachment's pretext/title/text/fallback/fields/blocks — so a flow's regex and its brief see the
// body the feed renders.
func matchableText(m Reply) string {
	parts := []string{m.Text, messageBlocksText(m.Blocks)}
	for _, a := range m.Attachments {
		parts = append(parts, a.Pretext, a.Title, a.Text, a.Fallback, blocksText(a.Blocks))
		for _, f := range a.Fields {
			parts = append(parts, f.Title, f.Value)
		}
	}
	var keep []string
	for _, p := range parts {
		if p != "" {
			keep = append(keep, p)
		}
	}
	return strings.Join(keep, "\n")
}

// formatThreadText is a fetched thread as plain `author: text` lines — network-free (no name or
// mention resolution), so the sweep is drivable without a token.
func formatThreadText(replies []Reply) string {
	var lines []string
	for _, r := range replies {
		who := r.Username
		if who == "" {
			who = r.User
		}
		if who == "" {
			who = "?"
		}
		if l := who + ": " + trimmed(matchableText(r)); len([]rune(l)) > 2 {
			lines = append(lines, l)
		}
	}
	return strings.Join(lines, "\n")
}
