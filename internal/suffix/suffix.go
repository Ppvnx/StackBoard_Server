// Package suffix is the "an agent wrote this, a human approved it" badge (lib/agent_suffix.ts),
// appended to an outbound body at SEND time — never at queue time, so what the user reads in Approvals
// is the model's own words. Every buffer (Slack, PR comments, Jira, Gmail) imports it; it imports
// nothing of theirs.
package suffix

import (
	"regexp"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
)

// meRe is /(\s*\bby)?\s*\{me\}/g with JavaScript's \s (wider than RE2's: \v, NBSP, the Unicode spaces).
var meRe = regexp.MustCompile(`([` + jsSpace + `]*\bby)?[` + jsSpace + `]*\{me\}`)

// claudeCodeRe is the attribution Claude Code signs its own PR text with; the badge replaces it, so a
// body never carries two robots.
var claudeCodeRe = regexp.MustCompile(`[` + jsSpace + `]*🤖 Generated with \[Claude Code\]\([^)]*\)[` + jsSpace + `]*$`)

const jsSpace = `\t\n\v\f\r \x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}\x{feff}`

// With appends the badge (suffix with `{me}` filled from me — the account the send goes out as) to
// body. A blank badge leaves body alone; an empty body IS the badge (an empty-bodied approve); a body
// already ending with it is returned unchanged. With nobody to name, `{me}` and a dangling "by" go:
// "🤖 Reviewed by {me}" → "🤖 Reviewed".
func With(body, suffix, me string) string {
	who := api.JSTrim(me)
	var b strings.Builder
	last := 0
	for _, m := range meRe.FindAllStringSubmatchIndex(suffix, -1) {
		b.WriteString(suffix[last:m[0]])
		if who != "" {
			if m[2] >= 0 {
				b.WriteString(suffix[m[2]:m[3]])
			}
			b.WriteString(" " + who)
		}
		last = m[1]
	}
	b.WriteString(suffix[last:])
	badge := api.JSTrim(b.String())
	if badge == "" {
		return body
	}
	text := strings.TrimRightFunc(claudeCodeRe.ReplaceAllString(body, ""), api.JSSpace)
	if text == "" {
		return badge
	}
	if strings.HasSuffix(text, badge) {
		return body
	}
	return text + "\n\n" + badge
}
