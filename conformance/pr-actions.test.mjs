/**
 * lib/pr_actions.mjs — the one table every PR decision is derived from.
 *
 * Pure, so this needs no host: the classifier, the owned/tracked split, and the
 * per-role policy. The point of the file under test is that the Bash deny list
 * and the `pr` tool's action set cannot drift apart, so the tests that matter
 * most here are the ones asserting they are the SAME set.
 */
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import {
  PR_ACTIONS,
  prActionAttach,
  prActionPolicy,
  prBashAction,
  prBashDenyReason,
  prHostDownDenyReason,
  prPolicyDenyReason,
} from "../lib/pr_actions.mjs";
import {
  directPostDenyReason,
  isDirectGithubPublishCommand,
  isDirectJiraWriteCommand,
  isDirectPrCommentCommand,
  isDirectSlackPostCommand,
  isJiraMcpWrite,
  isSelfApproveCommand,
  jiraMcpDenyReason,
} from "../lib/outbound_guard.ts";
import os from "node:os";

describe("prBashAction — what a shell command would do to a PR", () => {
  const WRITES = [
    ['gh pr create --base main --title "x" --body "y"', "create"],
    ["gh pr create", "create"],
    ['cd /w/infra; gh pr create --base main --head octocat/abc-1464 --title "t" --body "b"', "create"],
    ["gh pr edit 7058 --body x", "edit"],
    ["gh pr ready 19937", "ready"],
    ["gh pr ready 7058 --undo", "ready"],
    ["gh pr reopen 123", "reopen"],
    ["gh pr merge --squash", "merge"],
    ["gh pr close 12", "close"],
    ["gh pr lock 12", "edit"],
    ["gh pr unlock 12", "edit"],
    ['gh pr comment 7058 --body "hi"', "comment"],
    ["gh pr review --comment --body-file /tmp/x", "comment"],
    ["gh pr review --approve", "approve"],
    ["gh pr review --request-changes --body x", "request_changes"],
    ['gh issue comment 5 --body "x"', "comment"],
  ];
  for (const [cmd, expected] of WRITES) {
    it(`${expected}: ${cmd.slice(0, 48)}`, () => {
      assert.equal(prBashAction(cmd), expected);
    });
  }

  // The REST fallback: an agent whose `gh` can't resolve github.com reaches for
  // curl, and ABC-1445 opened three PRs that way.
  const REST = [
    ['curl -X POST https://api.github.com/repos/o/r/pulls -d \'{"title":"x"}\'', "create"],
    ["gh api --method POST repos/o/r/pulls -f title=x", "create"],
    ["curl -X PATCH https://api.github.com/repos/o/r/pulls/7 -d '{}'", "edit"],
    ["curl -X PUT https://api.github.com/repos/o/r/pulls/7/merge -d '{}'", "merge"],
    ["curl -X POST https://api.github.com/repos/o/r/pulls/7/comments -d '{}'", "comment"],
    ["gh api --method POST repos/o/r/pulls/7/reviews -f event=APPROVE", "comment"],
    ["curl -X POST https://api.github.com/repos/o/r/issues/7/comments -d '{}'", "comment"],
    // The `<n>/` segment is optional: `/pulls/comments/<id>` EDITS a posted
    // review comment. Requiring it was a hole the old guard did not have.
    ["gh api -X PATCH repos/o/r/pulls/comments/4049175723 -f body=edited", "comment"],
    ["gh api -X DELETE repos/o/r/issues/comments/99", "comment"],
  ];
  for (const [cmd, expected] of REST) {
    it(`REST ${expected}: ${cmd.slice(0, 44)}`, () => {
      assert.equal(prBashAction(cmd), expected);
    });
  }

  // Reads must stay null. `gh pr list`/`view` print PR urls from other repos,
  // and attaching those mis-attributes them to whichever session ran one.
  const READS = [
    "gh pr view 7058 --json state",
    "gh pr list --head octocat/abc-1464 --json number,title,url",
    "gh pr diff 7058",
    "gh pr checks --watch",
    "gh search prs --author @me",
    "gh api repos/o/r/pulls --jq '.[].html_url'",
    "gh api repos/o/r/pulls/7/comments --jq '.[].body'",
    "git log --oneline -5",
    "git push -u origin octocat/abc-1464",
    "echo https://github.com/o/r/pull/19937",
  ];
  for (const cmd of READS) {
    it(`read, not a touch: ${cmd.slice(0, 44)}`, () => {
      assert.equal(prBashAction(cmd), null);
    });
  }
});

