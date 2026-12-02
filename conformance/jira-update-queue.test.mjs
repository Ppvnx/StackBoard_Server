/**
 * The Jira update queue (lib/jira_update_queue) + its v2 routes: the task's
 * queue listing, the "Update Jira" proposal, approve / cancel.
 *
 * Mirrors test/pr-comment-queue.test.mjs: seed rows straight into the throwaway
 * host DB, then drive the HTTP surface. The one path deliberately NOT exercised
 * is the proposal that calls a model — the harness host has no launcher to
 * answer it — so what is pinned instead is the two guards in FRONT of that call
 * (a local key, an unconfigured Jira), which refuse before asking. Approve IS
 * reached: with no Jira configured lib/jira answers false and the row lands
 * `failed` saying so, which is the honest outcome and the retry path.
 */
import assert from "node:assert/strict";
import { after, before, describe, it } from "node:test";
import Database from "better-sqlite3";
import { BASE_URL, DB_PATH, api, startHost, stopHost } from "./helpers/host.mjs";
import { seedTask } from "./helpers/seed.mjs";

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

/** A jira_update row. `fire_at` an hour out so the per-minute sweep can't reach
 *  a pending one mid-test and apply it under an assertion. */
function seedUpdate({ taskId, jiraKey, kind = "comment", body = "Shipped it.", status = "pending" }) {
  const db = open();
  try {
    const now = Math.floor(Date.now() / 1000);
    return Number(
      db
        .prepare(
          `INSERT INTO jira_update
             (task_id, jira_key, kind, body, context_hash, status, fire_at, created_at)
           VALUES (?, ?, ?, ?, 'ctx', ?, ?, ?)`
        )
        .run(taskId, jiraKey, kind, body, status, status === "pending" ? now + 3600 : null, now)
        .lastInsertRowid
    );
  } finally {
    db.close();
  }
}

