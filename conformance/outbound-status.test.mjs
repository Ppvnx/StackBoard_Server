/**
 * The outbound status reads (lib/outbound_status + GET /api/v2/outbound and
 * /outbound/pending), the way back out of the four review buffers.
 *
 * The buffers are one-way from the agent's side: slack_post and queue_pr_comment
 * park a row and answer "queued", and the session never hears whether the user
 * approved it. This route is the answer, and the properties that matter are (1)
 * it reaches all three tables in one call, (2) it is scoped to the CALLING task —
 * an agent must not read another task's queue — and (3) a `pending` row with a
 * null fire_at is reported as such, because that is the difference between "the
 * user will see this" and "this sends itself in ten minutes".
 *
 * Rows are seeded straight into the throwaway host DB (the same shape
 * test/pr-comment-queue.test.mjs uses) — nothing here posts to Slack, GitHub or
 * Jira, and nothing touches the real board.
 */
import assert from "node:assert/strict";
import { after, before, describe, it } from "node:test";
import Database from "better-sqlite3";
import { BASE_URL, DB_PATH, startHost, stopHost } from "./helpers/host.mjs";
import { seedTask } from "./helpers/seed.mjs";

function open() {
  return new Database(DB_PATH);
}

async function req(pathname, init) {
  const res = await fetch(`${BASE_URL}${pathname}`, init);
  const text = await res.text();
  let body;
  try {
    body = text ? JSON.parse(text) : null;
  } catch {
    body = text;
  }
  return { status: res.status, body };
}

/** A bare agent_run, so the route can resolve a task by `?run=<id>` the way a
 *  real MCP call does, without a PTY. */
function seedRun(taskId) {
  const db = open();
  try {
    return Number(
      db.prepare(`INSERT INTO agent_run (task_id) VALUES (?)`).run(taskId).lastInsertRowid
    );
  } finally {
    db.close();
  }
}

const now = () => Math.floor(Date.now() / 1000);

function seedSlack(taskId, { text = "ping", status = "pending", fireAt = null } = {}) {
  const db = open();
  try {
    return Number(
      db
        .prepare(
          `INSERT INTO slack_sent (task_id, channel, channel_name, text, status, fire_at, created_at)
           VALUES (?, 'C123', 'eng-reviews', ?, ?, ?, ?)`
        )
        .run(taskId, text, status, fireAt, now()).lastInsertRowid
    );
  } finally {
    db.close();
  }
}

function seedPrComment(
  taskId,
  { body = "nit", action = "comment", status = "pending", path = null, line = null, quote = null } = {}
) {
  const db = open();
  try {
    return Number(
      db
        .prepare(
          `INSERT INTO pr_comment (task_id, pr_url, body, action, status, path, line, quote, fire_at, created_at)
           VALUES (?, 'https://github.com/acme/app/pull/3', ?, ?, ?, ?, ?, ?, NULL, ?)`
        )
        .run(taskId, body, action, status, path, line, quote, now()).lastInsertRowid
    );
  } finally {
    db.close();
  }
}

function seedGmail(taskId, { text = "sending this", status = "pending", reply = true } = {}) {
  const db = open();
  try {
    return Number(
      db
        .prepare(
          `INSERT INTO gmail_sent (task_id, thread_id, in_reply_to, to_addr, subject, text, status, fire_at, created_at)
           VALUES (?, 't1', ?, 'dana@example.com', 'Re: the rollout', ?, ?, NULL, ?)`
        )
        .run(taskId, reply ? "<msg-1>" : null, text, status, now()).lastInsertRowid
    );
  } finally {
    db.close();
  }
}

function seedJiraUpdate(taskId, { body = "progress", kind = "comment", status = "pending" } = {}) {
  const db = open();
  try {
    return Number(
      db
        .prepare(
          `INSERT INTO jira_update (task_id, jira_key, kind, body, context_hash, status, fire_at, created_at)
           VALUES (?, 'ABC-1', ?, ?, 'hash', ?, NULL, ?)`
        )
        .run(taskId, kind, body, status, now()).lastInsertRowid
    );
  } finally {
    db.close();
  }
}