describe("the owned/tracked split", () => {
  it("a write to the PR owns it", () => {
    for (const a of ["create", "edit", "ready", "draft", "reopen", "merge", "close"]) {
      assert.equal(prActionAttach(a), "owned", a);
    }
  });
  it("a comment or verdict only tracks it", () => {
    for (const a of ["comment", "reply", "approve", "request_changes", "track", "resolve"]) {
      assert.equal(prActionAttach(a), "tracked", a);
    }
  });
  it("covers every action — no action is unclassified", () => {
    for (const a of PR_ACTIONS) {
      assert.ok(["owned", "tracked"].includes(prActionAttach(a)), a);
    }
  });
});

describe("prActionPolicy — queue, direct, or refused", () => {
  it("a read-only pr_review may comment, reply and approve, and nothing else", () => {
    assert.equal(prActionPolicy("comment", "pr_review"), "queue");
    // Answering the thread a point was made in IS the reviewer's job — the
    // same act as a comment, in the place that keeps the review one
    // conversation instead of two.
    assert.equal(prActionPolicy("reply", "pr_review"), "queue");
    assert.equal(prActionPolicy("approve", "pr_review"), "queue");
    for (const a of ["create", "edit", "ready", "reopen", "merge", "close", "request_changes"]) {
      assert.equal(prActionPolicy(a, "pr_review"), "deny", a);
    }
    // Resolving says the point was dealt with, which on someone else's PR is
    // the author's call. Reading the threads is not.
    assert.equal(prActionPolicy("resolve", "pr_review"), "deny");
    assert.equal(prActionPolicy("threads", "pr_review"), "direct");
  });

  it("answering a review is one loop: threads reads, reply and resolve are buffered", () => {
    // The three the `pr` tool exists to make reachable — the READ runs now,
    // and the reply and the resolve park behind the same buffer a comment
    // does: a reply is prose a teammate reads, and a resolved thread is what
    // its author reads as "dealt with".
    for (const role of [null, "worker", "pr_reviewer"]) {
      assert.equal(prActionPolicy("threads", role), "direct", `threads/${role}`);
      assert.equal(prActionPolicy("reply", role), "queue", `reply/${role}`);
      assert.equal(prActionPolicy("resolve", role), "queue", `resolve/${role}`);
    }
    // The user clicking it themselves is the human the buffer exists for.
    assert.equal(prActionPolicy("resolve", "user"), "direct");
  });

  it("a read-only pr_review never reaches an owning action", () => {
    // The invariant behind finishReviewTasksForPr: a reviewer task closes off
    // the PR it TRACKS, so letting it OWN one would hand the poller a column it
    // must not drive.
    for (const a of PR_ACTIONS) {
      if (prActionAttach(a) !== "owned") continue;
      assert.equal(prActionPolicy(a, "pr_review"), "deny", a);
    }
  });

  it("the Orchestrator's pr_reviewer merges directly — Building is zero-human", () => {
    assert.equal(prActionPolicy("merge", "pr_reviewer"), "direct");
    assert.equal(prActionPolicy("edit", "pr_reviewer"), "direct");
    assert.equal(prActionPolicy("ready", "pr_reviewer"), "direct");
    assert.equal(prActionPolicy("reopen", "pr_reviewer"), "direct");
    // but it does not open the card's PR — that is the worker's
    assert.equal(prActionPolicy("create", "pr_reviewer"), "deny");
    // and its feedback is still reviewable
    assert.equal(prActionPolicy("comment", "pr_reviewer"), "queue");
    assert.equal(prActionPolicy("request_changes", "pr_reviewer"), "queue");
  });

  it("an ordinary session opens a PR directly and every later touch is reviewed", () => {
    for (const role of [null, undefined, "worker", "researcher"]) {
      // The one direct write: a PR that does not exist yet has nothing to
      // approve, and its url is what attaches the work to the board.
      assert.equal(prActionPolicy("create", role), "direct");
      // Everything that changes an EXISTING PR parks in the review buffer —
      // the description and title included, which is what an agent rewrites.
      for (const a of ["edit", "ready", "draft", "reopen", "merge", "close",
                       "comment", "approve", "request_changes", "resolve"]) {
        assert.equal(prActionPolicy(a, role), "queue", a);
      }
      // Reads and the attachment are not GitHub writes at all.
      assert.equal(prActionPolicy("track", role), "direct");
      assert.equal(prActionPolicy("threads", role), "direct");
    }
  });

  it("the USER's own click runs now — a review buffer cannot gate the reviewer", () => {
    // `user` is the role POST /api/v2/tasks/{id}/pr-act passes: the Focus
    // page's Quick Post and Merge. No run carries it (runRole has no `user`),
    // so nothing an agent does can reach this branch.
    for (const a of PR_ACTIONS) {
      assert.equal(prActionPolicy(a, "user"), "direct", a);
    }
  });

  it("an unknown action is refused for everyone", () => {
    for (const role of [null, "worker", "pr_review", "pr_reviewer"]) {
      assert.equal(prActionPolicy("rebase", role), "deny");
      assert.equal(prActionPolicy("", role), "deny");
    }
  });

  it("every action resolves to a policy for every role", () => {
    for (const a of PR_ACTIONS) {
      for (const role of [null, "worker", "pr_review", "pr_reviewer", "verifier"]) {
        assert.ok(["queue", "direct", "deny"].includes(prActionPolicy(a, role)), `${a}/${role}`);
      }
    }
  });
});

