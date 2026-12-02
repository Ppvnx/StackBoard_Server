package outbound

import (
	"regexp"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/prclassify"
)

// The outbound guard (lib/outbound_guard.ts): the ONE decision for which Bash commands are direct
// outbound paths around the four review buffers. Shared by the agent-hooks PreToolUse handler (task
// sessions) and `POST /api/agent-hooks/PreToolUse?guard=1` (Manager, aux, chat). Pure: the caller
// passes which destinations are still guarded.
//
// Reads always pass: a write is marked by a method or a data flag. The PR half is DERIVED from
// prclassify.BashAction, never a second list.

// Guards are the destinations a bundled extension's switch guards (`owns.guards`), each with the queue
// tool its deny names. A switched-off extension's destination is not guarded at all: its tool is
// withdrawn, and a deny naming a tool that does not exist is worse than none. PR/GitHub is always
// guarded.
var Guards = map[string]string{"slack": "slack_post", "gmail": "email_post", "jira": "jira_propose"}

const (
	EmailDenyReason = "StackBoard blocks sending mail directly (the Gmail API's messages.send) from agent sessions. " +
		"Use the `email_post` MCP tool instead — it queues the reply for the user to approve on the Email page."

	JiraDenyReason = "StackBoard blocks writing to Jira directly (the Jira REST API) from agent sessions. " +
		"Use the `jira_propose` MCP tool instead — it queues a title, description, comment, epic, " +
		"status or whole new ticket for the user to approve. " +
		"A ticket StackBoard is working changes status by a column move on the board, not an API call."

	GithubDenyReason = "StackBoard blocks creating or editing GitHub issues, releases, gists and repos from an " +
		"agent session — they are published the moment they exist and no one has reviewed them. " +
		"There is no queue for these: file it with `propose_action_items` so the user can act on it, " +
		"or ask the user directly. (Pull requests are different — the `pr` MCP tool is their door.)"

	SlackDenyReason = "StackBoard blocks reaching Slack directly from agent sessions — any Web API method a teammate " +
		"would SEE (posting, reactions, files, canvases, pins, invites) and any incoming webhook. " +
		"Reads are fine: conversations.history/replies/list/info, search.messages, users.info and the " +
		"rest of the read methods all run. To say something, use the `slack_post` MCP tool — it queues " +
		"the message for the user to approve on the Slack page."
)

// AllGuarded is every Guards destination — what a caller that does not know passes (fail shut).
func AllGuarded() map[string]bool { return map[string]bool{"slack": true, "gmail": true, "jira": true} }

// SelfApproveDenyReason names only the queue tools that exist for guarded.
func SelfApproveDenyReason(guarded map[string]bool) string {
	var tools []string
	if guarded["slack"] {
		tools = append(tools, "slack_post")
	}
	tools = append(tools, "queue_pr_comment")
	if guarded["gmail"] {
		tools = append(tools, "email_post")
	}
	if guarded["jira"] {
		tools = append(tools, "jira_propose")
	}
	tools = append(tools, "pr")
	for i, t := range tools {
		tools[i] = "`" + t + "`"
	}
	return "StackBoard blocks calling its own approval and send routes from an agent session. " +
		"Those endpoints are the USER's click — approving your own queued message is the one shape " +
		"that cannot be right. Queue it with the MCP tool (" + strings.Join(tools, ", ") + "), " +
		"say what you queued, and finish your turn; " +
		"`check_outbound_status` tells you what the user decided."
}

// slackReadMethods are the Slack Web API methods an agent may reach from a shell. DEFAULT-DENY is the
// point: the ways to say something in Slack never stop growing; the reads an agent needs are few.
var slackReadMethods = map[string]bool{
	"auth.test": true, "bookmarks.list": true, "conversations.history": true, "conversations.info": true,
	"conversations.list": true, "conversations.members": true, "conversations.open": true,
	"conversations.replies": true, "emoji.list": true, "files.info": true, "files.list": true,
	"reactions.get": true, "search.all": true, "search.messages": true, "team.info": true,
	"usergroups.list": true, "users.conversations": true, "users.info": true, "users.list": true,
	"users.lookupByEmail": true, "users.profile.get": true,
}

