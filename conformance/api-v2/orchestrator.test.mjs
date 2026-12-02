/**
 * The orchestrator group (M0-F12, D9 + D14).
 *
 * Every 200 below is more than "the route answered": the v2 route wrapper
 * validated the real payload against its declared schema before shipping it, so
 * a drift between `lib/` and the wire format would have been a 500 here.
 *
 * Determinism, which this group has to work harder for than any other, because
 * the thing it exposes SPAWNS AGENTS:
 *
 *   - The fixture project stays in `discovery`. `isCascadeActive` is false
 *     outside a build phase, so `dispatchProject` — reached by clearing a
 *     blocker and by every terminal column move — returns immediately and no
 *     worker is ever launched.
 *   - The lifecycle actions are exercised on a REPO-LESS project. `resumeProject`
 *     relaunches a dead discovery interview only when the epic has workspaces,
 *     so with none attached it is a guaranteed no-op. The one project that does
 *     get a repo attached is never resumed.
 *   - Cards are seeded through the Planner's own `create_subtask` endpoint, so
 *     they are real cascade cards built by the real `lib/` call rather than
 *     hand-written rows. The epic is a local `SB-` key, so no Jira issue is
 *     filed and nothing touches the network.
 *   - The ledger rows the dispatch listener writes land on a deferred queue, so
 *     they are awaited by POLLING the paged ledger to a deadline — never slept
 *     on.
 *
 * Nothing here provisions a worktree: no session is ever started, so every
 * workspace this file creates stays `pending` and materialises nothing on disk.
 */
import assert from "node:assert/strict";
import Database from "better-sqlite3";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { after, before, describe, it } from "node:test";
import { BASE_URL, DB_PATH, api, startHost, stopHost } from "../helpers/host.mjs";
import { seedTask } from "../helpers/seed.mjs";

/** The presentation check's pattern, applied to LIVE payload keys. */
const PRESENTATION = /display|formatted|_html|_text/i;

/** Epoch ms for 2001-09-09. Anything below it is a seconds value in disguise. */
const MS_FLOOR = 1_000_000_000_000;

let host;

/** Raw request — `api()` throws on non-2xx, and the error cases are the point. */
async function req(pathname, init = {}) {
  const res = await fetch(`${BASE_URL}${pathname}`, {
    ...init,
    headers: { "content-type": "application/json", ...init.headers },
  });
  const text = await res.text();
  let body;
  try {
    body = JSON.parse(text);
  } catch {
    body = text;
  }
  return { status: res.status, body };
}

function assertError(res, code) {
  assert.equal(
    res.body?.error?.code,
    code,
    `expected ${code}, got ${res.status}: ${JSON.stringify(res.body)}`
  );
  assert.equal(typeof res.body.error.message, "string");
}

function assertNoPresentationKeys(obj) {
  const bad = Object.keys(obj).filter((k) => PRESENTATION.test(k));
  assert.deepEqual(bad, [], `presentation-shaped key(s) on a live v2 payload: ${bad.join(", ")}`);
}

/** A throwaway git repo with one empty commit — no network, no worktree. */
function makeFixtureRepo() {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "sb-v2-orch-repo-"));
  const git = (...args) => execFileSync("git", args, { cwd: dir, stdio: "pipe" });
  git("init", "-b", "trunk");
  git("config", "user.email", "harness@stackboard.test");
  git("config", "user.name", "Harness");
  git("commit", "--allow-empty", "-m", "root");
  return dir;
}

/**
 * A card, built by the Planner's own `create_subtask` call.
 *
 * The endpoint resolves its project from a run row, so one is written straight
 * to SQLite — already `exited`, so nothing downstream mistakes the fixture for
 * a live session. No PTY is spawned: the route only reads the row's `task_id`.
 */
async function seedCard(projectId, card) {
  const db = new Database(DB_PATH);
  let runId;
  try {
    runId = Number(
      db.prepare("INSERT INTO agent_run (task_id, status) VALUES (?, 'exited')").run(projectId)
        .lastInsertRowid
    );
  } finally {
    db.close();
  }
  const created = await api(`/api/mcp/plan?run=${runId}`, {
    method: "POST",
    body: JSON.stringify({ action: "create_subtask", ...card }),
  });
  assert.ok(created.id, `create_subtask failed: ${JSON.stringify(created)}`);
  return created;
}

