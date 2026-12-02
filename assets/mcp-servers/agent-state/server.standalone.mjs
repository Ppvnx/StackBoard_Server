#!/usr/bin/env node
// DEPENDENCY-FREE twin of server.mjs, for REMOTE agent sessions.
//
// Why a second file: server.mjs imports @modelcontextprotocol/sdk + zod from
// node_modules. A remote box that runs Claude has node, but we don't want to
// ship node_modules (or a bundler) to it — so this twin hand-rolls the MCP
// stdio protocol (newline-delimited JSON-RPC 2.0) with zero imports beyond
// Node built-ins (global fetch). lib/remote_runtime.ts copies just this one
// file + the hooks dir to ~/.stackboard/agent-runtime on the remote, and
// lib/pty.ts points the remote `--mcp-config` at `node <thisfile>`.
//
// It exposes the SAME tools as server.mjs and POSTs to the SAME HOOK_BASE_URL
// endpoints (which reach this laptop over the ssh reverse tunnel). KEEP THE
// TOOL LIST IN SYNC WITH server.mjs.
//
// Deliberately NOT mirrored: `share_file` and `generate_image`. Both name a
// file by its path ON THE HOST, and a remote session's files are on the remote
// box — so a remote agent is never offered them (test/api-v2/files.test.mjs).

const HOOK_BASE_URL = process.env.HOOK_BASE_URL ?? "http://localhost:8442";

function runQuery() {
  const runId = process.env.STACKBOARD_RUN_ID;
  return runId && /^\d+$/.test(runId) ? `run=${runId}` : "";
}

function stateUrl() {
  const q = runQuery();
  return q
    ? `${HOOK_BASE_URL}/api/agent-hooks/AgentState?${q}`
    : `${HOOK_BASE_URL}/api/agent-hooks/AgentState`;
}

function endpointUrl(name) {
  const params = new URLSearchParams();
  const runId = process.env.STACKBOARD_RUN_ID;
  if (runId && /^\d+$/.test(runId)) params.set("run", runId);
  params.set("cwd", process.cwd());
  return `${HOOK_BASE_URL}/api/mcp/${name}?${params.toString()}`;
}

const text = (t, isError) => ({ content: [{ type: "text", text: t }], isError: !!isError });

/** One queued outbound row as a line an agent can read. Mirrors server.mjs's
 *  outboundLine: `fire_at` null means approval-only — it goes nowhere until the
 *  user acts — while a timestamp means the sweep will send it unapproved. */
function outboundLine(row) {
  const when =
    row.status !== "pending"
      ? ""
      : row.fire_at
        ? ` — auto-sends ${new Date(row.fire_at).toISOString()} unless cancelled`
        : " — awaiting approval, will NOT send on its own";
  const why = row.error ? ` — ${row.error}` : "";
  const body = String(row.body ?? "").replace(/\s+/g, " ").trim();
  const snippet = body.length > 120 ? `${body.slice(0, 120)}…` : body;
  return `[${row.status}] ${row.kind} ${row.action} → ${row.target} (id ${row.id})${when}${why}\n    ${snippet}`;
}

async function postState(state, reason) {
  try {
    const res = await fetch(stateUrl(), {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ cwd: process.cwd(), state, reason }),
    });
    if (!res.ok) {
      return text(`Failed to set task state to ${state} (HTTP ${res.status}). Continue anyway.`, true);
    }
  } catch (err) {
    return text(`Failed to reach StackBoard (${err?.message ?? err}). Continue anyway.`, true);
  }
  return text(`Task state set to ${state}: ${reason}`);
}

const reasonSchema = (example) => ({
  type: "object",
  properties: {
    reason: {
      type: "string",
      minLength: 1,
      description: `Short, concrete reason for the state change, e.g. ${example}.`,
    },
  },
  required: ["reason"],
});

