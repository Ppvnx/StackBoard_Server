#!/usr/bin/env node
// Regenerates golden_guard.json and ../../../suffix/testdata/golden_suffix.json by running the
// TypeScript host's OWN pure modules (lib/pr_actions.mjs, lib/outbound_guard.ts, lib/agent_suffix.ts)
// over the corpus below, read-only:
//
//   node --experimental-strip-types internal/outbound/testdata/gen/gen.mjs /path/to/StackBoard
//
// Nothing is written into the TypeScript checkout (type stripping keeps no cache).
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const HERE = path.dirname(fileURLToPath(import.meta.url));
const ts = path.resolve(process.argv[2] ?? "");
const imp = (rel) => import(pathToFileURL(path.join(ts, rel)).href);
const pa = await imp("lib/pr_actions.mjs");
const og = await imp("lib/outbound_guard.ts");
const sf = await imp("lib/agent_suffix.ts");

const CMDS = [
  // gh pr verbs
  'gh pr create --base main --title "x" --body "y"', "gh pr create",
  'cd /w/infra; gh pr create --base main --head octocat/abc-1464 --title "t" --body "b"',
  "gh pr edit 7058 --body x", "gh pr ready 19937", "gh pr ready 7058 --undo", "gh pr reopen 123",
  "gh pr merge --squash", "gh pr close 12", "gh pr lock 12", "gh pr unlock 12", 'gh pr comment 7058 --body "hi"',
  "gh pr review --comment --body-file /tmp/x", "gh pr review --approve", "gh pr review --request-changes --body x",
  'gh issue comment 5 --body "x"', "gh pr draft 3", "gh  pr\tmerge 9", "gh pr mergeable", "xgh pr merge 1",
  "gh pr track 1", "export GH_TOKEN=$(gh auth token --user someone 2>/dev/null); gh pr merge 7 --repo acme/app --squash",
  "cd /tmp/wt\ngh pr review 7 --approve",
  // REST
  'curl -X POST https://api.github.com/repos/o/r/pulls -d \'{"title":"x"}\'',
  "gh api --method POST repos/o/r/pulls -f title=x", "curl -X PATCH https://api.github.com/repos/o/r/pulls/7 -d '{}'",
  "curl -X PUT https://api.github.com/repos/o/r/pulls/7/merge -d '{}'",
  "curl -X POST https://api.github.com/repos/o/r/pulls/7/comments -d '{}'",
  "gh api --method POST repos/o/r/pulls/7/reviews -f event=APPROVE",
  "curl -X POST https://api.github.com/repos/o/r/issues/7/comments -d '{}'",
  "gh api -X PATCH repos/o/r/pulls/comments/4049175723 -f body=edited", "gh api -X DELETE repos/o/r/issues/comments/99",
  "gh api -X POST repos/acme/app/pulls/42/comments/900/replies -f body=fixed",
  `curl -X POST https://api.github.com/repos/acme/app/pulls/42/comments/900/replies -d '{"body":"fixed"}'`,
  "gh api -X POST repos/acme/app/pulls/42/comments -f body=nit",
  "gh api repos/acme/app/pulls/7/comments -f body=x -f path=a.ts",
  "gh api --method POST repos/acme/app/issues/7/comments --input body.json",
  'curl -s --resolve api.github.com:443:140.82.114.5 -H "Authorization: Bearer $(gh auth token)" -X POST https://api.github.com/repos/acme/app/pulls/7/reviews -d @review.json',
  "curl https://api.github.com/repos/acme/app/issues/7/comments --data '{\"body\":\"hi\"}'",
  "curl -X patch https://api.github.com/repos/o/r/pulls/7", "curl --request=PUT https://api.github.com/repos/o/r/pulls/7x",
  "curl -X PATCH https://api.github.com/repos/o/r/pulls/7/files", "curl -X POST https://api.github.com/repos/o/r/pulls?x=1",
  "curl -X POST https://api.github.com/repos/o/r/pullsx", "curl -X PUT https://api.github.com/repos/o/r/pulls/12345",
  "gh api repos/o/r/pulls -F draft=true", "gh api repos/o/r/pulls -f", "gh api repos/o/r/pulls/7 --field title=x",
  "curl -X DELETE 'https://api.github.com/repos/o/r/pulls/7'",
  // graphql
  `gh api graphql -f query='query { repository(owner:"o",name:"r"){ pullRequest(number:1){ reviewThreads(first:50){ nodes{ id isResolved } } } } }'`,
  `gh api graphql -f query='mutation { resolveReviewThread(input:{threadId:"PRRT_x"}){ thread{ isResolved } } }'`,
  `gh api graphql -f query='mutation { unresolveReviewThread(input:{threadId:"PRRT_x"}){ thread{ isResolved } } }'`,
  `gh api graphql -f query='mutation { addPullRequestReviewThreadReply(input:{pullRequestReviewThreadId:"PRRT_x",body:"fixed"}){ comment{ url } } }'`,
  `gh api graphql -f query='mutation { mergePullRequest(input:{pullRequestId:"x"}){ clientMutationId } }'`,
  `gh api graphql -f query='mutation { addComment(input: {}) { clientMutationId } }'`,
  `gh api graphql -f query='query { viewer { login } }'`,
  // reads
  "gh pr view 7058 --json state", "gh pr list --head octocat/abc-1464 --json number,title,url", "gh pr diff 7058",
  "gh pr checks --watch", "gh search prs --author @me", "gh api repos/o/r/pulls --jq '.[].html_url'",
  "gh api repos/o/r/pulls/7/comments --jq '.[].body'", "git log --oneline -5", "git push -u origin octocat/abc-1464",
  "echo https://github.com/o/r/pull/19937", "gh pr view 7 --comments", "gh pr view 1", "gh pr diff 1", "gh pr list", "gh pr checks",
  'curl -s -H "Authorization: Bearer $TOK" https://api.github.com/repos/acme/app/pulls/7/comments',
  // jira
  `curl -X POST -u "a@b.com:$(cat ~/.jira_token)" https://x.atlassian.net/rest/api/3/issue/ABC-1257/comment -d @/tmp/c.json`,
  `curl -s --request PUT https://x.atlassian.net/rest/api/3/issue/ABC-1257 -d '{"fields":{}}'`,
  `curl -X POST https://x.atlassian.net/rest/api/2/issue/ABC-1/transitions -d '{"transition":{"id":"31"}}'`,
  `curl -s -u "a@b.com:$TOK" "https://x.atlassian.net/rest/api/3/issue/ABC-1257?fields=summary,comment"`,
  `curl -s "https://x.atlassian.net/rest/api/3/issue/ABC-1257/comment"`, `curl -X POST https://example.com/rest/api/3/thing`,
  `curl -X post https://x.atlassian.net/REST/API/3/ISSUELINK -d x`, `curl https://x/rest/api/3/worklog --data-urlencode a=b`,
  `curl https://x/rest/api/3/issue/A-1 -dfoo`, `curl https://x/rest/api/3/issue/A-1 --data-binary=@f`,
  // jira: a write spelled in code or by another CLI (#4820)
  `cd /tmp/s\ncat > split.py <<'EOF'\nBASE = 'https://x.atlassian.net/rest/api/3'\nnew = call('POST', '/issue', {})\nEOF\npython3 -I split.py`,
  `python3 -c "import requests; requests.post('https://x.atlassian.net/rest/api/3/issue', json={})"`,
  `node -e "fetch('https://x.atlassian.net/rest/api/3/issue/ABC-1/comment', {method: 'POST', body: b})"`,
  `curl --json '{"body":"x"}' https://x.atlassian.net/rest/api/3/issue/ABC-1/comment`,
  `http PUT https://x.atlassian.net/rest/api/3/issue/ABC-1 summary=x`, `xh DELETE https://x.atlassian.net/rest/api/2/issueLink/9`,
  `curl -s -X POST https://x.atlassian.net/rest/api/3/search/jql -d '{"jql":"project=ABC"}'`,
  `curl -s https://x.atlassian.net/rest/api/3/issue/ABC-1 | grep -F summary; gh pr view 5 --json body,title`,
  `curl https://api.atlassian.com/ex/jira/c1/rest/api/3/issue --form f=@a`, `curl https://x/rest/api/3.1/issue -d x`,
  `BASE='https://x.atlassian.net/rest/api/3'; requests.put(BASE + '/issue/ABC-1')`, `s.delete('https://jira.x/rest/api/2/issue/1')`,
  `session.delete('https://jira.x/rest/api/2/issue/1')`, `curl --upload-file a https://x.atlassian.net/rest/api/3/issue/A-1/attachments`,
  `curl --post-data x https://x/rest/api/3/worklog`, `curl --body-file b https://x/rest/api/3/issueLink`,
  // self-approve
  "curl -X POST http://localhost:8442/api/v2/jira-updates/7/approve", "curl -X POST http://127.0.0.1:8442/api/v2/slack/queue/3/approve",
  "curl -X POST $HOOK_BASE_URL/api/v2/pr-comments/queue/9/approve", "curl -X POST https://localhost:8443/api/v2/gmail/queue/2/approve",
  "curl -X POST localhost:8442/api/v2/extensions/acme/outbound/x1/approve",
  `curl -X POST localhost:8442/api/v2/tasks/4195/pr-act -d '{"action":"merge"}'`, `curl localhost:8442/api/v2/prs/act -d '{"action":"merge"}'`,
  `curl localhost:8442/api/v2/tasks/4195/jira-comments -d '{"body":"done"}'`, `curl -X POST localhost:8442/api/v2/tasks/4195/ire-summary/jira-comment`,
  `curl localhost:8442/api/v2/slack/conversations/12/replies -d '{"text":"hi"}'`, `curl -X POST localhost:8442/api/v2/slack/conversations/12/jira-issue -d '{}'`,
  `curl localhost:8442/api/v2/gmail/threads/abc123/replies -d '{"text":"hi"}'`,
  "curl -X POST localhost:8442/api/v2/jira-updates/approve-closed", "curl -X POST localhost:8442/api/v2/x/approve-closed2",
  "curl -X POST localhost:8442/api/v2/x/approvex", "curl -X POST localhost:8442/api/v2/x/approve-", "curl -X POST localhost:8442/api/v2/prs/actions",
  "curl -X POST localhost:8442/api/v2/prs/act-now", "curl -X POST 'localhost:8442/api/v2/prs/act'", "curl -d x localhost/api/v2/tasks/1/pr-act?x",
  "curl -s localhost:8442/api/v2/outbound", "curl -s localhost:8442/api/v2/tasks/4195/jira-updates",
  "curl -s localhost:8442/api/v2/slack/conversations/12/replies", "curl -s localhost:8442/api/v2/tasks/4195/documents",
  // github publish
  'gh issue create --title "Follow-up" --body "x"', "gh issue edit 4195 --body x", "gh issue close 4195", 'gh release create v1.2.0 --notes "x"',
  "gh gist create notes.md", "gh repo create acme/scratch --public", `curl -X POST https://api.github.com/repos/o/r/issues -d '{"title":"x"}'`,
  "gh issue list", "gh issue view 4195", "gh release list", "gh api repos/o/r/issues --jq '.[].title'",
  "gh api repos/o/r/issues/12 -f state=closed", "gh api repos/o/r/issues/12/labels -f labels=x", "gh api -X POST repos/o/r/releases/1/assets",
  "gh api repos/o/r/discussions -F x=1", "gh api repos/o/r/gists?x -f a", "gh repo view", "gh repo clone o/r",
  // slack
  "curl -X POST https://slack.com/api/chat.postMessage -d @m.json", "curl -X POST https://slack.com/api/reactions.add -d 'name=eyes'",
  "curl -X POST https://slack.com/api/files.getUploadURLExternal", "curl -X POST https://slack.com/api/canvases.create",
  "curl -X POST https://slack.com/api/pins.add", "curl -X POST https://slack.com/api/conversations.invite",
  "curl -X POST https://hooks.slack.com/services/T0/B0/xxx -d @m.json",
  "curl -s 'https://slack.com/api/conversations.history?channel=C1'", "curl -s 'https://slack.com/api/conversations.replies?channel=C1&ts=1'",
  "curl -s 'https://slack.com/api/search.messages?query=is:dm'", "curl -s 'https://slack.com/api/users.info?user=U1'",
  "curl -s https://slack.com/api/users.info https://slack.com/api/chat.update", "curl https://slack.com/api/chat",
  "curl -s -X POST https://slack.com/api/chat.postMessage -H 'Authorization: Bearer $TOK' -d channel=C1 -d text=hi",
  "curl -X POST -H 'Content-type: application/json' --data '{\"text\":\"hi\"}' https://hooks.slack.com/services/T0/B0/xyz",
  // gmail
  "curl -X POST https://gmail.googleapis.com/gmail/v1/users/me/messages/send -d @m.json",
  'curl -s -H "Authorization: Bearer $TOK" https://gmail.googleapis.com/gmail/v1/users/me/threads',
  "curl https://gmail.googleapis.com/gmail/v1/users/a@b.com/drafts/send", "curl https://gmail.googleapis.com/gmail/v1/users//messages/send",
  // misc
  "", "ls -la", "echo gh pr merge", "gh api user --jq .login", "gh api -X GET /repos/o/r/actions/runs -f created=>=2024 -F per_page=100",
];