describe("jira update queue", () => {
  let host;
  let local;
  let keyed;

  before(async () => {
    host = await startHost();
    local = await seedTask({ title: "jira-update local" });
    // A real-looking key, so the local-key guard is not what is being tested;
    // the host has no Jira credentials, so lib/jira short-circuits without a fetch.
    keyed = await api("/api/v2/tasks", {
      method: "POST",
      body: JSON.stringify({ title: "jira-update keyed", jira_key: `SBJU${process.pid}-1` }),
    });
  });

  after(async () => {
    for (const t of [local, keyed]) if (t) await req(`/api/v2/tasks/${t.id}`, { method: "DELETE" });
    await stopHost(host);
  });

  it("lists nothing for a task with nothing queued, a local key included", async () => {
    const { status, body } = await req(`/api/v2/tasks/${local.id}/jira-updates`);
    assert.equal(status, 200, JSON.stringify(body));
    assert.deepEqual(body, { items: [] });
  });

  it("refuses to propose for a local key, and for an unconfigured Jira, before any model call", async () => {
    assert.match(local.jira_key, /^SB-/);
    const onLocal = await req(`/api/v2/tasks/${local.id}/jira-updates`, { method: "POST" });
    assert.equal(onLocal.status, 400, JSON.stringify(onLocal.body));
    assert.match(onLocal.body.error.message, /local key/);

    const onKeyed = await req(`/api/v2/tasks/${keyed.id}/jira-updates`, { method: "POST" });
    assert.equal(onKeyed.status, 400, JSON.stringify(onKeyed.body));
    assert.match(onKeyed.body.error.message, /not configured/);
  });

  it("lists the task's pending and failed rows with epoch-ms fire_at, and never a sent one", async () => {
    const pending = seedUpdate({ taskId: keyed.id, jiraKey: keyed.jira_key, kind: "comment" });
    const failed = seedUpdate({ taskId: keyed.id, jiraKey: keyed.jira_key, kind: "title", body: "Better title", status: "failed" });
    seedUpdate({ taskId: keyed.id, jiraKey: keyed.jira_key, kind: "description", status: "sent" });
    const { status, body } = await req(`/api/v2/tasks/${keyed.id}/jira-updates`);
    assert.equal(status, 200, JSON.stringify(body));
    assert.deepEqual(
      body.items.map((r) => [r.id, r.kind, r.status]),
      [
        [pending, "comment", "pending"],
        [failed, "title", "failed"],
      ]
    );
    const row = body.items[0];
    assert.equal(row.task_id, keyed.id);
    assert.equal(row.jira_key, keyed.jira_key);
    assert.ok(row.fire_at > Date.now() + 3000 * 1000, "fire_at is epoch MILLISECONDS");
    assert.ok(!("context_hash" in row), "the dedup hash is a host detail, not a wire field");
    // And the other task sees none of them.
    const other = await req(`/api/v2/tasks/${local.id}/jira-updates`);
    assert.deepEqual(other.body.items, []);
  });

  it("approve applies now — with no Jira it lands failed saying so — and a failed row retries or cancels", async () => {
    const id = seedUpdate({ taskId: keyed.id, jiraKey: keyed.jira_key, kind: "title", body: "Renamed" });
    const first = await req(`/api/v2/jira-updates/${id}/approve`, { method: "POST" });
    assert.equal(first.status, 200, JSON.stringify(first.body));
    assert.equal(first.body.status, "failed");
    assert.match(first.body.error, /not configured/);
    assert.equal(first.body.fire_at, null);

    // A failed row is the retry path: approve is allowed again.
    const retry = await req(`/api/v2/jira-updates/${id}/approve`, { method: "POST" });
    assert.equal(retry.status, 200, JSON.stringify(retry.body));
    assert.equal(retry.body.status, "failed");

    // Cancel drops it; a cancelled row is a conflict for both verbs.
    const cancel = await req(`/api/v2/jira-updates/${id}/cancel`, { method: "POST" });
    assert.equal(cancel.status, 200, JSON.stringify(cancel.body));
    assert.equal(cancel.body.status, "cancelled");
    assert.equal((await req(`/api/v2/jira-updates/${id}/cancel`, { method: "POST" })).status, 409);
    assert.equal((await req(`/api/v2/jira-updates/${id}/approve`, { method: "POST" })).status, 409);

    // And it has left the task's list.
    const list = await req(`/api/v2/tasks/${keyed.id}/jira-updates`);
    assert.ok(!list.body.items.some((r) => r.id === id));
  });

  it("404s an unknown id", async () => {
    assert.equal((await req("/api/v2/jira-updates/999999/approve", { method: "POST" })).status, 404);
    assert.equal((await req("/api/v2/jira-updates/999999/cancel", { method: "POST" })).status, 404);
  });

  describe("jira propose — the agent's queue door", () => {
    let epic;
    let ticket;
    let runId;

    /** A task the board reads as a Jira EPIC — what knownEpicKeys() selects. */
    function makeEpic(taskId) {
      const db = open();
      try {
        db.prepare("UPDATE task SET jira_issue_type = 'Epic' WHERE id = ?").run(taskId);
      } finally {
        db.close();
      }
    }

    /** An agent_run row so `?run=` resolves the calling task, with no PTY.
     *  Deliberately TERMINAL ('completed'): the route only reads `task_id` off
     *  it, while a 'running' row with no PTY behind it is a state the host's
     *  live-session machinery will try to act on. */
    function seedRunRow(taskId) {
      const db = open();
      try {
        return Number(
          db
            .prepare(
              "INSERT INTO agent_run (task_id, status, ended_at) VALUES (?, 'completed', unixepoch())"
            )
            .run(taskId).lastInsertRowid
        );
      } finally {
        db.close();
      }
    }

    const propose = (payload) =>
      req(`/api/v2/jira/propose?run=${runId}`, {
        method: "POST",
        body: JSON.stringify(payload),
      });

    before(async () => {
      epic = await api("/api/v2/tasks", {
        method: "POST",
        body: JSON.stringify({ title: "Platform hardening", jira_key: `SBEP${process.pid}-1` }),
      });
      makeEpic(epic.id);
      ticket = await api("/api/v2/tasks", {
        method: "POST",
        body: JSON.stringify({ title: "a historical ticket", jira_key: `SBEP${process.pid}-2` }),
      });
      runId = seedRunRow(ticket.id);
    });

    after(async () => {
      for (const t of [epic, ticket]) if (t) await req(`/api/v2/tasks/${t.id}`, { method: "DELETE" });
    });

    it("serves the epics a parent may name, and only epics", async () => {
      const { status, body } = await req("/api/v2/jira/epics");
      assert.equal(status, 200, JSON.stringify(body));
      const keys = body.items.map((e) => e.key);
      assert.ok(keys.includes(epic.jira_key), "the seeded epic is listed");
      assert.ok(!keys.includes(ticket.jira_key), "an ordinary ticket is not an epic");
    });

    it("refuses a parent that is not an epic on this board", async () => {
      const { status, body } = await propose({ kind: "parent", body: "ABC-999999" });
      assert.equal(status, 400, JSON.stringify(body));
      assert.match(body.error.message, /not an epic/);
    });

    it("queues a parent naming a real epic, against the calling task's own issue", async () => {
      const { status, body } = await propose({ kind: "parent", body: epic.jira_key });
      assert.equal(status, 200, JSON.stringify(body));
      assert.equal(body.queued, true);
      assert.equal(body.duplicate, false);
      assert.equal(body.kind, "parent");
      assert.equal(body.jira_key, ticket.jira_key, "the row targets the CALLING task");

      // The same proposal again is the same row, not a second one.
      const again = await propose({ kind: "parent", body: epic.jira_key });
      assert.equal(again.status, 200, JSON.stringify(again.body));
      assert.equal(again.body.duplicate, true);
      assert.equal(again.body.id, body.id);
    });

    it("targets another issue when jira_key names one, still filed under the calling task", async () => {
      const { status, body } = await propose({
        kind: "comment",
        body: "Blocked on this — see the linked PR.",
        jira_key: "ABC-424242",
      });
      assert.equal(status, 200, JSON.stringify(body));
      assert.equal(body.jira_key, "ABC-424242", "the row targets the NAMED issue");

      // On the ASKING task's queue — that page is where it is approved.
      const queue = await req(`/api/v2/tasks/${ticket.id}/jira-updates`);
      const row = queue.body.items.find((r) => r.id === body.id);
      assert.ok(row, JSON.stringify(queue.body));
      assert.equal(row.jira_key, "ABC-424242");

      const bad = await propose({ kind: "comment", body: "x", jira_key: "not a key" });
      assert.equal(bad.status, 400, JSON.stringify(bad.body));
      assert.match(bad.body.error.message, /not a Jira issue key/);
      const local = await propose({ kind: "comment", body: "x", jira_key: "SB-12" });
      assert.equal(local.status, 400, JSON.stringify(local.body));
      assert.match(local.body.error.message, /local SB- key/);
    });

    it("refuses a new issue with no epic, and one with no summary", async () => {
      const noEpic = await propose({ kind: "create", body: "Fix the thing", parent: "ABC-999999" });
      assert.equal(noEpic.status, 400, JSON.stringify(noEpic.body));
      assert.match(noEpic.body.error.message, /not an epic/);

      const noParent = await propose({ kind: "create", body: "Fix the thing" });
      assert.equal(noParent.status, 400, JSON.stringify(noParent.body));
      assert.match(noParent.body.error.message, /epic key/);
    });

    it("queues a new issue under the epic it names, not under the calling ticket", async () => {
      const { status, body } = await propose({
        kind: "create",
        parent: epic.jira_key,
        body: "Backfill the staging validator\n\nThe scope, as found in the PRs.",
      });
      assert.equal(status, 200, JSON.stringify(body));
      assert.equal(body.kind, "create");
      assert.equal(body.jira_key, epic.jira_key, "a create targets its EPIC, not the caller");

      // It is on the calling task's queue — every change stays task-associated.
      const queue = await req(`/api/v2/tasks/${ticket.id}/jira-updates`);
      const kinds = queue.body.items.map((r) => r.kind);
      assert.ok(kinds.includes("create"), JSON.stringify(kinds));
      assert.ok(kinds.includes("parent"), JSON.stringify(kinds));
    });

    it("moves a ticket's status only when no card is working it", async () => {
      const setColumn = (taskId, column) => {
        const db = open();
        try {
          db.prepare("UPDATE task SET column_id = ? WHERE id = ?").run(column, taskId);
        } finally {
          db.close();
        }
      };
      const worked = await api("/api/v2/tasks", {
        method: "POST",
        body: JSON.stringify({ title: "a card being worked", jira_key: `SBST${process.pid}-1` }),
      });
      try {
        // A ticket no card tracks is free to move.
        const untracked = await propose({ kind: "status", body: "Done", jira_key: "ABC-515151" });
        assert.equal(untracked.status, 200, JSON.stringify(untracked.body));
        assert.equal(untracked.body.kind, "status");

        // A card in a working column owns its ticket's status.
        setColumn(worked.id, "in_progress");
        const busy = await propose({ kind: "status", body: "Done", jira_key: worked.jira_key });
        assert.equal(busy.status, 400, JSON.stringify(busy.body));
        assert.match(busy.body.error.message, /being worked on.*In Progress/);

        // Parked in Backlog / Obsolete / Done, it may move.
        for (const column of ["backlog", "obsolete", "done"]) {
          setColumn(worked.id, column);
          const ok = await propose({ kind: "status", body: `To ${column}`, jira_key: worked.jira_key });
          assert.equal(ok.status, 200, `${column}: ${JSON.stringify(ok.body)}`);
        }

        // Re-checked at apply: the card was started while the row sat pending.
        const queued = await propose({ kind: "status", body: "Won't Do", jira_key: worked.jira_key });
        assert.equal(queued.status, 200, JSON.stringify(queued.body));
        setColumn(worked.id, "in_review");
        const applied = await req(`/api/v2/jira-updates/${queued.body.id}/approve`, { method: "POST" });
        assert.equal(applied.status, 200, JSON.stringify(applied.body));
        assert.equal(applied.body.status, "failed", JSON.stringify(applied.body));
        assert.match(applied.body.error, /being worked on.*In Review/);
      } finally {
        await req(`/api/v2/tasks/${worked.id}`, { method: "DELETE" });
      }
    });

    it("approves a whole ticket in one call, in kind order", async () => {
      // Queue a second ticket's worth so the bulk route is scoped, not global.
      const other = await api("/api/v2/tasks", {
        method: "POST",
        body: JSON.stringify({ title: "a bystander", jira_key: `SBEP${process.pid}-3` }),
      });
      const otherRun = seedRunRow(other.id);
      await req(`/api/v2/jira/propose?run=${otherRun}`, {
        method: "POST",
        body: JSON.stringify({ kind: "comment", body: "leave me alone" }),
      });

      const before = await req(`/api/v2/tasks/${ticket.id}/jira-updates`);
      assert.ok(before.body.items.length >= 2, "the ticket has several queued rows");

      const { status, body } = await req(`/api/v2/tasks/${ticket.id}/jira-updates/approve`, {
        method: "POST",
      });
      assert.equal(status, 200, JSON.stringify(body));
      // No Jira configured on the harness, so every row lands `failed` saying
      // so — which is the honest outcome AND proves each one was attempted.
      assert.equal(body.applied + body.failed, before.body.items.length);

      // The bystander ticket is untouched: this is a PER-TICKET decision.
      const bystander = await req(`/api/v2/tasks/${other.id}/jira-updates`);
      assert.equal(bystander.body.items.length, 1, JSON.stringify(bystander.body));
      assert.equal(bystander.body.items[0].status, "pending");
      await req(`/api/v2/tasks/${other.id}`, { method: "DELETE" });
    });

    it("cancels a whole ticket in one call", async () => {
      const r = await req(`/api/v2/jira/propose?run=${runId}`, {
        method: "POST",
        body: JSON.stringify({ kind: "comment", body: "a fresh one to reject" }),
      });
      assert.equal(r.status, 200, JSON.stringify(r.body));
      const { status, body } = await req(`/api/v2/tasks/${ticket.id}/jira-updates/cancel`, {
        method: "POST",
      });
      assert.equal(status, 200, JSON.stringify(body));
      assert.ok(body.cancelled >= 1, JSON.stringify(body));
      // Nothing actionable is left on the ticket.
      const after = await req(`/api/v2/tasks/${ticket.id}/jira-updates`);
      assert.deepEqual(after.body.items, [], JSON.stringify(after.body));
    });

    it("refuses a proposal from outside any task session", async () => {
      const { status, body } = await req("/api/v2/jira/propose", {
        method: "POST",
        body: JSON.stringify({ kind: "comment", body: "from nowhere" }),
      });
      assert.equal(status, 400, JSON.stringify(body));
      assert.match(body.error.message, /no calling task/);
    });
  });

});