describe("GET /api/v2/outbound", () => {
  let host;
  let taskId;
  let runId;
  before(async () => {
    host = await startHost();
    // lib/db.ts migrates LAZILY on the first getDb(). Ask for a DB-backed route
    // once so the three queue tables exist before this file writes into them.
    assert.equal((await req("/api/v2/pr-comments/queue")).status, 200);
    taskId = (await seedTask({ title: "outbound fixture" })).id;
    runId = seedRun(taskId);
  });
  after(async () => {
    await stopHost(host);
  });

  it("reaches all four buffers in one call, newest first", async () => {
    const slackId = seedSlack(taskId, { text: "can I get a review?" });
    const prId = seedPrComment(taskId, { body: "this leaks a handle", action: "request_changes" });
    const jiraId = seedJiraUpdate(taskId, { body: "shipped behind a flag" });
    const gmailId = seedGmail(taskId, { text: "following up on the rollout" });

    const { status, body } = await req(`/api/v2/outbound?run=${runId}`);
    assert.equal(status, 200);
    const byKind = Object.fromEntries(body.items.map((i) => [i.kind, i]));

    assert.equal(byKind.slack.id, slackId);
    assert.equal(byKind.slack.action, "post");
    assert.equal(byKind.slack.target, "eng-reviews");
    assert.equal(byKind.slack.body, "can I get a review?");

    assert.equal(byKind.pr_comment.id, prId);
    assert.equal(byKind.pr_comment.action, "request_changes");
    assert.equal(byKind.pr_comment.target, "https://github.com/acme/app/pull/3");
    // The group it is DECIDED with (`outboundGroupKey`): a PR row is keyed on
    // the pull request, a Jira row on its task, and a send on nothing.
    assert.equal(byKind.pr_comment.group_key, "pr:https://github.com/acme/app/pull/3");
    assert.equal(byKind.jira_update.group_key, `task:${taskId}`);
    assert.equal(byKind.slack.group_key, null);
    assert.equal(byKind.gmail.group_key, null);

    assert.equal(byKind.jira_update.id, jiraId);
    assert.equal(byKind.jira_update.action, "comment");
    assert.equal(byKind.jira_update.target, "ABC-1");

    assert.equal(byKind.gmail.id, gmailId);
    assert.equal(byKind.gmail.action, "reply");
    assert.equal(byKind.gmail.target, "dana@example.com");
    assert.equal(byKind.gmail.body, "following up on the rollout");

    const stamps = body.items.map((i) => i.created_at);
    assert.deepEqual(stamps, [...stamps].sort((a, b) => b - a), "newest first");
    // Seeded in SECONDS; the wire is epoch MILLISECONDS.
    assert.ok(byKind.slack.created_at > 1e12, "created_at is epoch ms");
  });

  it("reports a null fire_at — approval-only, it never sends itself", async () => {
    const id = seedSlack(taskId, { text: "held" });
    const { body } = await req(`/api/v2/outbound?run=${runId}`);
    const row = body.items.find((i) => i.kind === "slack" && i.id === id);
    assert.equal(row.status, "pending");
    assert.equal(row.fire_at, null);
  });

  it("converts a fire_at to epoch ms", async () => {
    const fireAt = now() + 600;
    const id = seedSlack(taskId, { text: "counting down", fireAt });
    const { body } = await req(`/api/v2/outbound?run=${runId}`);
    const row = body.items.find((i) => i.kind === "slack" && i.id === id);
    assert.equal(row.fire_at, fireAt * 1000);
  });

  it("carries the resolved statuses back, failures with their reason", async () => {
    const sentId = seedPrComment(taskId, { body: "approved one", status: "sent" });
    const cancelledId = seedPrComment(taskId, { body: "refused one", status: "cancelled" });
    const db = open();
    try {
      db.prepare(`UPDATE pr_comment SET status = 'failed', error = ? WHERE id = ?`).run(
        "gh: 422 unprocessable",
        cancelledId
      );
    } finally {
      db.close();
    }
    const { body } = await req(`/api/v2/outbound?run=${runId}`);
    assert.equal(body.items.find((i) => i.id === sentId && i.kind === "pr_comment").status, "sent");
    const failed = body.items.find((i) => i.id === cancelledId && i.kind === "pr_comment");
    assert.equal(failed.status, "failed");
    assert.equal(failed.error, "gh: 422 unprocessable");
  });

  it("is scoped to the calling task — one agent can't read another's queue", async () => {
    const otherTask = (await seedTask({ title: "someone else's work" })).id;
    const otherRun = seedRun(otherTask);
    seedSlack(otherTask, { text: "not yours" });

    const mine = await req(`/api/v2/outbound?run=${runId}`);
    assert.ok(
      !mine.body.items.some((i) => i.body === "not yours"),
      "the other task's row is absent"
    );
    const theirs = await req(`/api/v2/outbound?run=${otherRun}`);
    assert.equal(theirs.body.items.length, 1);
    assert.equal(theirs.body.items[0].body, "not yours");
  });

  it("rejects a call it can't pin to a task", async () => {
    const { status, body } = await req("/api/v2/outbound");
    assert.equal(status, 400);
    assert.match(body.error.message, /resolve the calling task/);
  });

  // The task PAGE's read of the same rows. The agent's call resolves its task
  // from a run or a cwd because it is an MCP tool inside the session; the page
  // knows the id and nothing else, so it addresses the task directly — and the
  // two must answer with the same rows, or the section is a third story about
  // one queue.
  it("answers the same rows by task id", async () => {
    const byRun = await req(`/api/v2/outbound?run=${runId}`);
    const byTask = await req(`/api/v2/tasks/${taskId}/outbound`);
    assert.equal(byTask.status, 200);
    assert.deepEqual(byTask.body, byRun.body);
  });

  it("404s for a task that does not exist", async () => {
    const { status } = await req("/api/v2/tasks/999999/outbound");
    assert.equal(status, 404);
  });
});

