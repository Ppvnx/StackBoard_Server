/**
 * The v2 priority group: the one list answering "what should I do next".
 *
 * What is asserted here is the STATIC FLOOR and the union, not the groomer —
 * the groomer is a model call, and a test that needed one would be a test of
 * the network. The floor is the half that must hold when the model is absent,
 * which is exactly the state the harness host runs in, so these assertions and
 * the real failure mode are the same thing.
 *
 * Seeded over `/api/v2` through the shared helpers, so the rows are real board
 * tasks and real action items, moved by the real column API.
 */
import assert from "node:assert/strict";
import Database from "better-sqlite3";
import { after, before, describe, it } from "node:test";
import { BASE_URL, DB_PATH, api, startHost, stopHost } from "../helpers/host.mjs";
import { moveTask, seedNotification, seedRun, seedTask } from "../helpers/seed.mjs";

let host;
before(async () => {
  host = await startHost();
});
after(async () => {
  await stopHost(host);
});

const queue = () => api("/api/v2/priority");
const find = (items, kind, refId) =>
  items.find((r) => r.kind === kind && r.ref_id === refId);

describe("GET /api/v2/priority", () => {
  it("answers with a collection, whatever is on the board", async () => {
    const { items } = await queue();
    assert.ok(Array.isArray(items));
  });

  it("lists a parked card and leaves out one an agent is working", async () => {
    const parked = await seedTask({ title: "Priority: parked" });
    const working = await seedTask({ title: "Priority: working" });
    await moveTask(working.id, "in_progress");

    const { items } = await queue();
    const row = find(items, "task", parked.id);
    assert.ok(row, "a backlog card is a candidate");
    assert.equal(row.title, "Priority: parked");
    assert.equal(
      find(items, "task", working.id),
      undefined,
      "in_progress is the agent's move, not the user's"
    );
  });

  it("ranks an agent's question over a card merely sitting in the backlog", async () => {
    const asking = await seedTask({ title: "Priority: asking" });
    const idle = await seedTask({ title: "Priority: idle" });
    await moveTask(asking.id, "awaiting_feedback");

    const { items } = await queue();
    const a = find(items, "task", asking.id);
    const b = find(items, "task", idle.id);
    assert.ok(a && b);
    assert.ok(a.score > b.score, `${a.score} should beat ${b.score}`);
    assert.ok(items.indexOf(a) < items.indexOf(b), "and sort above it");
    assert.match(a.reason, /waiting on your answer/);
  });

  it("carries no ranking until the groomer has run", async () => {
    const { items } = await queue();
    // The harness host has no model reachable, so every row is unranked — and
    // that is the contract: null, never an invented position.
    for (const row of items) {
      assert.equal(row.rank, null);
      assert.equal(row.ranked_at, null);
      assert.equal(row.groomer_note, null, "and no judgement it never made");
      assert.ok(row.reason.length > 0, "but the signal is always there");
      assert.ok(row.score > 0, "and so is the score that orders it meanwhile");
    }
  });

  it("ships timestamps in epoch milliseconds", async () => {
    const { items } = await queue();
    if (!items.length) return;
    // Seconds would read as 1970 in a Dart DateTime. 2001-09-09 in ms.
    assert.ok(items.every((r) => r.since > 1_000_000_000_000));
  });

  it("puts no number or duration in a reason", async () => {
    const { items } = await queue();
    for (const row of items) {
      assert.doesNotMatch(row.reason, /\d/, `"${row.reason}" pre-formats an age`);
    }
  });
});

/**
 * Someone else's request, and the one thing that lifts it over the user's own.
 *
 * A routine review request scoring 75 — above a finished card waiting on the
 * user's sign-off — is what made this list read as an inbox to drain. It now
 * scores 30, and only the ask's OWN words ("hotfix", "blocking the release")
 * put it back on top. The items are written straight into the host's DB: the
 * POST is the MCP hook and wants a live session behind it, which this case has
 * no use for.
 */
describe("GET /api/v2/priority — a review request", () => {
  let routine;
  let urgent;
  let mine;

  before(async () => {
    mine = await seedTask({ title: "Priority: my own card" });
    await moveTask(mine.id, "pending_done");
    const db = new Database(DB_PATH);
    try {
      const add = db.prepare(
        `INSERT INTO action_item (kind, title, detail, source, source_ref)
         VALUES ('review_pr', ?, ?, 'session', ?)`
      );
      routine = Number(
        add.run(
          "Review acme/web#1",
          "Whenever you get a chance, could you take a look?",
          "priority:routine"
        ).lastInsertRowid
      );
      urgent = Number(
        add.run(
          "Review acme/web#2",
          "Hotfix for the checkout outage — this is blocking the release.",
          "priority:urgent"
        ).lastInsertRowid
      );
    } finally {
      db.close();
    }
  });

  it("sits under the user's own work when the ask is routine", async () => {
    const { items } = await queue();
    const row = find(items, "action_item", routine);
    const card = find(items, "task", mine.id);
    assert.ok(row && card);
    assert.ok(row.score < card.score, `${row.score} must not beat ${card.score}`);
    assert.ok(items.indexOf(card) < items.indexOf(row), "and sort below it");
  });

  it("goes to the top when the ask says it is urgent, and says why", async () => {
    const { items } = await queue();
    const row = find(items, "action_item", urgent);
    assert.ok(row);
    assert.equal(row.score, 100);
    assert.match(row.reason, /the ask says it is urgent/);
    assert.ok(row.score > find(items, "action_item", routine).score);
  });
});

/**
 * The PR lifecycle, on the one page the user works top-down.
 *
 * Each of these rows has a SINGLE move that ends it — post your own LGTM,
 * land the PR, sign the card off — and the client picks which button to draw
 * from `signal`, the rule id, never from `reason`, which is a sentence the
 * user can see change. So the contract tested here is: every row names a rule
 * that exists in the same payload, and the lifecycle rules are ordered the way
 * the flow runs. Whether a given PR has YOUR LGTM on it depends on which `gh`
 * account this machine is logged into, which is `test/self-review-lgtm` and
 * not something to pin to a host.
 */
