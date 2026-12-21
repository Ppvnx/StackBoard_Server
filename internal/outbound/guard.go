package outbound

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/prclassify"
)

// The outbound guard (lib/outbound_guard.ts): the ONE decision for which Bash commands are direct
// outbound paths around the four review buffers. Shared by the agent-hooks PreToolUse handler (task
// sessions) and `POST /api/agent-hooks/PreToolUse?guard=1` (aux, chat). Pure: the caller
// passes which destinations are still guarded.
//
// Reads always pass: a write is marked by a method or a data flag. The PR half is DERIVED from
// prclassify.BashAction, never a second list. Only what an agent session sends is judged here; the
// host's own templated posts and what the user typed in the app never pass through it.

// Guards are the destinations a bundled extension's switch guards (`owns.guards`), each with the queue
// tool its deny names. A switched-off extension's destination is not guarded at all: its tool is
// withdrawn, and a deny naming a tool that does not exist is worse than none. PR/GitHub is always
// guarded.
var Guards = map[string]string{"slack": "slack_post", "gmail": "email_post", "jira": "jira_propose"}

const (
	EmailDenyReason = "StackBoard blocks sending mail directly (the Gmail API's messages.send) from agent sessions. " +
		"Use the `email_post` MCP tool instead — it queues the reply for the user to approve on the Email page."

	JiraDenyReason = "StackBoard blocks writing to Jira directly from agent sessions — the REST API from a shell " +
		"or a script, or any Jira MCP tool — even when the user asked for the change in this " +
		"conversation: approving the queued change IS their go-ahead. " +
		"Use the `jira_propose` MCP tool instead — it queues a title, description, comment, epic, " +
		"status or whole new ticket for the user to approve (a split is a `create` plus a `title`/`description`). " +
		"A ticket StackBoard is working changes status by a column move on the board, not an API call. Reading stays open."

	GithubDenyReason = "StackBoard blocks creating or editing GitHub issues, gists and repos from an " +
		"agent session — they are published the moment they exist and no one has reviewed them. " +
		"There is no queue for these: file it with `propose_action_items` so the user can act on it, " +
		"or ask the user directly. (Pull requests are different — the `pr` MCP tool is their door.)"

	SlackDenyReason = "StackBoard blocks reaching Slack directly from agent sessions — any Web API method a teammate " +
		"would SEE (posting, reactions, files, canvases, pins, invites) and any incoming webhook. " +
		"Reads are fine: conversations.history/replies/list/info, search.messages, users.info and the " +
		"rest of the read methods all run. To say something, use the `slack_post` MCP tool — it queues " +
		"the message for the user to approve on the Slack page."

	InjectDenyReason = "StackBoard blocks a task's agent from typing into another session — `stackboard task " +
		"inject`/`answer`, a task's queue, or a terminal, chat or run's input route. A message to another " +
		"task's agent goes through the `message_session` MCP tool: the user approves it, then it reaches that " +
		"session once it is idle (`list_sessions` and `read_session` show who is doing what). Queue it, say " +
		"what you queued, and finish your turn."

	ChatSpawnDenyReason = "StackBoard blocks an agent from opening a chat (`POST /api/v2/chats`) — a BBot Chat or any " +
		"other. Chats are the user's own panes, opened from the Terminal page. Hand work to a running session with " +
		"`message_session`, or file it with `propose_action_items`."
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
	tools = append(tools, "message_session", "pr")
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
	reJiraBase    = regexp.MustCompile(`/rest/api/[23](?:[^\w.]|$)|api\.atlassian\.com/ex/jira\b`)
	reJiraWord    = regexp.MustCompile(`(?i)atlassian|jira`)
	reJiraLeaf    = regexp.MustCompile(`/(?:issue|issueLink|worklog)\b`)
	reWriteMethod = regexp.MustCompile(`(?i)(?:^|\s)(?:-X|--request|--method)[\s=]*["']?(POST|PUT|PATCH|DELETE)\b`)
	reDataFlag    = regexp.MustCompile(`(?:^|\s)(?:-d|--data(?:-raw|-binary|-urlencode)?|--form|--upload-file|--(?:post|body)-(?:data|file))[\s=]`)
	// curl's `--json '{…}'` / `--json @f`, never `gh … --json body,title` (a read).
	reJSONFlag  = regexp.MustCompile(`(?:^|\s)--json[\s=]+["'@{]`)
	reHTTPieCLI = regexp.MustCompile(`\b(?:http|https|xh)\s+(?:POST|PUT|PATCH|DELETE)\b`)
	// StackBoard's own CLI: `stackboard api POST /api/v2/…` reaches any route with no curl flag at all.
	reStackboardAPIWrite = regexp.MustCompile(`(?i)\bstackboard\s+api\s+(?:POST|PUT|PATCH|DELETE)\b`)
	// reCodeWrite is CODE_WRITE: a write in CODE rather than on a curl line — a quoted method (`'POST'`,
	// `method: "PUT"`) or an HTTP client's write call (`requests.post(`).
	reCodeWrite = regexp.MustCompile("[\"'`](?:POST|PUT|PATCH|DELETE)[\"'`]|\\.(?:post|put|patch)\\s*\\(|\\b(?:requests|httpx|axios|session)\\.delete\\s*\\(")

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

	// A task's agent typing into ANOTHER session: the CLI verbs, and every input route they reach.
	reInjectCLI       = regexp.MustCompile(`\bstackboard\s+task\s+(?:inject|answer|ans)\b`)
	sessionInputPaths = []*regexp.Regexp{
		regexp.MustCompile("/api/v2/tasks/[^/\\s\"'`]+/queue(?:[^\\w-]|$)"),
		regexp.MustCompile("/api/v2/(?:terminals|aux-sessions|chats)/[^/\\s\"'`]+/messages(?:[^\\w-]|$)"),
		regexp.MustCompile("/api(?:/v2)?/runs/[^/\\s\"'`]+/feedback(?:[^\\w-]|$)"),
	}

	reIssueWrite   = regexp.MustCompile(`\bgh\s+issue\s+(create|edit|close|reopen|delete|transfer|pin|unpin|lock|unlock)\b`)
	reGistWrite    = regexp.MustCompile(`\bgh\s+gist\s+(create|edit|delete)\b`) // releases are allowed: the user cuts them from agent sessions
	reRepoWrite    = regexp.MustCompile(`\bgh\s+repo\s+(create|edit|delete|rename|archive)\b`)
	reGraphQL      = regexp.MustCompile(`\bgh\s+api\s+graphql\b`)
	reMutation     = regexp.MustCompile(`\bmutation\b`)
	reIsAPI        = regexp.MustCompile(`\bgh\s+api\b|api\.github\.com/`)
	reFieldFlag    = regexp.MustCompile(`(^|\s)-(f|F)([\s=@"']|$)|--(field|raw-field|input)\b`)
	rePublishPaths = regexp.MustCompile(`/(issues|gists|discussions)(?:[^/\w]|$)|/issues/\d+(?:[^/\w]|$)`)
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
//
// A script spells it in pieces: #4820 split a ticket with `BASE = 'https://x.atlassian.net/rest/api/3'`
// and `call('POST', '/issue', …)` in a python file, so the base, the path and the method are matched
// apart — over the command AND the files it runs (ScriptsRunBy, the caller's job).
//
// ponytail: what a string match can see — a write in a module the script imports, or a url assembled
// at runtime, still passes. Airtight needs the network, not the hook.
func IsDirectJiraWriteCommand(cmd string) bool {
	jira := reJiraPath.MatchString(cmd) ||
		(reJiraBase.MatchString(cmd) && reJiraWord.MatchString(cmd) && reJiraLeaf.MatchString(cmd))
	return jira && (hasWriteMethod(cmd) || reCodeWrite.MatchString(cmd))
}

// hasWriteMethod: a write method or a request body — what tells a curl that READS from one that
// changes. Shared by the Jira and self-approve checks.
func hasWriteMethod(cmd string) bool {
	return reWriteMethod.MatchString(cmd) || reDataFlag.MatchString(cmd) || reJSONFlag.MatchString(cmd) ||
		reHTTPieCLI.MatchString(cmd) || reStackboardAPIWrite.MatchString(cmd)
}

var (
	// reInterpreter: the interpreters whose first non-flag argument is the file they run.
	reInterpreter = regexp.MustCompile(`^(?:python[\d.]*|node|bun|deno|ruby|perl|php|bash|sh|zsh|tsx|ts-node)$`)
	reCd          = regexp.MustCompile(`(?:^|[\s;&|(])cd\s+["']?([^\s;&|"')]+)`)
	reSegment     = regexp.MustCompile(`&&|\|\||[;|\n]`)
	rePrefixWord  = regexp.MustCompile(`^(?:\w+=.*|env|sudo|time|exec|nohup|command)$`)
	reScriptExt   = regexp.MustCompile(`\.(?:py|[cm]?js|[cm]?ts|sh|bash|zsh|rb|pl|php)$`)
)

// ScriptsRunBy is scriptsRunBy: the text of the script files a Bash command RUNS — `python3 -I
// split.py`, `node x.mjs`, `./x.sh` — so a write kept in a file is judged like one typed on the command
// line. #4820 wrote split.py in its scratchpad and ran `cd <scratchpad> && python3 -I split.py`.
//
// Resolved against the session's cwd ("" = the home directory) and every directory the command `cd`s
// into. A file merely NAMED (`cat x.py`, `git add x.py`) is not read: only a file that executes can
// write. Inline code (`-c`, `-e`, a heredoc) is in the command text already.
func ScriptsRunBy(cmd, cwd string) string {
	home, _ := os.UserHomeDir()
	expand := func(p string) string {
		if p == "~" || strings.HasPrefix(p, "~/") {
			return home + p[1:]
		}
		return p
	}
	resolve := func(dir, p string) string {
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		abs, _ := filepath.Abs(p)
		return abs
	}
	base := cwd
	if base == "" {
		base = home
	}
	dirs := []string{base}
	for _, m := range reCd.FindAllStringSubmatch(cmd, -1) {
		dirs = append(dirs, resolve(base, expand(m[1])))
	}
	var files []string
	add := func(f string) {
		for _, g := range files {
			if g == f {
				return
			}
		}
		files = append(files, f)
	}
	for _, seg := range reSegment.Split(cmd, -1) {
		words := strings.Fields(seg)
		for i, w := range words {
			if strings.HasPrefix(w, `"`) || strings.HasPrefix(w, "'") {
				w = w[1:]
			}
			if strings.HasSuffix(w, `"`) || strings.HasSuffix(w, "'") {
				w = w[:len(w)-1]
			}
			words[i] = w
		}
		i := 0
		for i < len(words) && rePrefixWord.MatchString(words[i]) {
			i++
		}
		head := ""
		if i < len(words) {
			head = words[i]
		}
		if reInterpreter.MatchString(head[strings.LastIndex(head, "/")+1:]) {
			for i++; i < len(words) && (strings.HasPrefix(words[i], "-") || words[i] == "run"); i++ {
			}
			if i < len(words) && words[i] != "" {
				add(words[i])
			}
		} else if strings.Contains(head, "/") && reScriptExt.MatchString(head) {
			add(head)
		}
	}
	var out strings.Builder
	for _, file := range files {
		for _, dir := range dirs {
			path := resolve(dir, expand(file))
			st, err := os.Stat(path)
			if err != nil {
				continue // not in this directory — try the next
			}
			if st.Size() > 1_000_000 {
				break
			}
			b, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			out.WriteString("\n" + string(b))
			break
		}
	}
	return out.String()
}

// jiraReadVerbs are the words that make a Jira MCP tool a READ (`getJiraIssue`,
// `searchJiraIssuesUsingJql`, `jira_get_issue`).
var jiraReadVerbs = map[string]bool{"get": true, "search": true, "lookup": true, "list": true, "read": true,
	"fetch": true, "view": true, "find": true}

var (
	reJiraTool  = regexp.MustCompile(`(?i)jira|atlassian`)
	reIssueLeaf = regexp.MustCompile(`(?i)jira|issue|worklog`)
	reUpper     = regexp.MustCompile(`[A-Z]`)
)

// IsJiraMCPWrite is isJiraMcpWrite: an Atlassian or Jira MCP server's issue tool that is not a read —
// `createJiraIssue`, `editJiraIssue`, `addCommentToJiraIssue`, a community server's
// `jira_create_issue`. StackBoard's own server is excluded: `jira_propose` IS the door. Confluence tools
// are not issue tools, and the document gate (tasks.DocWriteDenyReason) owns them.
func IsJiraMCPWrite(toolName string) bool {
	if !strings.HasPrefix(toolName, "mcp__") || strings.HasPrefix(toolName, "mcp__stackboard__") {
		return false
	}
	if !reJiraTool.MatchString(toolName) {
		return false
	}
	leaf := toolName[strings.LastIndex(toolName, "__")+2:]
	if !reIssueLeaf.MatchString(leaf) {
		return false
	}
	// The leaf's words: split on every non-letter and before every capital (camelCase and snake_case).
	words := strings.FieldsFunc(reUpper.ReplaceAllString(leaf, "_$0"), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z')
	})
	for _, w := range words {
		if jiraReadVerbs[strings.ToLower(w)] {
			return false
		}
	}
	return true
}