// RE2 has no lookahead: X(?![\w-]) is X(?:[^\w-]|$) and X(?![/\w]) is X(?:[^/\w]|$) — for an
// existence test over the whole command these accept exactly the same strings.
var (
	reSlackHook   = regexp.MustCompile(`hooks\.slack\.com/services/`)
	reSlackMethod = regexp.MustCompile(`slack\.com/api/([a-zA-Z]+(?:\.[a-zA-Z]+)+)`)
	reEmailSend   = regexp.MustCompile(`gmail\.googleapis\.com/gmail/v1/users/[^/\s]+/(messages/send|drafts/send)`)
	reJiraPath    = regexp.MustCompile(`(?i)/rest/api/[23]/(issue|issueLink|worklog)`)
	reWriteMethod = regexp.MustCompile(`(?i)(?:^|\s)(?:-X|--request|--method)[\s=]*["']?(POST|PUT|PATCH|DELETE)\b`)
	reDataFlag    = regexp.MustCompile(`(?:^|\s)(?:-d|--data(?:-raw|-binary|-urlencode)?)[\s=]`)

	hostWritePaths = []*regexp.Regexp{
		// Every review buffer's approve, an extension's included — and every BULK form of it.
		regexp.MustCompile("/api/v2/[^\\s\"'`]*/approve(?:-[a-z-]+)?(?:[^\\w-]|$)"),
		// The user's own door to gh — role `user`, so nothing is queued.
		regexp.MustCompile(`/api/v2/prs/act(?:[^\w-]|$)`),
		regexp.MustCompile(`/api/v2/tasks/\d+/pr-act(?:[^\w-]|$)`),
		// Jira, posted now rather than queued.
		regexp.MustCompile(`/api/v2/tasks/\d+/jira-comments(?:[^\w-]|$)`),
		regexp.MustCompile(`/api/v2/tasks/\d+/ire-summary/jira-comment(?:[^\w-]|$)`),
		// The Slack page's own reply and "create the ticket" buttons.
		regexp.MustCompile("/api/v2/slack/conversations/[^/\\s\"'`]+/(replies|jira-issue)(?:[^\\w-]|$)"),
		// The Email page's reply composer.
		regexp.MustCompile("/api/v2/gmail/threads/[^/\\s\"'`]+/replies(?:[^\\w-]|$)"),
	}

	reIssueWrite   = regexp.MustCompile(`\bgh\s+issue\s+(create|edit|close|reopen|delete|transfer|pin|unpin|lock|unlock)\b`)
	reReleaseGist  = regexp.MustCompile(`\bgh\s+(release|gist)\s+(create|edit|delete|upload)\b`)
	reRepoWrite    = regexp.MustCompile(`\bgh\s+repo\s+(create|edit|delete|rename|archive)\b`)
	reGraphQL      = regexp.MustCompile(`\bgh\s+api\s+graphql\b`)
	reMutation     = regexp.MustCompile(`\bmutation\b`)
	reIsAPI        = regexp.MustCompile(`\bgh\s+api\b|api\.github\.com/`)
	reFieldFlag    = regexp.MustCompile(`(^|\s)-(f|F)([\s=@"']|$)|--(field|raw-field|input)\b`)
	rePublishPaths = regexp.MustCompile(`/(issues|releases|gists|discussions)(?:[^/\w]|$)|/issues/\d+(?:[^/\w]|$)`)
)

// IsDirectPRCommand reports whether a Bash command acts on a PR at all — prclassify.BashAction and
// nothing else, which is the point: the deny list is derived from the tool's table.
func IsDirectPRCommand(cmd string) bool { return prclassify.BashAction(cmd) != "" }

// IsDirectSlackPostCommand: any Web API method outside the read allowlist, or an incoming webhook.
func IsDirectSlackPostCommand(cmd string) bool {
	if reSlackHook.MatchString(cmd) {
		return true
	}
	for _, m := range reSlackMethod.FindAllStringSubmatch(cmd, -1) {
		if !slackReadMethods[m[1]] {
			return true
		}
	}
	return false
}