describe("GET /api/v2/priority — the signal a client acts on", () => {
  it("names a rule from the same payload on every row", async () => {
    const { items, rules } = await queue();
    const ids = new Set(rules.map((r) => r.id));
    for (const row of items) {
      assert.ok(row.signal, `${row.kind}:${row.ref_id} carries no signal`);
      assert.ok(ids.has(row.signal), `"${row.signal}" is not a rule in the table`);
    }
  });

  it("agrees with the rule it names about the sentence and the score", async () => {
    const { items, rules } = await queue();
    const byId = new Map(rules.map((r) => [r.id, r]));
    for (const row of items) {
      const rule = byId.get(row.signal);
      // The unread bonus is ADDED to a task row, so only the sentence is
      // pinned there; everything else must be the rule's own number.
      // `includes` rather than equality: the urgent escalation composes the
      // item's own sentence with the rule's ("…, and the ask says it is
      // urgent"), which is the one row carrying two.
      assert.ok(row.reason.includes(rule.reason), `${row.signal}: "${row.reason}"`);
      if (row.unread === 0) assert.equal(row.score, rule.score, row.signal);
    }
  });

  it("runs the PR lifecycle in the order the flow does", async () => {
    const { rules } = await queue();
    const score = (id) => {
      const rule = rules.find((r) => r.id === id);
      assert.ok(rule, `the table is missing ${id}`);
      return rule.score;
    };
    // A red PR first, then your own sign-off, then the merge, then the card.
    assert.ok(score("ci_failure") > score("pr_approved"));
    assert.ok(score("pr_approved") > score("needs_lgtm"));
    assert.ok(score("needs_lgtm") > score("in_review"));
    // Once the ask is out there is nothing to do but wait, so it is the
    // lowest signal there is — but still ABOVE the backlog catch-all, whose
    // `when` is `true`: a rule under that one can never be reached, and the
    // row then reads "waiting in the backlog", which a PR out for review is
    // precisely not.
    assert.ok(score("peer_review") > score("backlog"));
    assert.ok(score("peer_review") < score("unread"));
  });
});

/**
 * A card's PRs, not its lane, decide whether the work is done.
 *
 * `pr.merged` → `pending_done` (`lib/built_in_transitions.ts`) only fires on
 * the tick that SEES the merge, on a PR the task owns, with every sibling
 * already resolved. Miss any of those — the PR merged while the host was
 * down, it was only ever tracked, a second PR was still open at the time —
 * and the card sits in the lane it reached for good. On a board where cards
 * live in In Review that is the normal case, not the edge one, so the queue
 * asks GitHub: nothing open and something merged IS "move it to Done".
 */
describe("GET /api/v2/priority — a card whose PRs have landed", () => {
  const PR = (n) => `https://github.com/acme/web/pull/${n}`;
  const snapshot = (url, state) => {
    const db = new Database(DB_PATH);
    try {
      db.prepare(
        `INSERT INTO pr_snapshot (url, state, merged_at) VALUES (?, ?, ?)`
      ).run(url, state, state === "MERGED" ? "2026-10-22T10:00:00Z" : null);
    } finally {
      db.close();
    }
  };
  const attach = (taskId, url) =>
    api(`/api/v2/tasks/${taskId}/prs`, { method: "POST", body: JSON.stringify({ url }) });

  let landed;
  let partly;
  let shelved;

  before(async () => {
    landed = await seedTask({ title: "Priority: everything landed" });
    partly = await seedTask({ title: "Priority: one still open" });
    // Seeded cards start in Backlog; this one stays there.
    shelved = await seedTask({ title: "Priority: landed, then shelved" });
    snapshot(PR(9004), "MERGED");
    await attach(shelved.id, PR(9004));
    // Both stay in In Review the whole time — the lane never moves, which is
    // exactly the state this rule exists for.
    await moveTask(landed.id, "in_review");
    await moveTask(partly.id, "in_review");
    snapshot(PR(9001), "MERGED");
    snapshot(PR(9002), "MERGED");
    snapshot(PR(9003), "OPEN");
    await attach(landed.id, PR(9001));
    await attach(partly.id, PR(9002));
    await attach(partly.id, PR(9003));
  });

  it("asks for the sign-off a lane that never moved cannot ask for", async () => {
    const { items } = await queue();
    const row = find(items, "task", landed.id);
    assert.ok(row);
    assert.equal(row.signal, "prs_merged");
    assert.match(row.reason, /move it to Done/);
    assert.equal(row.score, 70, "level with the lane it should have reached");
  });

  it("keeps watching while one of them is still open", async () => {
    const { items } = await queue();
    const row = find(items, "task", partly.id);
    assert.ok(row);
    assert.notEqual(row.signal, "prs_merged", "one merge of three is not done");
    assert.equal(row.pr_url, PR(9003), "and the row is about the one still open");
  });

  it("leaves a card the user moved to Backlog in the backlog", async () => {
    const { items } = await queue();
    const row = find(items, "task", shelved.id);
    assert.ok(row);
    assert.equal(row.signal, "backlog", "the move to Backlog overrules 'move it to Done'");
  });

  // SB-392: a long-lived ops card lands PRs as it goes; quiet in In Progress
  // it is an idle session, not a sign-off.
  it("never asks to sign off a card still in a working lane", async () => {
    const card = await seedTask({ title: "Priority: landed, still in progress" });
    await moveTask(card.id, "in_progress");
    snapshot(PR(9005), "MERGED");
    await attach(card.id, PR(9005));
    const db = new Database(DB_PATH);
    try {
      db.prepare(`UPDATE task SET updated_at = ? WHERE id = ?`)
        .run(Math.floor(Date.now() / 1000) - 600, card.id);
    } finally {
      db.close();
    }
    assert.equal(find((await queue()).items, "task", card.id)?.signal, "session_idle");
  });
});