/**
 * The bulk action: approve every queued change on tickets nobody will review.
 *
 * What is pinned is the GATE, because bulk is the one approval with no reader:
 * a reason is required, `preview` counts without touching anything, and
 * "closed" is `done_at` — not `updated_at`, which the Jira sync rewrites on
 * every pass and would select a ticket finished in June as touched a minute ago.
 */
describe("bulk approve — tickets closed long enough that nobody reviews them", () => {
  let host;
  let old;
  let fresh;

  function open2() {
    return new Database(DB_PATH);
  }

  /** Close a task `days` ago, the way the board records it. */
  function closeTask(taskId, days) {
    const db = open2();
    try {
      db.prepare(
        `UPDATE task SET column_id = 'done',
             done_at = unixepoch() - ? * 86400,
             updated_at = unixepoch()
           WHERE id = ?`
      ).run(days, taskId);
    } finally {
      db.close();
    }
  }

  before(async () => {
    host = await startHost();
    old = await api("/api/v2/tasks", {
      method: "POST",
      body: JSON.stringify({ title: "closed long ago", jira_key: `SBBK${process.pid}-1` }),
    });
    fresh = await api("/api/v2/tasks", {
      method: "POST",
      body: JSON.stringify({ title: "closed yesterday", jira_key: `SBBK${process.pid}-2` }),
    });
    seedUpdate({ taskId: old.id, jiraKey: old.jira_key, kind: "comment", body: "old work" });
    seedUpdate({ taskId: fresh.id, jiraKey: fresh.jira_key, kind: "comment", body: "recent work" });
    closeTask(old.id, 90);
    closeTask(fresh.id, 1);
  });

  after(async () => {
    for (const t of [old, fresh]) if (t) await req(`/api/v2/tasks/${t.id}`, { method: "DELETE" });
    await stopHost(host);
  });

  it("previews only the tickets closed long enough, and touches nothing", async () => {
    const { status, body } = await req("/api/v2/jira-updates/approve-closed", {
      method: "POST",
      body: JSON.stringify({ days: 30, preview: true }),
    });
    assert.equal(status, 200, JSON.stringify(body));
    assert.equal(body.preview, true);
    assert.ok(body.tickets >= 1, JSON.stringify(body));
    assert.equal(body.applied, 0, "a preview applies nothing");

    // The recently-closed ticket still has its row.
    const stillThere = await req(`/api/v2/tasks/${fresh.id}/jira-updates`);
    assert.equal(stillThere.body.items.length, 1);
    assert.equal(stillThere.body.items[0].status, "pending");
  });

  it("refuses to run without a reason", async () => {
    const { status, body } = await req("/api/v2/jira-updates/approve-closed", {
      method: "POST",
      body: JSON.stringify({ days: 30 }),
    });
    assert.equal(status, 400, JSON.stringify(body));
    assert.match(body.error.message, /reason/);
    // And nothing moved.
    const untouched = await req(`/api/v2/tasks/${old.id}/jira-updates`);
    assert.equal(untouched.body.items[0].status, "pending");
  });

  it("leaves a recently-closed ticket alone when it runs", async () => {
    const { status, body } = await req("/api/v2/jira-updates/approve-closed", {
      method: "POST",
      body: JSON.stringify({ days: 30, reason: "history nobody will review" }),
    });
    assert.equal(status, 200, JSON.stringify(body));
    assert.equal(body.preview, false);
    // No Jira on the harness ⇒ each attempt lands `failed`, which still proves
    // it was ATTEMPTED — and proves which tickets were in scope.
    assert.equal(body.applied + body.failed, body.rows);

    const fresher = await req(`/api/v2/tasks/${fresh.id}/jira-updates`);
    assert.equal(fresher.body.items.length, 1, "the recent ticket was out of scope");
    assert.equal(fresher.body.items[0].status, "pending");
  });
});