// IsDirectEmailSendCommand: Gmail's messages.send / drafts.send, by whichever client.
func IsDirectEmailSendCommand(cmd string) bool { return reEmailSend.MatchString(cmd) }

// IsDirectJiraWriteCommand: a Jira REST issue/link/worklog path with an explicit write method or body.
// A GET reads the thread, which is how an agent picks up a ticket.
func IsDirectJiraWriteCommand(cmd string) bool {
	return reJiraPath.MatchString(cmd) && hasWriteMethod(cmd)
}

// hasWriteMethod: a write method or a request body — what tells a curl that READS from one that
// changes. Shared by the Jira and self-approve checks.
func hasWriteMethod(cmd string) bool {
	return reWriteMethod.MatchString(cmd) || reDataFlag.MatchString(cmd)
}

// IsSelfApproveCommand: a write to StackBoard's OWN approve or direct-send routes. Host and port are
// deliberately not matched (the TLS proxy, 127.0.0.1 and $VAR expansions are the same door).
func IsSelfApproveCommand(cmd string) bool {
	if !hasWriteMethod(cmd) {
		return false
	}
	for _, re := range hostWritePaths {
		if re.MatchString(cmd) {
			return true
		}
	}
	return false
}

// IsDirectGithubPublishCommand: an issue, release, gist or repo published on GitHub (pull requests are
// prclassify's). `gh issue comment` is absent on purpose — BashAction claims it.
func IsDirectGithubPublishCommand(cmd string) bool {
	if reIssueWrite.MatchString(cmd) || reReleaseGist.MatchString(cmd) || reRepoWrite.MatchString(cmd) {
		return true
	}
	if reGraphQL.MatchString(cmd) && reMutation.MatchString(cmd) {
		return true
	}
	if !reIsAPI.MatchString(cmd) {
		return false
	}
	if !hasWriteMethod(cmd) && !reFieldFlag.MatchString(cmd) {
		return false
	}
	return rePublishPaths.MatchString(cmd)
}

// DirectPostDenyReason is the deny reason for a direct outbound command, or "" when it may run.
// Role-independent: Bash is never the door, whoever asks. guarded is the Guards destinations still
// guarded; nil means all of them (a caller that forgets fails shut). Self-approve stays denied either
// way. Order: PR → Slack → Gmail → Jira → GitHub publish → self-approve.
func DirectPostDenyReason(cmd string, guarded map[string]bool) string {
	if guarded == nil {
		guarded = AllGuarded()
	}
	if a := prclassify.BashAction(cmd); a != "" {
		return prclassify.BashDenyReason(a)
	}
	if guarded["slack"] && IsDirectSlackPostCommand(cmd) {
		return SlackDenyReason
	}
	if guarded["gmail"] && IsDirectEmailSendCommand(cmd) {
		return EmailDenyReason
	}
	if guarded["jira"] && IsDirectJiraWriteCommand(cmd) {
		return JiraDenyReason
	}
	if IsDirectGithubPublishCommand(cmd) {
		return GithubDenyReason
	}
	if IsSelfApproveCommand(cmd) {
		return SelfApproveDenyReason(guarded)
	}
	return ""
}

// PreToolUseDeny is Claude Code's PreToolUse deny shape. NO top-level `decision`: Claude Code only
// takes approve|block there, rejects "deny", drops the WHOLE reply as a non-blocking error and the
// command RUNS. The allow answer is {"ok":true} and must never contain "hookSpecificOutput" (the hook
// commands pipe through `grep -F hookSpecificOutput`).
type PreToolUseDeny struct {
	HookSpecificOutput struct {
		HookEventName            string `json:"hookEventName"`
		PermissionDecision       string `json:"permissionDecision"`
		PermissionDecisionReason string `json:"permissionDecisionReason"`
	} `json:"hookSpecificOutput"`
}

// Deny builds the PreToolUse deny for reason.
func Deny(reason string) PreToolUseDeny {
	var d PreToolUseDeny
	d.HookSpecificOutput.HookEventName = "PreToolUse"
	d.HookSpecificOutput.PermissionDecision = "deny"
	d.HookSpecificOutput.PermissionDecisionReason = reason
	return d
}