/** A /clear lands a card in Pending Done with an empty session — idle, not a sign-off. */
describe("GET /api/v2/priority — a cleared session in Pending Done", () => {
  it("reads IDLE while the latest run is cleared, SIGN OFF once it is not", async () => {
    const card = await seedTask({ title: "Priority: cleared" });
    await moveTask(card.id, "pending_done");
    const db = new Database(DB_PATH);
    try {
      // An older cleared run must not count — only the latest one does.
      const run = db.prepare(`INSERT INTO agent_run (task_id, status, cleared_at) VALUES (?, 'completed', ?)`);
      run.run(card.id, 1);
      const latest = Number(run.run(card.id, 2).lastInsertRowid);
      let row = find((await queue()).items, "task", card.id);
      assert.equal(row.signal, "idle");
      assert.equal(row.score, 20);

      db.prepare(`UPDATE agent_run SET cleared_at = NULL WHERE id = ?`).run(latest);
      row = find((await queue()).items, "task", card.id);
      assert.equal(row.signal, "pending_done");
    } finally {
      db.close();
    }
  });

  // A card started and forgotten: In Progress with nothing running on it.
  it("lists an In Progress card whose session is quiet as session_idle, once past the grace", async () => {
    const card = await seedTask({ title: "Priority: forgotten start" });
    await moveTask(card.id, "in_progress");
    const db = new Database(DB_PATH);
    try {
      assert.equal(find((await queue()).items, "task", card.id), undefined, "just moved — still in the grace");
      const old = Math.floor(Date.now() / 1000) - 600;
      db.prepare(`UPDATE task SET updated_at = ? WHERE id = ?`).run(old, card.id);
      db.prepare(`INSERT INTO agent_run (task_id, status, started_at) VALUES (?, 'completed', ?)`).run(card.id, old);
      const row = find((await queue()).items, "task", card.id);
      assert.equal(row?.signal, "session_idle");
      assert.equal(row.score, 20);

      // 30+ minutes quiet: forgotten — promoted out of Idle, onto the badge.
      const older = Math.floor(Date.now() / 1000) - 3600;
      db.prepare(`UPDATE task SET updated_at = ? WHERE id = ?`).run(older, card.id);
      db.prepare(`UPDATE agent_run SET started_at = ? WHERE task_id = ?`).run(older, card.id);
      assert.equal(find((await queue()).items, "task", card.id)?.signal, "session_forgotten");
    } finally {
      db.close();
    }
  });

  // SB-392: a host bounce empties the in-memory working set, and a session
  // waiting on a background job — in-turn, so no Stop ever lands — fires no
  // hook to refill it. A freshly re-attached live run is exactly that state.
  it("keeps a live session waiting on a background job off the list, until the job ends", async () => {
    const card = await seedTask({ title: "Priority: waiting on a background job" });
    await moveTask(card.id, "in_progress");
    const { runId } = await seedRun(card.id);
    const db = new Database(DB_PATH);
    try {
      const old = Math.floor(Date.now() / 1000) - 600;
      db.prepare(`UPDATE task SET updated_at = ? WHERE id = ?`).run(old, card.id);
      db.prepare(`UPDATE agent_run SET started_at = ? WHERE id = ?`).run(old, runId);
      const bg = db.prepare(
        `INSERT INTO background_task (task_id, bg_id, type, status) VALUES (?, ?, ?, 'running')`
      );
      bg.run(card.id, "bg-monitor", "monitor");
      assert.equal(find((await queue()).items, "task", card.id)?.signal, "session_idle", "a monitor is not a wait");

      bg.run(card.id, "bg-wait", "shell");
      assert.equal(find((await queue()).items, "task", card.id), undefined, "the agent is waiting on the job");

      db.prepare(`UPDATE background_task SET status = 'completed' WHERE bg_id = 'bg-wait'`).run();
      assert.equal(find((await queue()).items, "task", card.id)?.signal, "session_idle");
    } finally {
      db.close();
    }
  });

  // SB-392: the agent called mark_awaiting_user_action and kept working; the
  // card sat in Action Items for the whole turn.
  it("keeps a parked card off the list while its agent is mid-turn, lists it once the turn ends", async () => {
    const card = await seedTask({ title: "Priority: parked, agent still working" });
    await moveTask(card.id, "awaiting_user_action");
    const { runId } = await seedRun(card.id);
    const hook = (event, body) =>
      api(`/api/agent-hooks/${event}?run=${runId}`, {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify(body),
      });
    assert.ok(find((await queue()).items, "task", card.id), "parked and idle: the user's move");

    await hook("PreToolUse", { tool_name: "Bash", tool_input: { command: "true" } });
    assert.equal(find((await queue()).items, "task", card.id), undefined, "the agent is still at it");

    await hook("Stop", { stop_hook_active: false });
    assert.ok(find((await queue()).items, "task", card.id), "the turn ended: the user's move");

    // An open AskUserQuestion keeps the turn "working". Written straight to the
    // run: the real hook files a notification, and its Auto Start Manager would
    // land in the next file's pool (sessions.test "stops the whole pool").
    await hook("PreToolUse", { tool_name: "Bash", tool_input: { command: "true" } });
    const db = new Database(DB_PATH);
    try {
      db.prepare(`UPDATE agent_run SET pending_question = '{}' WHERE id = ?`).run(runId);
    } finally {
      db.close();
    }
    assert.ok(find((await queue()).items, "task", card.id), "a question mid-turn is the user's move");
  });

  // Replying to a FORGOTTEN card moves no card, so nothing told the client to
  // refetch and the row sat there. The turn's first hook must say so.
  it("announces a reply to a forgotten card on the priority stream, and drops the row", async () => {
    const card = await seedTask({ title: "Priority: forgotten, then answered" });
    await moveTask(card.id, "in_progress");
    const { runId } = await seedRun(card.id);
    const db = new Database(DB_PATH);
    const older = Math.floor(Date.now() / 1000) - 3600;
    db.prepare(`UPDATE agent_run SET started_at = ? WHERE id = ?`).run(older, runId);
    db.close();
    assert.equal(find((await queue()).items, "task", card.id)?.signal, "session_forgotten");

    const stream = new AbortController();
    const res = await fetch(`${BASE_URL}/api/v2/events`, { signal: stream.signal });
    const priorityFrame = (async () => {
      let buf = "";
      for await (const chunk of res.body) {
        buf += Buffer.from(chunk).toString();
        if (/^event: priority$/m.test(buf)) return true;
      }
    })().catch(() => false);
    await api(`/api/agent-hooks/UserPromptSubmit?run=${runId}`, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ prompt: "carry on" }),
    });
    const timeout = setTimeout(() => stream.abort(), 10_000);
    assert.equal(await priorityFrame, true, "no priority frame after the reply");
    clearTimeout(timeout);
    stream.abort();
    assert.equal(find((await queue()).items, "task", card.id), undefined, "the reply un-forgets it");
  });

  // SB-271: the resume inherited the stub's /clear mark but landed on the
  // pre-clear conversation (90k tokens of context), and read IDLE for days.
  it("stays IDLE resuming the cleared stub, drops it resuming another conversation", async () => {
    const card = await seedTask({ title: "Priority: cleared then resumed" });
    await moveTask(card.id, "pending_done");
    const db = new Database(DB_PATH);
    const resume = (runId, sessionId) =>
      fetch(`${BASE_URL}/api/agent-hooks/SessionStart?run=${runId}`, {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({ source: "resume", session_id: sessionId }),
      });
    try {
      const insert = db.prepare(
        `INSERT INTO agent_run (task_id, status, cleared_at, claude_session_id) VALUES (?, ?, ?, ?)`
      );
      insert.run(card.id, "completed", 7, "stub");
      // createRun's inheritance: the mark, but no session until a hook stamps it.
      let run = Number(insert.run(card.id, "completed", 7, null).lastInsertRowid);
      await resume(run, "stub");
      assert.equal(find((await queue()).items, "task", card.id).signal, "idle");

      run = Number(insert.run(card.id, "completed", 7, null).lastInsertRowid);
      await resume(run, "pre-clear");
      assert.equal(find((await queue()).items, "task", card.id).signal, "pending_done");
    } finally {
      db.close();
    }
  });
});