/**
 * The policy promises "direct" — `lib/pr_act.ts` has to be able to deliver it.
 *
 * `directArgs` is a switch over actions and nothing checked that it covered
 * the ones a role can reach without the queue. It did not: while every direct
 * role was a writer, `comment` / `approve` / `request_changes` were always
 * queued, so none of them had a form — and the user's own door (role `user`,
 * POST /api/v2/tasks/{id}/pr-act, the Focus page's Quick Post) answered
 * `400 "comment" has no direct form` on its first click.
 *
 * Read off the source rather than by importing it: `lib/pr_act.ts` reaches
 * `lib/tasks` and so `lib/db`, and a unit test must never be a thing that can
 * open the real board.
 */
describe("every action a role may run directly has a direct form", () => {
  const SOURCE = fs.readFileSync(
    path.join(path.dirname(fileURLToPath(import.meta.url)), "..", "lib", "pr_act.ts"),
    "utf8"
  );
  const directArgs = SOURCE.slice(SOURCE.indexOf("function directArgs"));
  const ROLES = [null, "worker", "pr_review", "pr_reviewer", "user"];

  for (const action of PR_ACTIONS) {
    // Answered before directArgs is reached: `create` opens the PR (createPr),
    // `track` only writes the attachment, `threads` is a GraphQL read
    // (fetchReviewThreads), and `resolve`/`reply` address a THREAD — neither
    // has a `gh pr` form at all, so both go out through the queue's own sender
    // (postPrComment) and neither belongs in this switch.
    if (["create", "track", "threads", "resolve", "reply"].includes(action)) continue;
    const direct = ROLES.filter((r) => prActionPolicy(action, r) === "direct");
    if (!direct.length) continue;
    it(`${action} — direct for ${direct.map((r) => r ?? "a plain session").join(", ")}`, () => {
      assert.match(
        directArgs,
        new RegExp(`case "${action}"`),
        `lib/pr_act.ts directArgs has no case for "${action}"`
      );
    });
  }
});