// Tool registry: { name, description, inputSchema, handler }. Mirrors server.mjs.
const TOOLS = [
  {
    name: "mark_awaiting_user_action",
    description:
      "Call this whenever the next step requires the user to perform an action you cannot do yourself — paste a credential, run a command on their machine, open or approve something in a browser, edit a file outside the repo, install a tool, restart a service, configure a secret, etc. The task is moved to the 'Awaiting User Action' column with the given reason. Use this whenever the user must DO something next — for ordinary clarifying questions about the task itself, use AskUserQuestion instead.",
    inputSchema: reasonSchema("'add Vault token at secret/foo' or 'approve the GitHub OAuth prompt'"),
    handler: ({ reason }) => postState("awaiting_user_action", reason),
  },
  {
    name: "mark_awaiting_feedback",
    description:
      "Move the task to 'Awaiting Answers'. Call this when you need the user's input on a clarifying question or design choice about the task itself — ambiguity in requirements, a fork in approach, or a decision that needs human judgement. For structured questions prefer AskUserQuestion (it auto-moves the lane). Use this tool when you've already asked in plain prose and want the lane to reflect that you're waiting on the user.",
    inputSchema: reasonSchema("'asked which auth strategy to use' or 'waiting on which repos to include'"),
    handler: ({ reason }) => postState("awaiting_feedback", reason),
  },
  {
    name: "mark_blocked",
    description:
      "Move the task to 'Blocked'. Call this when the work cannot continue and NEITHER you NOR the user can unblock it right now — waiting on another team, an upstream fix or release, a third-party outage, an access request in someone else's queue, a decision owned elsewhere. The reason is posted on the Jira ticket as a comment, so write it for a reader who is not in this session. Pick the other two lanes first when they fit: mark_awaiting_user_action when the USER can do the next step, and mark_awaiting_feedback (or AskUserQuestion) when you just need an answer.",
    inputSchema: reasonSchema("'waiting on platform team to grant Vault access (ticket OPS-412)' or 'upstream fix lands in next week\'s release'"),
    handler: ({ reason }) => postState("blocked", reason),
  },
  {
    name: "mark_in_review",
    description:
      "Move the task to 'In Review'. Call this once you've opened or updated a PR (or otherwise shipped the change for human review) and there's nothing more you plan to do until a reviewer comments. The PR-creation bash patterns auto-move the lane already; use this tool when the move didn't happen automatically or when review is the right state for some other reason.",
    inputSchema: reasonSchema("'opened PR #123' or 'pushed review fixes, awaiting re-review'"),
    handler: ({ reason }) => postState("in_review", reason),
  },
  {
    name: "mark_in_testing",
    description:
      "Move the task to 'In Testing'. Call this when you've kicked off a CI run, long-running test suite, or staging deploy and the next milestone is its result. The configured testing bash patterns auto-move the lane; use this tool when the move didn't happen automatically (e.g. the test runner was invoked via a non-matching command).",
    inputSchema: reasonSchema("'kicked off integration suite' or 'waiting on staging deploy'"),
    handler: ({ reason }) => postState("in_testing", reason),
  },
  {
    name: "mark_obsolete",
    description:
      "Move the task to 'Obsolete'. Call this when the task is no longer relevant — superseded by another approach, the underlying issue was resolved elsewhere, or the requirement was dropped. This is a terminal state like Done: no agent will be woken on this task again. Only use this when you're confident the work is truly no longer needed.",
    inputSchema: reasonSchema("'superseded by IVY-1234' or 'requirement dropped per product decision'"),
    handler: ({ reason }) => postState("obsolete", reason),
  },
  {
    name: "mark_pending_done",
    description:
      "Move the task to 'Pending Done'. Call this when you believe the work is complete and ready for the human to verify and drag to Done. Only the user can move a card to Done; this tool is the agent's way of saying 'I'm done, please check'. Don't call this if there are still TODOs, failing checks, or unresolved questions.",
    inputSchema: reasonSchema(
      "'implemented and tested locally, ready for review' or 'change deployed, verified in staging'"
    ),
    handler: ({ reason }) => postState("pending_done", reason),
  },
  {
    name: "read_from_stack_clipboard",
    description:
      "Read the current contents of this task's shared StackBoard clipboard — a free-text scratchpad the user and you both edit. Use it to pick up notes, plans, snippets, or instructions the user left for you in the task's detail page. Returns the full current text (empty if nothing has been written yet).",
    inputSchema: { type: "object", properties: {} },
    handler: async () => {
      try {
        const res = await fetch(endpointUrl("pastebin"));
        if (!res.ok) return text(`Failed to read StackBoard clipboard (HTTP ${res.status}).`, true);
        const data = await res.json();
        const content = typeof data?.content === "string" ? data.content : "";
        return text(content || "(clipboard is empty)");
      } catch (err) {
        return text(`Failed to reach StackBoard (${err?.message ?? err}).`, true);
      }
    },
  },
  {
    name: "write_to_stack_clipboard",
    description:
      "Replace the entire contents of this task's shared StackBoard clipboard scratchpad with the given text. This OVERWRITES whatever is there — to append or edit, call read_from_stack_clipboard first, then write back the combined text. The user sees the update live in the task's detail page.",
    inputSchema: {
      type: "object",
      properties: {
        content: {
          type: "string",
          description: "The full new contents of the StackBoard clipboard (replaces the previous text).",
        },
      },
      required: ["content"],
    },
    handler: async ({ content }) => {
      try {
        const res = await fetch(endpointUrl("pastebin"), {
          method: "POST",
          headers: { "content-type": "application/json" },
          body: JSON.stringify({ cwd: process.cwd(), content }),
        });
        if (!res.ok) return text(`Failed to write StackBoard clipboard (HTTP ${res.status}).`, true);
        return text("Clipboard updated.");
      } catch (err) {
        return text(`Failed to reach StackBoard (${err?.message ?? err}).`, true);
      }
    },
  },
  {
    name: "slack_post",
    description:
      "Send a Slack message as the StackBoard user. Use this to notify, ask, or report to a channel or person from inside a task. `text` is Slack mrkdwn. If this task was created from / linked to a Slack thread, this can ONLY reply into that thread — just send `text` and it lands in the linked thread (the oldest if several); a `channel`/`thread_ts` that isn't a linked thread is rejected, and the error lists the threads you may reply to. Otherwise `channel` is optional — give a channel name ('eng-reviews'), a channel id (C…), a DM channel id (D…), or a USER id (U…) to direct-message that person; omit it to post to this task's configured channel. Pass `thread_ts` to reply inside an existing thread. The message appears as the user (not a bot), so keep it concise and human.",
    inputSchema: {
      type: "object",
      properties: {
        text: { type: "string", minLength: 1, description: "The message body (Slack mrkdwn)." },
        channel: {
          type: "string",
          description:
            "Where to post: a channel name/id, a DM channel id (D…), or a user id (U…) to DM that person. Omit to use this task's configured channel.",
        },
        thread_ts: {
          type: "string",
          description: "Timestamp (ts) of a parent message to reply to in-thread.",
        },
      },
      required: ["text"],
    },
    handler: async ({ text: body, channel, thread_ts }) => {
      try {
        const res = await fetch(endpointUrl("slack"), {
          method: "POST",
          headers: { "content-type": "application/json" },
          body: JSON.stringify({ cwd: process.cwd(), text: body, channel, thread_ts }),
        });
        const data = await res.json().catch(() => ({}));
        if (!res.ok) return text(`Failed to post to Slack: ${data?.error ?? `HTTP ${res.status}`}.`, true);
        const where = data?.channel ? ` to ${data.channel}` : "";
        if (data?.queued)
          return text(
            `Queued to post to Slack${where}${data?.id ? ` (id ${data.id})` : ""} — it sends once the ` +
              `user approves it in StackBoard's Send queue. It will not go out on its own; ` +
              `check_outbound_status says whether it was approved, cancelled or failed.`
          );
        const link = data?.permalink ? ` (${data.permalink})` : "";
        return text(`Posted to Slack${where}${link}.`);
      } catch (err) {
        return text(`Failed to reach StackBoard (${err?.message ?? err}).`, true);
      }
    },
  },
  {
    name: "email_post",
    description:
      "Reply to ONE email thread, as the user. Pass the `thread` id the first message of this session names and `text` — the body of the reply, plain prose, no markdown. Nothing is sent: it enters a review queue on StackBoard's Email page for the user to approve or cancel (a host may also let it go after a delay). Who it goes to and the subject are resolved from the thread itself — you cannot name an address, and you cannot reach a thread you were not pointed at. This is the ONLY way to send mail; never curl Gmail and never send from a script. Queue exactly one draft, then stop and say what you queued.",
    inputSchema: {
      type: "object",
      properties: {
        thread: {
          type: "string",
          description: "The StackBoard email thread id the first message of this session names.",
        },
        text: { type: "string", minLength: 1, description: "The reply body — plain prose, no markdown." },
      },
      required: ["thread", "text"],
    },
    handler: async ({ thread, text: body }) => {
      try {
        const params = new URLSearchParams();
        const runId = process.env.STACKBOARD_RUN_ID;
        if (runId && /^\d+$/.test(runId)) params.set("run", runId);
        params.set("cwd", process.cwd());
        const res = await fetch(`${HOOK_BASE_URL}/api/v2/gmail/enqueue?${params.toString()}`, {
          method: "POST",
          headers: { "content-type": "application/json" },
          body: JSON.stringify({ cwd: process.cwd(), thread, text: body }),
        });
        const data = await res.json().catch(() => ({}));
        if (!res.ok) {
          const reason = data?.error?.message ?? data?.error ?? `HTTP ${res.status}`;
          return text(`Failed to queue the email reply: ${reason}.`, true);
        }
        return text(
          `Queued a reply to ${data?.to ?? "the thread"} — it sends once the user approves it on StackBoard's Email page.`
        );
      } catch (err) {
        return text(`Failed to reach StackBoard (${err?.message ?? err}).`, true);
      }
    },
  },
  {
    name: "pr",
    description:
      "Act on a pull request \u2014 StackBoard's single door to `gh pr`. EVERY way of touching a PR comes through here: `gh pr create`, `edit`, `ready`, `merge`, `comment`, `review`, `close` and the equivalent `gh api`/curl writes are all blocked from your shell. That is not a restriction on what you may do \u2014 this tool does all of it \u2014 it is what ATTACHES the PR to your task. A pull request touched past this tool is invisible to the board. `action` is the verb: `create` opens one (needs `title`; `body`, `base`, `head`, `draft`, `repo` optional) and answers with the url \u2014 do NOT `git push` and then shell out to `gh pr create`. A task that spans several repos opens the PR in the repo `head` is a branch of, or the one `repo` names (its name or path); your current directory otherwise \u2014 so a PR from a secondary worktree needs `repo` or a `head` only that checkout has; `edit` changes `title`/`body`/`base` or adds `add_label`; `ready` takes it out of draft and `draft` puts it back; `reopen` reopens a closed one; `merge` takes `method` (squash is the default); `close` closes it; `comment` OPENS one conversation \u2014 omit `path`/`line` for a top-level one or pass BOTH to anchor it inline (`side` RIGHT = the new version, LEFT = the old; default RIGHT), and propose concrete fixes as ```suggestion blocks the author applies in one click; `reply` ANSWERS a conversation that already exists and takes `thread` (an id from `threads`) plus `body` \u2014 use it for every word you say back to a reviewer: an inline `comment` on a line somebody has already commented on opens a SECOND thread beside theirs, which is how an agent ends up talking past the review instead of answering it; `approve` and `request_changes` are ONE verdict each, and an approval needs no body; `track` attaches a PR you did not make \u2014 a teammate's you are reviewing or waiting on \u2014 without acting on it; `threads` lists the PR's unresolved review threads with their ids, `reply` answers ONE of them and `resolve` queues ONE to be marked resolved, both by `thread` id \u2014 those three are the loop for answering a review: `threads`, fix what each one asks for and push, `reply` IN the thread saying what you did, then `resolve` the ones you actually addressed. A reply and a resolve are reviewed like a comment, so each reaches GitHub only once the user approves it. Never resolve a point you did not deal with \u2014 `reply` instead. Some actions run immediately and some enter a review queue for the user to approve or cancel; the reply tells you which happened. Never wait on a queued one \u2014 say what you queued and finish your turn, and use `check_outbound_status` to learn whether it was approved, cancelled or failed. `url` names the PR; omit it to act on the one this task already has. A task spawned to review a PR always lands on that PR and cannot target another. Not every session may do everything: a read-only PR reviewer may only `comment`, `reply`, `approve` and `threads`, and anything else is refused.",
    inputSchema: {
          "type": "object",
          "properties": {
                "action": {
                      "type": "string",
                      "enum": [
                            "create",
                            "edit",
                            "ready",
                            "draft",
                            "reopen",
                            "merge",
                            "close",
                            "comment",
                            "reply",
                            "approve",
                            "request_changes",
                            "track",
                            "threads",
                            "resolve"
                      ],
                      "description": "The verb: create / edit / ready / draft / reopen / merge / close / comment / reply / approve / request_changes / track / threads / resolve."
                },
                "url": {
                      "type": "string",
                      "description": "The PR's GitHub url (https://github.com/owner/repo/pull/123). Omit to act on the PR this task already has; required for `track`, and for any action on a task with no PR yet."
                },
                "title": {
                      "type": "string",
                      "description": "PR title. Required for `create`; optional for `edit`."
                },
                "body": {
                      "type": "string",
                      "description": "GitHub markdown \u2014 the PR description for create/edit, or the text for a comment, a reply or a request_changes. An approval needs none."
                },
                "base": {
                      "type": "string",
                      "description": "Base branch (create/edit). Defaults to the repo's default branch."
                },
                "head": {
                      "type": "string",
                      "description": "Head branch for `create`. Defaults to the current branch."
                },
                "repo": {
                      "type": "string",
                      "description": "Which of this task's repos to open the PR in (`create` only) \u2014 the repo's name as StackBoard lists it, or its path. Default: the checkout `head` is a branch of, else your current directory."
                },
                "draft": {
                      "type": "boolean",
                      "description": "Open as a draft (`create` only)."
                },
                "path": {
                      "type": "string",
                      "description": "Repo-relative file path for an inline comment. Omit for a top-level comment."
                },
                "line": {
                      "type": "integer",
                      "description": "Line number in the file (required when `path` is set)."
                },
                "side": {
                      "type": "string",
                      "enum": [
                            "RIGHT",
                            "LEFT"
                      ],
                      "description": "Diff side for an inline comment: RIGHT (new) or LEFT (old). Default RIGHT."
                },
                "method": {
                      "type": "string",
                      "enum": [
                            "squash",
                            "merge",
                            "rebase"
                      ],
                      "description": "Merge strategy for `merge`: squash (default), merge or rebase."
                },
                "add_label": {
                      "type": "string",
                      "description": "Label to add to the PR (`edit` only)."
                },
                "thread": {
                      "type": "string",
                      "description": "The review thread's id for `reply` and `resolve`, exactly as `threads` printed it (a GraphQL node id like PRRT_...)."
                }
          },
          "required": [
                "action"
          ]
    },
    handler: async (args) => {
      try {
        const params = new URLSearchParams();
        const runId = process.env.STACKBOARD_RUN_ID;
        if (runId && /^\d+$/.test(runId)) params.set("run", runId);
        params.set("cwd", process.cwd());
        const res = await fetch(`${HOOK_BASE_URL}/api/v2/prs/act?${params}`, {
          method: "POST",
          headers: { "content-type": "application/json" },
          body: JSON.stringify({ ...args, cwd: process.cwd() }),
        });
        const data = await res.json().catch(() => ({}));
        if (!res.ok) {
          const reason = data?.error?.message ?? data?.error ?? `HTTP ${res.status}`;
          return text(`pr(${args.action}) refused: ${reason}`, true);
        }
        return text(data?.message ?? "Done.");
      } catch (err) {
        return text(
          `Failed to reach StackBoard (${err?.message ?? err}). The PR was NOT touched — retry rather than reaching for a shell command.`,
          true
        );
      }
    },
  },
  {
    name: "queue_pr_comment",
    description:
      "Act on a pull request — ONE comment, or ONE verdict. On a task spawned to review a PR it always lands on that PR (omit `pr_url`; you cannot target another). On any other task pass `pr_url` — the PR's GitHub url — and StackBoard tracks that PR against this task. This is the ONLY sanctioned way: `gh pr comment`, `gh pr review`, `gh pr close` and `gh api …/comments` writes are blocked. Nothing happens immediately — it enters a review queue for the user to approve or cancel (a host may also let it fire after a delay). Call once per comment. `action` says what it does: `comment` (the default), `approve`, `request_changes`, `close` or `merge`. For a comment, omit `path`/`line` for a top-level one or pass both to anchor it inline to a file and line in the diff (`side` RIGHT = the new version, LEFT = the old; defaults to RIGHT) — and propose a concrete fix as a ```suggestion block in the body, which the author applies in one click. Every other action is top-level: omit `path`/`line`. Not every agent may queue every action — a read-only PR reviewer may `comment` and `approve` only, and anything else is refused.",
    inputSchema: {
      type: "object",
      properties: {
        pr_url: {
          type: "string",
          description:
            "The PR's GitHub url (https://github.com/owner/repo/pull/123). Required when this task isn't already reviewing a PR; omit otherwise.",
        },
        body: {
          type: "string",
          description:
            "The text (GitHub markdown). Required for a comment; optional for a verdict — an approval needs no words, so queue it with no body unless something is genuinely worth saying.",
        },
        path: {
          type: "string",
          description: "Repo-relative file path for an inline comment. Omit for a top-level comment.",
        },
        line: {
          type: "integer",
          description: "Line number in the file (required when `path` is set).",
        },
        side: {
          type: "string",
          enum: ["RIGHT", "LEFT"],
          description: "Diff side for an inline comment: RIGHT (new) or LEFT (old). Default RIGHT.",
        },
        action: {
          type: "string",
          enum: ["comment", "approve", "request_changes", "close", "merge"],
          description:
            "What this does to the PR: comment (default) / approve / request_changes / close / merge. Everything but `comment` is top-level — omit path/line.",
        },
        approve: {
          type: "boolean",
          description: 'Deprecated alias for `action: "approve"`.',
        },
      },
      required: [],
    },
    handler: async ({ pr_url, body, path, line, side, action, approve }) => {
      try {
        // The v2 surface, not /api/mcp/* (frozen at M0's routes). endpointUrl only
        // builds /api/mcp/<name>, so build this one's query the same way inline.
        const params = new URLSearchParams();
        const runId = process.env.STACKBOARD_RUN_ID;
        if (runId && /^\d+$/.test(runId)) params.set("run", runId);
        params.set("cwd", process.cwd());
        const res = await fetch(`${HOOK_BASE_URL}/api/v2/pr-comments/enqueue?${params}`, {
          method: "POST",
          headers: { "content-type": "application/json" },
          body: JSON.stringify({ cwd: process.cwd(), pr_url, body, path, line, side, action, approve }),
        });
        const data = await res.json().catch(() => ({}));
        if (!res.ok) {
          // v2 errors are `{ error: { code, message } }`.
          const reason = data?.error?.message ?? data?.error ?? `HTTP ${res.status}`;
          return text(`Failed to queue PR comment: ${reason}.`, true);
        }
        return text(
          `Queued a PR ${(action ?? (approve ? "approve" : "comment")).replace("_", " ")}` +
            `${data?.id ? ` (id ${data.id})` : ""} — it reaches GitHub once the user approves it in ` +
            `StackBoard's review queue. check_outbound_status says whether it was approved, cancelled or failed.`
        );
      } catch (err) {
        return text(`Failed to reach StackBoard (${err?.message ?? err}).`, true);
      }
    },
  },
  {
    name: "check_outbound_status",
    description:
      "Check what this task has waiting in StackBoard's review queues and whether the user approved it. Everything you send outward — slack_post, queue_pr_comment, and the task's Jira updates — is parked for the user to approve, cancel, or let fire; the queueing tool only tells you it was PARKED. Call this to learn what happened to it: each row comes back as pending (still waiting), sent (it went out), cancelled (the user refused it) or failed (approved, but Slack/GitHub/Jira rejected it — the reason is included). A pending row marked 'awaiting approval' will NOT send on its own, so do not wait on it: say what you queued and finish your turn. Never poll this in a loop. Each line carries the `kind` and `id` that `cancel_outbound` takes, if you need to withdraw one.",
    inputSchema: { type: "object", properties: {} },
    handler: async () => {
      try {
        // The v2 surface, not /api/mcp/* (frozen at M0's routes) — same inline
        // query build as queue_pr_comment's.
        const params = new URLSearchParams();
        const runId = process.env.STACKBOARD_RUN_ID;
        if (runId && /^\d+$/.test(runId)) params.set("run", runId);
        params.set("cwd", process.cwd());
        const res = await fetch(`${HOOK_BASE_URL}/api/v2/outbound?${params}`);
        const data = await res.json().catch(() => ({}));
        if (!res.ok) {
          const reason = data?.error?.message ?? data?.error ?? `HTTP ${res.status}`;
          return text(`Failed to read outbound status: ${reason}.`, true);
        }
        const items = Array.isArray(data?.items) ? data.items : [];
        if (items.length === 0) return text("Nothing queued — this task has sent nothing outward.");
        return text(items.map(outboundLine).join("\n"));
      } catch (err) {
        return text(`Failed to reach StackBoard (${err?.message ?? err}).`, true);
      }
    },
  },
  {
    name: "cancel_outbound",
    description:
      "Take back something THIS task queued that the user has not decided on yet \u2014 a slack_post, a queue_pr_comment, an email_post or a jira_propose row. Use it when you queued something and then found it wrong: a comment on a finding that turned out to be your own bug, a status note the next commit made false, a message you are about to replace with a better one. The row becomes `cancelled` and never sends. Name it with the `kind` and `id` check_outbound_status prints on its line. You can only cancel your own task's rows, and only while they are still pending \u2014 a row the user already approved has left. There is no approve: only the user can let something out.",
    inputSchema: {
      type: "object",
      properties: {
        kind: {
          type: "string",
          enum: ["slack", "pr_comment", "jira_update", "gmail", "extension"],
          description: "Which queue the row is in, as check_outbound_status names it.",
        },
        id: { type: "number", description: "The row's id in that queue \u2014 ids are per-queue." },
      },
      required: ["kind", "id"],
    },
    handler: async ({ kind, id }) => {
      try {
        // The v2 surface, not /api/mcp/* (frozen at M0's routes) — same inline
        // query build as check_outbound_status's.
        const params = new URLSearchParams();
        const runId = process.env.STACKBOARD_RUN_ID;
        if (runId && /^\d+$/.test(runId)) params.set("run", runId);
        params.set("cwd", process.cwd());
        const res = await fetch(`${HOOK_BASE_URL}/api/v2/outbound/cancel?${params}`, {
          method: "POST",
          headers: { "content-type": "application/json" },
          body: JSON.stringify({ kind, id }),
        });
        const data = await res.json().catch(() => ({}));
        if (!res.ok) {
          const reason = data?.error?.message ?? data?.error ?? `HTTP ${res.status}`;
          return text(`Could not cancel that ${kind} row: ${reason}.`, true);
        }
        return text(`Cancelled the ${kind} ${data?.action ?? "row"} (id ${id}) — it will not send.`);
      } catch (err) {
        return text(`Failed to reach StackBoard (${err?.message ?? err}).`, true);
      }
    },
  },
  {
    name: "track_pr",
    description:
      "Attach a pull request to THIS task as a TRACKED PR — it shows up in the task's 'Tracked Pull Requests' and on StackBoard's PRs page with a link back here. Use it for any PR that belongs to this work but that this task did not produce: a teammate's PR you are reviewing or waiting on, a dependency's PR, a PR the user pointed you at. Tracking only watches — it never moves this task's column when that PR merges or its CI fails (that is reserved for PRs this task itself opened). Idempotent: tracking the same PR twice is fine.",
    inputSchema: {
      type: "object",
      properties: {
        url: {
          type: "string",
          description: "The PR's GitHub url (https://github.com/owner/repo/pull/123).",
        },
      },
      required: ["url"],
    },
    handler: async ({ url }) => {
      try {
        // v2, not /api/mcp/* — endpointUrl only builds the latter, so the query
        // is built the same way inline (as queue_pr_comment does).
        const params = new URLSearchParams();
        const runId = process.env.STACKBOARD_RUN_ID;
        if (runId && /^\d+$/.test(runId)) params.set("run", runId);
        params.set("cwd", process.cwd());
        const res = await fetch(`${HOOK_BASE_URL}/api/v2/prs/track?${params}`, {
          method: "POST",
          headers: { "content-type": "application/json" },
          body: JSON.stringify({ cwd: process.cwd(), url }),
        });
        const data = await res.json().catch(() => ({}));
        if (!res.ok) {
          const reason = data?.error?.message ?? data?.error ?? `HTTP ${res.status}`;
          return text(`Failed to track the PR: ${reason}.`, true);
        }
        return text(`Tracking ${data?.url ?? url} on this task.`);
      } catch (err) {
        return text(`Failed to reach StackBoard (${err?.message ?? err}).`, true);
      }
    },
  },
  {
    name: "suggest_meet_questions",
    description:
      "You are the meeting copilot: hand the user up to 3 SHORT things worth asking or raising in the live Google Meet call RIGHT NOW — a question starts with who should answer it, as the captions name them (`Alice: …`, `Everyone: …`; never the user), anything else with `Raise:`. This is your ONLY output channel — BBot, the desktop pet, shows the items in its bubble; anything you type in the terminal reaches nobody. Keep each item within the character limit the host stated. Pass an EMPTY list when there is nothing worth adding (it clears the bubble) — never invent filler. Fails if this session is not the current call's meeting copilot.",
    inputSchema: {
      type: "object",
      properties: {
        questions: {
          type: "array",
          items: {
            type: "object",
            properties: {
              text: {
                type: "string",
                minLength: 1,
                description: "The question, addressed (`Alice: …`, `Everyone: …`), or `Raise: …` for a non-question.",
              },
              why: {
                type: "string",
                description:
                  "ONE clause the user can read in a second: what was just said, or which of their notes/tickets, makes this worth asking now. Never leave it empty.",
              },
            },
            required: ["text", "why"],
          },
          maxItems: 3,
          description: "Up to 3 items, most useful first; [] = nothing to add.",
        },
      },
      required: ["questions"],
    },
    handler: async ({ questions }) => {
      try {
        const params = new URLSearchParams();
        const runId = process.env.STACKBOARD_RUN_ID;
        if (runId && /^\d+$/.test(runId)) params.set("run", runId);
        const res = await fetch(`${HOOK_BASE_URL}/api/v2/meet/suggestions?${params}`, {
          method: "POST",
          headers: { "content-type": "application/json" },
          body: JSON.stringify({ questions }),
        });
        const data = await res.json().catch(() => ({}));
        if (!res.ok) {
          const reason = data?.error?.message ?? data?.error ?? `HTTP ${res.status}`;
          return text(`Failed to hand over the suggestions: ${reason}.`, true);
        }
        const n = (questions ?? []).filter((q) => String(q?.text ?? "").trim()).length;
        return text(n ? `BBot is showing ${n} suggestion${n === 1 ? "" : "s"}.` : "Bubble cleared — nothing to add.");
      } catch (err) {
        return text(`Failed to reach StackBoard (${err?.message ?? err}).`, true);
      }
    },
  },
  {
    name: "propose_action_items",
    description:
      "File things the USER should do next on StackBoard's Action Items screen, where they accept or dismiss each one — and on accept StackBoard DOES it: a `task` becomes a board task started on its repo with your detail as the brief, a `review_pr` spawns a read-only PR review, a `reply` is queued to send on Slack, `other` is left for the user to do by hand. Nothing happens until the user accepts. Use it for follow-up work you discover but were not asked to do, and — as the meeting copilot — when the host asks for the call's action items. Pass an empty list when there is nothing; never invent filler.",
    inputSchema: {
      type: "object",
      properties: {
        items: {
          type: "array",
          maxItems: 10,
          description: "Up to 10 items; [] = nothing to propose.",
          items: {
            type: "object",
            properties: {
              kind: {
                type: "string",
                enum: ["task", "review_pr", "reply", "other"],
                description:
                  "task = build/change something in a repo; review_pr = look at a PR; reply = a message the user owes someone; other = only the user can do it.",
              },
              title: { type: "string", minLength: 1, description: "One imperative line." },
              detail: {
                type: "string",
                description:
                  "Enough to act on without the source: what, where, why, who asked. For a reply, the drafted message itself.",
              },
              pr_url: { type: ["string", "null"], description: "The PR's url, for review_pr." },
              repo: {
                type: ["string", "null"],
                description: "The name of a repo configured in StackBoard the work belongs to, for task.",
              },
            },
            required: ["kind", "title"],
          },
        },
      },
      required: ["items"],
    },
    handler: async ({ items }) => {
      try {
        const params = new URLSearchParams();
        const runId = process.env.STACKBOARD_RUN_ID;
        if (runId && /^\d+$/.test(runId)) params.set("run", runId);
        const res = await fetch(`${HOOK_BASE_URL}/api/v2/action-items?${params}`, {
          method: "POST",
          headers: { "content-type": "application/json" },
          body: JSON.stringify({ items }),
        });
        const data = await res.json().catch(() => ({}));
        if (!res.ok) {
          const reason = data?.error?.message ?? data?.error ?? `HTTP ${res.status}`;
          return text(`Failed to file the action items: ${reason}.`, true);
        }
        const n = Array.isArray(data?.items) ? data.items.length : 0;
        return text(
          n
            ? `Filed ${n} action item${n === 1 ? "" : "s"} — the user decides on the Action Items screen.`
            : "Nothing filed."
        );
      } catch (err) {
        return text(`Failed to reach StackBoard (${err?.message ?? err}).`, true);
      }
    },
  },
  {
    name: "jira_propose",
    description:
      "Queue a change to a Jira issue — the one THIS task is attached to unless `jira_key` names another — or a brand new issue, for the user to approve. Nothing is written to Jira by this call, and this is the ONLY way to change a ticket: never curl the Jira REST API. `kind` picks what the change IS. `title`: a better summary, only when the current one is a placeholder or misleading. `description`: the FULL replacement description (it REPLACES the whole field, so keep the original ask and add the scope, approach and outcome). `comment`: a progress or findings note appended to the ticket. `parent`: file this ticket under an epic — `body` is the epic KEY alone, and it must be one that EXISTS (read them with `curl -s $HOOK_BASE_URL/api/v2/jira/epics`). `status`: move a ticket to another Jira status — `body` is the status NAME as Jira spells it (e.g. 'Done', 'Won\'t Do', 'To Do'). Only for a ticket StackBoard is NOT working: one with no card, or whose card is in Backlog, Obsolete or Done — anything else is refused, since a worked card's status follows its board column. `create`: file a NEW ticket — `body` is its summary on the first line and its Markdown description below, and `parent` names the epic it goes under (required). `bulk_approve`: ask the user to approve a whole grooming sweep as ONE set — `body` is the scope on the first line with its day window in it (e.g. 'Closed 30+ days — 55 tickets, 90 changes') and the reason under it. It writes nothing to Jira itself; approving it approves every queued change on every ticket closed that long. Call it once per change; several kinds is several calls. State only facts you have actually seen in the repo, the PRs or the ticket — never invent dates, numbers or outcomes. Never wait on a queued row: say what you queued and finish your turn, and use `check_outbound_status` to learn whether it was approved, cancelled or failed.",
    inputSchema: {
      type: "object",
      properties: {
        kind: {
          type: "string",
          enum: ["title", "description", "comment", "parent", "status", "create", "bulk_approve"],
          description: "What the change is.",
        },
        body: {
          type: "string",
          minLength: 1,
          description:
            "The new title / description / comment, the epic KEY for a parent, the Jira status name for a status, or summary-then-description for a create.",
        },
        parent: {
          type: "string",
          description: "`create` only: the epic key to file the new issue under.",
        },
        jira_key: {
          type: "string",
          description:
            "`title` / `description` / `comment` / `parent` / `status`: the issue to change when it is NOT this task's own (e.g. a blocker or a sibling). Omit it for this task's issue.",
        },
      },
      required: ["kind", "body"],
    },
    handler: async ({ kind, body, parent, jira_key }) => {
      try {
        const params = new URLSearchParams();
        const runId = process.env.STACKBOARD_RUN_ID;
        if (runId && /^\d+$/.test(runId)) params.set("run", runId);
        params.set("cwd", process.cwd());
        const res = await fetch(`${HOOK_BASE_URL}/api/v2/jira/propose?${params.toString()}`, {
          method: "POST",
          headers: { "content-type": "application/json" },
          body: JSON.stringify({ cwd: process.cwd(), kind, body, parent, jira_key }),
        });
        const data = await res.json().catch(() => ({}));
        if (!res.ok)
          return text(
            `Could not queue that ${kind}: ${data?.error?.message ?? data?.error ?? `HTTP ${res.status}`}.`,
            true
          );
        if (data?.duplicate)
          return text(`That ${kind} is already queued for ${data?.jira_key} — not queued twice.`);
        return text(
          kind === "create"
            ? `Queued a NEW issue under ${data?.jira_key} — it is created once the user approves it.`
            : `Queued a ${kind} change on ${data?.jira_key} — it lands once the user approves it.`
        );
      } catch (err) {
        return text(`Failed to reach StackBoard (${err?.message ?? err}).`, true);
      }
    },
  },
];