/**
 * An approval is not permission to merge.
 *
 * A branch protected by CODEOWNERS wants a *specific* approval, a base that
 * moved on wants a rebase, a conflict wants a human — and GitHub says so in
 * `mergeStateStatus`, which the poller already stores. Offering **Merge** on
 * any of those produces a click that fails, which is worse than not offering
 * one, so they get their own signal and their own sentence.
 */
describe("GET /api/v2/priority — approved, and GitHub still says no", () => {
  const PR = (n) => `https://github.com/acme/web/pull/${n}`;
  const approved = (url, mergeState, viewer, checks = { failed: 0, pending: 0 }) => {
    const db = new Database(DB_PATH);
    try {
      db.prepare(
        `INSERT INTO pr_snapshot
           (url, state, review_decision, merge_state_status, comments_json,
            checks_failed, checks_pending)
         VALUES (?, 'OPEN', 'APPROVED', ?, ?, ?, ?)`
      ).run(
        url,
        mergeState,
        // Your own LGTM is already on it, so `needs_lgtm` is out of the way
        // and the merge gate is the only thing left to decide the row. Keyed
        // to whoever `gh` is HERE: with no account resolved the host answers
        // "cannot tell", which keeps that rule out of the way just the same.
        JSON.stringify(
          viewer
            ? [{ author: { login: viewer }, body: "LGTM", createdAt: "2026-10-22T09:00:00Z" }]
            : []
        ),
        checks.failed,
        checks.pending
      );
    } finally {
      db.close();
    }
  };

  let clean;
  let blocked;
  let gated;

  before(async () => {
    const viewer = (await api("/api/v2/github/viewer")).login;
    clean = await seedTask({ title: "Priority: approved and clean" });
    blocked = await seedTask({ title: "Priority: approved and blocked" });
    gated = await seedTask({ title: "Priority: approved, apply pending" });
    await moveTask(clean.id, "in_review");
    await moveTask(blocked.id, "in_review");
    await moveTask(gated.id, "in_review");
    approved(PR(9101), "CLEAN", viewer);
    approved(PR(9102), "BLOCKED", viewer);
    // Same BLOCKED, and nothing wrong with it: an apply-before-merge gate
    // (Terrateam, Atlantis) holding a required check open until the comment
    // that runs it lands.
    approved(PR(9103), "BLOCKED", viewer, { failed: 0, pending: 2 });
    await api(`/api/v2/tasks/${clean.id}/prs`, {
      method: "POST",
      body: JSON.stringify({ url: PR(9101) }),
    });
    await api(`/api/v2/tasks/${blocked.id}/prs`, {
      method: "POST",
      body: JSON.stringify({ url: PR(9102) }),
    });
    await api(`/api/v2/tasks/${gated.id}/prs`, {
      method: "POST",
      body: JSON.stringify({ url: PR(9103) }),
    });
  });

  it("offers the merge when every gate is green", async () => {
    const row = find((await queue()).items, "task", clean.id);
    assert.ok(row);
    assert.equal(row.signal, "pr_approved");
    assert.match(row.reason, /ready to merge/);
  });

  it("says so instead when a required approval or a rebase is missing", async () => {
    const row = find((await queue()).items, "task", blocked.id);
    assert.ok(row);
    assert.equal(row.signal, "merge_blocked");
    assert.match(row.reason, /will not merge it yet/);
    assert.ok(row.score < 80, "and it ranks under one that can actually be landed");
  });

  /**
   * The same BLOCKED, and the opposite move.
   *
   * Nobody has to approve anything and nothing has to be rebased — a required
   * check has not finished, which in an apply-before-merge repo means the
   * comment that runs the apply IS the merge. Calling that "blocked" sent the
   * user looking for a reviewer who was never missing.
   */
  it("separates a gate that is only a pending check", async () => {
    const row = find((await queue()).items, "task", gated.id);
    assert.ok(row);
    assert.equal(row.signal, "merge_checks");
    assert.match(row.reason, /still pending/);
    assert.ok(row.score > 65, "it outranks the rows that really are blocked");
    assert.ok(row.score < 80, "and sits under the one GitHub will take right now");
  });
});

/**
 * Asking for the review, and asking again.
 *
 * A PR nobody has been told about is not "in review", it is parked — and the
 * only person who can un-park it is its author, so that row carries a move
 * (`ask_review`) rather than sitting at the bottom with the ones that are
 * genuinely only waiting. Once asked it goes quiet (`peer_review`, 5) until
 * `priority.review_stale_hours` runs out, and then it comes back up as
 * `review_stale` — a nudge, which `review-request` posts as a threaded re-ask
 * rather than a second top-level message.
 */
