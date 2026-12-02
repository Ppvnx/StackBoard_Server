// Package prclassify is every way an agent may touch a pull request, and what each one means — the
// port of lib/pr_actions.mjs.
//
// It is a pure leaf (stdlib only, no DB, no settings, no network) because three callers need these
// decisions and only one of them has a host:
//
//  1. the outbound guard builds the Bash deny list FROM this table, so the tool's action set and the
//     deny list cannot drift apart (they had: `merge` was queueable while `gh pr merge` ran free);
//  2. the `pr` MCP tool dispatches on Policy — queue it, run it now, or refuse it for this role;
//  3. the hook transport runs BashAction with the host DOWN, so a PR write attempted during a restart
//     is denied locally (HostDownDenyReason) instead of running unattached.
//
// Attach is the user's rule: an action that WRITES to the PR makes the task OWN it (task_pr, the
// poller drives its column); one that only says something about it TRACKS it (task_tracking_pr).
//
// A role is a string; "" stands for TS null (a run with no stamped role).
package prclassify

import (
	"regexp"
	"slices"
	"strings"
)

// Actions is every action the `pr` MCP tool accepts, in the order the deny text lists them. The Bash
// deny list is derived from this, so adding a row here closes that door in the same commit.
var Actions = []string{
	"create", "edit", "ready", "draft", "reopen", "merge", "close",
	"comment", "reply", "approve", "request_changes", "track", "threads", "resolve",
}

// owning are the actions that WRITE to the PR ⇒ task_pr. `track` is tracked by definition and
// `threads` is a read that attaches nothing at all (the caller skips it).
var owning = map[string]bool{
	"create": true, "edit": true, "ready": true, "draft": true, "reopen": true, "merge": true, "close": true,
}

// Known reports whether action is one of Actions.
func Known(action string) bool { return slices.Contains(Actions, action) }

// Attach is which table this action attaches the PR to: "owned" or "tracked".
func Attach(action string) string {
	if owning[action] {
		return "owned"
	}
	return "tracked"
}

// Policy is what happens when role asks for action: "queue" (a review-buffer row the user approves),
// "direct" (the host runs gh now) or "deny".
//
//   - `pr_review` is the PRs page's READ-ONLY reviewer: comment, reply and approve queue; the rest is
//     refused, which is what keeps it from ever owning (and the poller from driving) its subject.
//   - `pr_reviewer` is the Orchestrator's CARD reviewer: Building is zero-human, so its owning actions
//     (bar close) run directly; it may not create — a card's PR is the worker's.
//   - `user` is the human clicking it themselves (POST /api/v2/tasks/{id}/pr-act): everything direct.
//   - everyone else: create is the single direct write; every later touch parks in the buffer.
func Policy(action, role string) string {
	if !Known(action) {
		return "deny"
	}
	if action == "track" || action == "threads" {
		return "direct"
	}
	switch role {
	case "user":
		return "direct"
	case "pr_review":
		if action == "comment" || action == "reply" || action == "approve" {
			return "queue"
		}
		return "deny"
	case "pr_reviewer":
		if action == "create" {
			return "deny"
		}
		if owning[action] && action != "close" {
			return "direct"
		}
		return "queue"
	}
	if action == "create" {
		return "direct"
	}
	return "queue"
}

// PolicyDenyReason is why this role may not do this, for the tool's refusal (agents and tests read it
// verbatim).
func PolicyDenyReason(action, role string) string {
	if !Known(action) {
		return `unknown action "` + action + `" — one of: ` + strings.Join(Actions, ", ")
	}
	if role == "pr_review" {
		return `a read-only PR reviewer may only "comment", "reply" and "approve" — "` + action + `" is refused. ` +
			`Decisions about someone's PR belong to its author and the user.`
	}
	if role == "pr_reviewer" && action == "create" {
		return "the card's pull request belongs to its worker — a reviewer does not open one."
	}
	return `"` + action + `" is not available to this session.`
}

