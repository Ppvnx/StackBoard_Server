/**
 * Action items (lib/action_items) + their v2 routes: the propose_action_items
 * hook, the listing, accept, done and dismiss.
 *
 * Mirrors test/pr-comment-queue.test.mjs: a live run seeded through the daemon
 * drives the MCP hook (`POST /api/v2/action-items?run=`), Slack-sourced rows
 * are seeded straight into the throwaway host DB (the one-shot that would
 * propose them needs an LLM), and the HTTP surface is asserted on top.
 *
 * What is deliberately NOT exercised: an accept that SPAWNS — a `task` or a
 * `reply` with a repo wakes a real `claude`, a `review_pr` launches the
 * reviewer. Every accept below is repo-less, which the host answers with the
 * task and its staged kickoff and no session, and that is every state change
 * the routes own without a process behind it.
 */
import assert from "node:assert/strict";
import { after, before, describe, it } from "node:test";
import Database from "better-sqlite3";
import { BASE_URL, DB_PATH, api, startHost, stopHost } from "./helpers/host.mjs";
import { seedRun, seedTask } from "./helpers/seed.mjs";

function open() {
  return new Database(DB_PATH);
}

/** A request that returns status + parsed body without throwing on non-2xx —
 *  the error shape is as much of the contract as the success shape. */
async function req(pathname, init = {}) {
  const res = await fetch(`${BASE_URL}${pathname}`, {
    ...init,
    headers: { "content-type": "application/json", ...init.headers },
  });
  const text = await res.text();
  let body;
  try {
    body = text ? JSON.parse(text) : null;
  } catch {
    body = text;
  }
  return { status: res.status, body };
}

/** A Slack conversation the feed would have stored — a DM awaiting a reply. */
function seedSlackConversation() {
  const db = open();
  try {
    const now = Math.floor(Date.now() / 1000);
    return Number(
      db
        .prepare(
          `INSERT INTO slack_activity
             (dedup_key, kind, channel, channel_name, author, author_name, text, permalink, ts, thread_ts, created_at, messages)
           VALUES (?, 'dm', 'D1', NULL, 'U2', 'Alice', 'can you look at the retry?', 'https://acme.slack.com/archives/D1/p1', '1700000000.000100', NULL, ?, ?)`
        )
        .run(`dm:D1:${now}:${Math.random()}`, now, JSON.stringify([
          { author: "U2", authorName: "Alice", authorAvatar: null, text: "can you look at the retry?", ts: "1700000000.000100" },
        ])).lastInsertRowid
    );
  } finally {
    db.close();
  }
}

/** A proposed row as the Slack one-shot would have written it. `status` +
 *  `resolvedAt` + `taskId` seed an already-settled round, which is what a
 *  re-review arrives on top of. */
function seedActionItem({
  kind,
  title,
  detail = "",
  source = "slack",
  sourceRef,
  prUrl = null,
  status = "pending",
  resolvedAt = null,
  taskId = null,
}) {
  const db = open();
  try {
    return Number(
      db
        .prepare(
          `INSERT INTO action_item (kind, title, detail, source, source_ref, source_link, pr_url, status, resolved_at, task_id)
           VALUES (?, ?, ?, ?, ?, 'https://acme.slack.com/archives/D1/p1', ?, ?, ?, ?)`
        )
        .run(kind, title, detail, source, sourceRef, prUrl, status, resolvedAt, taskId)
        .lastInsertRowid
    );
  } finally {
    db.close();
  }
}

/** A read-only reviewer already open on [url], the way POST /api/v2/prs/review
 *  leaves one: a task_tracking_pr row and a latest run of role `pr_review`. */
function seedReviewer(taskId, url) {
  const db = open();
  try {
    db.prepare(`INSERT INTO agent_run (task_id, role) VALUES (?, 'pr_review')`).run(taskId);
    db.prepare(`INSERT OR IGNORE INTO task_tracking_pr (task_id, url) VALUES (?, ?)`).run(taskId, url);
  } finally {
    db.close();
  }
}