describe("GET /api/v2/priority — asking for a review", () => {
  const PR = (n) => `https://github.com/acme/web/pull/${n}`;
  const HOUR = 3600;

  /** An open PR nobody has decided on, already carrying your own LGTM so
   *  `needs_lgtm` is out of the way whether or not `gh` is logged in here.
   *  `REVIEW_REQUIRED` by default — what a protected repo answers from the
   *  moment a PR opens, and the value that once made every rule here
   *  unreachable; `null` is the unprotected repo. The LGTM is two days old
   *  unless said otherwise, so the self-review wait is already over. */
  const openPr = (
    url,
    viewer,
    askedAgoHours,
    { lgtmAgoHours = 48, decision = "REVIEW_REQUIRED" } = {}
  ) => {
    const db = new Database(DB_PATH);
    try {
      db.prepare(
        `INSERT INTO pr_snapshot (url, state, review_decision, merge_state_status, comments_json)
         VALUES (?, 'OPEN', ?, 'CLEAN', ?)`
      ).run(
        url,
        decision,
        JSON.stringify(
          viewer
            ? [
                {
                  author: { login: viewer },
                  body: "LGTM",
                  createdAt: new Date(Date.now() - lgtmAgoHours * HOUR * 1000).toISOString(),
                },
              ]
            : []
        )
      );
      if (askedAgoHours !== null) {
        db.prepare(
          `INSERT INTO pr_ask_review (url, slack_url, channel, ts, channel_id, asked_at)
           VALUES (?, 'https://acme.slack.com/archives/C1/p1', '#eng', '1.2', 'C1', ?)`
        ).run(url, Math.floor(Date.now() / 1000) - askedAgoHours * HOUR);
      }
    } finally {
      db.close();
    }
  };

  let unasked;
  let waiting;
  let fresh;
  let stale;
  let savedPriority;
  /** The self-review wait can only be seen when the host can tell the LGTM
   *  is YOURS — no `gh` login here means `self_lgtm` is "cannot tell". */
  let viewer;

  before(async () => {
    savedPriority = (await api("/api/v2/settings")).priority;
    viewer = (await api("/api/v2/github/viewer")).login;
    unasked = await seedTask({ title: "Priority: nobody asked" });
    waiting = await seedTask({ title: "Priority: signed off two hours ago" });
    fresh = await seedTask({ title: "Priority: asked just now" });
    stale = await seedTask({ title: "Priority: asked two days ago" });
    for (const t of [unasked, waiting, fresh, stale]) await moveTask(t.id, "in_review");
    openPr(PR(9201), viewer, null);
    openPr(PR(9204), viewer, null, { lgtmAgoHours: 2 });
    // Two hours, not one: the window is in whole hours and the rule is a
    // strict `>`, so "asked exactly one hour ago" against a one-hour window
    // is the boundary and would flip on the second the test took to run.
    openPr(PR(9202), viewer, 2, { decision: null });
    openPr(PR(9203), viewer, 48);
    const attach = (task, url) =>
      api(`/api/v2/tasks/${task.id}/prs`, { method: "POST", body: JSON.stringify({ url }) });
    await attach(unasked, PR(9201));
    await attach(waiting, PR(9204));
    await attach(fresh, PR(9202));
    await attach(stale, PR(9203));
  });

  after(async () => {
    await api("/api/v2/settings", {
      method: "PATCH",
      body: JSON.stringify({ priority: savedPriority }),
    });
  });

  it("asks you to ask, when nobody has been asked and the sign-off is a day old", async () => {
    const row = find((await queue()).items, "task", unasked.id);
    assert.ok(row, "REVIEW_REQUIRED is 'undecided', not a decision");
    assert.equal(row.signal, "ask_review");
    assert.match(row.reason, /nobody has been asked/);
  });

  it("holds a PR you signed off today off the list until the window runs out", async (t) => {
    if (!viewer) return t.skip("no gh login on this host — a self-LGTM cannot be told");
    assert.equal(find((await queue()).items, "task", waiting.id), undefined);
  });

  it("goes quiet once the ask is out", async () => {
    const row = find((await queue()).items, "task", fresh.id);
    assert.ok(row);
    assert.equal(row.signal, "peer_review");
    const backlog = (await queue()).rules.find((r) => r.id === "backlog").score;
    assert.ok(row.score > backlog, "but it still says what the row IS");
    assert.ok(row.score < 40, "waiting on someone else is not your move");
  });

  it("comes back up when the ask has gone unanswered past the window", async () => {
    const row = find((await queue()).items, "task", stale.id);
    assert.ok(row);
    assert.equal(row.signal, "review_stale");
    assert.ok(row.score > find((await queue()).items, "task", fresh.id).score);
  });

  it("measures the wait against the user's own window", async () => {
    // A week-long window: two days is no longer stale.
    await api("/api/v2/settings", {
      method: "PATCH",
      body: JSON.stringify({ priority: { ...savedPriority, review_stale_hours: 168 } }),
    });
    assert.equal(find((await queue()).items, "task", stale.id).signal, "peer_review");
    if (viewer) {
      assert.equal(
        find((await queue()).items, "task", unasked.id),
        undefined,
        "the same window holds a two-day-old sign-off back from asking"
      );
    }

    // …and zero turns the nudge off entirely rather than making everything stale.
    await api("/api/v2/settings", {
      method: "PATCH",
      body: JSON.stringify({ priority: { ...savedPriority, review_stale_hours: 0 } }),
    });
    assert.equal(find((await queue()).items, "task", stale.id).signal, "peer_review");
    if (viewer) {
      assert.equal(
        find((await queue()).items, "task", unasked.id),
        undefined,
        "0 never nudges: a signed-off PR stays quiet until you ask"
      );
    }

    await api("/api/v2/settings", {
      method: "PATCH",
      body: JSON.stringify({ priority: { ...savedPriority, review_stale_hours: 1 } }),
    });
    assert.equal(find((await queue()).items, "task", fresh.id).signal, "review_stale");
    if (viewer) {
      assert.equal(find((await queue()).items, "task", waiting.id).signal, "ask_review");
    }
  });
});

/**
 * A blocked card is nobody's move here — until it has been blocked long enough
 * that "is it still?" becomes one. Past `priority.blocked_recheck_hours` it
 * comes back as `recheck_blocked`; "Still blocked" (the same PATCH, to the
 * same lane) re-stamps `blocked_at` and the window starts over.
 */
describe("GET /api/v2/priority — rechecking a blocked card", () => {
  const HOUR = 3600;
  let fresh;
  let old;
  let savedPriority;

  const setHours = (h) =>
    api("/api/v2/settings", {
      method: "PATCH",
      body: JSON.stringify({ priority: { ...savedPriority, blocked_recheck_hours: h } }),
    });
  const blockedAgo = (task, hours) => {
    const db = new Database(DB_PATH);
    try {
      db.prepare(`UPDATE task SET blocked_at = ? WHERE id = ?`).run(
        Math.floor(Date.now() / 1000) - hours * HOUR,
        task.id
      );
    } finally {
      db.close();
    }
  };

  before(async () => {
    savedPriority = (await api("/api/v2/settings")).priority;
    fresh = await seedTask({ title: "Priority: blocked just now" });
    old = await seedTask({ title: "Priority: blocked two days ago" });
    await moveTask(fresh.id, "blocked");
    await moveTask(old.id, "blocked");
    blockedAgo(old, 48);
  });

  after(async () => {
    await api("/api/v2/settings", {
      method: "PATCH",
      body: JSON.stringify({ priority: savedPriority }),
    });
  });

  it("leaves a freshly blocked card off the list", async () => {
    assert.equal(find((await queue()).items, "task", fresh.id), undefined);
  });

  it("asks you to look again once it has sat there past the window", async () => {
    const row = find((await queue()).items, "task", old.id);
    assert.ok(row);
    assert.equal(row.signal, "recheck_blocked");
    assert.match(row.reason, /still is/);
  });

  it("measures the wait against the user's own window, and 0 never asks", async () => {
    await setHours(168);
    assert.equal(find((await queue()).items, "task", old.id), undefined);
    await setHours(0);
    assert.equal(find((await queue()).items, "task", old.id), undefined);
    await setHours(1);
    assert.equal(find((await queue()).items, "task", old.id).signal, "recheck_blocked");
  });

  it("'Still blocked' re-stamps the card and the row leaves", async () => {
    await moveTask(old.id, "blocked");
    assert.equal(find((await queue()).items, "task", old.id), undefined);
  });
});

/**
 * The rule table is the user's.
 *
 * The scores were constants in `lib/priority.ts` — StackBoard's opinion of what
 * matters, with no way for a user whose week looks different to say so. They
 * are now `settings.priority`, served beside the rows so the Focus page can
 * edit the same table the ranker reads. What is asserted here is the half that
 * must hold without a model: an override moves the rows that rule scored, and
 * the urgent words are the user's vocabulary rather than a constant.
 */