const SETS = { all: undefined, none: new Set(), slack: new Set(["slack"]), gmail: new Set(["gmail"]), jira: new Set(["jira"]) };
const guard = CMDS.map((cmd) => ({
  cmd,
  bash_action: pa.prBashAction(cmd) ?? "",
  slack: og.isDirectSlackPostCommand(cmd),
  gmail: og.isDirectEmailSendCommand(cmd),
  jira: og.isDirectJiraWriteCommand(cmd),
  github: og.isDirectGithubPublishCommand(cmd),
  self: og.isSelfApproveCommand(cmd),
  deny: Object.fromEntries(Object.entries(SETS).map(([k, s]) => [k, code(og.directPostDenyReason(cmd, s) ?? "", k)])),
}));
// The deny TEXTS are checked once each (texts below); per command only which one fired is kept.
function code(reason, set) {
  if (!reason) return "";
  for (const a of pa.PR_ACTIONS) if (reason === pa.prBashDenyReason(a)) return `pr:${a}`;
  for (const [k, v] of Object.entries({ slack: og.SLACK_DENY_REASON, gmail: og.EMAIL_DENY_REASON, jira: og.JIRA_DENY_REASON, github: og.GITHUB_DENY_REASON })) {
    if (reason === v) return k;
  }
  if (reason === og.selfApproveDenyReason(SETS[set])) return "self";
  throw new Error(`unclassified reason: ${reason}`);
}
const texts = {
  slack: og.SLACK_DENY_REASON, gmail: og.EMAIL_DENY_REASON, jira: og.JIRA_DENY_REASON, github: og.GITHUB_DENY_REASON,
  ...Object.fromEntries(Object.entries(SETS).map(([k, s]) => [`self_${k}`, og.selfApproveDenyReason(s)])),
};