describe("the deny list is DERIVED from the action table, not maintained beside it", () => {
  // This is the whole point of the file. Before it, `merge` was queueable
  // through the MCP tool while `gh pr merge` ran free in Bash, and `create` and
  // `ready` were in neither — so the only thing attaching a created PR to its
  // task was a fire-and-forget PostToolUse curl. One restart lost it.
  it("every action the tool performs is denied from a shell", () => {
    const shellFor = {
      create: "gh pr create --title x",
      edit: "gh pr edit 1 --body x",
      ready: "gh pr ready 1",
      draft: "gh pr ready 1 --undo",
      reopen: "gh pr reopen 1",
      merge: "gh pr merge --squash",
      close: "gh pr close 1",
      comment: "gh pr comment 1 --body x",
      approve: "gh pr review --approve",
      request_changes: "gh pr review --request-changes --body x",
    };
    for (const [action, cmd] of Object.entries(shellFor)) {
      assert.ok(isDirectPrCommentCommand(cmd), `${action} must be denied from Bash`);
      const reason = directPostDenyReason(cmd);
      assert.ok(reason, `${action} must have a deny reason`);
      // The deny has to NAME the tool, or the agent has nowhere to go.
      assert.match(reason, /\bpr\b/);
      assert.match(reason, /MCP tool/);
    }
  });

  it("`track` and `threads` have no shell spelling to deny", () => {
    // Nothing in a shell "tracks" a PR — it is StackBoard's own verb — and
    // `threads` is a READ, which stays null for the reason every read does.
    assert.equal(prBashAction("gh pr track 1"), null);
    assert.equal(
      prBashAction(`gh api graphql -f query='query { repository(owner:"o",name:"r"){ pullRequest(number:1){ reviewThreads(first:50){ nodes{ id isResolved } } } } }'`),
      null
    );
  });

  it("the one GraphQL mutation with a tool verb is classified, not left to the blanket deny", () => {
    // resolveReviewThread has no REST endpoint, so GraphQL is the only way and
    // the deny has to point at `pr(action: "resolve")` rather than dead-end.
    const mutation = `gh api graphql -f query='mutation { resolveReviewThread(input:{threadId:"PRRT_x"}){ thread{ isResolved } } }'`;
    assert.equal(prBashAction(mutation), "resolve");
    assert.ok(isDirectPrCommentCommand(mutation));
    const reason = directPostDenyReason(mutation);
    assert.match(reason, /"resolve"/);
    assert.match(reason, /MCP tool/);
    assert.equal(
      prBashAction(`gh api graphql -f query='mutation { unresolveReviewThread(input:{threadId:"PRRT_x"}){ thread{ isResolved } } }'`),
      "resolve"
    );
  });

  it("a reply into a review thread is caught in both spellings", () => {
    // The symptom this closed: with no `reply` verb, an agent answering a
    // review opened a NEW thread beside the one it was answering. Both doors to
    // the real thing are denied, and each points at the verb that does it.
    const graphql =
      `gh api graphql -f query='mutation { addPullRequestReviewThreadReply(input:{pullRequestReviewThreadId:"PRRT_x",body:"fixed"}){ comment{ url } } }'`;
    assert.equal(prBashAction(graphql), "reply");
    assert.match(directPostDenyReason(graphql), /"reply"/);
    // REST's own spelling, which would otherwise read as a plain comment.
    assert.equal(prBashAction(`gh api -X POST repos/acme/app/pulls/42/comments/900/replies -f body=fixed`), "reply");
    assert.equal(
      prBashAction(`curl -X POST https://api.github.com/repos/acme/app/pulls/42/comments/900/replies -d '{"body":"fixed"}'`),
      "reply"
    );
    // Opening a thread is still a comment — the two are not the same act.
    assert.equal(prBashAction(`gh api -X POST repos/acme/app/pulls/42/comments -f body=nit`), "comment");
  });

  it("every other GraphQL mutation still meets the blanket GitHub deny", () => {
    // Classifying one mutation must not hand the rest a door the tool lacks.
    const merge = `gh api graphql -f query='mutation { mergePullRequest(input:{pullRequestId:"x"}){ clientMutationId } }'`;
    assert.equal(prBashAction(merge), null);
    assert.ok(directPostDenyReason(merge));
  });

  it("the deny names the action it caught", () => {
    assert.match(prBashDenyReason("merge"), /"merge"/);
    assert.match(prBashDenyReason("create"), /"create"/);
  });

  it("the host-down deny tells the agent to retry, not to work around it", () => {
    const reason = prHostDownDenyReason("create");
    assert.match(reason, /restarting/i);
    assert.match(reason, /attached to nothing/i);
    assert.match(reason, /\bpr\b/);
  });

  it("a refusal says why, per role", () => {
    assert.match(prPolicyDenyReason("merge", "pr_review"), /comment.*approve/is);
    assert.match(prPolicyDenyReason("create", "pr_reviewer"), /worker/i);
  });

  it("a read is never denied — the guard must not block a reviewer reading", () => {
    for (const cmd of ["gh pr view 1", "gh pr diff 1", "gh pr list", "gh pr checks"]) {
      assert.equal(directPostDenyReason(cmd), null, cmd);
    }
  });
});