describe("GET /api/v2/priority — the rule table", () => {
  let savedPriority;
  let signoff;
  let review;

  const setPriority = (priority) =>
    api("/api/v2/settings", {
      method: "PATCH",
      body: JSON.stringify({ priority: { ...savedPriority, ...priority } }),
    });

  before(async () => {
    savedPriority = (await api("/api/v2/settings")).priority;
    signoff = await seedTask({ title: "Priority: rules — my own card" });
    await moveTask(signoff.id, "pending_done");
    const db = new Database(DB_PATH);
    try {
      review = Number(
        db
          .prepare(
            `INSERT INTO action_item (kind, title, detail, source, source_ref)
             VALUES ('review_pr', 'Review acme/web#3', 'No rush at all.', 'session', 'priority:rules')`
          )
          .run().lastInsertRowid
      );
    } finally {
      db.close();
    }
  });
  after(async () => {
    await api("/api/v2/settings", {
      method: "PATCH",
      body: JSON.stringify({ priority: savedPriority }),
    });
  });

  it("serves every rule with what it is worth and what it ships as", async () => {
    const { rules } = await queue();
    assert.ok(Array.isArray(rules) && rules.length >= 14);
    const byId = new Map(rules.map((r) => [r.id, r]));
    // The ids a client binds its fields to: `priority.scores.<id>`.
    for (const id of ["ci_failure", "backlog", "item_review_pr", "urgent", "unread_bonus"]) {
      assert.ok(byId.has(id), `the table is missing ${id}`);
    }
    for (const rule of rules) {
      assert.ok(rule.reason.length > 0, `${rule.id} has no sentence`);
      // Untouched settings: every rule is worth exactly what it ships as.
      assert.equal(rule.score, rule.default_score, rule.id);
    }
  });

  it("moves the rows a rule scored when the user changes its number", async () => {
    const before = await queue();
    const was = before.items.find((r) => r.kind === "action_item" && r.ref_id === review);
    const card = before.items.find((r) => r.kind === "task" && r.ref_id === signoff.id);
    assert.ok(was && card);
    assert.ok(was.score < card.score, "a routine review starts under your own work");

    // The number IS the precedence: nothing else is said, and the review goes
    // over a card the shipped table put above it.
    await setPriority({ scores: { item_review_pr: 99 } });
    const after = await queue();
    const now = after.items.find((r) => r.kind === "action_item" && r.ref_id === review);
    assert.equal(now.score, 99);
    assert.ok(
      after.items.indexOf(now) <
        after.items.indexOf(after.items.find((r) => r.kind === "task" && r.ref_id === signoff.id)),
      "and it sorts above the card it now outscores"
    );
    const { rules } = after;
    const rule = rules.find((r) => r.id === "item_review_pr");
    assert.equal(rule.score, 99, "the table reports the user's number");
    assert.equal(rule.default_score, 30, "and still says what it shipped as");
  });

  it("escalates on the user's own urgent words, and only those", async () => {
    const db = new Database(DB_PATH);
    try {
      db.prepare(`UPDATE action_item SET detail = ? WHERE id = ?`).run(
        "This is a firedrill, the checkout is down.",
        review
      );
    } finally {
      db.close();
    }
    // "firedrill" is nobody's default — it is this shop's word for it.
    await setPriority({ scores: {}, urgent_words: ["firedrill"] });
    const { items } = await queue();
    const row = items.find((r) => r.kind === "action_item" && r.ref_id === review);
    assert.equal(row.score, 100);
    assert.match(row.reason, /says it is urgent/);

    // And an empty list is a real choice: never escalate, not escalate everything.
    await setPriority({ scores: {}, urgent_words: [] });
    const quiet = await queue();
    const same = quiet.items.find((r) => r.kind === "action_item" && r.ref_id === review);
    assert.equal(same.score, 30);
  });
});

/**
 * Only the user's own work is a candidate.
 *
 * The Jira mirror pulls the WHOLE project — that is what lets any ticket be
 * tagged, searched and linked from a card — so the board legitimately carries
 * every colleague's ticket. The queue is the opposite question: "what should I
 * do next" has exactly one owner. Before this filter the list was 390 rows of
 * which 22 were the user's, and the groomer was billed to rank all of them.
 *
 * The identity has to be configured for the filter to mean anything, hence the
 * settings patch — and `jira` is restored on the way out. Nothing else on the
 * shared host writes that group (test/api-v2/config.test.mjs snapshots only
 * `github` + `custom_tabs`, deliberately).
 */
describe("GET /api/v2/priority — whose work it is", () => {
  let savedJira;
  /** A card created while `jira.email` is X is stamped as X's (POST /tasks). */
  const beMe = (email) =>
    api("/api/v2/settings", {
      method: "PATCH",
      body: JSON.stringify({ jira: { ...savedJira, email } }),
    });

  before(async () => {
    savedJira = (await api("/api/v2/settings")).jira;
  });
  after(async () => {
    await api("/api/v2/settings", {
      method: "PATCH",
      body: JSON.stringify({ jira: savedJira }),
    });
  });

  it("keeps a StackBoard-local card and drops a ticket that is not yours", async () => {
    await beMe("colleague@example.com");
    const theirs = await api("/api/v2/tasks", {
      method: "POST",
      body: JSON.stringify({ title: "Priority: someone else's ticket", jira_key: "ABC-99001" }),
    });
    assert.equal(theirs.jira_assignee_email, "colleague@example.com");

    await beMe("me@example.com");
    // An `SB-` key has no Jira assignee of its own but IS the user's work — the
    // same carve-out the board's "Mine" filter makes (flutter_client board.dart).
    const mine = await seedTask({ title: "Priority: my own card" });

    const { items } = await queue();
    assert.ok(find(items, "task", mine.id), "your own card is on the list");
    assert.equal(
      find(items, "task", theirs.id),
      undefined,
      "a mirrored ticket you are not the assignee of is not your move"
    );
  });
});

/**
 * The fourth thing that wants the user: a send parked in a review buffer.
 *
 * Until these were candidates the four queues were four screens the user had
 * to remember to visit, which is the opposite of what this list claims to be.
 * What is asserted is the floor and the NAMING: a buffer row's ids are
 * per-table, so (kind, ref_id) is the only thing that names one — two rows
 * with the same id in different buffers must be two rows here.
 */
