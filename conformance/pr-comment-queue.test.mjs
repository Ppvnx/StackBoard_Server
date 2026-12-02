/**
 * The PR review comment queue (lib/pr_comment_queue) + its v2 routes (the
 * queue_pr_comment enqueue hook, the queue listing, approve/cancel).
 *
 * Mirrors test/api-v2/slack.test.mjs: seed pending rows straight into the
 * throwaway host DB, then drive the HTTP surface. The one path deliberately NOT
 * exercised is approve-that-posts — it shells `gh pr comment`, which would dial
 * out to GitHub; the tests below reach `approve` only on an already-resolved row,
 * where the 409 guard fires before any gh call.
 *
 * The property that matters most is the ASSOCIATION: a queue_pr_comment call
 * lands on the PR its task was spawned to review (its task_tracking_pr) and can't
 * be redirected; a task tracking no PR must NAME one, which is then tracked. The
 * other half of "every agent comment is reviewable" is the PreToolUse deny of
 * the direct `gh` paths, pinned at the bottom.
 */
import assert from "node:assert/strict";
import { after, before, describe, it } from "node:test";
import Database from "better-sqlite3";
import fs, { readFileSync } from "node:fs";
import os from "node:os";
import path from "node:path";
import { execFileSync } from "node:child_process";
import { BASE_URL, DB_PATH, startHost, stopHost } from "./helpers/host.mjs";
import { seedRepo, seedTask } from "./helpers/seed.mjs";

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

/** A pending pr_comment row. `fire_at` an hour out so the per-minute sweep can't
 *  reach it mid-test and post/change it under an assertion. */
function seedComment({
  taskId = null,
  prUrl = "https://github.com/acme/app/pull/1",
  body = "note",
  path = null,
  line = null,
  side = null,
} = {}) {
  const db = open();
  try {
    const now = Math.floor(Date.now() / 1000);
    return Number(
      db
        .prepare(
          `INSERT INTO pr_comment
             (task_id, task_key, pr_url, body, path, line, side, status, fire_at, created_at)
           VALUES (?, NULL, ?, ?, ?, ?, ?, 'pending', ?, ?)`
        )
        .run(taskId, prUrl, body, path, line, side, now + 3600, now).lastInsertRowid
    );
  } finally {
    db.close();
  }
}

const commentRow = (id) => {
  const db = open();
  try {
    return db.prepare(`SELECT * FROM pr_comment WHERE id = ?`).get(id) ?? null;
  } finally {
    db.close();
  }
};

/** A bare agent_run so the MCP hook can resolve a task by `?run=<id>` without a
 *  real PTY. Only task_id is required; the rest default. */
function seedRun(taskId, role = null) {
  const db = open();
  try {
    return Number(
      db.prepare(`INSERT INTO agent_run (task_id, role) VALUES (?, ?)`).run(taskId, role)
        .lastInsertRowid
    );
  } finally {
    db.close();
  }
}

/** The PRs a task OWNS (task_pr). Read from the DB because
 *  `/api/v2/tasks/<id>/prs` exposes only POST/DELETE — there is no GET to ask. */
function ownedPrUrls(taskId) {
  const db = open();
  try {
    return db
      .prepare(`SELECT url FROM task_pr WHERE task_id = ? ORDER BY id`)
      .all(taskId)
      .map((r) => r.url);
  } finally {
    db.close();
  }
}

/** Track a PR against a task the way the spawn route (POST /api/v2/prs/review)
 *  does — a task_tracking_pr row, which is what queue_pr_comment targets. */
function setReviewPrUrl(taskId, url) {
  const db = open();
  try {
    db.prepare(`INSERT OR IGNORE INTO task_tracking_pr (task_id, url) VALUES (?, ?)`).run(
      taskId,
      url
    );
  } finally {
    db.close();
  }
}