/** Merge a patch into a task's `orchestrator` blob, the way `lib/` writes it. */
function patchBlob(taskId, patch) {
  const db = new Database(DB_PATH);
  try {
    const row = db.prepare("SELECT orchestrator FROM task WHERE id = ?").get(taskId);
    const merged = { ...JSON.parse(row.orchestrator ?? "{}"), ...patch };
    db.prepare("UPDATE task SET orchestrator = ? WHERE id = ?").run(
      JSON.stringify(merged),
      taskId
    );
  } finally {
    db.close();
  }
}

/**
 * Poll a bounded deadline for a condition over `fn`'s result.
 *
 * Two things here are eventually consistent and neither is sleep-able: the
 * dispatch listener defers its ledger writes onto a serial queue that runs on a
 * later tick, and `listTasks()` memoises for 50ms so a blob written directly to
 * SQLite becomes visible a beat later. Both resolve in milliseconds; the
 * deadline exists so a regression FAILS instead of hanging.
 */
async function until(fn, predicate, what, timeoutMs = 15_000) {
  const deadline = Date.now() + timeoutMs;
  let last;
  for (;;) {
    last = await fn();
    if (predicate(last)) return last;
    if (Date.now() > deadline) {
      throw new Error(`timed out waiting for ${what}; last saw ${JSON.stringify(last)?.slice(0, 400)}`);
    }
    await new Promise((r) => setTimeout(r, 100));
  }
}

/** Every ledger row for a project, walked page by page. */
async function allEvents(projectId, limit = 100) {
  const out = [];
  let cursor;
  for (;;) {
    const q = cursor ? `?limit=${limit}&cursor=${cursor}` : `?limit=${limit}`;
    const pageResult = await api(`/api/v2/projects/${projectId}/events${q}`);
    out.push(...pageResult.items);
    if (!pageResult.next_cursor) return out;
    cursor = pageResult.next_cursor;
  }
}

before(async () => {
  host = await startHost();
});
after(async () => {
  await stopHost(host);
});