describe("GET /api/v2/priority — a queued send", () => {
  let slackId;
  let prId;
  let task;

  before(async () => {
    task = await seedTask({ title: "Priority: the agent that queued it" });
    const db = new Database(DB_PATH);
    try {
      slackId = Number(
        db
          .prepare(
            `INSERT INTO slack_sent (task_id, channel, channel_name, text, status, fire_at)
             VALUES (?, 'C1', 'eng-reviews', 'shipping this now', 'pending', NULL)`
          )
          .run(task.id).lastInsertRowid
      );
      prId = Number(
        db
          .prepare(
            `INSERT INTO pr_comment (task_id, pr_url, body, action, status, fire_at)
             VALUES (?, 'https://github.com/acme/web/pull/42', 'LGTM', 'approve', 'pending', NULL)`
          )
          .run(task.id).lastInsertRowid
      );
      // Resolved rows are the LOG, not a decision — each buffer's own screen
      // has them.
      db.prepare(
        `INSERT INTO slack_sent (task_id, channel, channel_name, text, status)
         VALUES (?, 'C1', 'eng-reviews', 'already went out', 'sent')`
      ).run(task.id);
    } finally {
      db.close();
    }
  });

  it("lists a pending send, named by its buffer and its own id", async () => {
    const { items } = await queue();
    const slack = find(items, "slack", slackId);
    assert.ok(slack, "the queued Slack message is a candidate");
    assert.match(slack.reason, /waiting for your approval/);
    assert.equal(slack.task_id, task.id, "and carries the task whose agent queued it");
    assert.match(slack.title, /Slack post → #eng-reviews/);
  });

  it("keeps two buffers' rows apart even when their ids collide", async () => {
    const { items } = await queue();
    const pr = find(items, "pr_comment", prId);
    assert.ok(pr, "the queued PR verdict is its own row");
    assert.match(pr.title, /PR approve → acme\/web#42/, "and names the PR, not its url");
    assert.equal(pr.pr_url, "https://github.com/acme/web/pull/42");
    if (prId === slackId) {
      assert.notEqual(pr.title, find(items, "slack", slackId).title, "two rows, not one");
    }
  });

  it("outranks the card it was queued from, and leaves resolved rows alone", async () => {
    const { items } = await queue();
    const slack = find(items, "slack", slackId);
    const card = find(items, "task", task.id);
    if (card) assert.ok(slack.score > card.score, `${slack.score} should beat ${card.score}`);
    assert.ok(
      !items.some((r) => r.kind === "slack" && /already went out/.test(r.title)),
      "a sent row is the log, not a decision"
    );
  });

  it("offers the approval rule in the table it serves beside the rows", async () => {
    const { rules } = await queue();
    const rule = rules.find((r) => r.id === "approval");
    assert.ok(rule, "the user can reprice it like every other signal");
    assert.equal(rule.default_score, 85);
  });
});

/**
 * "Later" — the queue's one manual move.
 *
 * The claim worth pinning is that it beats the ORDER and not the list: the row
 * stays, keeps its signal and its score, and sorts under everything until the
 * same call undoes it. A deferral that quietly dropped the row would be a
 * dismissal, which is a different thing and is not what this button says.
 */
describe("POST /api/v2/priority/defer", () => {
  const defer = (kind, refId, deferred) =>
    api("/api/v2/priority/defer", {
      method: "POST",
      body: JSON.stringify({ kind, ref_id: refId, deferred }),
    });

  it("sends a row to the bottom and brings it back", async () => {
    const loud = await seedTask({ title: "Defer: the agent is asking" });
    const quiet = await seedTask({ title: "Defer: just sitting there" });
    await moveTask(loud.id, "awaiting_feedback");

    const before = await queue();
    assert.ok(
      before.items.indexOf(find(before.items, "task", loud.id)) <
        before.items.indexOf(find(before.items, "task", quiet.id)),
      "the asking card leads on signal alone"
    );

    const after = (await defer("task", loud.id, true)).items;
    const row = find(after, "task", loud.id);
    assert.equal(row.deferred, true);
    assert.match(row.reason, /waiting on your answer/, "its signal is untouched");
    assert.ok(row.score > find(after, "task", quiet.id).score, "and so is its score");
    assert.equal(after[after.length - 1].ref_id, loud.id, "it just sits at the bottom now");

    const back = (await defer("task", loud.id, false)).items;
    assert.equal(find(back, "task", loud.id).deferred, false);
    assert.ok(
      back.indexOf(find(back, "task", loud.id)) < back.indexOf(find(back, "task", quiet.id)),
      "and leads again"
    );
  });

  // The bottom is the BOTTOM, including under the rows that are already there.
  // Deferring the top row used to re-sort the deferred group by rank and
  // score, so once everything was deferred the row came back to the top of it
  // and "later" on the first row did nothing at all.
  it("puts a row under the rows already deferred, every time", async () => {
    const first = await seedTask({ title: "Defer order: asked first" });
    const second = await seedTask({ title: "Defer order: asked second" });
    await moveTask(first.id, "awaiting_feedback");
    await moveTask(second.id, "awaiting_feedback");

    await defer("task", first.id, true);
    const two = (await defer("task", second.id, true)).items;
    assert.equal(two[two.length - 1].ref_id, second.id, "the one sent down last is last");
    assert.ok(
      two.indexOf(find(two, "task", first.id)) < two.indexOf(find(two, "task", second.id)),
      "and the first one sent down stays above it"
    );

    const again = (await defer("task", first.id, true)).items;
    assert.equal(again[again.length - 1].ref_id, first.id, "deferring it again moves it under");

    await defer("task", first.id, false);
    await defer("task", second.id, false);
  });

  // Dismiss is the same call with a window: OFF the list rather than under it,
  // and back on its own when the window is up. It cannot be a "never" — the
  // signal behind the row is a checked fact and the next read would put it
  // straight back — so what is pinned here is that the row LEAVES, that the
  // same call undoes it, and that a window already past hides nothing.
  it("dismisses a row for a window, and brings it back", async () => {
    const hidden = await seedTask({ title: "Dismiss: the agent is asking" });
    await moveTask(hidden.id, "awaiting_feedback");
    assert.ok(find((await queue()).items, "task", hidden.id), "on the list to start with");

    const after = (
      await api("/api/v2/priority/defer", {
        method: "POST",
        body: JSON.stringify({ kind: "task", ref_id: hidden.id, deferred: true, dismiss_hours: 24 }),
      })
    ).items;
    assert.equal(
      after.find((r) => r.kind === "task" && r.ref_id === hidden.id),
      undefined,
      "dismissed rows are off the list, not at the bottom of it"
    );

    const back = (await defer("task", hidden.id, false)).items;
    assert.ok(find(back, "task", hidden.id), "and the same call brings it back");

    // 0 is the setting's "off": nothing to hide a row for, so it is a plain
    // "later" and the row stays.
    const zero = (
      await api("/api/v2/priority/defer", {
        method: "POST",
        body: JSON.stringify({ kind: "task", ref_id: hidden.id, deferred: true, dismiss_hours: 0 }),
      })
    ).items;
    assert.equal(find(zero, "task", hidden.id).deferred, true, "a 0-hour dismissal is a defer");
    await defer("task", hidden.id, false);
  });
});

/**
 * An unread notification is always the user's move — whatever its card is.
 *
 * The fold ("unread notifications raise their task's row and are counted on
 * it") only ever worked for a card that was ALREADY a candidate. A `pr_merged`
 * ping on a card with siblings still open, a `ci_failed` on one an agent is
 * still working, a late merge on a card already signed off: the hub counted
 * them, the Action Items badge lit, and this list said nothing — so the only
 * way to clear one was the Notifications pane, which is the one place Focus
 * exists to make unnecessary.
 *
 * Two halves, and both have to hold: the row EXISTS, and it says the one true
 * thing about itself rather than borrowing its lane's sentence.
 */
describe("GET /api/v2/priority — an unread notification puts its card on the list", () => {
  const readTask = (taskId) =>
    api("/api/v2/notifications", {
      method: "PATCH",
      body: JSON.stringify({ read_task_id: taskId }),
    });

  it("lists a card an agent is working, and says why it is here", async () => {
    const busy = await seedTask({ title: "Unread: agent still working" });
    await moveTask(busy.id, "in_progress");
    assert.equal(
      find((await queue()).items, "task", busy.id),
      undefined,
      "nothing unread yet, so in_progress is still the agent's move"
    );

    seedNotification({ taskId: busy.id });
    const row = find((await queue()).items, "task", busy.id);
    assert.ok(row, "the notification is the user's move even while the agent works");
    assert.equal(row.signal, "unread");
    assert.match(row.reason, /unread notifications/);
    assert.equal(row.unread, 1);

    await readTask(busy.id);
    assert.equal(
      find((await queue()).items, "task", busy.id),
      undefined,
      "clearing it from the pane takes the row with it"
    );
  });

  // A card that is already signed off must not come back reading "its pull
  // requests have all landed — move it to Done" and offering a Mark done on a
  // card that is done. On the list for its notifications ⇒ it says so.
  it("does not borrow a finished card's lane for its sentence", async () => {
    const settled = await seedTask({ title: "Unread: already signed off" });
    await moveTask(settled.id, "done");
    seedNotification({ taskId: settled.id });

    const row = find((await queue()).items, "task", settled.id);
    assert.ok(row, "a late ping on a done card is still a count someone must clear");
    assert.equal(row.signal, "unread");

    await readTask(settled.id);
    assert.equal(find((await queue()).items, "task", settled.id), undefined);
  });

  /**
   * The other half of the hub: a notification with NO task.
   *
   * "Auto Start woke a manager", "Morning Warm ran", a session that crashed
   * before it had a task — there is no card to fold these into, so folding
   * meant dropping them: the Action Items badge counted them and this list
   * could not say what they were. They get a row of their own, which is the
   * only kind of row here that IS a notification.
   */
  it("gives a task-less notification a row of its own", async () => {
    const row = seedNotification();
    const listed = find((await queue()).items, "notification", row.id);
    assert.ok(listed, "nothing else on this list could have carried it");
    assert.equal(listed.title, row.title, "the title is the whole content");
    assert.equal(listed.signal, "notification");
    assert.equal(listed.task_id, null, "there is no card to open");
    assert.equal(listed.unread, 1);

    await api("/api/v2/notifications", {
      method: "PATCH",
      body: JSON.stringify({ read_id: row.id }),
    });
    assert.equal(
      find((await queue()).items, "notification", row.id),
      undefined,
      "the pane's one click takes the row with it"
    );
  });

  // The rule table is what the Focus page's editor renders, and a signal the
  // table does not carry is a row the user cannot re-score or even explain.
  it("carries its rule in the table the editor reads", async () => {
    const { rules } = await queue();
    const rule = rules.find((r) => r.id === "notification");
    assert.ok(rule, "the row's signal must be a rule the editor can show");
    assert.equal(rule.default_score, 20, "under every ask, over a backlog card");
    assert.match(rule.reason, /no card behind it/);
  });
});

/**
 * CI RED is about a PR that is still open, not about a run that was ever red.
 *
 * The signal used to read `task_workflow_run` — an append-only log of every
 * run a task ever touched — so "has this card ever had a red run" decided a
 * 90. Three cards sat in the backlog reading CI RED for months on a failure
 * from August that a green batch superseded nine minutes later, their PRs
 * closed the same day. The live check counts on the PR snapshot are what the
 * poller's own `ci_failure` arm and the PRs page already ask.
 */
describe("GET /api/v2/priority — CI red on a PR that is still open", () => {
  const PR = (n) => `https://github.com/acme/web/pull/${n}`;
  const RUN = (n) => `https://github.com/acme/web/actions/runs/${n}`;
  const seedDb = (fn) => {
    const db = new Database(DB_PATH);
    try {
      fn(db);
    } finally {
      db.close();
    }
  };
  const snapshot = (url, state, failed) =>
    seedDb((db) =>
      db
        .prepare(
          `INSERT INTO pr_snapshot (url, state, checks_failed, checks_pending)
           VALUES (?, ?, ?, 0)`
        )
        .run(url, state, failed)
    );
  const failedRun = (taskId, url) =>
    seedDb((db) => {
      db.prepare(`INSERT INTO run_snapshot (url, status, conclusion)
                  VALUES (?, 'completed', 'failure')`).run(url);
      db.prepare(`INSERT INTO task_workflow_run (task_id, url) VALUES (?, ?)`).run(taskId, url);
    });
  const attach = (taskId, url) =>
    api(`/api/v2/tasks/${taskId}/prs`, { method: "POST", body: JSON.stringify({ url }) });

  let stale;
  let red;

  before(async () => {
    stale = await seedTask({ title: "Priority: red once, PR closed" });
    red = await seedTask({ title: "Priority: red right now" });
    snapshot(PR(9301), "CLOSED", 0);
    snapshot(PR(9302), "OPEN", 1);
    await attach(stale.id, PR(9301));
    await attach(red.id, PR(9302));
    // Both have a failed run in their history; only one has anything to fix.
    failedRun(stale.id, RUN(1));
    failedRun(red.id, RUN(2));
  });

  it("leaves a backlog card with a closed PR in the backlog", async () => {
    const { items } = await queue();
    const row = find(items, "task", stale.id);
    assert.ok(row);
    assert.equal(row.signal, "backlog", "a closed PR's old red run is no move");
    assert.match(row.reason, /backlog/);
  });

  it("still says so while the red PR is open", async () => {
    const { items } = await queue();
    const row = find(items, "task", red.id);
    assert.ok(row);
    assert.equal(row.signal, "ci_failure");
  });
});