describe("the Jira half of the guard — a write is denied, a read is not", () => {
  // ABC-1257 took five agent-authored comments straight onto the ticket: the
  // MCP tool posted without a queue, and curl was the same door one layer down.
  const WRITES = [
    `curl -X POST -u "a@b.com:$(cat ~/.jira_token)" https://x.atlassian.net/rest/api/3/issue/ABC-1257/comment -d @/tmp/c.json`,
    `curl -s --request PUT https://x.atlassian.net/rest/api/3/issue/ABC-1257 -d '{"fields":{}}'`,
    `curl -X POST https://x.atlassian.net/rest/api/2/issue/ABC-1/transitions -d '{"transition":{"id":"31"}}'`,
  ];
  const READS = [
    `curl -s -u "a@b.com:$TOK" "https://x.atlassian.net/rest/api/3/issue/ABC-1257?fields=summary,comment"`,
    `curl -s "https://x.atlassian.net/rest/api/3/issue/ABC-1257/comment"`,
    // Not Jira at all, and a POST: the path gate is what keeps this quiet.
    `curl -X POST https://example.com/rest/api/3/thing`,
  ];

  it("denies a Jira REST write and names the tool", () => {
    for (const cmd of WRITES) {
      assert.ok(isDirectJiraWriteCommand(cmd), cmd);
      const reason = directPostDenyReason(cmd);
      assert.ok(reason, cmd);
      assert.match(reason, /jira_propose/);
      assert.match(reason, /approve/i);
    }
  });

  it("leaves a read alone — reading the thread is how an agent picks up the ticket", () => {
    for (const cmd of READS) {
      assert.equal(isDirectJiraWriteCommand(cmd), false, cmd);
      assert.equal(directPostDenyReason(cmd), null, cmd);
    }
  });
});