/**
 * The bulk approval as a ROW. The sweep used to be reachable only from a button
 * on the Approvals tab, which is a thing the user has to already know is there —
 * so the ASK is now an ordinary `jira_update` row on the task that is doing the
 * grooming, and therefore on Focus, in Approvals and on that task's page with
 * every other approval. It writes nothing to Jira itself.
 */
describe("bulk approve as an approval row — the ask itself is reviewed", () => {
  let host;
  let asker;
  let buried;
  let runId;

  function db2() {
    return new Database(DB_PATH);
  }

  function seedRunRow(taskId) {
    const db = db2();
    try {
      return Number(
        db
          .prepare("INSERT INTO agent_run (task_id, status, ended_at) VALUES (?, 'completed', unixepoch())")
          .run(taskId).lastInsertRowid
      );
    } finally {
      db.close();
    }
  }

  const propose = (payload) =>
    req(`/api/v2/jira/propose?run=${runId}`, { method: "POST", body: JSON.stringify(payload) });

  before(async () => {
    host = await startHost();
    // A LOCAL key on purpose: the grooming task is a StackBoard card, and the
    // SB- guard that refuses every other kind must not refuse this one.
    asker = await api("/api/v2/tasks", {
      method: "POST",
      body: JSON.stringify({ title: "Groom all previous tasks", jira_key: "SB-999" }),
    });
    runId = seedRunRow(asker.id);
    buried = await api("/api/v2/tasks", {
      method: "POST",
      body: JSON.stringify({ title: "closed last spring", jira_key: `SBRW${process.pid}-1` }),
    });
    seedUpdate({ taskId: buried.id, jiraKey: buried.jira_key, kind: "comment", body: "what shipped" });
    const db = db2();
    try {
      db.prepare(
        `UPDATE task SET column_id = 'done', done_at = unixepoch() - 200 * 86400 WHERE id = ?`
      ).run(buried.id);
    } finally {
      db.close();
    }
  });

  after(async () => {
    for (const t of [asker, buried]) if (t) await req(`/api/v2/tasks/${t.id}`, { method: "DELETE" });
    await stopHost(host);
  });

  it("refuses a scope with no day window and a scope with no reason", async () => {
    const noWindow = await propose({ kind: "bulk_approve", body: "Everything old\nnobody reviews it" });
    assert.equal(noWindow.status, 400, JSON.stringify(noWindow.body));
    assert.match(noWindow.body.error.message, /day window/);

    const noReason = await propose({ kind: "bulk_approve", body: "Closed 30+ days" });
    assert.equal(noReason.status, 400, JSON.stringify(noReason.body));
    assert.match(noReason.body.error.message, /reason/);
  });

  it("queues on the grooming task's own local key, where every other kind is refused", async () => {
    const refused = await propose({ kind: "comment", body: "an ordinary comment" });
    assert.equal(refused.status, 400, "a comment on an SB- key is still refused");
    assert.match(refused.body.error.message, /SB-/);

    const { status, body } = await propose({
      kind: "bulk_approve",
      body: "Closed 30+ days — 1 ticket\nNobody is going to review a ticket that closed last spring.",
    });
    assert.equal(status, 200, JSON.stringify(body));
    assert.equal(body.queued, true);
    assert.equal(body.kind, "bulk_approve");
    assert.equal(body.jira_key, "SB-999");

    // And it is on the asking task's page like any other approval.
    const list = await req(`/api/v2/tasks/${asker.id}/jira-updates`);
    assert.equal(list.body.items.length, 1);
    assert.equal(list.body.items[0].kind, "bulk_approve");
    assert.equal(list.body.items[0].status, "pending");
  });

  it("is never its own candidate — the ask cannot approve itself", async () => {
    const { body } = await req("/api/v2/jira-updates/approve-closed", {
      method: "POST",
      body: JSON.stringify({ days: 30, preview: true }),
    });
    const ids = (await req(`/api/v2/tasks/${asker.id}/jira-updates`)).body.items;
    assert.equal(ids.length, 1, "the ask is still queued");
    // The asking task is not done, and a bulk row is excluded whatever column
    // it sits in — so the ask is in nobody's scope, its own included.
    assert.ok(body.tickets >= 1, JSON.stringify(body));
    assert.ok(!body.taskIds?.includes?.(asker.id));
  });

  it("approving the ask runs the sweep — and says so honestly when Jira refuses", async () => {
    const askId = (await req(`/api/v2/tasks/${asker.id}/jira-updates`)).body.items[0].id;
    const { status, body } = await req(`/api/v2/jira-updates/${askId}/approve`, { method: "POST" });
    assert.equal(status, 200, JSON.stringify(body));
    // No Jira on the harness ⇒ every swept row fails, so the ask reports the
    // failure rather than reading `sent` over writes that never happened.
    assert.equal(body.status, "failed");
    assert.match(body.error, /failed/);

    // The buried ticket WAS attempted: it is no longer pending.
    const swept = await req(`/api/v2/tasks/${buried.id}/jira-updates`);
    assert.equal(swept.body.items[0].status, "failed", "the closed ticket's row was swept");
  });
});