describe("api/v2 orchestrator — projects", () => {
  let project;

  before(async () => {
    project = await api("/api/v2/projects", {
      method: "POST",
      body: JSON.stringify({ title: "V2 fixture project", goal: "prove D9 end to end" }),
    });
  });

  it("creates a project in the discovery stage", () => {
    assert.equal(project.status, "discovery");
    assert.equal(project.goal, "prove D9 end to end");
    assert.equal(project.stopped, false);
    assert.equal(project.cascade_active, false, "discovery is not a build phase");
    assert.deepEqual(project.cards, []);
    assert.deepEqual(project.contract, []);
    assert.deepEqual(project.phases, []);
    assert.equal(project.live_run_id, null);
    assertNoPresentationKeys(project);
  });

  it("requires a title or a jira key", async () => {
    const res = await req("/api/v2/projects", { method: "POST", body: JSON.stringify({}) });
    assertError(res, "invalid_request");
  });

  it("lists the project with its card counts and an epoch-ms timestamp", async () => {
    const { items } = await api("/api/v2/projects");
    const row = items.find((p) => p.id === project.id);
    assert.ok(row, "the new project is not in the list");
    assert.equal(row.jira_key, project.jira_key);
    assert.equal(row.status, "discovery");
    assert.equal(row.has_prd, false);
    assert.equal(row.child_count, 0);
    assert.ok(row.updated_at > MS_FLOOR, `updated_at ${row.updated_at} is unix seconds, not ms`);
    assertNoPresentationKeys(row);
  });

  it("404s a task that is not an orchestrator project", async () => {
    const task = await seedTask({ title: "not a project" });
    assertError(await req(`/api/v2/projects/${task.id}`), "not_found");
  });

  it("400s a non-numeric id rather than 404ing it", async () => {
    assertError(await req("/api/v2/projects/nope"), "invalid_request");
  });

  it("patches goal and status, and leaves unsent fields alone", async () => {
    const patched = await api(`/api/v2/projects/${project.id}`, {
      method: "PATCH",
      body: JSON.stringify({ goal: "a sharper goal" }),
    });
    assert.equal(patched.goal, "a sharper goal");
    assert.equal(patched.status, "discovery", "an unsent field must not change");

    const rejected = await req(`/api/v2/projects/${project.id}`, {
      method: "PATCH",
      body: JSON.stringify({ status: "shipping" }),
    });
    assertError(rejected, "invalid_request");
  });

  it("reads the design and mission docs as absent rather than erroring", async () => {
    for (const kind of ["design", "mission"]) {
      const doc = await api(`/api/v2/projects/${project.id}/${kind}`);
      assert.equal(doc.path, null, `${kind} path`);
      assert.equal(doc.content, null, `${kind} content`);
    }
  });

  it("refuses to start a stage agent with no repo attached", async () => {
    for (const stage of ["discovery", "plan", "review", "design"]) {
      const res = await req(`/api/v2/projects/${project.id}/${stage}`, { method: "POST" });
      assertError(res, "conflict");
    }
  });

  it("refuses a phase gate on a project that is not a phased mission", async () => {
    const res = await req(`/api/v2/projects/${project.id}/phases`, {
      method: "POST",
      body: JSON.stringify({}),
    });
    assertError(res, "conflict");
  });

  it("stops and un-stops the cascade", async () => {
    const stopped = await api(`/api/v2/projects/${project.id}/stop`, {
      method: "POST",
      body: JSON.stringify({ stopped: true }),
    });
    assert.deepEqual(stopped, { stopped: true, actions: [] });
    assert.equal((await api(`/api/v2/projects/${project.id}`)).stopped, true);

    const resumed = await api(`/api/v2/projects/${project.id}/stop`, {
      method: "POST",
      body: JSON.stringify({ stopped: false }),
    });
    assert.equal(resumed.stopped, false);
    // Repo-less, so there is nothing for the re-entry to relaunch.
    assert.deepEqual(resumed.actions, []);
    assert.equal((await api(`/api/v2/projects/${project.id}`)).stopped, false);
  });

  it("resumes idempotently, relaunching nothing on a healthy project", async () => {
    const resumed = await api(`/api/v2/projects/${project.id}/resume`, { method: "POST" });
    assert.deepEqual(resumed.actions, []);
    assert.equal(resumed.recheck, true);
  });

  it("renders the contract and the roadmap the discovery stage writes", async () => {
    // finalize_prd's own output, written straight to the blob: reaching it
    // through the MCP tool would need a provisioned worktree to commit a PRD
    // file into, and what is under test is the projection, not that commit.
    patchBlob(project.id, {
      contract: [
        { id: "D1", statement: "the thing exists", acceptance: "run it", demo: "open it" },
        { id: "D2", statement: "the other thing", acceptance: "check it", demo: "see it" },
      ],
      phases: [
        {
          id: "M1",
          title: "foundations",
          outcome: "the base is laid",
          status: "active",
          startedAt: 1_700_000_000,
        },
        { id: "M2", title: "the rest", outcome: "shipped", status: "queued", dependsOn: ["M1"] },
      ],
    });
    const detail = await until(
      () => api(`/api/v2/projects/${project.id}`),
      (p) => p.contract.length === 2,
      "the contract to appear on the project detail"
    );
    assert.deepEqual(
      detail.contract.map((c) => [c.id, c.status, c.cards]),
      [
        ["D1", "pending", []],
        ["D2", "pending", []],
      ],
      "a contract item nothing delivers yet is pending"
    );
    assert.equal(detail.phases.length, 2);
    assert.deepEqual(detail.phases[1].depends_on, ["M1"]);
    assert.equal(detail.phases[0].started_at, 1_700_000_000_000, "phase timestamps are epoch ms");
    assert.equal(detail.phases[1].started_at, null);

    // Polled, like the read above, for a different eventual consistency: this
    // is the suite's FIRST request to this route file, and a cold Turbopack
    // compile answers the racing request with Next's own HTML 404 before the
    // handler exists. `until` waits for the route to answer AS a route; one
    // that is genuinely broken still fails, on the deadline.
    const missing = await until(
      () => req(`/api/v2/projects/${project.id}/phases/M2/doc`),
      (r) => typeof r.body?.error?.code === "string",
      "the phase-doc route to answer with a v2 error envelope"
    );
    assertError(missing, "not_found");
  });

  it("attaches a repo to a project, recording it on the project", async () => {
    // A second, throwaway project: attaching a repo makes `resume` able to
    // relaunch a discovery interview, and no test may spawn a real agent.
    const other = await api("/api/v2/projects", {
      method: "POST",
      body: JSON.stringify({ title: "V2 repo-attach fixture" }),
    });
    assert.deepEqual(other.repo_ids, []);

    const repo = await api("/api/v2/repos", {
      method: "POST",
      body: JSON.stringify({ path: makeFixtureRepo() }),
    });
    const attached = await api(`/api/v2/projects/${other.id}/repos`, {
      method: "POST",
      body: JSON.stringify({ repo_id: repo.id }),
    });
    assert.deepEqual(attached.repo_ids, [repo.id]);

    const workspaces = await api(`/api/v2/workspaces?task_id=${other.id}`);
    assert.equal(workspaces.items.length, 1, "the attach created the epic's workspace");

    const bad = await req(`/api/v2/projects/${other.id}/repos`, {
      method: "POST",
      body: JSON.stringify({}),
    });
    assertError(bad, "invalid_request");

    await api(`/api/v2/projects/${other.id}`, { method: "DELETE" });
    assertError(await req(`/api/v2/projects/${other.id}`), "not_found");
  });
});