describe("the Jira guard sees a write kept in a script (#4820, ABC-1717)", () => {
  // The split that reached Jira with no approval: the base, the path and the
  // method were three separate strings in a python file the agent wrote, and
  // the command that ran it was `python3 -I split.py`.
  const SPLIT_PY = [
    "import json, base64, subprocess",
    "TOK = open('/Users/x/.jira_token').read().strip()",
    "BASE = 'https://x.atlassian.net/rest/api/3'",
    "def call(method, path, body=None):",
    "    cmd = ['curl', '-sS', '-X', method, BASE + path]",
    "    return subprocess.run(cmd, input=json.dumps(body), capture_output=True, text=True).stdout",
    "new = call('POST', '/issue', {'fields': {'summary': 'mail'}})",
    "call('PUT', f'/issue/ABC-1717', {'fields': {'summary': 'email'}})",
  ].join("\n");
  const READ_PY = [
    "import json, subprocess",
    "BASE = 'https://x.atlassian.net/rest/api/3'",
    "out = subprocess.run(['curl', '-s', BASE + '/issue/ABC-1717'], capture_output=True).stdout",
    "print(json.loads(out)['fields']['summary'])",
  ].join("\n");
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "sb-guard-"));
  fs.writeFileSync(path.join(dir, "split.py"), SPLIT_PY);
  fs.writeFileSync(path.join(dir, "read.py"), READ_PY);

  it("denies the script when it is written inline (the heredoc the agent first ran)", () => {
    const cmd = `cd ${dir}\ncat > split.py <<'EOF'\n${SPLIT_PY}\nEOF\npython3 -I split.py`;
    assert.match(directPostDenyReason(cmd) ?? "", /jira_propose/);
  });

  it("denies running the file, from the session's cwd or after a cd", () => {
    for (const [cmd, cwd] of [
      ["python3 -I split.py", dir],
      [`cd ${dir} && python3 -I split.py`, "/"],
      [`sed -n 5,16p split.py; python3 -I split.py`, dir],
      [`cd ${dir} && ./split.py`, null],
    ]) {
      assert.match(directPostDenyReason(cmd, undefined, cwd) ?? "", /jira_propose/, cmd);
    }
  });

  it("other ways to spell a write in code or on a CLI", () => {
    for (const cmd of [
      `python3 -c "import requests; requests.post('https://x.atlassian.net/rest/api/3/issue', json={})"`,
      `node -e "fetch('https://x.atlassian.net/rest/api/3/issue/ABC-1/comment', {method: 'POST', body: b})"`,
      `curl --json '{"body":"x"}' https://x.atlassian.net/rest/api/3/issue/ABC-1/comment`,
      `http PUT https://x.atlassian.net/rest/api/3/issue/ABC-1 summary=x`,
    ]) {
      assert.ok(isDirectJiraWriteCommand(cmd), cmd);
    }
  });

  it("leaves reads alone — a read-only script, a GET, a file only NAMED, a JQL search", () => {
    for (const [cmd, cwd] of [
      ["python3 read.py", dir],
      ["cat split.py", dir],
      ["git add split.py", dir],
      [`curl -s -u "a@b.com:$T" "https://x.atlassian.net/rest/api/3/issue/ABC-1717?expand=renderedFields" | python3 -c "import json,sys; print(json.load(sys.stdin)['key'])"`, dir],
      [`curl -s -X POST https://x.atlassian.net/rest/api/3/search/jql -d '{"jql":"project=ABC"}'`, dir],
      [`curl -s https://x.atlassian.net/rest/api/3/issue/ABC-1 | grep -F summary; gh pr view 5 --json body,title`, dir],
    ]) {
      assert.equal(directPostDenyReason(cmd, undefined, cwd), null, cmd);
    }
  });

  it("reads no file unless the caller passes the cwd", () => {
    assert.equal(directPostDenyReason("python3 -I split.py"), null);
  });

  it("does not guard Jira when the Jira extension is off", () => {
    assert.equal(directPostDenyReason("python3 -I split.py", new Set(["slack", "gmail"]), dir), null);
  });
});