const ROLES = ["", "worker", "pr_review", "pr_reviewer", "user", "verifier"];
const ACTIONS = [...pa.PR_ACTIONS, "rebase", ""];
const policy = [];
for (const a of ACTIONS) for (const r of ROLES) {
  const role = r === "" ? null : r;
  policy.push({ action: a, role: r, policy: pa.prActionPolicy(a, role), deny: pa.prPolicyDenyReason(a, role), attach: pa.prActionAttach(a) });
}
const reasons = ACTIONS.map((a) => ({ action: a, bash: pa.prBashDenyReason(a), host_down: pa.prHostDownDenyReason(a) }));

const TOOLS = [
  "mcp__claude_ai_Atlassian_MCP__createJiraIssue", "mcp__claude_ai_Atlassian_Rovo__editJiraIssue",
  "mcp__claude_ai_Atlassian_MCP__addCommentToJiraIssue", "mcp__claude_ai_Atlassian_MCP__createIssueLink",
  "mcp__jira__jira_create_issue", "mcp__claude_ai_Atlassian_MCP__getJiraIssue",
  "mcp__claude_ai_Atlassian_MCP__searchJiraIssuesUsingJql", "mcp__claude_ai_Atlassian_MCP__lookupJiraAccountId",
  "mcp__jira__jira_get_issue", "mcp__claude_ai_Atlassian_MCP__createConfluencePage",
  "mcp__claude_ai_Atlassian_MCP__atlassianUserInfo", "mcp__github__create_issue", "mcp__stackboard__jira_propose",
  "Bash", "", "mcp__", "mcp__jira", "mcp__JIRA__TRANSITIONISSUE", "mcp__jira__GETIssue", "mcp__jira__add_worklog",
  "mcp__atlassian__transitionJiraIssue", "mcp__jira__issue2Find", "mcp__x__jiraIssue", "mcp__jira__x__viewIssue",
];
const mcp = TOOLS.map((tool) => ({ tool, write: og.isJiraMcpWrite(tool), deny: og.jiraMcpDenyReason(tool) !== null }));

fs.writeFileSync(path.join(HERE, "..", "golden_guard.json"), JSON.stringify({ guard, policy, reasons, texts, mcp }, null, 1) + "\n");

const SUFFIXES = ["🤖 by a robot", "  ", "", "🤖 Reviewed by {me}", ":claude: Reviewed by {me} :stackboard:", "{me}", "by{me}",
  "🤖 Reviewed by @someone", "{me} and {me}", "x by {me}", "Reviewed\u000bby {me}", "nearby{me}", "{me}!", " by  {me} by {me}"];
const BODIES = ["ship it", "ship it\n", "", "   \n", "ship it\n🤖 by a robot", "ship it\n\n🤖 Reviewed by @octo", "x ", "a\r\n"];
const MES = [null, "", "  ", "@octo", " @pat ", "me@example.com"];
const suffix = [];
for (const b of BODIES) for (const s of SUFFIXES) for (const m of MES) {
  suffix.push({ body: b, suffix: s, me: m ?? "", out: sf.withAgentSuffix(b, s, m) });
}
fs.writeFileSync(path.join(HERE, "..", "..", "..", "suffix", "testdata", "golden_suffix.json"), JSON.stringify(suffix, null, 1) + "\n");