/**
 * The USER's read of the same four tables: everything still waiting, across
 * every task. The properties that matter are the mirror image of the agent
 * read's — it is NOT scoped to a task (an approval nobody can see is an agent
 * parked forever) and it carries ONLY `pending` rows (the log lives on each
 * buffer's own screen).
 */
describe("GET /api/v2/outbound/pending", () => {
  let host;
  let mine;
  let theirs;
  before(async () => {
    host = await startHost();
    assert.equal((await req("/api/v2/pr-comments/queue")).status, 200);
    mine = (await seedTask({ title: "pending fixture" })).id;
    theirs = (await seedTask({ title: "another task's queue" })).id;
  });
  after(async () => {
    await stopHost(host);
  });

  it("lists every task's pending rows, and carries the task they came from", async () => {
    const a = seedSlack(mine, { text: "waiting on you" });
    const b = seedGmail(theirs, { text: "also waiting" });

    const { status, body } = await req("/api/v2/outbound/pending");
    assert.equal(status, 200);
    const slack = body.items.find((i) => i.kind === "slack" && i.id === a);
    const gmail = body.items.find((i) => i.kind === "gmail" && i.id === b);
    assert.ok(slack, "the first task's row");
    assert.ok(gmail, "and the second's — this read has no task scope");
    assert.equal(slack.task_id, mine);
    assert.equal(gmail.task_id, theirs);
  });

  it("leaves out everything already resolved", async () => {
    const sent = seedSlack(mine, { text: "already gone", status: "sent" });
    const cancelled = seedPrComment(mine, { body: "waved off", status: "cancelled" });
    const { body } = await req("/api/v2/outbound/pending");
    assert.ok(!body.items.some((i) => i.kind === "slack" && i.id === sent));
    assert.ok(!body.items.some((i) => i.kind === "pr_comment" && i.id === cancelled));
    assert.ok(body.items.every((i) => i.status === "pending"));
  });

  // A `resolve` row posts a GraphQL node id and nothing else, so the READ half
  // has to say which review comment the user is calling dealt with — approving
  // "PRRT_kwDO…" is approving nothing anyone can judge.
  it("a resolve row reads as its anchor and the comment it resolves", async () => {
    const id = seedPrComment(mine, {
      body: "PRRT_kwDOabc123",
      action: "resolve",
      path: "lib/pr_act.ts",
      line: 42,
      quote: "@dana: extract this into a helper",
    });
    const bare = seedPrComment(mine, { body: "PRRT_kwDOdef456", action: "resolve" });

    const { body } = await req("/api/v2/outbound/pending");
    const row = body.items.find((i) => i.kind === "pr_comment" && i.id === id);
    assert.equal(row.body, "lib/pr_act.ts:42\n@dana: extract this into a helper");
    // Queued before `quote` existed, and top-level: the id is still all there
    // is, and showing it beats showing an empty card.
    const old = body.items.find((i) => i.kind === "pr_comment" && i.id === bare);
    assert.equal(old.body, "PRRT_kwDOdef456");
  });

  // A `reply` answers a thread that already exists, so the prose on its own
  // reads as a remark about nothing — the card has to show what is being
  // answered above it.
  it("a reply row reads as the comment it answers, then the answer", async () => {
    const id = seedPrComment(mine, {
      body: "Fixed — it reads the cached handle now.",
      action: "reply",
      path: "lib/pr_act.ts",
      line: 42,
      quote: "@dana: this leaks a handle",
    });
    const { body } = await req("/api/v2/outbound/pending");
    const row = body.items.find((i) => i.kind === "pr_comment" && i.id === id);
    assert.equal(
      row.body,
      "Replying to lib/pr_act.ts:42 — @dana: this leaks a handle\n\n" +
        "Fixed — it reads the cached handle now."
    );
    assert.equal(row.action, "reply");
  });

  // The other half of the same union: what the user already decided, which is
  // what the Approvals tab lists under the waiting rows.
  it("the history is exactly what the pending read left out", async () => {
    const failed = seedGmail(theirs, { text: "bounced", status: "failed" });
    const waiting = seedJiraUpdate(mine, { body: "still queued" });

    const { status, body } = await req("/api/v2/outbound/history");
    assert.equal(status, 200);
    assert.ok(body.items.some((i) => i.kind === "gmail" && i.id === failed));
    assert.ok(
      !body.items.some((i) => i.kind === "jira_update" && i.id === waiting),
      "a pending row belongs to the to-do list, never the log"
    );
    assert.ok(body.items.every((i) => i.status !== "pending"));
    // Every buffer, every task — the same union, so the scope is the same too.
    assert.equal(body.items.find((i) => i.kind === "gmail" && i.id === failed).task_id, theirs);
  });
});