/**
 * Pending sends that were NOT there before — the only question these assertions
 * ask. A plain count over the table is a claim about the whole shared host, and
 * another file's queue sweep cancelling an unrelated pending row made it fall
 * rather than rise ("0 !== 1"), failing a test about something being ADDED.
 */
const sendsAddedSince = (before) => pendingSlackSends().filter((r) => !before.has(r.id));
const pendingSendIds = () => new Set(pendingSlackSends().map((r) => r.id));

const pendingSlackSends = () => {
  const db = open();
  try {
    return db.prepare(`SELECT * FROM slack_sent WHERE status = 'pending'`).all();
  } finally {
    db.close();
  }
};

describe("action items", () => {
  let host;
  let task;
  let run;
  before(async () => {
    host = await startHost();
    task = await seedTask({ title: "Action items fixture" });
    run = await seedRun(task.id);
  });
  after(async () => {
    await stopHost(host);
  });

  describe("the propose hook", () => {
    it("refuses a call it cannot pin to a session", async () => {
      const { status, body } = await req("/api/v2/action-items", {
        method: "POST",
        body: JSON.stringify({ items: [{ kind: "other", title: "x" }] }),
      });
      assert.equal(status, 400);
      assert.equal(body.error.code, "invalid_request");
    });

    it("files a session's proposals against its task, repo names resolved, review_pr without a url kept as other", async () => {
      const { status, body } = await req(`/api/v2/action-items?run=${run.runId}`, {
        method: "POST",
        body: JSON.stringify({
          items: [
            { kind: "task", title: "Add retry to the sync", detail: "429s go unretried", repo: "no-such-repo" },
            { kind: "review_pr", title: "Look at the retry PR" },
            { kind: "review_pr", title: "Look at #9", pr_url: "https://github.com/acme/app/pull/9" },
          ],
        }),
      });
      assert.equal(status, 200, JSON.stringify(body));
      assert.equal(body.items.length, 3);
      for (const row of body.items) {
        assert.equal(row.source, "session");
        assert.equal(row.source_ref, String(task.id));
        assert.equal(row.status, "pending");
        assert.equal(typeof row.created_at, "number");
      }
      assert.equal(body.items[0].repo_id, null, "an unknown repo name resolves to no repo");
      assert.equal(body.items[1].kind, "other", "a review with no PR is not a review");
      assert.equal(body.items[2].kind, "review_pr");
      assert.equal(body.items[2].pr_url, "https://github.com/acme/app/pull/9");
    });

    it("does not double up a title the source already carries, and an empty list is fine", async () => {
      const again = await req(`/api/v2/action-items?run=${run.runId}`, {
        method: "POST",
        body: JSON.stringify({ items: [{ kind: "task", title: "add retry to the sync" }] }),
      });
      assert.equal(again.status, 200);
      assert.deepEqual(again.body.items, []);
      const empty = await req(`/api/v2/action-items?run=${run.runId}`, {
        method: "POST",
        body: JSON.stringify({ items: [] }),
      });
      assert.equal(empty.status, 200);
      assert.deepEqual(empty.body.items, []);
    });

    it("proposes a PR over ONCE, across sources", async () => {
      // A Slack thread already asked for this PR; a session proposing it under
      // its own source_ref must not add a second row — the title gate cannot
      // see across source_refs, which is how one PR got two items.
      const seen = "https://github.com/acme/other/pull/42";
      seedActionItem({ kind: "review_pr", title: "Review it", sourceRef: "9001", prUrl: seen });
      const { status, body } = await req(`/api/v2/action-items?run=${run.runId}`, {
        method: "POST",
        body: JSON.stringify({
          items: [
            // Same PR, different wording and different owner CASE — still skipped.
            { kind: "review_pr", title: "Review PR #42 in other", pr_url: "https://github.com/ACME/other/pull/42" },
            { kind: "review_pr", title: "Review #43", pr_url: "https://github.com/acme/other/pull/43" },
          ],
        }),
      });
      assert.equal(status, 200, JSON.stringify(body));
      assert.deepEqual(
        body.items.map((r) => r.pr_url),
        ["https://github.com/acme/other/pull/43"]
      );
    });

    it("LINKS the folded source to the item it was deduped into", async () => {
      // Dropping the proposal left the thread looking like one nothing was ever
      // proposed from — the Slack page resolves its "Open action item" button
      // through (source, source_ref), so the folded thread lost its way in.
      const url = "https://github.com/acme/other/pull/88";
      const kept = seedActionItem({ kind: "review_pr", title: "Review 88", sourceRef: "9200", prUrl: url });
      const { status, body } = await req(`/api/v2/action-items?run=${run.runId}`, {
        method: "POST",
        body: JSON.stringify({ items: [{ kind: "review_pr", title: "Approve #88", pr_url: url }] }),
      });
      assert.equal(status, 200, JSON.stringify(body));
      assert.deepEqual(body.items, [], "no duplicate row");
      const list = await api("/api/v2/action-items");
      const row = list.items.find((r) => r.id === kept);
      assert.deepEqual(row.links, [{ source: "session", source_ref: String(task.id) }]);
      // And the folded source counts as asked, so it is not re-proposed over.
      const again = await req(`/api/v2/action-items?run=${run.runId}`, {
        method: "POST",
        body: JSON.stringify({ items: [{ kind: "review_pr", title: "Approve #88 again", pr_url: url }] }),
      });
      assert.deepEqual(again.body.items, []);
      assert.equal(
        (await api("/api/v2/action-items")).items.find((r) => r.id === kept).links.length,
        1,
        "linking twice writes one row"
      );
    });

    it("re-proposes a PR whose round is OVER, carrying the earlier review", async () => {
      // A teammate asking again after you reviewed ("can I get a re-review?")
      // is new work, not a duplicate — folding it is how a re-review request
      // vanished entirely. The new row carries the settled row's task so the
      // review that read the PR the first time is one click away, and accept
      // sends THAT session back instead of spawning a second reviewer.
      const url = "https://github.com/acme/other/pull/6726";
      const earlier = seedActionItem({
        kind: "review_pr",
        title: "Review PR #6726",
        sourceRef: "9300",
        prUrl: url,
        status: "accepted",
        resolvedAt: Math.floor(Date.now() / 1000) - 3600,
        taskId: task.id,
      });
      const { status, body } = await req(`/api/v2/action-items?run=${run.runId}`, {
        method: "POST",
        body: JSON.stringify({
          items: [{ kind: "review_pr", title: "Re-review PR #6726", pr_url: url }],
        }),
      });
      assert.equal(status, 200, JSON.stringify(body));
      assert.deepEqual(
        body.items.map((r) => r.pr_url),
        [url],
        "a settled round does not suppress a later ask"
      );
      assert.equal(body.items[0].task_id, task.id, "links back to the earlier review");
      assert.notEqual(body.items[0].id, earlier);
    });

    it("stamps the reviewer already OPEN on a PR, with no earlier item to inherit from", async () => {
      // A review started from the PRs page leaves no action item behind, so a
      // thread asking for that PR used to arrive as a bare "Review PR" — while
      // accept would in fact send the running reviewer back for another pass.
      // The item now carries that task from birth: the client labels it
      // "Review PR (In Progress)" and offers Open task before any click.
      const url = "https://github.com/acme/other/pull/6747";
      const reviewer = await seedTask({ title: "Review: acme/other#6747" });
      seedReviewer(reviewer.id, url);
      const { status, body } = await req(`/api/v2/action-items?run=${run.runId}`, {
        method: "POST",
        body: JSON.stringify({
          items: [{ kind: "review_pr", title: "Review PR #6747", pr_url: `${url}/files` }],
        }),
      });
      assert.equal(status, 200, JSON.stringify(body));
      assert.equal(body.items[0].status, "pending");
      assert.equal(body.items[0].task_id, reviewer.id, "the open reviewer, url canonicalised");
    });

    it("still folds an ask that PREDATES the round it duplicates", async () => {
      // The carve-out above is about asking AGAIN, not about asking late: a
      // second thread that was already open when the user accepted is the
      // duplicate the gate exists for. `pending` suppresses unconditionally.
      const url = "https://github.com/acme/other/pull/6727";
      const kept = seedActionItem({
        kind: "review_pr",
        title: "Review PR #6727",
        sourceRef: "9400",
        prUrl: url,
        status: "accepted",
        resolvedAt: Math.floor(Date.now() / 1000) + 3600,
      });
      const { body } = await req(`/api/v2/action-items?run=${run.runId}`, {
        method: "POST",
        body: JSON.stringify({
          items: [{ kind: "review_pr", title: "Please look at #6727", pr_url: url }],
        }),
      });
      assert.deepEqual(body.items, [], "folded, not re-proposed");
      const row = (await api("/api/v2/action-items")).items.find((r) => r.id === kept);
      assert.equal(row.links.length, 1, "folded sources are still linked");
    });

    it("re-proposes a PR whose only row was DISMISSED", async () => {
      // Dismissing says "not this ask", not "never this PR": a channel-wide
      // "team, look at this dashboard" waved off is not the DM the next day
      // asking you personally to approve it. pending/accepted/done still
      // suppress — those are rows the user acted on.
      const url = "https://github.com/acme/other/pull/77";
      const seeded = seedActionItem({ kind: "review_pr", title: "Team: add metrics", sourceRef: "9100", prUrl: url });
      const gone = await req(`/api/v2/action-items/${seeded}/dismiss`, { method: "POST" });
      assert.equal(gone.body.status, "dismissed");
      const { status, body } = await req(`/api/v2/action-items?run=${run.runId}`, {
        method: "POST",
        body: JSON.stringify({
          items: [{ kind: "review_pr", title: "Approve PR #77", pr_url: url }],
        }),
      });
      assert.equal(status, 200, JSON.stringify(body));
      assert.deepEqual(
        body.items.map((r) => r.pr_url),
        [url]
      );
    });
  });

  describe("the list", () => {
    it("serves pending rows, newest first, with the resolved ones behind them", async () => {
      const list = await api("/api/v2/action-items");
      const pending = list.items.filter((r) => r.status === "pending");
      assert.ok(pending.length >= 3);
      assert.ok(
        pending.every((r, i) => i === 0 || pending[i - 1].id > r.id),
        "pending rows are newest first"
      );
      const firstResolved = list.items.findIndex((r) => r.status !== "pending");
      assert.ok(
        firstResolved === -1 || list.items.slice(firstResolved).every((r) => r.status !== "pending"),
        "resolved rows come after every pending one"
      );
    });
  });

  describe("accept", () => {
    it("a repo-less task becomes a board task with the brief as its pastebin, and nothing spawns", async () => {
      const list = await api("/api/v2/action-items");
      const item = list.items.find((r) => r.title === "Add retry to the sync");
      const { status, body } = await req(`/api/v2/action-items/${item.id}/accept`, { method: "POST" });
      assert.equal(status, 200, JSON.stringify(body));
      assert.equal(body.status, "accepted");
      assert.equal(typeof body.task_id, "number");
      assert.equal(typeof body.resolved_at, "number");
      const created = await api(`/api/v2/tasks/${body.task_id}`);
      assert.equal(created.title, "Add retry to the sync");
      assert.equal(created.column_id, "backlog", "no repo ⇒ not started");
      const pastebin = await api(`/api/v2/tasks/${body.task_id}/pastebin`);
      assert.match(pastebin.content, /429s go unretried/);
    });

    it("a reply puts an agent on the thread — a task with the thread staged, nothing sent", async () => {
      // The item's `detail` is the one-shot's read of the ASK, not a message:
      // queueing it verbatim is what posted a description at the person who
      // asked (lib/slack_reply_task). Accept now spawns the reply agent, whose
      // own draft goes through the send queue later — so nothing is queued here.
      const convoId = seedSlackConversation();
      const id = seedActionItem({
        kind: "reply",
        title: "Answer Alice",
        detail: "Alice asked whether the retry is in — she needs to know before the release.",
        sourceRef: String(convoId),
      });
      const before = pendingSendIds();
      const { status, body } = await req(`/api/v2/action-items/${id}/accept`, { method: "POST" });
      assert.equal(status, 200, JSON.stringify(body));
      assert.equal(body.status, "accepted");
      assert.equal(typeof body.task_id, "number", "the reply agent's task");
      assert.deepEqual(sendsAddedSince(before), [], "the agent writes the reply, not the item");
      const task = await api(`/api/v2/tasks/${body.task_id}`);
      assert.equal(task.title, "Answer Alice");
      assert.equal(task.column_id, "backlog", "no repo ⇒ nowhere to spawn; left for Start");
      // The kickoff is staged for that session: the thread, the ask, and the
      // address slack_post has to be given.
      const { messages } = await api(`/api/v2/tasks/${body.task_id}/queue`);
      assert.equal(messages.length, 1);
      assert.match(messages[0], /Answer Alice/);
      assert.match(messages[0], /channel `D1`/);
      assert.match(messages[0], /can you look at the retry\?/, "the conversation itself");
      assert.match(messages[0], /before the release/, "the item's brief, as context");
    });

    it("a message-keyed Slack ref still resolves its conversation", async () => {
      // The one-shot writes '<conversation>:<message ts>' so the Slack page can
      // hang its button on the one message that asks — every reader of the ref
      // must still find the thread behind it (lib/action_items slackConvId).
      const convoId = seedSlackConversation();
      const id = seedActionItem({
        kind: "reply",
        title: "Answer Alice, from message 1",
        detail: "Looking now.",
        sourceRef: `${convoId}:1700000000.000100`,
      });
      const { status, body } = await req(`/api/v2/action-items/${id}/accept`, { method: "POST" });
      assert.equal(status, 200, JSON.stringify(body));
      const { messages } = await api(`/api/v2/tasks/${body.task_id}/queue`);
      assert.match(messages[0], /channel `D1`/, "the thread behind the message ref");
    });

    it("a reply whose conversation is gone stays pending with the reason", async () => {
      const id = seedActionItem({ kind: "reply", title: "Ghost", detail: "hi", sourceRef: "999999" });
      const { status, body } = await req(`/api/v2/action-items/${id}/accept`, { method: "POST" });
      assert.equal(status, 400);
      assert.equal(body.error.code, "invalid_request");
      const row = (await api("/api/v2/action-items")).items.find((r) => r.id === id);
      assert.equal(row.status, "pending");
    });

    it("`other` is a tick, and a second accept is a conflict", async () => {
      const id = seedActionItem({ kind: "other", title: "Book the room", sourceRef: "1" });
      const first = await req(`/api/v2/action-items/${id}/accept`, { method: "POST" });
      assert.equal(first.status, 200);
      assert.equal(first.body.status, "accepted");
      assert.equal(first.body.task_id, null);
      const second = await req(`/api/v2/action-items/${id}/accept`, { method: "POST" });
      assert.equal(second.status, 409);
      assert.equal(second.body.error.code, "conflict");
    });
  });

  describe("change kind", () => {
    it("a pending reply re-kinded as a task is accepted as one: a board task, nothing sent to Slack", async () => {
      const convoId = seedSlackConversation();
      const id = seedActionItem({ kind: "reply", title: "File the retry fix", detail: "On it.", sourceRef: String(convoId) });
      const patched = await req(`/api/v2/action-items/${id}`, { method: "PATCH", body: JSON.stringify({ kind: "task" }) });
      assert.equal(patched.status, 200, JSON.stringify(patched.body));
      assert.equal(patched.body.kind, "task");
      assert.equal(patched.body.status, "pending");
      const before = pendingSendIds();
      const { status, body } = await req(`/api/v2/action-items/${id}/accept`, { method: "POST" });
      assert.equal(status, 200, JSON.stringify(body));
      assert.equal(typeof body.task_id, "number");
      assert.deepEqual(sendsAddedSince(before), [], "a task, not a reply: nothing queued");
      assert.equal((await api(`/api/v2/tasks/${body.task_id}`)).title, "File the retry fix");
      // Settled rows are settled: the kind is no longer the user's to change.
      const again = await req(`/api/v2/action-items/${id}`, { method: "PATCH", body: JSON.stringify({ kind: "reply" }) });
      assert.equal(again.status, 409);
    });
  });

  // The same three gestures for an item with no thread behind it: the link
  // goes on the ITEM, and the AI's guess is asked of the item's brief.
  describe("linking an item that has no Slack thread", () => {
    it("`task_id` on the item closes it as accepted, exactly as the thread's link does", async () => {
      const id = seedActionItem({
        kind: "task",
        title: "Build the code-base scanner",
        detail: "Weekly cron that files findings as issues.",
        source: "meet",
        sourceRef: "aya-ubnt-iin-2026-11-03T14-02-43",
      });
      const { status, body } = await req(`/api/v2/action-items/${id}`, {
        method: "PATCH",
        body: JSON.stringify({ task_id: task.id }),
      });
      assert.equal(status, 200, JSON.stringify(body));
      assert.equal(body.status, "accepted");
      assert.equal(body.task_id, task.id);
      assert.equal(typeof body.resolved_at, "number");
      // Settled is settled — the same 409 the kind edit gets.
      const again = await req(`/api/v2/action-items/${id}`, {
        method: "PATCH",
        body: JSON.stringify({ task_id: task.id }),
      });
      assert.equal(again.status, 409);
    });

    it("an empty patch is a 400, not a silent no-op", async () => {
      const id = seedActionItem({ kind: "task", title: "Nothing to change", sourceRef: "3" });
      const { status, body } = await req(`/api/v2/action-items/${id}`, {
        method: "PATCH",
        body: JSON.stringify({}),
      });
      assert.equal(status, 400, JSON.stringify(body));
      assert.equal(body.error.code, "invalid_request");
    });

    /**
     * `link-suggestion` spawns a real one-shot on its happy path — network, a
     * seat, no determinism. What a client depends on, and what IS
     * deterministic, is that it resolves the ITEM first and refuses a missing
     * one before doing any of that: a regression moving the lookup after the
     * agent call would hang the suite rather than 404.
     */
    it("404s a link suggestion for an item that does not exist", async () => {
      const { status, body } = await req("/api/v2/action-items/99999999/link-suggestion", {
        method: "POST",
      });
      assert.equal(status, 404, `expected 404, got ${status}: ${JSON.stringify(body)}`);
      assert.equal(body.error.code, "not_found");
      assert.match(body.error.message, /action item 99999999/);
    });
  });

  describe("the Slack thread's own task buttons", () => {
    it("a pending `task` closes as accepted when its thread is linked to a task", async () => {
      const convoId = seedSlackConversation();
      const id = seedActionItem({
        kind: "task",
        title: "Investigate the failed uploads",
        detail: "Alice asked.",
        sourceRef: `${convoId}:1700000000.000100`,
      });
      // What the Action Items pane's "Link task" and the Slack page's own both
      // do — one route, so the row closes wherever it was clicked.
      const { status } = await req(`/api/v2/slack/conversations/${convoId}`, {
        method: "PATCH",
        body: JSON.stringify({ task_id: task.id }),
      });
      assert.equal(status, 200);
      const row = (await api("/api/v2/action-items")).items.find((r) => r.id === id);
      assert.equal(row.status, "accepted");
      assert.equal(row.task_id, task.id, "the task behind it is the one the thread got");
      assert.equal(typeof row.resolved_at, "number");
    });

    it("`action_item_id` closes that ask alone, and leaves the thread's key on the first task", async () => {
      // One standup message, three asks — what the one-shot actually proposes.
      const convoId = seedSlackConversation();
      const ref = `${convoId}:1700000000.000100`;
      const first = seedActionItem({ kind: "task", title: "Add TTL for S3 Tables", sourceRef: ref });
      const second = seedActionItem({ kind: "task", title: "Add Grafana metrics", sourceRef: ref });
      const other = await seedTask({ title: "The second ask's own task" });

      for (const [item, pick] of [
        [first, task],
        [second, other],
      ]) {
        const { status } = await req(`/api/v2/slack/conversations/${convoId}`, {
          method: "PATCH",
          body: JSON.stringify({ task_id: pick.id, action_item_id: item }),
        });
        assert.equal(status, 200);
      }

      const rows = (await api("/api/v2/action-items")).items;
      assert.equal(rows.find((r) => r.id === first).task_id, task.id);
      assert.equal(
        rows.find((r) => r.id === second).task_id,
        other.id,
        "the second ask kept its own task — the first link must not have swept it"
      );
      const db = open();
      try {
        const convo = db.prepare(`SELECT jira_key FROM slack_activity WHERE id = ?`).get(convoId);
        assert.equal(convo.jira_key, task.jira_key, "the thread points at the FIRST task filed");
      } finally {
        db.close();
      }
    });

    it("leaves a thread's other kinds, and an already-resolved row, alone", async () => {
      const convoId = seedSlackConversation();
      const reply = seedActionItem({ kind: "reply", title: "Answer Bob", sourceRef: `${convoId}` });
      const dismissed = seedActionItem({
        kind: "task",
        title: "Not happening",
        sourceRef: `${convoId}`,
        status: "dismissed",
        resolvedAt: Math.floor(Date.now() / 1000),
      });
      await req(`/api/v2/slack/conversations/${convoId}`, {
        method: "PATCH",
        body: JSON.stringify({ task_id: task.id }),
      });
      const rows = (await api("/api/v2/action-items")).items;
      assert.equal(rows.find((r) => r.id === reply).status, "pending");
      assert.equal(rows.find((r) => r.id === dismissed).status, "dismissed");
    });
  });

  describe("done", () => {
    it("stamps a pending row without doing anything, conflicts on a resolved one, 404s on none", async () => {
      const id = seedActionItem({ kind: "task", title: "Handled it myself", sourceRef: "3" });
      const first = await req(`/api/v2/action-items/${id}/done`, { method: "POST" });
      assert.equal(first.status, 200);
      assert.equal(first.body.status, "done");
      assert.equal(first.body.task_id, null, "done spawns nothing");
      const second = await req(`/api/v2/action-items/${id}/done`, { method: "POST" });
      assert.equal(second.status, 409);
      const missing = await req(`/api/v2/action-items/999999/done`, { method: "POST" });
      assert.equal(missing.status, 404);
    });
  });

  describe("dismiss", () => {
    it("resolves a pending row, conflicts on a resolved one, 404s on none", async () => {
      const id = seedActionItem({ kind: "task", title: "Not this", sourceRef: "2" });
      const first = await req(`/api/v2/action-items/${id}/dismiss`, { method: "POST" });
      assert.equal(first.status, 200);
      assert.equal(first.body.status, "dismissed");
      const second = await req(`/api/v2/action-items/${id}/dismiss`, { method: "POST" });
      assert.equal(second.status, 409);
      const missing = await req(`/api/v2/action-items/999999/dismiss`, { method: "POST" });
      assert.equal(missing.status, 404);
    });

    it("undismiss puts a dismissed row back to pending and nothing else", async () => {
      const id = seedActionItem({ kind: "task", title: "Wrong click", sourceRef: "3" });
      const early = await req(`/api/v2/action-items/${id}/undismiss`, { method: "POST" });
      assert.equal(early.status, 409, "a pending row is not dismissed");
      await req(`/api/v2/action-items/${id}/dismiss`, { method: "POST" });
      const back = await req(`/api/v2/action-items/${id}/undismiss`, { method: "POST" });
      assert.equal(back.status, 200);
      assert.equal(back.body.status, "pending");
      assert.equal(back.body.resolved_at, null);
      const missing = await req(`/api/v2/action-items/999999/undismiss`, { method: "POST" });
      assert.equal(missing.status, 404);
    });

    it("undone puts a done row back to pending, and only a done one", async () => {
      const id = seedActionItem({ kind: "task", title: "Not done after all", sourceRef: "4" });
      const early = await req(`/api/v2/action-items/${id}/undone`, { method: "POST" });
      assert.equal(early.status, 409, "a pending row is not done");
      await req(`/api/v2/action-items/${id}/done`, { method: "POST" });
      const back = await req(`/api/v2/action-items/${id}/undone`, { method: "POST" });
      assert.equal(back.status, 200);
      assert.equal(back.body.status, "pending");
      assert.equal(back.body.resolved_at, null);
      // Each undo is its own stamp's: a dismissed row is not undone.
      await req(`/api/v2/action-items/${id}/dismiss`, { method: "POST" });
      const crossed = await req(`/api/v2/action-items/${id}/undone`, { method: "POST" });
      assert.equal(crossed.status, 409);
      const missing = await req(`/api/v2/action-items/999999/undone`, { method: "POST" });
      assert.equal(missing.status, 404);
    });
  });

  // `priority.auto_resolve` is the table that says which kinds never get asked
  // about. `dismiss` is the verb exercised here for the same reason the accept
  // tests are repo-less: `accept` on a `review_pr` spawns the reviewer.
  describe("auto-resolve", () => {
    async function setAutoResolve(table) {
      const current = await api("/api/v2/settings");
      const res = await req("/api/v2/settings", {
        method: "PATCH",
        body: JSON.stringify({ priority: { ...current.priority, auto_resolve: table } }),
      });
      assert.equal(res.status, 200, JSON.stringify(res.body));
    }

    after(() => setAutoResolve({}));

    it("resolves a listed kind at proposal time and leaves the others pending", async () => {
      await setAutoResolve({ review_pr: "dismiss" });
      const { status, body } = await req(`/api/v2/action-items?run=${run.runId}`, {
        method: "POST",
        body: JSON.stringify({
          items: [
            { kind: "review_pr", title: "Auto PR", pr_url: "https://github.com/acme/app/pull/555" },
            { kind: "task", title: "Auto task" },
          ],
        }),
      });
      assert.equal(status, 200, JSON.stringify(body));
      assert.equal(body.items.length, 2);
      // The row comes back already stamped — it never sat on the list.
      assert.equal(body.items[0].kind, "review_pr");
      assert.equal(body.items[0].status, "dismissed");
      assert.equal(typeof body.items[0].resolved_at, "number");
      // A kind the table does not name is untouched by the same call.
      assert.equal(body.items[1].status, "pending");
    });

    it("an empty table asks about everything, which is how it ships", async () => {
      await setAutoResolve({});
      const { status, body } = await req(`/api/v2/action-items?run=${run.runId}`, {
        method: "POST",
        body: JSON.stringify({
          items: [
            { kind: "review_pr", title: "Asked PR", pr_url: "https://github.com/acme/app/pull/556" },
          ],
        }),
      });
      assert.equal(status, 200, JSON.stringify(body));
      assert.equal(body.items[0].status, "pending");
    });
  });
});
