// Package blocked is lib/blocked_comment.ts: the Blocked lane's Jira comment, a pure function of the
// reason and the template — the one branchy part of the Jira mirror's column hook that decides whether
// anything is posted to a real ticket at all. A wrong render puts a literal `{reason}` on someone's
// ticket, which is why it is its own leaf.
package blocked

import (
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
)

// CommentBody is blockedCommentBody: the comment, or "" when there is nothing to post — no reason
// (the reason is optional) or a cleared template (settings.jira.blocked_comment_template, which is how
// the feature is turned off). `{reason}` is the only placeholder; a template without it still posts.
func CommentBody(reason, template string) string {
	why := strings.TrimFunc(reason, api.JSSpace)
	body := strings.TrimFunc(template, api.JSSpace)
	if why == "" || body == "" {
		return ""
	}
	return strings.ReplaceAll(body, "{reason}", why)
}