// JiraMCPDenyReason is the deny for a Jira write through an MCP tool, or "". guarded nil = all.
func JiraMCPDenyReason(toolName string, guarded map[string]bool) string {
	if guarded == nil {
		guarded = AllGuarded()
	}
	if guarded["jira"] && IsJiraMCPWrite(toolName) {
		return JiraDenyReason
	}
	return ""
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

// Except is cmd with each of paths that is a host write route blanked out — moves that are the caller's
// own to make (a BBot Chat's claimed rows, claim.Service.Moves) — so the guard judges only the rest.
// A path matches whole: `/session-messages/1/approve` never blanks `/1/approve-all` or `/1/approve/x`.
func Except(cmd string, paths []string) string {
	for _, p := range paths {
		guarded := false
		for _, re := range hostWritePaths {
			guarded = guarded || re.MatchString(p)
		}
		if guarded {
			cmd = regexp.MustCompile(regexp.QuoteMeta(p)+`([^\w/.-]|$)`).ReplaceAllString(cmd, " ${1}")
		}
	}
	return cmd
}

// InjectDenyReasonFor is the deny for a board task's agent typing into another session — the CLI's
// `task inject`/`task answer`, or a write to a task's queue or a terminal, chat, aux pane or run's
// input — or "". Task sessions only (hooks' InjectDeny): BBot and the user's own chats act on the
// user's word, and a proposal BBot Triage runs is the host's exec, never a session's shell.
// ponytail: a task queuing into its OWN session is denied too — message_session is the one door.
func InjectDenyReasonFor(cmd string) string {
	if reInjectCLI.MatchString(cmd) {
		return InjectDenyReason
	}
	if !hasWriteMethod(cmd) {
		return ""
	}
	for _, re := range sessionInputPaths {
		if re.MatchString(cmd) {
			return InjectDenyReason
		}
	}
	return ""
}

// IsDirectGithubPublishCommand: an issue, release, gist or repo published on GitHub (pull requests are
// prclassify's). `gh issue comment` is absent on purpose — BashAction claims it.
func IsDirectGithubPublishCommand(cmd string) bool {
	if reIssueWrite.MatchString(cmd) || reGistWrite.MatchString(cmd) || reRepoWrite.MatchString(cmd) {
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
//
// cwd is the session's directory. Given (even ""), the scripts the command runs are read too
// (ScriptsRunBy) and judged with it for Slack, Gmail and Jira — the destinations whose messages an
// agent WRITES. PR stays command-only; a script that runs `gh pr` is a known gap.
// ponytail: variadic = TS's optional parameter (undefined reads no file).
func DirectPostDenyReason(cmd string, guarded map[string]bool, cwd ...string) string {
	if guarded == nil {
		guarded = AllGuarded()
	}
	if a := prclassify.BashAction(cmd); a != "" {
		return prclassify.BashDenyReason(a)
	}
	text := cmd
	if len(cwd) > 0 {
		text += ScriptsRunBy(cmd, cwd[0])
	}
	if guarded["slack"] && IsDirectSlackPostCommand(text) {
		return SlackDenyReason
	}
	if guarded["gmail"] && IsDirectEmailSendCommand(text) {
		return EmailDenyReason
	}
	if guarded["jira"] && IsDirectJiraWriteCommand(text) {
		return JiraDenyReason
	}
	if IsDirectGithubPublishCommand(cmd) {
		return GithubDenyReason
	}
	if IsSelfApproveCommand(cmd) {
		return SelfApproveDenyReason(guarded)
	}
	if IsChatSpawnCommand(cmd) {
		return ChatSpawnDenyReason
	}
	return ""
}

// reChatCreate is the chat-opening route itself, never a chat's own `/chats/{id}/…` routes.
var reChatCreate = regexp.MustCompile("/api/v2/chats(?:[^\\w/-]|$)")

// IsChatSpawnCommand: an agent's shell opening a chat — a BBot Chat starting more BBot Chats.
func IsChatSpawnCommand(cmd string) bool { return hasWriteMethod(cmd) && reChatCreate.MatchString(cmd) }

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