describe("PR comment review queue", () => {
  let host;
  before(async () => {
    host = await startHost();
    // lib/db.ts opens SQLite and runs its migrations LAZILY, on the first
    // getDb() — and the readiness probe (`/api/version`) never touches the DB. So
    // ask the host for the queue once before seeding: that request is what creates
    // the pr_comment table this file then writes into.
    assert.equal((await req("/api/v2/pr-comments/queue")).status, 200);
  });
  after(async () => {
    await stopHost(host);
  });

  describe("GET /api/v2/pr-comments/queue", () => {
    it("lists pending rows with epoch-ms fire_at", async () => {
      const id = seedComment({
        prUrl: "https://github.com/acme/app/pull/7",
        body: "top-level note",
      });
      const { status, body } = await req("/api/v2/pr-comments/queue");
      assert.equal(status, 200);
      const item = body.items.find((i) => i.id === id);
      assert.ok(item, "the seeded row shows in the queue");
      assert.equal(item.status, "pending");
      assert.equal(item.pr_url, "https://github.com/acme/app/pull/7");
      assert.equal(item.body, "top-level note");
      assert.equal(item.path, null);
      assert.equal(item.fire_at, commentRow(id).fire_at * 1000, "fire_at is epoch ms");
      await req(`/api/v2/pr-comments/queue/${id}/cancel`, { method: "POST" });
    });

    it("carries inline anchor fields", async () => {
      const id = seedComment({ body: "inline", path: "lib/x.ts", line: 12, side: "RIGHT" });
      const { body } = await req("/api/v2/pr-comments/queue");
      const item = body.items.find((i) => i.id === id);
      assert.equal(item.path, "lib/x.ts");
      assert.equal(item.line, 12);
      assert.equal(item.side, "RIGHT");
      await req(`/api/v2/pr-comments/queue/${id}/cancel`, { method: "POST" });
    });
  });

  describe("GET /api/v2/pr-comments/sent", () => {
    it("lists resolved rows newest first, and never a pending one", async () => {
      const pending = seedComment({ body: "still waiting" });
      const resolved = seedComment({ body: "dropped" });
      assert.equal(
        (await req(`/api/v2/pr-comments/queue/${resolved}/cancel`, { method: "POST" })).status,
        200
      );

      const { status, body } = await req("/api/v2/pr-comments/sent");
      assert.equal(status, 200);
      const ids = body.items.map((i) => i.id);
      assert.ok(ids.includes(resolved), "the cancelled row is in the log");
      assert.ok(!ids.includes(pending), "a row still in the queue is not");
      assert.equal(body.items.find((i) => i.id === resolved).status, "cancelled");
      assert.deepEqual(ids, [...ids].sort((a, b) => b - a), "newest first");

      await req(`/api/v2/pr-comments/queue/${pending}/cancel`, { method: "POST" });
    });
  });

  describe("POST /api/v2/pr-comments/queue/{id}/{cancel,approve}", () => {
    it("cancels a pending row; a resolved row is a conflict, not a no-op", async () => {
      const id = seedComment();
      const first = await req(`/api/v2/pr-comments/queue/${id}/cancel`, { method: "POST" });
      assert.equal(first.status, 200);
      assert.equal(first.body.status, "cancelled");
      assert.equal(commentRow(id).status, "cancelled");

      const { body: queue } = await req("/api/v2/pr-comments/queue");
      assert.ok(!queue.items.some((i) => i.id === id), "a cancelled row leaves the queue");

      // A second cancel — and an approve — on a resolved row are 409s. The
      // approve 409s BEFORE it would ever shell gh.
      const again = await req(`/api/v2/pr-comments/queue/${id}/cancel`, { method: "POST" });
      assert.equal(again.status, 409);
      const approve = await req(`/api/v2/pr-comments/queue/${id}/approve`, { method: "POST" });
      assert.equal(approve.status, 409);
    });

    it("a failed row is still the user's to dismiss (and to retry)", async () => {
      // GitHub refused this one — the row keeps its buttons, as the Jira queue's
      // does, so the pane's ✗ has something to do. Both used to 409: a failed
      // row was stuck on the list with two dead buttons.
      const id = seedComment();
      const db = open();
      try {
        db.prepare(`UPDATE pr_comment SET status = 'failed', error = ? WHERE id = ?`).run(
          "gh: Validation Failed (HTTP 422)",
          id
        );
      } finally {
        db.close();
      }
      const { status, body } = await req(`/api/v2/pr-comments/queue/${id}/cancel`, {
        method: "POST",
      });
      assert.equal(status, 200);
      assert.equal(body.status, "cancelled");
      assert.equal(commentRow(id).status, "cancelled");
    });

    it("404s an unknown id", async () => {
      const { status } = await req("/api/v2/pr-comments/queue/99999999/cancel", {
        method: "POST",
      });
      assert.equal(status, 404);
    });
  });

  describe("pr(action: \"reply\") — answering a thread instead of opening one", () => {
    it("refuses a reply that names no thread, and says where the ids come from", async () => {
      // The whole point of the verb: an inline comment on a line somebody has
      // already commented on opens a SECOND thread beside theirs. A reply has
      // to name the thread it answers, and the refusal is reached before any
      // GitHub call — which is why this one is testable offline.
      const task = await seedTask({ title: "pr act reply" });
      const runId = seedRun(task.id);
      const res = await req(`/api/v2/prs/act?run=${runId}`, {
        method: "POST",
        body: JSON.stringify({
          action: "reply",
          url: "https://github.com/acme/app/pull/70",
          body: "fixed in the latest push",
        }),
      });
      assert.equal(res.status, 400);
      assert.match(res.body.error.message, /reply needs/);
      assert.match(res.body.error.message, /threads/);
    });
  });

  // The grouped decision: a PR's queued rows are ONE review (the description
  // the agent rewrote, the threads it answered, the verdict, the merge), so
  // they are approved or refused together — `outboundGroupKey` keys a PR row on
  // its url, and these are the routes that key addresses.
  describe("POST /api/v2/pr-comments/queue/{approve,cancel} — the whole PR", () => {
    it("cancels every row queued on one PR, and leaves another PR's alone", async () => {
      const pr = "https://github.com/acme/app/pull/90";
      const other = "https://github.com/acme/app/pull/91";
      const first = seedComment({ prUrl: pr, body: "the rewritten description" });
      const second = seedComment({ prUrl: pr, body: "answering the thread" });
      const elsewhere = seedComment({ prUrl: other, body: "another PR entirely" });

      const { status, body } = await req("/api/v2/pr-comments/queue/cancel", {
        method: "POST",
        body: JSON.stringify({ pr_url: pr }),
      });
      assert.equal(status, 200);
      assert.equal(body.cancelled, 2);
      assert.deepEqual(body.items, [], "the PR's queue is empty afterwards");
      assert.equal(commentRow(first).status, "cancelled");
      assert.equal(commentRow(second).status, "cancelled");
      assert.equal(
        commentRow(elsewhere).status,
        "pending",
        "one PR's no is never another's — the key is the url, not the task"
      );
      await req(`/api/v2/pr-comments/queue/${elsewhere}/cancel`, { method: "POST" });
    });

    it("approves nothing on a PR with nothing queued", async () => {
      // The one approve path reachable offline: no pending row means no gh call
      // at all, and no re-poll either.
      const { status, body } = await req("/api/v2/pr-comments/queue/approve", {
        method: "POST",
        body: JSON.stringify({ pr_url: "https://github.com/acme/app/pull/999" }),
      });
      assert.equal(status, 200);
      assert.deepEqual(
        { applied: body.applied, failed: body.failed, items: body.items.length },
        { applied: 0, failed: 0, items: 0 }
      );
    });
  });

  describe("POST /api/v2/prs/act (the `pr` MCP tool)", () => {
    it("track attaches a PR the task did not make, without acting on it", async () => {
      const task = await seedTask({ title: "pr act track" });
      const runId = seedRun(task.id);
      const res = await req(`/api/v2/prs/act?run=${runId}`, {
        method: "POST",
        body: JSON.stringify({ action: "track", url: "https://github.com/acme/app/pull/60/files" }),
      });
      assert.equal(res.status, 200);
      assert.equal(res.body.mode, "done");
      // canonicalised on the way in — one spelling, or the same PR lands twice
      assert.equal(res.body.url, "https://github.com/acme/app/pull/60");
      const { body: tracked } = await req(`/api/v2/tasks/${task.id}/tracking-prs`);
      assert.deepEqual(tracked.items.map((p) => p.url), ["https://github.com/acme/app/pull/60"]);
      assert.deepEqual(ownedPrUrls(task.id), [], "tracking must never own");
    });

    it("a comment queues behind the review buffer AND attaches the PR first", async () => {
      const task = await seedTask({ title: "pr act comment" });
      const runId = seedRun(task.id);
      const res = await req(`/api/v2/prs/act?run=${runId}`, {
        method: "POST",
        body: JSON.stringify({
          action: "comment",
          url: "https://github.com/acme/app/pull/61",
          body: "critical: this breaks callers",
        }),
      });
      assert.equal(res.status, 200);
      assert.equal(res.body.mode, "queued");
      assert.ok(res.body.id > 0);
      // Attached even though the comment has NOT reached GitHub — the record of
      // what this session reached for is honest either way.
      const { body: tracked } = await req(`/api/v2/tasks/${task.id}/tracking-prs`);
      assert.deepEqual(tracked.items.map((p) => p.url), ["https://github.com/acme/app/pull/61"]);
    });

    it("refuses an owning action from a read-only pr_review, by role not by argument", async () => {
      const task = await seedTask({ title: "pr act ro" });
      const runId = seedRun(task.id, "pr_review");
      setReviewPrUrl(task.id, "https://github.com/acme/app/pull/62");
      for (const action of ["merge", "close", "create", "ready", "reopen", "request_changes"]) {
        const res = await req(`/api/v2/prs/act?run=${runId}`, {
          method: "POST",
          body: JSON.stringify({ action, title: "t", body: "b" }),
        });
        assert.equal(res.status, 400, action);
        assert.match(res.body.error.message, /read-only PR reviewer|does not open one/);
      }
      // ...and the PR it reviews never becomes one it OWNS.
      assert.deepEqual(ownedPrUrls(task.id), []);
    });

    it("rejects an unknown action and a create with nothing to create from", async () => {
      const task = await seedTask({ title: "pr act shape" });
      const runId = seedRun(task.id);
      const bogus = await req(`/api/v2/prs/act?run=${runId}`, {
        method: "POST",
        body: JSON.stringify({ action: "rebase" }),
      });
      assert.equal(bogus.status, 400);

      // `create` runs `gh` for real, so the offline assertion is the shape gate
      // in front of it: no title ⇒ refused before anything is spawned.
      const untitled = await req(`/api/v2/prs/act?run=${runId}`, {
        method: "POST",
        body: JSON.stringify({ action: "create", body: "no title", cwd: "/tmp" }),
      });
      assert.equal(untitled.status, 400);
      assert.match(untitled.body.error.message, /title/);
    });

    it("create opens the PR in the repo `repo` names, not only the agent's cwd", async () => {
      // A task spans N repos and the agent's cwd is only the PRIMARY worktree
      // (the MCP server's cwd never moves) — ABC-1358 got nine "No commits
      // between master and <a branch of infra>" refusals because every create
      // ran in widgets. A second repo beside the checkout stands in for infra.
      const other = fs.mkdtempSync(path.join(os.tmpdir(), `sb-pr-act-${process.pid}-`));
      const env = {
        ...process.env,
        GIT_AUTHOR_NAME: "t", GIT_AUTHOR_EMAIL: "t@t", GIT_COMMITTER_NAME: "t", GIT_COMMITTER_EMAIL: "t@t",
      };
      execFileSync("git", ["-C", other, "init", "-q", "-b", "main"], { env });
      execFileSync("git", ["-C", other, "commit", "-q", "--allow-empty", "-m", "init"], { env });
      const primary = await seedRepo();
      const second = await seedRepo(other);
      const task = await seedTask({ title: "pr act repo", repoIds: [primary.id, second.id] });
      const runId = seedRun(task.id);

      // A repo the task has no workspace for is refused, naming the ones it has.
      const unknown = await req(`/api/v2/prs/act?run=${runId}`, {
        method: "POST",
        body: JSON.stringify({ action: "create", title: "t", repo: "nope", cwd: primary.path }),
      });
      assert.equal(unknown.status, 400);
      assert.match(unknown.body.error.message, /isn't one of this task's repos/);
      assert.ok(unknown.body.error.message.includes(path.basename(other)), unknown.body.error.message);

      // A known name gets past the repo gate — the next refusal is the title's,
      // which is how the resolution is pinned without spawning `gh`.
      const known = await req(`/api/v2/prs/act?run=${runId}`, {
        method: "POST",
        body: JSON.stringify({ action: "create", body: "b", repo: path.basename(other), cwd: primary.path }),
      });
      assert.equal(known.status, 400);
      assert.match(known.body.error.message, /title/);
      fs.rmSync(other, { recursive: true, force: true });
    });

    it("a task with no PR is told to name one, and can't be redirected off its review", async () => {
      const task = await seedTask({ title: "pr act target" });
      const runId = seedRun(task.id);
      const none = await req(`/api/v2/prs/act?run=${runId}`, {
        method: "POST",
        body: JSON.stringify({ action: "comment", body: "hi" }),
      });
      assert.equal(none.status, 400);
      assert.match(none.body.error.message, /tracks no PR/);

      setReviewPrUrl(task.id, "https://github.com/acme/app/pull/63");
      const elsewhere = await req(`/api/v2/prs/act?run=${runId}`, {
        method: "POST",
        body: JSON.stringify({
          action: "comment",
          body: "hi",
          url: "https://github.com/acme/other/pull/9",
        }),
      });
      assert.equal(elsewhere.status, 400);
      assert.match(elsewhere.body.error.message, /can't target another PR/);
    });
  });

  describe("POST /api/v2/pr-comments/enqueue (queue_pr_comment hook)", () => {
    it("a task tracking no PR must name one, which it then tracks; a reviewer can't redirect", async () => {
      const task = await seedTask({ title: "review gate" });
      const runId = seedRun(task.id);

      // Empty body → 400.
      const empty = await req(`/api/v2/pr-comments/enqueue?run=${runId}`, {
        method: "POST",
        body: JSON.stringify({ body: "  " }),
      });
      assert.equal(empty.status, 400);

      // A task tracking no PR and naming none can't queue anything.
      const ungated = await req(`/api/v2/pr-comments/enqueue?run=${runId}`, {
        method: "POST",
        body: JSON.stringify({ body: "looks good" }),
      });
      assert.equal(ungated.status, 400);
      assert.match(ungated.body.error.message, /tracks no PR — pass pr_url/);

      // Naming a non-PR url is rejected too.
      const junk = await req(`/api/v2/pr-comments/enqueue?run=${runId}`, {
        method: "POST",
        body: JSON.stringify({ body: "x", pr_url: "https://github.com/acme/app/issues/9" }),
      });
      assert.equal(junk.status, 400);
      assert.match(junk.body.error.message, /isn't a GitHub PR url/);

      // Naming a PR queues it AND tracks that PR against the task (canonicalised).
      const named = await req(`/api/v2/pr-comments/enqueue?run=${runId}`, {
        method: "POST",
        body: JSON.stringify({ body: "nit here", path: "a.ts", line: 5, pr_url: "https://github.com/acme/app/pull/42/files" }),
      });
      assert.equal(named.status, 200);
      assert.equal(named.body.queued, true);
      const { body: tracking } = await req(`/api/v2/tasks/${task.id}/tracking-prs`);
      assert.deepEqual(
        tracking.items.map((p) => p.url),
        ["https://github.com/acme/app/pull/42"]
      );

      // Now that the task tracks a PR, omitting pr_url targets it — the spawned
      // reviewer's path — and naming ANOTHER PR is refused.
      const ok = await req(`/api/v2/pr-comments/enqueue?run=${runId}`, {
        method: "POST",
        body: JSON.stringify({ body: "second", path: "a.ts", line: 6 }),
      });
      assert.equal(ok.status, 200);
      const redirect = await req(`/api/v2/pr-comments/enqueue?run=${runId}`, {
        method: "POST",
        body: JSON.stringify({ body: "elsewhere", pr_url: "https://github.com/acme/app/pull/43" }),
      });
      assert.equal(redirect.status, 400);
      assert.match(redirect.body.error.message, /can't target another PR/);

      const { body: queue } = await req("/api/v2/pr-comments/queue");
      const mine = queue.items.filter((i) => i.task_id === task.id);
      assert.equal(mine.length, 2);
      for (const row of mine) assert.equal(row.pr_url, "https://github.com/acme/app/pull/42");
      const first = mine.find((i) => i.body === "nit here");
      assert.equal(first.path, "a.ts");
      assert.equal(first.line, 5);
      assert.equal(first.side, "RIGHT");
      for (const row of mine) {
        await req(`/api/v2/pr-comments/queue/${row.id}/cancel`, { method: "POST" });
      }
    });

    it("approve is top-level only and rides the row (legacy flag included)", async () => {
      const task = await seedTask({ title: "approve gate" });
      const runId = seedRun(task.id);
      setReviewPrUrl(task.id, "https://github.com/acme/app/pull/44");
      const inline = await req(`/api/v2/pr-comments/enqueue?run=${runId}`, {
        method: "POST",
        body: JSON.stringify({ body: "x", path: "a.ts", line: 1, action: "approve" }),
      });
      assert.equal(inline.status, 400);
      assert.match(inline.body.error.message, /omit path\/line/);
      // `approve: true` is the pre-`action` spelling and still means the same
      // thing — a session mid-review on the older tool keeps its verdict.
      const ok = await req(`/api/v2/pr-comments/enqueue?run=${runId}`, {
        method: "POST",
        body: JSON.stringify({ body: "nit: fine as is, approving", approve: true }),
      });
      assert.equal(ok.status, 200);
      const { body: queue } = await req("/api/v2/pr-comments/queue");
      const row = queue.items.find((i) => i.task_id === task.id);
      assert.equal(row.action, "approve");
      assert.equal(row.path, null);
      await req(`/api/v2/pr-comments/queue/${row.id}/cancel`, { method: "POST" });
    });

    it("an ordinary agent may queue every action; the read-only reviewer may not", async () => {
      // Anything a human can do to a PR can be QUEUED — the queue is the review.
      const task = await seedTask({ title: "every action" });
      const runId = seedRun(task.id, "worker");
      setReviewPrUrl(task.id, "https://github.com/acme/app/pull/45");
      for (const action of ["comment", "approve", "request_changes", "close", "merge"]) {
        const res = await req(`/api/v2/pr-comments/enqueue?run=${runId}`, {
          method: "POST",
          body: JSON.stringify({ body: `doing ${action}`, action }),
        });
        assert.equal(res.status, 200, action);
      }
      const { body: queue } = await req("/api/v2/pr-comments/queue");
      const mine = queue.items.filter((i) => i.task_id === task.id);
      assert.deepEqual(
        mine.map((r) => r.action).sort(),
        ["approve", "close", "comment", "merge", "request_changes"]
      );

      // …but the read-only reviewer is held to comment + approve, and the
      // refusal names what it MAY do rather than failing silently.
      const ro = await seedTask({ title: "read-only reviewer" });
      const roRun = seedRun(ro.id, "pr_review");
      setReviewPrUrl(ro.id, "https://github.com/acme/app/pull/46");
      for (const action of ["request_changes", "close", "merge"]) {
        const res = await req(`/api/v2/pr-comments/enqueue?run=${roRun}`, {
          method: "POST",
          body: JSON.stringify({ body: `doing ${action}`, action }),
        });
        assert.equal(res.status, 400, action);
        assert.match(res.body.error.message, /only "comment", "reply" and "approve"/);
      }
      for (const action of ["comment", "approve"]) {
        const res = await req(`/api/v2/pr-comments/enqueue?run=${roRun}`, {
          method: "POST",
          body: JSON.stringify({ body: `doing ${action}`, action }),
        });
        assert.equal(res.status, 200, action);
      }
      // request_changes without a body says so rather than posting an empty one.
      const empty = await req(`/api/v2/pr-comments/enqueue?run=${runId}`, {
        method: "POST",
        body: JSON.stringify({ body: "   ", action: "request_changes" }),
      });
      assert.equal(empty.status, 400);

      const { body: after } = await req("/api/v2/pr-comments/queue");
      for (const row of after.items.filter((i) => i.task_id === task.id || i.task_id === ro.id)) {
        await req(`/api/v2/pr-comments/queue/${row.id}/cancel`, { method: "POST" });
      }
    });

    it("rejects a partial inline anchor (path without line)", async () => {
      const task = await seedTask({ title: "partial anchor" });
      const runId = seedRun(task.id);
      setReviewPrUrl(task.id, "https://github.com/acme/app/pull/43");
      const res = await req(`/api/v2/pr-comments/enqueue?run=${runId}`, {
        method: "POST",
        body: JSON.stringify({ body: "x", path: "a.ts" }),
      });
      assert.equal(res.status, 400);
      assert.match(res.body.error.message, /both path and line/);
    });
  });

  describe("PreToolUse denies direct PR commenting and Slack posting", () => {
    const hook = (runId, command) =>
      req(`/api/agent-hooks/PreToolUse?run=${runId}`, {
        method: "POST",
        body: JSON.stringify({ tool_name: "Bash", tool_input: { command } }),
      });

    it("blocks gh pr comment / review and gh api writes, naming the tool; reads pass", async () => {
      const task = await seedTask({ title: "deny gate" });
      const runId = seedRun(task.id);
      for (const cmd of [
        "gh pr comment 18005 --body 'looks fine'",
        "cd /tmp/wt\ngh pr review 7 --approve",
        "gh issue comment 7 --body hi",
        "gh pr close 7 --comment 'superseded'",
        "gh api repos/acme/app/pulls/7/comments -f body=x -f path=a.ts",
        "gh api -X PATCH repos/acme/app/pulls/comments/4049175723 -f body=edited",
        "gh api --method POST repos/acme/app/issues/7/comments --input body.json",
        // The curl fallback an agent reaches for when `gh` can't resolve
        // github.com (ABC-1445). Same endpoint, same floor.
        'curl -s --resolve api.github.com:443:140.82.114.5 -H "Authorization: Bearer $(gh auth token)"' +
          " -X POST https://api.github.com/repos/acme/app/pulls/7/reviews -d @review.json",
        "curl https://api.github.com/repos/acme/app/issues/7/comments --data '{\"body\":\"hi\"}'",
        // The merge that walked past the review buffer (task #318, PR #255).
        "export GH_TOKEN=$(gh auth token --user someone 2>/dev/null); gh pr merge 7 --repo acme/app --squash",
      ]) {
        const { status, body } = await hook(runId, cmd);
        assert.equal(status, 200, cmd);
        assert.equal(body.hookSpecificOutput?.permissionDecision, "deny", cmd);
        // Claude Code rejects any top-level `decision` but approve|block and then
        // drops the WHOLE reply — the deny above never lands and the command runs.
        assert.equal(body.decision, undefined, cmd);
        // The deny names the `pr` tool now — one door for every action, and the
        // reason says WHICH action it caught (lib/pr_actions prBashDenyReason).
        assert.match(body.hookSpecificOutput.permissionDecisionReason, /`pr` MCP tool/);
        assert.match(body.hookSpecificOutput.permissionDecisionReason, /pr\(action: "/);
      }
      for (const cmd of [
        "curl -s -X POST https://slack.com/api/chat.postMessage -H 'Authorization: Bearer $TOK' -d channel=C1 -d text=hi",
        "curl -X POST -H 'Content-type: application/json' --data '{\"text\":\"hi\"}' https://hooks.slack.com/services/T0/B0/xyz",
      ]) {
        const { body } = await hook(runId, cmd);
        assert.equal(body.hookSpecificOutput?.permissionDecision, "deny", cmd);
        assert.match(body.hookSpecificOutput.permissionDecisionReason, /slack_post/);
      }
      for (const cmd of [
        "curl -s -X POST -H \"Authorization: Bearer $TOK\" https://gmail.googleapis.com/gmail/v1/users/me/messages/send -d @mail.json",
      ]) {
        const { body } = await hook(runId, cmd);
        assert.equal(body.hookSpecificOutput?.permissionDecision, "deny", cmd);
        assert.match(body.hookSpecificOutput.permissionDecisionReason, /email_post/);
      }
      for (const cmd of [
        "gh api repos/acme/app/pulls/7/comments --jq '.[] | .body'",
        "curl -s -H \"Authorization: Bearer $TOK\" https://api.github.com/repos/acme/app/pulls/7/comments",
        "gh pr view 7 --comments",
        "gh pr diff 7",
        "curl -s https://slack.com/api/conversations.history?channel=C1",
        // Reading mail is not sending it.
        "curl -s -H \"Authorization: Bearer $TOK\" https://gmail.googleapis.com/gmail/v1/users/me/threads",
      ]) {
        const { body } = await hook(runId, cmd);
        assert.equal(body.hookSpecificOutput, undefined, cmd);
      }
    });

    it("the guard route answers the same for a session with no task (Manager / aux / chat)", async () => {
      const guard = (command) =>
        req("/api/agent-hooks/PreToolUse?guard=1", {
          method: "POST",
          body: JSON.stringify({ tool_name: "Bash", tool_input: { command } }),
        });
      const denied = await guard("gh pr comment 5 --body 'ship it'");
      assert.equal(denied.body.hookSpecificOutput?.permissionDecision, "deny");
      const slack = await guard("curl https://slack.com/api/chat.postMessage -d text=x");
      assert.equal(slack.body.hookSpecificOutput?.permissionDecision, "deny");
      const allowed = await guard("gh pr view 5");
      assert.deepEqual(allowed.body, { ok: true });
      // Not a Bash call at all → nothing to judge.
      const other = await req("/api/agent-hooks/PreToolUse?guard=1", {
        method: "POST",
        body: JSON.stringify({ tool_name: "Read", tool_input: { file_path: "x" } }),
      });
      assert.deepEqual(other.body, { ok: true });
      // A Jira MCP write is the same door as curl (#4820); a read is not.
      const mcp = (tool_name) =>
        req("/api/agent-hooks/PreToolUse?guard=1", {
          method: "POST",
          body: JSON.stringify({ tool_name, tool_input: { cloudId: "x", issueIdOrKey: "ABC-1" } }),
        });
      const write = await mcp("mcp__claude_ai_Atlassian_MCP__editJiraIssue");
      assert.equal(write.body.hookSpecificOutput?.permissionDecision, "deny");
      assert.match(write.body.hookSpecificOutput?.permissionDecisionReason ?? "", /jira_propose/);
      assert.deepEqual((await mcp("mcp__claude_ai_Atlassian_MCP__getJiraIssue")).body, { ok: true });
    });

    it("every session kind's hook file forwards the deny to Claude Code and nothing else", () => {
      // `{ok:true}` would be parsed as hook output on every Bash call; only the
      // deny JSON may reach stdout. Task sessions are judged inside the
      // PreToolUse report; Manager, aux and chat sessions carry the guard route.
      const bashHook = (file) => {
        const hooks = JSON.parse(readFileSync(new URL(`../hooks/${file}`, import.meta.url), "utf8")).hooks;
        return hooks.PreToolUse.find((g) => g.matcher === "Bash").hooks[0].command;
      };
      // …and their MCP calls too, for the Jira MCP deny (task sessions already
      // forward `mcp__.*` to the report).
      const mcpHook = (file) => {
        const hooks = JSON.parse(readFileSync(new URL(`../hooks/${file}`, import.meta.url), "utf8")).hooks;
        return hooks.PreToolUse.find((g) => g.matcher === "mcp__.*")?.hooks[0].command ?? "";
      };
      assert.match(bashHook("settings.json"), /agent-hooks\/PreToolUse/);
      assert.match(bashHook("settings.json"), /\| grep -F hookSpecificOutput \|\| true$/);
      for (const file of ["manager-settings.json", "aux-settings.json", "chat-settings.json"]) {
        assert.match(bashHook(file), /agent-hooks\/PreToolUse\?guard=1/, file);
        assert.equal(mcpHook(file), bashHook(file), file);
        assert.match(bashHook(file), /\| grep -F hookSpecificOutput \|\| true$/, file);
      }
    });
  });

  describe("POST /api/v2/prs/track (track_pr hook)", () => {
    it("tracks a PR against the calling run's task, canonicalised and idempotent", async () => {
      const task = await seedTask({ title: "track_pr" });
      const runId = seedRun(task.id);
      const res = await req(`/api/v2/prs/track?run=${runId}`, {
        method: "POST",
        body: JSON.stringify({ url: "https://github.com/acme/app/pull/99/files#diff-1" }),
      });
      assert.equal(res.status, 200, JSON.stringify(res.body));
      assert.deepEqual(res.body, {
        tracked: true,
        task_id: task.id,
        url: "https://github.com/acme/app/pull/99",
      });
      await req(`/api/v2/prs/track?run=${runId}`, {
        method: "POST",
        body: JSON.stringify({ url: "https://github.com/acme/app/pull/99" }),
      });
      const { body: tracking } = await req(`/api/v2/tasks/${task.id}/tracking-prs`);
      assert.deepEqual(
        tracking.items.map((p) => p.url),
        ["https://github.com/acme/app/pull/99"],
        "idempotent per (task, url)"
      );
      // Tracked, never owned — the poller must not drive this task's column.
      assert.equal(tracking.items[0].is_tracking, true);
    });

    it("400s a non-PR url and an unresolvable caller", async () => {
      const task = await seedTask({ title: "track_pr guards" });
      const runId = seedRun(task.id);
      const junk = await req(`/api/v2/prs/track?run=${runId}`, {
        method: "POST",
        body: JSON.stringify({ url: "https://github.com/acme/app/issues/9" }),
      });
      assert.equal(junk.status, 400);
      assert.match(junk.body.error.message, /not a GitHub PR url/);
      const nobody = await req("/api/v2/prs/track", {
        method: "POST",
        body: JSON.stringify({ url: "https://github.com/acme/app/pull/99" }),
      });
      assert.equal(nobody.status, 400);
      assert.match(nobody.body.error.message, /resolve the calling task/);
    });
  });

  describe("POST /api/v2/prs/review", () => {
    it("400s a url that isn't a GitHub PR", async () => {
      const { status } = await req("/api/v2/prs/review", {
        method: "POST",
        body: JSON.stringify({ url: "https://github.com/acme/app" }),
      });
      assert.equal(status, 400);
    });

    it("400s a PR whose repo StackBoard has not configured", async () => {
      const { status, body } = await req("/api/v2/prs/review", {
        method: "POST",
        body: JSON.stringify({ url: "https://github.com/no-such-owner/no-such-repo/pull/1" }),
      });
      assert.equal(status, 400);
      assert.match(body.error.message, /configured/i);
    });
  });

  describe("POST /api/v2/prs/recheck", () => {
    // The nudge itself can't be driven here (it wakes a real PTY); what this
    // pins is the refusal — no open reviewer means recheck must NOT quietly
    // spawn a first one, which is `/api/v2/prs/review`'s job.
    it("400s a PR with no open review session", async () => {
      const { status, body } = await req("/api/v2/prs/recheck", {
        method: "POST",
        body: JSON.stringify({ url: "https://github.com/acme/app/pull/4242" }),
      });
      assert.equal(status, 400);
      assert.match(body.error.message, /no open review/i);
    });
  });

  // Source-level, like test/pr-review-triage.test.mjs: the posting path shells
  // `gh`, so what a test can hold is the WIRING around it. Both halves fail
  // silently — a reviewer left in In Progress never parks (and never frees its
  // PTY), and one that comes back role-less is invisible to every role-scoped
  // lookup, so the next re-review spawns a SECOND reviewer on the same PR.
  describe("a posted comment parks the read-only reviewer", () => {
    const read = (f) => readFileSync(new URL(`../${f}`, import.meta.url), "utf8");

    it("trackPrToTask canonicalises the url itself (startPrReview hands it a raw one)", () => {
      // A Slack-pasted `.../pull/7223/` was stored as-is by the spawn, then the
      // reviewer's own attachPr stored `.../pull/7223` — one PR, two Tracked rows.
      const tasks = read("lib/tasks.ts");
      const fn = tasks.slice(tasks.indexOf("export function trackPrToTask"));
      assert.match(
        fn.slice(0, fn.indexOf("getDb()")),
        /canonicalPrUrl\(rawUrl\)/
      );
    });

    it("parks on the posted branch only, out of in_progress, for a pr_review task", () => {
      const queue = read("lib/pr_comment_queue.ts");
      const sent = queue.slice(queue.indexOf("export async function sendQueuedComment"));
      // On the ok branch (where comment_url is stamped), and for the two that
      // say something to the author — a `comment` and a `reply`, which is the
      // same act inside the thread it answers. An approve settles the PR
      // instead (the next test).
      assert.match(
        sent.slice(sent.indexOf("if (result.ok)"), sent.indexOf("} else {")),
        /row\.action === "comment" \|\| row\.action === "reply"[\s\S]*?parkReviewerAfterComment\(row\.task_id, row\.pr_url\)/
      );

      const task = read("lib/pr_review_task.ts");
      const park = task.slice(task.indexOf("export function parkReviewerAfterComment"));
      assert.match(park, /column_id !== "in_progress"\) return;/);
      assert.match(park, /latestRunForTask\(taskId\)\?\.role !== "pr_review"\) return;/);
      // Blocked waits on the author — unless the PR already merged/closed (a
      // review resumed after the poller's one-shot close), which is Done:
      // nothing would ever move it out of Blocked again.
      assert.match(
        park,
        /moveTask\(taskId, state === "MERGED" \|\| state === "CLOSED" \? "done" : "blocked"\)/
      );
      // …and the re-review un-parks it, or the second round reports as waiting.
      const recheck = task.slice(task.indexOf("export function recheckPrReview"));
      assert.match(recheck.slice(0, recheck.indexOf("const agent")), /moveTask\(taskId, "in_progress"\)/);
    });

    it("settles the PR on the approve branch — review task done, review item cleared", () => {
      const queue = read("lib/pr_comment_queue.ts");
      const sent = queue.slice(queue.indexOf("export async function sendQueuedComment"));
      assert.match(
        sent.slice(sent.indexOf("if (result.ok)"), sent.indexOf("} else {")),
        /row\.action === "approve"[\s\S]*?settleApprovedPr\(row\.pr_url\)/
      );
      // The user's own Approve goes through the same settle, or clicking it in
      // the Focus pane leaves the reviewer running and the item on the list.
      const act = read("lib/pr_act.ts");
      assert.match(
        act.slice(act.indexOf("// policy === \"direct\"")),
        /action === "approve"\) settleApprovedPr\(url\)/
      );
      const task = read("lib/pr_review_task.ts");
      const settle = task.slice(task.indexOf("export function settleApprovedPr"));
      assert.match(settle, /finishReviewTasksForPr\(url, \[taskId\], "approved"\)/);
      assert.match(settle, /resolveReviewItemsForPr\(url\)/);
      // …and the thread that ASKED for the review hears about it: :eyes: when
      // it was picked up, :white_check_mark: now. Keyed by url, so the PRs
      // page's Review button acknowledges the Slack ask the same way.
      assert.match(settle, /reactToPrReviewAsks\(url, "white_check_mark"\)/);
      // A PR's FIRST poll is a baseline, not an approval: a reviewer spawned on
      // a PR someone else already approved was killed on its first tick.
      const poller = read("lib/poller.ts");
      assert.match(poller, /else if \(before && was\.decision !== now\.decision && now\.decision === "APPROVED"\)/);
      const start = task.slice(task.indexOf("export function startPrReview"));
      assert.match(start.slice(0, start.indexOf("export function recheckPrReview")), /reactToPrReviewAsks\(url, "eyes"\)/);
      const items = read("lib/action_items.ts");
      const react = items.slice(items.indexOf("export async function reactToPrReviewAsks"));
      assert.match(react, /kind = 'review_pr' AND source = 'slack'/);
      assert.match(react, /canonicalPrUrl\(row\.pr_url!\) \?\? row\.pr_url!\) === want/);
    });

    it("a resume re-stamps the standing role the parked session was closed with", () => {
      const pty = read("lib/pty.ts");
      assert.match(pty, /runRole = opts\.role \?\? \(isStandingRole\(prevRole\) \? prevRole : undefined\)/);
      assert.match(pty, /createRun\(taskId, \{[^}]*role: runRole/);
      assert.match(read("lib/runs.ts"), /STANDING_ROLES[\s\S]*?"pr_review"/);
    });
  });
});