describe("api/v2 orchestrator — cards, blockers and the ledger", () => {
  let project;
  let cards;

  before(async () => {
    project = await api("/api/v2/projects", {
      method: "POST",
      body: JSON.stringify({ title: "V2 cascade fixture", goal: "cards and the ledger" }),
    });
    patchBlob(project.id, {
      contract: [
        { id: "D1", statement: "the API", acceptance: "call it", demo: "curl it" },
        { id: "D2", statement: "the docs", acceptance: "read them", demo: "open them" },
      ],
    });
    const f0 = await seedCard(project.id, {
      feature_id: "F0",
      title: "the foundation",
      description: "delivers D1",
      verification: "npm test passes",
      delivers: ["D1"],
    });
    const f1 = await seedCard(project.id, {
      feature_id: "F1",
      title: "the follow-up",
      description: "delivers D2",
      verification: "the doc exists",
      delivers: ["D2"],
      depends_on: ["F0"],
    });
    cards = { f0, f1 };
  });

  it("carries every card fact the tab renders, with the state matrix's inputs", async () => {
    const detail = await until(
      () => api(`/api/v2/projects/${project.id}`),
      (p) => p.cards.length === 2,
      "both seeded cards to appear"
    );
    const [f0, f1] = detail.cards;
    assert.equal(f0.feature_id, "F0");
    assert.equal(f0.card_type, "code");
    assert.deepEqual(f0.delivers, ["D1"]);
    assert.equal(f0.verification, "npm test passes");
    assert.equal(f0.column, "backlog");
    assert.equal(f0.live_role, null);
    assert.equal(f0.pending_question, false);
    assert.equal(f0.park_reason, null);
    assert.equal(f0.review_attempts, 0);
    assert.equal(f0.verify_attempts, 0);
    assert.equal(f0.pr_approved, false);
    assert.deepEqual(f0.blockers, []);
    assertNoPresentationKeys(f0);

    // The DAG edge, both as ids and as the feature ids that name the wait.
    assert.deepEqual(f0.depends_on, []);
    assert.deepEqual(f0.blocked_by, []);
    assert.deepEqual(f1.depends_on, [f0.id]);
    assert.deepEqual(f1.blocked_by, ["F0"]);
    // Both read "blocked" here for DIFFERENT reasons — F1 on its dependency,
    // F0 only because the cascade is not driving this project. The tone alone
    // cannot tell them apart, and it is not meant to: `blocked_by` and
    // `cascade_active` ship precisely so the client can say which it is.
    assert.equal(f0.state_tone, "blocked");
    assert.equal(f1.state_tone, "blocked");
    assert.equal(detail.cascade_active, false);

    // The contract now knows which cards deliver each item.
    assert.deepEqual(
      detail.contract.map((c) => [c.id, c.status, c.cards]),
      [
        ["D1", "pending", ["F0"]],
        ["D2", "pending", ["F1"]],
      ]
    );
  });

  it("files a blocker, and the ledger records it", async () => {
    const filed = await api(`/api/v2/cards/${cards.f0.id}/blockers`, {
      method: "POST",
      body: JSON.stringify({
        type: "decision",
        label: "F0 needs a naming call",
        question: "snake_case or camelCase on the wire?",
      }),
    });
    assert.match(filed.message, /decision/i);

    const detail = await until(
      () => api(`/api/v2/projects/${project.id}`),
      (p) => p.cards[0].blockers.length === 1,
      "the blocker to land on the card"
    );
    const blocker = detail.cards[0].blockers[0];
    assert.equal(blocker.index, 0);
    assert.equal(blocker.type, "decision");
    assert.equal(blocker.question, "snake_case or camelCase on the wire?");
    assert.equal(blocker.answer, null);
    assert.equal(blocker.cleared_at, null);
    assert.ok(blocker.created_at > MS_FLOOR, `created_at ${blocker.created_at} is not epoch ms`);
    // A decision is the user's turn, not a wait on the machine — which is what
    // puts the card in the Decision Inbox rather than the blocked pile.
    assert.equal(detail.cards[0].state_tone, "yours");

    const events = await allEvents(project.id);
    const row = events.find((e) => e.kind === "blocked" && e.task_id === cards.f0.id);
    assert.ok(row, `no 'blocked' ledger row: ${JSON.stringify(events.map((e) => e.kind))}`);
    assert.match(row.summary, /F0 blocked \(decision\)/);
    assert.equal(row.data.type, "decision", "the row carries the blocker's typed payload");
    assert.ok(row.at > MS_FLOOR, `ledger at ${row.at} is unix seconds, not ms`);
    assertNoPresentationKeys(row);
  });

  it("rejects a blocker missing the field its type requires", async () => {
    for (const body of [
      { type: "decision", label: "no question" },
      { type: "external_pr", label: "no url" },
    ]) {
      const res = await req(`/api/v2/cards/${cards.f0.id}/blockers`, {
        method: "POST",
        body: JSON.stringify(body),
      });
      assertError(res, "invalid_request");
    }
    const notACard = await seedTask({ title: "a plain task" });
    const res = await req(`/api/v2/cards/${notACard.id}/blockers`, {
      method: "POST",
      body: JSON.stringify({ type: "external_condition", label: "nope" }),
    });
    assertError(res, "conflict");
  });

  it("answers a decision-inbox item, and the ledger records the answer", async () => {
    const answer = "snake_case, and it is not up for debate";
    const cleared = await api(`/api/v2/cards/${cards.f0.id}/blockers/0`, {
      method: "PATCH",
      body: JSON.stringify({ cleared: true, answer }),
    });
    assert.equal(cleared.message, "blocker cleared");

    const detail = await until(
      () => api(`/api/v2/projects/${project.id}`),
      (p) => p.cards[0].blockers[0]?.cleared_at !== null,
      "the blocker to read as cleared"
    );
    const blocker = detail.cards[0].blockers[0];
    assert.equal(blocker.answer, answer, "the answer rides into the resuming worker's kickoff");
    assert.ok(blocker.cleared_at > MS_FLOOR);
    assert.equal(
      detail.cards[0].blockers.length,
      1,
      "a cleared blocker stays on the wire — dropping it would renumber the live ones"
    );

    const events = await allEvents(project.id);
    const row = events.find((e) => e.kind === "unblocked" && e.task_id === cards.f0.id);
    assert.ok(row, "no 'unblocked' ledger row");
    assert.match(row.summary, /answered: snake_case/);

    // Same effect as the Decision Inbox button: clearing twice is a conflict,
    // not a silent second write.
    const again = await req(`/api/v2/cards/${cards.f0.id}/blockers/0`, {
      method: "PATCH",
      body: JSON.stringify({ cleared: true }),
    });
    assertError(again, "conflict");

    const missing = await req(`/api/v2/cards/${cards.f0.id}/blockers/7`, {
      method: "PATCH",
      body: JSON.stringify({ cleared: true }),
    });
    assertError(missing, "not_found");
  });

  it("moves a parked card back to the cascade, with the board move's side effects", async () => {
    // A card the cascade parked on a cap trip, exactly as `parkCard` leaves it.
    patchBlob(cards.f1.id, {
      escalated: true,
      parkReason: "verify attempts exhausted",
      verifyAttempts: 3,
      reviewAttempts: 2,
    });
    await api(`/api/v2/tasks/${cards.f1.id}`, {
      method: "PATCH",
      body: JSON.stringify({ column_id: "awaiting_user_action" }),
    });
    const parked = await until(
      () => api(`/api/v2/projects/${project.id}`),
      (p) => p.cards[1].park_reason === "verify attempts exhausted",
      "the parked card to read as parked"
    );
    assert.equal(parked.cards[1].state_tone, "parked");
    assert.equal(parked.cards[1].verify_attempts, 3);

    // The drag back to In Progress — through v2, as a FIELD edit on the task.
    const moved = await api(`/api/v2/tasks/${cards.f1.id}`, {
      method: "PATCH",
      body: JSON.stringify({ column_id: "in_progress" }),
    });
    assert.equal(moved.column_id, "in_progress");

    const events = await until(
      () => allEvents(project.id),
      (rows) => rows.some((e) => e.kind === "resumed" && e.task_id === cards.f1.id),
      "the 'resumed' ledger row the drag-back writes"
    );
    const row = events.find((e) => e.kind === "resumed" && e.task_id === cards.f1.id);
    assert.match(row.summary, /retry budgets reset/);

    // …and the same side effect the web UI drag has: the loop counters reset.
    const after = await until(
      () => api(`/api/v2/projects/${project.id}`),
      (p) => p.cards[1].verify_attempts === 0,
      "the cap counters to reset"
    );
    assert.equal(after.cards[1].review_attempts, 0);
    assert.equal(after.cards[1].park_reason, null);
  });

  it("pages the ledger in a stable, non-overlapping sequence", async () => {
    const whole = await api(`/api/v2/projects/${project.id}/events?limit=500`);
    assert.deepEqual(
      [...whole.items].reverse().map((e) => e.kind),
      ["blocked", "unblocked", "resumed"],
      "the fixture's three writes, oldest first"
    );
    assert.equal(whole.next_cursor, null, "one page held everything");

    const walked = [];
    let cursor;
    let pages = 0;
    for (;;) {
      const q = cursor ? `?limit=2&cursor=${cursor}` : "?limit=2";
      const pageResult = await api(`/api/v2/projects/${project.id}/events${q}`);
      assert.ok(pageResult.items.length <= 2, "a page may not exceed its limit");
      walked.push(...pageResult.items);
      pages += 1;
      if (!pageResult.next_cursor) break;
      cursor = pageResult.next_cursor;
      assert.ok(pages < 50, "the cursor is not advancing");
    }
    assert.equal(pages, 2, "three rows at limit=2 is two pages");
    assert.deepEqual(
      walked.map((e) => e.id),
      whole.items.map((e) => e.id),
      "walking the cursor must reproduce the unpaged sequence exactly"
    );
    assert.equal(new Set(walked.map((e) => e.id)).size, walked.length, "pages overlapped");
    for (let i = 1; i < walked.length; i++) {
      assert.ok(walked[i].id < walked[i - 1].id, "the ledger is not strictly newest-first");
    }
  });

  it("rejects a cursor that is not one it issued", async () => {
    assertError(
      await req(`/api/v2/projects/${project.id}/events?cursor=yesterday`),
      "invalid_request"
    );
    assertError(await req(`/api/v2/projects/${project.id}/events?limit=0`), "invalid_request");
  });

  it("dissolves the project into ordinary tickets, keeping every card", async () => {
    const res = await api(`/api/v2/projects/${project.id}/dissolve`, { method: "POST" });
    assert.deepEqual(res, { dissolved: true, card_ids: [cards.f0.id, cards.f1.id] });
    const f1 = await api(`/api/v2/tasks/${cards.f1.id}`);
    assert.equal(f1.orchestrator, null);
    assert.deepEqual(f1.depends_on, []);
    assert.equal((await api(`/api/v2/tasks/${project.id}`)).orchestrator, null);
    assertError(await req(`/api/v2/projects/${project.id}`), "not_found");
  });
});