/**
 * POST /api/v2/outbound/cancel — the way an agent takes a queued row BACK.
 *
 * The buffers were one-way out and one-way back: queue it, read what the user
 * decided, and no way to change your mind — so a comment an agent found wrong
 * five minutes later still had to be refused by hand. The properties that
 * matter are the ones that keep a withdrawal from becoming an escalation: it
 * reaches every buffer, it is scoped to the CALLING task, and it only ever
 * moves a row pending → cancelled (there is no approve twin at all — a buffer
 * whose filler can approve it is not a buffer).
 */
describe("POST /api/v2/outbound/cancel", () => {
  let host;
  let taskId;
  let runId;
  let otherRun;
  before(async () => {
    host = await startHost();
    assert.equal((await req("/api/v2/pr-comments/queue")).status, 200);
    taskId = (await seedTask({ title: "cancel fixture" })).id;
    runId = seedRun(taskId);
    otherRun = seedRun((await seedTask({ title: "someone else's queue" })).id);
  });
  after(async () => {
    await stopHost(host);
  });

  const cancel = (run, body) =>
    req(`/api/v2/outbound/cancel?run=${run}`, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify(body),
    });

  it("cancels a pending row in every buffer, and the row stays as the log", async () => {
    const rows = {
      slack: seedSlack(taskId, { text: "withdrawn" }),
      pr_comment: seedPrComment(taskId, { body: "my own bug, not theirs" }),
      jira_update: seedJiraUpdate(taskId, { body: "no longer true" }),
      gmail: seedGmail(taskId, { text: "replacing this" }),
    };
    for (const [kind, id] of Object.entries(rows)) {
      const { status, body } = await cancel(runId, { kind, id });
      assert.equal(status, 200, `${kind}: ${JSON.stringify(body)}`);
      assert.equal(body.status, "cancelled");
      assert.equal(body.kind, kind);
      assert.equal(body.id, id);
    }
    const after = await req(`/api/v2/outbound?run=${runId}`);
    for (const [kind, id] of Object.entries(rows)) {
      const row = after.body.items.find((i) => i.kind === kind && i.id === id);
      assert.equal(row.status, "cancelled", `${kind} is cancelled, not gone`);
    }
    const pending = await req("/api/v2/outbound/pending");
    for (const [kind, id] of Object.entries(rows)) {
      assert.ok(!pending.body.items.some((i) => i.kind === kind && i.id === id));
    }
  });

  it("refuses a row that is no longer pending", async () => {
    const id = seedSlack(taskId, { text: "already gone", status: "sent" });
    const { status, body } = await cancel(runId, { kind: "slack", id });
    assert.equal(status, 409);
    assert.match(body.error.message, /already sent/);
  });

  it("will not reach another task's queue", async () => {
    const id = seedSlack(taskId, { text: "not yours to cancel" });
    const { status } = await cancel(otherRun, { kind: "slack", id });
    assert.equal(status, 404);
    const pending = await req("/api/v2/outbound/pending");
    assert.ok(
      pending.body.items.some((i) => i.kind === "slack" && i.id === id),
      "the row is untouched"
    );
  });

  it("rejects a call it can't pin to a task", async () => {
    const { status, body } = await req("/api/v2/outbound/cancel", {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ kind: "slack", id: 1 }),
    });
    assert.equal(status, 400);
    assert.match(body.error.message, /resolve the calling task/);
  });

  it("validates the body", async () => {
    const { status } = await cancel(runId, { kind: "telegram", id: 1 });
    assert.equal(status, 400);
  });
});