describe("a Jira MCP tool that writes is the same door", () => {
  it("denies the Atlassian and community write tools", () => {
    for (const name of [
      "mcp__claude_ai_Atlassian_MCP__createJiraIssue",
      "mcp__claude_ai_Atlassian_Rovo__editJiraIssue",
      "mcp__claude_ai_Atlassian_MCP__addCommentToJiraIssue",
      "mcp__claude_ai_Atlassian_MCP__createIssueLink",
      "mcp__jira__jira_create_issue",
    ]) {
      assert.ok(isJiraMcpWrite(name), name);
      assert.match(jiraMcpDenyReason(name) ?? "", /jira_propose/, name);
    }
  });

  it("leaves reads, Confluence, GitHub and StackBoard's own door alone", () => {
    for (const name of [
      "mcp__claude_ai_Atlassian_MCP__getJiraIssue",
      "mcp__claude_ai_Atlassian_MCP__searchJiraIssuesUsingJql",
      "mcp__claude_ai_Atlassian_MCP__lookupJiraAccountId",
      "mcp__jira__jira_get_issue",
      "mcp__claude_ai_Atlassian_MCP__createConfluencePage",
      "mcp__claude_ai_Atlassian_MCP__atlassianUserInfo",
      "mcp__github__create_issue",
      "mcp__stackboard__jira_propose",
      "Bash",
    ]) {
      assert.equal(isJiraMcpWrite(name), false, name);
    }
  });

  it("is off with the Jira extension", () => {
    assert.equal(jiraMcpDenyReason("mcp__claude_ai_Atlassian_MCP__createJiraIssue", new Set(["slack"])), null);
  });
});

describe("StackBoard's own approval routes are not a door", () => {
  // A review buffer is worthless if the agent that filled it can also approve
  // it, and `curl -X POST localhost:8442/api/v2/jira-updates/7/approve` is one
  // line. The host cannot tell that request from the client's — so it is
  // refused at the shell, where the asker is known to be an agent.
  const DOORS = [
    "curl -X POST http://localhost:8442/api/v2/jira-updates/7/approve",
    "curl -X POST http://127.0.0.1:8442/api/v2/slack/queue/3/approve",
    "curl -X POST $HOOK_BASE_URL/api/v2/pr-comments/queue/9/approve",
    "curl -X POST https://localhost:8443/api/v2/gmail/queue/2/approve",
    "curl -X POST localhost:8442/api/v2/extensions/acme/outbound/x1/approve",
    `curl -X POST localhost:8442/api/v2/tasks/4195/pr-act -d '{"action":"merge"}'`,
    `curl localhost:8442/api/v2/prs/act -d '{"action":"merge"}'`,
    `curl localhost:8442/api/v2/tasks/4195/jira-comments -d '{"body":"done"}'`,
    `curl -X POST localhost:8442/api/v2/tasks/4195/ire-summary/jira-comment`,
    `curl localhost:8442/api/v2/slack/conversations/12/replies -d '{"text":"hi"}'`,
    `curl -X POST localhost:8442/api/v2/slack/conversations/12/jira-issue -d '{}'`,
    `curl localhost:8442/api/v2/gmail/threads/abc123/replies -d '{"text":"hi"}'`,
  ];

  it("denies every approve and every direct-send route", () => {
    for (const cmd of DOORS) {
      assert.ok(isSelfApproveCommand(cmd), cmd);
      const reason = directPostDenyReason(cmd);
      assert.ok(reason, cmd);
      assert.match(reason, /check_outbound_status/);
    }
  });

  it("leaves the reads alone — a session lists its own queue to know what happened", () => {
    for (const cmd of [
      "curl -s localhost:8442/api/v2/outbound",
      "curl -s localhost:8442/api/v2/tasks/4195/jira-updates",
      "curl -s localhost:8442/api/v2/slack/conversations/12/replies",
      "curl -s localhost:8442/api/v2/tasks/4195/documents",
    ]) {
      assert.equal(directPostDenyReason(cmd), null, cmd);
    }
  });
});