// The classifier's patterns. JS lookaheads are rewritten for RE2: X(?![/\w]) is X(?:[^/\w]|$), which is
// the same existence test (\d ⊂ \w, so a digit run before it can only end at the full run either way).
var (
	reGhPR        = regexp.MustCompile(`\bgh\s+pr\s+(create|edit|ready|draft|reopen|merge|close|comment|review|lock|unlock)\b`)
	reApprove     = regexp.MustCompile(`--approve\b`)
	reReqChanges  = regexp.MustCompile(`--request-changes\b`)
	reIssueCmt    = regexp.MustCompile(`\bgh\s+issue\s+comment\b`)
	reGraphQL     = regexp.MustCompile(`\bgh\s+api\s+graphql\b`)
	reResolve     = regexp.MustCompile(`\b(un)?resolveReviewThread\b`)
	reThreadReply = regexp.MustCompile(`\baddPullRequestReviewThreadReply\b`)
	reIsAPI       = regexp.MustCompile(`\bgh\s+api\b|api\.github\.com/`)
	reMethod      = regexp.MustCompile(`(?i)(?:-X|--request|--method)[\s=]*["']?(POST|PATCH|PUT|DELETE)\b`)
	reGhAPIWrite  = regexp.MustCompile(`(^|\s)-(f|F|d)([\s=@"']|$)|--(field|raw-field|input|data)\b`)
	reReplies     = regexp.MustCompile(`/pulls/(\d+/)?comments/\d+/replies\b`)
	reComments    = regexp.MustCompile(`/(pulls|issues)/(\d+/)?(comments|reviews)\b`)
	reMerge       = regexp.MustCompile(`/pulls/\d+/merge\b`)
	rePullsColl   = regexp.MustCompile(`/pulls(?:[^/\w]|$)`)
	rePullsOne    = regexp.MustCompile(`/pulls/\d+(?:[^/\w]|$)`)
)

// BashAction is the action a Bash command performs on a PR, or "" when it performs none.
//
// READS STAY "", deliberately: `gh pr view/list/diff`, `gh search prs` and `git log` surface PR urls
// from other repos, and attaching those mis-attributes them. A write is marked by the subcommand, or —
// for an agent whose gh can't resolve github.com and falls back to curl — by an HTTP method against a
// pulls endpoint. Of GraphQL only the two review-thread mutations are classified (they have no REST
// spelling taking a thread id); every other mutation meets the guard's final GitHub-publish deny.
func BashAction(cmd string) string {
	if cmd == "" {
		return ""
	}
	if m := reGhPR.FindStringSubmatch(cmd); m != nil {
		switch verb := m[1]; verb {
		case "lock", "unlock":
			return "edit"
		case "review":
			if reApprove.MatchString(cmd) {
				return "approve"
			}
			if reReqChanges.MatchString(cmd) {
				return "request_changes"
			}
			return "comment"
		default:
			return verb
		}
	}
	if reIssueCmt.MatchString(cmd) {
		return "comment"
	}
	if reGraphQL.MatchString(cmd) {
		if reResolve.MatchString(cmd) {
			return "resolve"
		}
		if reThreadReply.MatchString(cmd) {
			return "reply"
		}
	}

	isAPI := reIsAPI.MatchString(cmd)
	method := reMethod.FindStringSubmatch(cmd)
	ghAPIWrite := isAPI && reGhAPIWrite.MatchString(cmd)
	if method == nil && !ghAPIWrite {
		return ""
	}
	verb := "POST"
	if method != nil {
		verb = strings.ToUpper(method[1])
	}
	switch {
	case reReplies.MatchString(cmd):
		return "reply"
	case reComments.MatchString(cmd):
		return "comment"
	case reMerge.MatchString(cmd):
		return "merge"
	case rePullsColl.MatchString(cmd) && verb == "POST":
		return "create"
	case rePullsOne.MatchString(cmd) && (verb == "PATCH" || verb == "PUT"):
		return "edit"
	}
	return ""
}

// BashDenyReason is the deny shown when a PR action is attempted from Bash. Role-independent on
// purpose: Bash is never the door, and which actions a session may then take is Policy's decision.
func BashDenyReason(action string) string {
	return `StackBoard blocks acting on a pull request from a shell command — this one would "` + action + `" it. ` +
		"Use the `pr` MCP tool instead: `pr(action: \"" + action + "\", …)`. " +
		"It is the only door, and it is what attaches the PR to this task — a PR touched past it is invisible to the board. " +
		"Actions: create, edit, ready, draft, reopen, merge, close, comment, reply, approve, request_changes, track, threads, resolve. " +
		"Some are queued for the user to approve (the tool says which when you call it); the rest run immediately and answer with the result."
}

// HostDownDenyReason is the deny for a PR write attempted while the host is unreachable (the hook
// transport decides this with no network). Fail CLOSED here and open everywhere else: a PR opened
// during a restart is a PR attached to nothing, and a retry costs the agent one turn.
func HostDownDenyReason(action string) string {
	return `StackBoard is restarting, so this "` + action + `" cannot be recorded against the task right now. ` +
		"Wait a few seconds and call the `pr` MCP tool — `pr(action: \"" + action + "\", …)`. " +
		"Do NOT work around this with a shell command: a pull request opened while the board is down is attached to nothing."
}