// Orchestrator-only tools — the dependency-free twin of server.mjs's block.
// Registered ONLY when the session sets STACKBOARD_ORCHESTRATOR=1 (lib/pty.ts
// sets it for project-epic tasks), so ordinary task agents never see them.
// KEEP IN SYNC with server.mjs. The endpoints differ from the tool names:
// finalize_prd → /api/mcp/prd, finalize_design → /api/mcp/design,
// finish_review_round → /api/mcp/review-round,
// report_pr_review → /api/mcp/pr-review, report_verification → /api/mcp/verify,
// finish_audit → /api/mcp/audit. report_pr_review/report_verification are also
// available to the PR Reviewer/Verifier on a child card (lib/pty.ts forces
// STACKBOARD_ORCHESTRATOR for those sessions via opts.orchestratorTools).
if (process.env.STACKBOARD_ORCHESTRATOR === "1") {
  TOOLS.push(
    {
      name: "finalize_prd",
      description:
        "Finalize the Product Requirements Document for THIS Orchestrator project. " +
        "The PRD is a markdown FILE in the repo (its path is given to you in the " +
        "first message) — write and revise that file directly during discovery, " +
        "then call this to COMMIT it (the first finalize also advances the " +
        "project to Planning; a refinement re-run just commits the revision). " +
        "Only pass `prd` if you want this tool to write the file for you " +
        "instead; normally omit it and just finalize the file you already wrote. " +
        "Always targets the calling project, never another. This is your LAST " +
        "action: the call ends your session, so say anything you need to say " +
        "before calling it.",
      inputSchema: {
        type: "object",
        properties: {
          prd: {
            type: "string",
            description:
              "Optional: the complete PRD markdown to write to the file before " +
              "finalizing (## Problem, ## Users, ## MVP scope, ## Non-goals, " +
              "## Success criteria, ## Deployment, ## Open assumptions). Omit if " +
              "you've already written the PRD file yourself.",
          },
          deliverables: {
            type: "array",
            items: {
              type: "object",
              properties: {
                id: { type: "string", description: "Stable deliverable id, e.g. 'D1'." },
                statement: { type: "string", description: "What exists when this is delivered." },
                acceptance: { type: "string", description: "Observable check(s) proving it." },
                demo: { type: "string", description: "How a human sees it working (URL/command/file)." },
              },
              required: ["id"],
            },
            description:
              "REQUIRED in practice: the structured OUTCOME CONTRACT (one entry per " +
              "## MVP scope deliverable, D1…Dn) — the planner maps cards onto these " +
              "ids and the UI tracks them as the outcome checklist.",
          },
          phases: {
            type: "array",
            items: {
              type: "object",
              properties: {
                id: { type: "string", description: "Stable phase id, e.g. 'M1'." },
                title: { type: "string", description: "Short phase title." },
                outcome: {
                  type: "string",
                  description: "One-line outcome — what exists when this phase is delivered.",
                },
                depends_on: {
                  type: "array",
                  items: { type: "string" },
                  description:
                    "Phase ids that must be DELIVERED first. Phases with no dependency " +
                    "between them can build in PARALLEL; omit for strictly sequential.",
                },
                deliverables: {
                  type: "array",
                  items: {
                    type: "object",
                    properties: {
                      id: { type: "string" },
                      statement: { type: "string" },
                      acceptance: { type: "string" },
                      demo: { type: "string" },
                    },
                    required: ["id"],
                  },
                  description:
                    "THIS phase's own outcome contract (its PRD's numbered deliverables). " +
                    "Requires the phase's PRD file on disk — rejected otherwise.",
                },
              },
              required: ["id"],
            },
            description:
              "PHASED MISSIONS ONLY: the signed-off roadmap (M1…Mk) when the idea is " +
              "too big for one PRD — this PRD then covers ONLY the active phase, and " +
              "the mission doc (<prd base>.master.md, MUST exist on disk or this call is " +
              "rejected) carries the full vision. Omit for normal single-PRD projects.",
          },
        },
      },
      handler: async ({ prd, deliverables, phases }) => {
        try {
          const res = await fetch(endpointUrl("prd"), {
            method: "POST",
            headers: { "content-type": "application/json" },
            body: JSON.stringify({ cwd: process.cwd(), ...(prd ? { prd } : {}), deliverables, phases }),
          });
          const data = await res.json().catch(() => ({}));
          if (!res.ok) return text(`Failed to finalize PRD: ${data?.error ?? `HTTP ${res.status}`}.`, true);
          return text(`PRD finalized${data?.path ? ` (${data.path})` : ""}. The project is now in the Planning stage.`);
        } catch (err) {
          return text(`Failed to reach StackBoard (${err?.message ?? err}).`, true);
        }
      },
    },
    {
      name: "finalize_design",
      description:
        "Finalize the UI design doc for THIS Orchestrator project. The design doc " +
        "is a markdown FILE in the repo (its path is given to you in the first " +
        "message) — write and revise that file directly during the design " +
        "interview, and call this ONLY after the user has EXPLICITLY APPROVED the " +
        "design (their approval is the design review). It commits the file and " +
        "records it as the project's UI contract: the Planner scopes UI cards " +
        "against it, build workers must match it exactly, and the PR reviewer + " +
        "verifier treat deviation from it as a defect. Pass `assets` with every " +
        "generated image file the user approved, so they land on the default " +
        "branch where build workers can actually see them. Only pass `design` if " +
        "you want this tool to write the file for you; normally omit it. This is " +
        "your LAST action: the call ends your session, so say anything you need " +
        "to say before calling it.",
      inputSchema: {
        type: "object",
        properties: {
          design: {
            type: "string",
            description:
              "Optional: the complete design doc markdown to write to the file " +
              "before finalizing (## Screens, ## Layout, ## Components, " +
              "## States & interactions, ## Visual style, ## Assets). Omit if " +
              "you've already written the file yourself.",
          },
          assets: {
            type: "array",
            items: { type: "string" },
            description:
              "Repo-relative paths of the generated asset files the user picked " +
              "(scene art, page backgrounds, UI element images, split icon PNGs). " +
              "They are committed with the doc AND published to the default " +
              "branch — a card worker's branch is cut from there, so an asset you " +
              "omit is one no worker can see. Candidates the user rejected and " +
              "any scratch/sheet files: leave OUT.",
          },
        },
      },
      handler: async ({ design, assets }) => {
        try {
          const res = await fetch(endpointUrl("design"), {
            method: "POST",
            headers: { "content-type": "application/json" },
            body: JSON.stringify({
              cwd: process.cwd(),
              ...(design ? { design } : {}),
              ...(Array.isArray(assets) && assets.length ? { assets } : {}),
            }),
          });
          const data = await res.json().catch(() => ({}));
          if (!res.ok) return text(`Failed to finalize design: ${data?.error ?? `HTTP ${res.status}`}.`, true);
          const n = Array.isArray(data?.assets) ? data.assets.length : 0;
          return text(
            `UI design finalized${data?.path ? ` (${data.path})` : ""}` +
              `${n ? ` with ${n} asset file(s) published` : ""}. It is now the project's UI contract.`
          );
        } catch (err) {
          return text(`Failed to reach StackBoard (${err?.message ?? err}).`, true);
        }
      },
    },
    {
      name: "finish_review_round",
      description:
        "Call this ONCE, at the end of your single review pass, for THIS Orchestrator " +
        "project. It commits any edits you made to the PRD file and decides what " +
        "happens next: if you changed the PRD and rounds remain, a FRESH independent " +
        "reviewer runs the next round; if you made no changes (the PRD is solid) or " +
        "the round budget is spent, the review finishes. Do not loop or start another " +
        "round yourself — this tool drives the chain. Save your edits to the doc " +
        "files first. Pass `phases` ONLY if your review RESTRUCTURED a phased " +
        "mission's roadmap (added/split/rescoped phases) — file edits alone never " +
        "reach the board's roadmap.",
      inputSchema: {
        type: "object",
        properties: {
          phases: {
            type: "array",
            items: {
              type: "object",
              properties: {
                id: { type: "string", description: "Stable phase id, e.g. 'M1'." },
                title: { type: "string", description: "Short phase title." },
                outcome: {
                  type: "string",
                  description: "One-line outcome — what exists when this phase is delivered.",
                },
                depends_on: {
                  type: "array",
                  items: { type: "string" },
                  description: "Phase ids that must be DELIVERED before this phase can start.",
                },
                deliverables: {
                  type: "array",
                  items: {
                    type: "object",
                    properties: {
                      id: { type: "string" },
                      statement: { type: "string" },
                      acceptance: { type: "string" },
                      demo: { type: "string" },
                    },
                    required: ["id"],
                  },
                  description: "This phase's own outcome contract.",
                },
              },
              required: ["id"],
            },
            description:
              "ONLY when this round restructured the mission roadmap: the FULL phase " +
              "list (every phase, not just changed ones — statuses are preserved by " +
              "id). Every phase's PRD file must exist on disk and every non-done " +
              "phase needs its own deliverables, or the call is rejected. Omit when " +
              "the round only deepened existing docs.",
          },
        },
      },
      handler: async ({ phases } = {}) => {
        try {
          const res = await fetch(endpointUrl("review-round"), {
            method: "POST",
            headers: { "content-type": "application/json" },
            body: JSON.stringify({ cwd: process.cwd(), ...(phases ? { phases } : {}) }),
          });
          const data = await res.json().catch(() => ({}));
          if (!res.ok) return text(`Failed to finish review round: ${data?.error ?? `HTTP ${res.status}`}.`, true);
          return text(data?.message ?? "Review round recorded.");
        } catch (err) {
          return text(`Failed to reach StackBoard (${err?.message ?? err}).`, true);
        }
      },
    },
    {
      name: "create_subtask",
      description:
        "Create ONE child build card under THIS Orchestrator project (the Planner " +
        "uses this to turn the PRD into a DAG of cards). Each card becomes an " +
        "independent worker on its own branch. Give a stable feature_id (F0, F1, …), " +
        "a title, a description (what to build, referencing the PRD), a verification " +
        "(the observable check that proves it's done), and depends_on (feature_ids of " +
        "the cards that must land first). CREATE CARDS IN DEPENDENCY ORDER so a " +
        "card's blockers already exist — if a dependency can't be resolved, the tool " +
        "tells you which, and you should create that card first.",
      inputSchema: {
        type: "object",
        properties: {
          feature_id: {
            type: "string",
            minLength: 1,
            description: "Stable feature id, e.g. 'F0', 'F1'. F0 is the shared foundation.",
          },
          title: { type: "string", minLength: 1, description: "Imperative card title, e.g. 'Add auth API'." },
          description: {
            type: "string",
            description: "What to build and why, referencing the relevant PRD requirement.",
          },
          verification: {
            type: "string",
            description: "The observable, testable check that proves this card is done.",
          },
          depends_on: {
            type: "array",
            items: { type: "string" },
            description: "feature_ids of the cards that must land before this one (its blockers).",
          },
          delivers: {
            type: "array",
            items: { type: "string" },
            description:
              "Outcome-contract deliverable ids (D1…) this card serves — every card " +
              "should serve at least one.",
          },
          card_type: {
            type: "string",
            enum: ["code", "asset", "action"],
            description:
              "code (default, PR flow); asset (artifact files derived from design-approved " +
              "art — gates view/play them); " +
              "action (external effect — no PR, finishes via report_action_result). " +
              "There is no human card type: the build runs zero-human, so anything " +
              "needing the user is resolved during planning, not planned as a card.",
          },
        },
        required: ["feature_id", "title"],
      },
      handler: async ({ feature_id, title, description, verification, depends_on, delivers, card_type, taste_gate }) => {
        try {
          const res = await fetch(endpointUrl("plan"), {
            method: "POST",
            headers: { "content-type": "application/json" },
            body: JSON.stringify({
              cwd: process.cwd(),
              action: "create_subtask",
              feature_id,
              title,
              description,
              verification,
              depends_on,
              delivers,
              card_type,
              taste_gate,
            }),
          });
          const data = await res.json().catch(() => ({}));
          if (!res.ok) return text(`Failed to create card: ${data?.error ?? `HTTP ${res.status}`}.`, true);
          return text(data?.message ?? "Card created.");
        } catch (err) {
          return text(`Failed to reach StackBoard (${err?.message ?? err}).`, true);
        }
      },
    },
    {
      name: "finalize_plan",
      description:
        "Call this ONCE, after every build card is created, for THIS Orchestrator " +
        "project. Pass the full technical SPEC as markdown — the design workers treat " +
        "as source of truth (architecture, the shared interfaces/data model, key " +
        "decisions, how the cards fit together). It saves the spec and advances the " +
        "project from Planning to Building. Fails if no cards exist yet. This is " +
        "your LAST action: the call ends your session, so say anything you need to " +
        "say before calling it.",
      inputSchema: {
        type: "object",
        properties: {
          spec: {
            type: "string",
            minLength: 1,
            description: "The full technical spec markdown — the workers' source of truth.",
          },
        },
        required: ["spec"],
      },
      handler: async ({ spec }) => {
        try {
          const res = await fetch(endpointUrl("plan"), {
            method: "POST",
            headers: { "content-type": "application/json" },
            body: JSON.stringify({ cwd: process.cwd(), action: "finalize", spec }),
          });
          const data = await res.json().catch(() => ({}));
          if (!res.ok) return text(`Failed to finalize plan: ${data?.error ?? `HTTP ${res.status}`}.`, true);
          return text(data?.message ?? "Plan finalized.");
        } catch (err) {
          return text(`Failed to reach StackBoard (${err?.message ?? err}).`, true);
        }
      },
    },
    {
      name: "report_pr_review",
      description:
        "Call this ONCE, after reviewing the card's PR. approved=true means you " +
        "already MERGED the PR (merge first — only report approved after the merge " +
        "succeeds); the card advances to verification automatically. approved=false " +
        "bounces the card back to the worker with your summary (post the detailed " +
        "feedback on the PR itself first). Do NOT fix code defects yourself (merge " +
        "conflicts / rebases are yours to resolve before judging).",
      inputSchema: {
        type: "object",
        properties: {
          approved: {
            type: "boolean",
            description: "True only if the PR is good and you merged it successfully.",
          },
          summary: {
            type: "string",
            description:
              "One line on approval; on rejection, the concrete changes the worker must make.",
          },
          reason: {
            type: "string",
            enum: ["defect", "conflict", "blocked"],
            description:
              "With approved=false only: 'defect' (default) = real code problems — " +
              "counts against the review-attempt cap. 'conflict' = merge conflicts you " +
              "could not cleanly resolve yourself — the worker rebases without " +
              "consuming an attempt. 'blocked' = the code is GOOD but branch protection " +
              "won't let you merge (a required approval you can't provide) — the card is " +
              "parked for a human to approve.",
          },
          skip_verification: {
            type: "boolean",
            description:
              "With approved=true only: true skips the post-merge verifier and the card " +
              "goes straight to Done once the merge lands. Set it ONLY if the change has " +
              "no runtime surface (docs/config/comments/pure refactor covered by tests) " +
              "or you yourself RAN the card's acceptance check on this code and it " +
              "passed. When in doubt, omit it and let the verifier run.",
          },
          confidence: {
            type: "string",
            enum: ["high", "medium", "low"],
            description: "How thorough this review could be. Stored on the card's timeline.",
          },
        },
        required: ["approved"],
      },
      handler: async ({ approved, summary, reason, skip_verification, confidence }) => {
        try {
          const res = await fetch(endpointUrl("pr-review"), {
            method: "POST",
            headers: { "content-type": "application/json" },
            body: JSON.stringify({ cwd: process.cwd(), approved, summary, reason, skip_verification, confidence }),
          });
          const data = await res.json().catch(() => ({}));
          if (!res.ok) return text(`Failed to report PR review: ${data?.error ?? `HTTP ${res.status}`}.`, true);
          return text(data?.message ?? "Review recorded.");
        } catch (err) {
          return text(`Failed to reach StackBoard (${err?.message ?? err}).`, true);
        }
      },
    },
    {
      name: "report_verification",
      description:
        "Call this ONCE, after you have RUN the card's acceptance check against the " +
        "MERGED default branch, to report whether it genuinely passed. passed=true " +
        "advances the card to Done automatically (its PR is already merged) and " +
        "unblocks dependent cards; passed=false bounces the card back to the worker " +
        "with your summary so it can fix forward. Do NOT fix anything yourself — " +
        "you are the gate.",
      inputSchema: {
        type: "object",
        properties: {
          passed: { type: "boolean", description: "True only if you ran the check and it genuinely passed." },
          summary: {
            type: "string",
            description:
              "EVIDENCE, not assertion: the exact commands you ran, what you observed, " +
              "and the verdict rationale; on failure, the concrete gap to fix. Stored " +
              "as the card's permanent verification record.",
          },
          evidence_paths: {
            type: "array",
            items: { type: "string" },
            description:
              "Worktree-relative paths of screenshots/recordings saved under " +
              ".stackboard-evidence/ that show the check running.",
          },
          confidence: {
            type: "string",
            enum: ["high", "medium", "low"],
            description: "How sure you are the verdict is right. Stored on the card's timeline.",
          },
        },
        required: ["passed"],
      },
      handler: async ({ passed, summary, evidence_paths, confidence }) => {
        try {
          const res = await fetch(endpointUrl("verify"), {
            method: "POST",
            headers: { "content-type": "application/json" },
            body: JSON.stringify({ cwd: process.cwd(), passed, summary, evidence_paths, confidence }),
          });
          const data = await res.json().catch(() => ({}));
          if (!res.ok) return text(`Failed to report verification: ${data?.error ?? `HTTP ${res.status}`}.`, true);
          return text(data?.message ?? "Verdict recorded.");
        } catch (err) {
          return text(`Failed to reach StackBoard (${err?.message ?? err}).`, true);
        }
      },
    },
    {
      name: "finish_audit",
      description:
        "Call this ONCE, after auditing the delivered repo against the PRD (and " +
        "filing any gap cards with create_subtask). delivered=true (nothing missing) " +
        "advances the project to Done; delivered=false (you filed gap cards) keeps it " +
        "Building and dispatches workers on the new cards.",
      inputSchema: {
        type: "object",
        properties: {
          delivered: {
            type: "boolean",
            description: "True only if the PRD is fully delivered and you filed no gap cards.",
          },
          report: {
            type: "string",
            description:
              "The DELIVERY REPORT (markdown), walked item by item against the outcome " +
              "contract: delivered or not, what you ran to confirm each item, how the " +
              "user sees it working, and how to run/reach the whole product.",
          },
        },
        required: ["delivered"],
      },
      handler: async ({ delivered, report }) => {
        try {
          const res = await fetch(endpointUrl("audit"), {
            method: "POST",
            headers: { "content-type": "application/json" },
            body: JSON.stringify({ cwd: process.cwd(), delivered, report }),
          });
          const data = await res.json().catch(() => ({}));
          if (!res.ok) return text(`Failed to finish audit: ${data?.error ?? `HTTP ${res.status}`}.`, true);
          return text(data?.message ?? "Audit recorded.");
        } catch (err) {
          return text(`Failed to reach StackBoard (${err?.message ?? err}).`, true);
        }
      },
    },
    {
      name: "report_blocked",
      description:
        "You (a cascade worker) hit a blocker you CANNOT clear yourself — a pull " +
        "request in ANOTHER repo waiting on a human review, another team's " +
        "migration/release that must land first, or a genuine product decision that " +
        "isn't yours to make. Call this INSTEAD of guessing past it or sitting idle. " +
        "It ends your session and parks the card visibly: pollable blockers " +
        "(external_pr, external_condition) self-clear and the card resumes " +
        "automatically; a decision goes to the user's Decision Inbox and the card " +
        "resumes with their answer. Say anything you need to say before calling it.",
      inputSchema: {
        type: "object",
        properties: {
          type: {
            type: "string",
            enum: ["external_pr", "external_condition", "decision"],
            description:
              "external_pr = a PR elsewhere awaits (usually a human review); " +
              "external_condition = an external fact must become true; decision = the " +
              "user must decide.",
          },
          label: { type: "string", description: "One-liner of what you're blocked on." },
          pr_url: {
            type: "string",
            description: "external_pr: the PR URL to watch — REQUIRED for that type.",
          },
          probe: {
            type: "string",
            description:
              "external_condition: shell command run in this worktree; exit 0 = condition met.",
          },
          question: {
            type: "string",
            description:
              "decision: the exact question the user must answer — REQUIRED for that type.",
          },
        },
        required: ["type", "label"],
      },
      handler: async ({ type, label, pr_url, probe, question }) => {
        try {
          const res = await fetch(endpointUrl("blocked"), {
            method: "POST",
            headers: { "content-type": "application/json" },
            body: JSON.stringify({ cwd: process.cwd(), type, label, pr_url, probe, question }),
          });
          const data = await res.json().catch(() => ({}));
          if (!res.ok) return text(`Failed to report blocker: ${data?.error ?? `HTTP ${res.status}`}.`, true);
          return text(data?.message ?? "Blocker recorded.");
        } catch (err) {
          return text(`Failed to reach StackBoard (${err?.message ?? err}).`, true);
        }
      },
    },
    {
      name: "report_action_result",
      description:
        "ACTION cards only (the kickoff says if yours is one): you performed the " +
        "card's external effect (deploy/submit/publish/configure) and CONFIRMED the " +
        "observable state yourself. This call is the card's finish line — no PR is " +
        "expected; commit any config you changed first. An independent verifier then " +
        "re-confirms the external state before the card counts as Done. This ends " +
        "your session; say anything you need to say before calling it.",
      inputSchema: {
        type: "object",
        properties: {
          summary: {
            type: "string",
            description:
              "What you did and what you observed (URL responding, submission status, " +
              "published version) — evidence, not assertion.",
          },
        },
        required: ["summary"],
      },
      handler: async ({ summary }) => {
        try {
          const res = await fetch(endpointUrl("action-result"), {
            method: "POST",
            headers: { "content-type": "application/json" },
            body: JSON.stringify({ cwd: process.cwd(), summary }),
          });
          const data = await res.json().catch(() => ({}));
          if (!res.ok) return text(`Failed to report action result: ${data?.error ?? `HTTP ${res.status}`}.`, true);
          return text(data?.message ?? "Action recorded.");
        } catch (err) {
          return text(`Failed to reach StackBoard (${err?.message ?? err}).`, true);
        }
      },
    }
  );
}