describe("GitHub beyond pull requests", () => {
  // prBashAction covers pull requests and nothing else, so `gh issue create`
  // filed a ticket the whole org reads with no one in front of it.
  const PUBLISHES = [
    'gh issue create --title "Follow-up" --body "x"',
    "gh issue edit 4195 --body x",
    "gh issue close 4195",
    'gh release create v1.2.0 --notes "x"',
    "gh gist create notes.md",
    "gh repo create acme/scratch --public",
    `gh api graphql -f query='mutation { addComment(input: {}) { clientMutationId } }'`,
    `curl -X POST https://api.github.com/repos/o/r/issues -d '{"title":"x"}'`,
  ];

  it("denies publishing an issue, release, gist or repo and says where to go", () => {
    for (const cmd of PUBLISHES) {
      assert.ok(isDirectGithubPublishCommand(cmd), cmd);
      assert.match(directPostDenyReason(cmd), /propose_action_items/);
    }
  });

  it("leaves the reads alone", () => {
    for (const cmd of [
      "gh issue list",
      "gh issue view 4195",
      "gh release list",
      `gh api graphql -f query='query { viewer { login } }'`,
      "gh api repos/o/r/issues --jq '.[].title'",
    ]) {
      assert.equal(isDirectGithubPublishCommand(cmd), false, cmd);
    }
  });

  it("an issue COMMENT is still the pr tool's, not this deny", () => {
    // Same endpoint as a PR comment, and prBashAction claims it first.
    assert.equal(prBashAction('gh issue comment 1 --body "x"'), "comment");
  });
});

describe("Slack is default-deny outside the reads", () => {
  it("denies anything a teammate would SEE, not just chat.*", () => {
    for (const cmd of [
      "curl -X POST https://slack.com/api/chat.postMessage -d @m.json",
      "curl -X POST https://slack.com/api/reactions.add -d 'name=eyes'",
      "curl -X POST https://slack.com/api/files.getUploadURLExternal",
      "curl -X POST https://slack.com/api/canvases.create",
      "curl -X POST https://slack.com/api/pins.add",
      "curl -X POST https://slack.com/api/conversations.invite",
      "curl -X POST https://hooks.slack.com/services/T0/B0/xxx -d @m.json",
    ]) {
      assert.ok(isDirectSlackPostCommand(cmd), cmd);
      assert.match(directPostDenyReason(cmd), /slack_post/);
    }
  });

  it("leaves the reads an agent actually needs", () => {
    for (const cmd of [
      "curl -s 'https://slack.com/api/conversations.history?channel=C1'",
      "curl -s 'https://slack.com/api/conversations.replies?channel=C1&ts=1'",
      "curl -s 'https://slack.com/api/search.messages?query=is:dm'",
      "curl -s 'https://slack.com/api/users.info?user=U1'",
    ]) {
      assert.equal(isDirectSlackPostCommand(cmd), false, cmd);
      assert.equal(directPostDenyReason(cmd), null, cmd);
    }
  });
});

describe("a switched-off extension's guard goes with it", () => {
  const SLACK = "curl -X POST https://slack.com/api/chat.postMessage -d @m.json";
  const GMAIL = "curl -X POST https://gmail.googleapis.com/gmail/v1/users/me/messages/send -d @m.json";
  const JIRA = `curl -X POST https://x.atlassian.net/rest/api/3/issue/ABC-1/comment -d @c.json`;
  const APPROVE = "curl -X POST localhost:8442/api/v2/pr-comments/queue/9/approve";

  it("denies each destination only while it is guarded", () => {
    const none = new Set();
    for (const cmd of [SLACK, GMAIL, JIRA]) {
      assert.ok(directPostDenyReason(cmd), cmd);
      assert.equal(directPostDenyReason(cmd, none), null, cmd);
    }
    assert.ok(directPostDenyReason(SLACK, new Set(["slack"])));
    assert.equal(directPostDenyReason(GMAIL, new Set(["slack"])), null);
  });

  it("keeps the PR and self-approve guards, naming only the tools that exist", () => {
    const none = new Set();
    assert.ok(directPostDenyReason("gh pr merge 7", none));
    const reason = directPostDenyReason(APPROVE, none);
    assert.match(reason, /`queue_pr_comment`, `pr`/);
    assert.doesNotMatch(reason, /slack_post|email_post|jira_propose/);
    assert.match(directPostDenyReason(APPROVE), /`slack_post`, `queue_pr_comment`, `email_post`, `jira_propose`, `pr`/);
  });
});