const TOOL_BY_NAME = new Map(TOOLS.map((t) => [t.name, t]));
const PROTOCOL_VERSION = "2024-11-05";

function send(msg) {
  process.stdout.write(JSON.stringify(msg) + "\n");
}

function reply(id, result) {
  send({ jsonrpc: "2.0", id, result });
}

function replyError(id, code, message) {
  send({ jsonrpc: "2.0", id, error: { code, message } });
}

async function handle(msg) {
  // Notifications (no id) are fire-and-forget; we only care about requests.
  const { id, method, params } = msg;
  const isNotification = id === undefined || id === null;
  switch (method) {
    case "initialize":
      reply(id, {
        protocolVersion: params?.protocolVersion ?? PROTOCOL_VERSION,
        capabilities: { tools: {} },
        serverInfo: { name: "stackboard-agent-state", version: "1.0.0" },
      });
      return;
    case "notifications/initialized":
    case "initialized":
      return; // ack-less
    case "ping":
      if (!isNotification) reply(id, {});
      return;
    case "tools/list":
      reply(id, {
        tools: TOOLS.map((t) => ({
          name: t.name,
          description: t.description,
          inputSchema: t.inputSchema,
        })),
      });
      return;
    case "tools/call": {
      const tool = TOOL_BY_NAME.get(params?.name);
      if (!tool) {
        reply(id, text(`Unknown tool: ${params?.name}`, true));
        return;
      }
      try {
        const result = await tool.handler(params?.arguments ?? {});
        reply(id, result);
      } catch (err) {
        reply(id, text(`Tool ${params?.name} failed: ${err?.message ?? err}`, true));
      }
      return;
    }
    default:
      if (!isNotification) replyError(id, -32601, `Method not found: ${method}`);
  }
}

// Newline-delimited JSON-RPC reader over stdin.
let buf = "";
process.stdin.setEncoding("utf8");
process.stdin.on("data", (chunk) => {
  buf += chunk;
  let i;
  while ((i = buf.indexOf("\n")) >= 0) {
    const line = buf.slice(0, i).trim();
    buf = buf.slice(i + 1);
    if (!line) continue;
    let msg;
    try {
      msg = JSON.parse(line);
    } catch {
      continue; // skip malformed line
    }
    // Each line is independent; handle async without blocking the reader.
    handle(msg).catch((err) => {
      process.stderr.write(`[agent-state.standalone] handler error: ${err?.stack ?? err}\n`);
    });
  }
});
process.stdin.on("end", () => process.exit(0));
