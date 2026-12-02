/**
 * `sweepStuckBackgroundTaskItems` (lib/action_items), run by
 * `builtin:session-sweep`: a card in a working column whose agent has waited
 * on background tasks for over `settings.stuck_bg_task.minutes` (30 by default)
 * gets ONE `other` action item —
 * however many are stuck. The clock (`agent_run.bg_wait_since`) starts at the
 * first Stop holding a live task and survives the bg-task nudge's own Stops; a
 * real user reply closes the item and the next Stop starts the clock again.
 *
 * Driven through the real Stop / UserPromptSubmit hook sinks. Ages are then
 * backdated in the throwaway host DB — a 30-minute wait cannot be made any
 * other way — and the run is a bare `running` row with no PTY.
 */
import assert from "node:assert/strict";
import { after, before, test } from "node:test";
import Database from "better-sqlite3";
import { BASE_URL, DB_PATH, startHost, stopHost } from "./helpers/host.mjs";
import { seedTask } from "./helpers/seed.mjs";

const db = (fn) => {
  const d = new Database(DB_PATH);
  try {
    return fn(d);
  } finally {
    d.close();
  }
};

/** Run one builtin cron job now and wait for it to leave `running`. */
async function runCron(key) {
  const jobs = await (await fetch(`${BASE_URL}/api/v2/cron-jobs`)).json();
  const job = jobs.items.find((j) => j.key === key);
  assert.ok(job, `no cron job ${key}`);
  const res = await fetch(`${BASE_URL}/api/v2/cron-jobs/${job.id}/run`, { method: "POST" });
  // 409 = the 30s schedule beat us to it; waiting below covers that run too.
  assert.ok(res.status === 200 || res.status === 409, `could not start ${key}: ${res.status}`);
  for (let i = 0; i < 100; i++) {
    const now = await (await fetch(`${BASE_URL}/api/v2/cron-jobs`)).json();
    if (now.items.find((j) => j.id === job.id)?.last_status !== "running") return;
    await new Promise((r) => setTimeout(r, 100));
  }
  assert.fail(`${key} never finished`);
}
const sweep = async () => {
  setColumn("in_progress"); // whatever a Stop did to the lane, the sweep reads a working card
  await runCron("builtin:session-sweep");
};

let taskId;
let runId;
const items = () =>
  db((d) =>
    d
      .prepare(`SELECT * FROM action_item WHERE source = 'session' AND source_ref LIKE ? ORDER BY id`)
      .all(`${taskId}:bg:%`)
  );
const setColumn = (column) =>
  db((d) => d.prepare(`UPDATE task SET column_id = ? WHERE id = ?`).run(column, taskId));
const waitSince = () =>
  db((d) => d.prepare(`SELECT bg_wait_since FROM agent_run WHERE id = ?`).get(runId).bg_wait_since);
const hook = async (event, body) => {
  const res = await fetch(`${BASE_URL}/api/agent-hooks/${event}?run=${runId}`, {
    method: "POST",
    headers: { "content-type": "application/json" },
    body: JSON.stringify(body),
  });
  assert.equal(res.status, 200, `${event} hook: ${res.status}`);
};
const stop = () =>
  hook("Stop", {
    stop_hook_active: false,
    background_tasks: [
      { id: "b-old", type: "shell", status: "running", description: "full test suite" },
      { id: "b-old2", type: "subagent", status: "running", description: "deploy job" },
      { id: "b-watch", type: "monitor", status: "running", description: "artifact watch" },
    ],
  });
/** Push the wait and both tasks `sec` (50 minutes) into the past. */
const age = (sec = 3000) =>
  db((d) => {
    d.prepare(`UPDATE agent_run SET bg_wait_since = bg_wait_since - ? WHERE id = ?`).run(sec, runId);
    d.prepare(`UPDATE background_task SET created_at = created_at - ? WHERE task_id = ?`).run(sec, taskId);
  });

before(async () => {
  await startHost();
  taskId = (await seedTask({ title: "Stuck background task fixture" })).id;
  setColumn("in_progress");
  runId = db((d) =>
    Number(d.prepare(`INSERT INTO agent_run (task_id, status) VALUES (?, 'running')`).run(taskId).lastInsertRowid)
  );
});

after(async () => {
  await stopHost();
});

test("a fresh wait raises nothing", async () => {
  await stop();
  assert.ok(waitSince(), "a Stop holding a live task starts the clock");
  await sweep();
  assert.equal(items().length, 0);
});

test("raises ONE item for the card, naming every long-running background task", async () => {
  age();
  await sweep();
  await sweep(); // a second pass must not duplicate it
  const rows = items();
  assert.equal(rows.length, 1);
  assert.equal(rows[0].source_ref, `${taskId}:bg:${waitSince()}`);
  assert.equal(rows[0].kind, "other");
  assert.equal(rows[0].status, "pending");
  assert.equal(rows[0].task_id, taskId);
  assert.match(rows[0].title, /waited 50m on 2 background tasks/);
  assert.match(rows[0].detail, /full test suite/);
  assert.match(rows[0].detail, /deploy job/);
  assert.doesNotMatch(rows[0].detail, /artifact watch/, "a monitor is armed, not running");
});

test("the nudge's own Stop keeps the clock", async () => {
  const before = waitSince();
  await stop();
  assert.equal(waitSince(), before);
  await sweep();
  assert.deepEqual(items().map((r) => r.status), ["pending"]);
});

test("a user reply closes it, and the next Stop starts the clock again", async () => {
  await hook("UserPromptSubmit", { prompt: "is the deploy hung?" });
  assert.equal(waitSince(), null);
  await sweep();
  assert.deepEqual(items().map((r) => r.status), ["dismissed"]);

  await stop();
  await sweep();
  assert.equal(items().length, 1, "a restarted clock waits its own 30 minutes");

  age();
  await sweep();
  assert.deepEqual(items().map((r) => r.status), ["dismissed", "pending"]);
});

test("closes itself when the card leaves the working columns, and stays closed", async () => {
  setColumn("pending_done");
  await runCron("builtin:session-sweep");
  assert.deepEqual(items().map((r) => r.status), ["dismissed", "dismissed"]);

  await sweep(); // back in a working column, same wait
  assert.deepEqual(items().map((r) => r.status), ["dismissed", "dismissed"], "a dismissed wait is never raised again");
  setColumn("pending_done");
});

test("the bar is settings.stuck_bg_task.minutes", async () => {
  const setMinutes = async (minutes) => {
    const res = await fetch(`${BASE_URL}/api/v2/settings`, {
      method: "PATCH",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ stuck_bg_task: { minutes } }),
    });
    assert.equal(res.status, 200, `settings PATCH: ${res.status}`);
  };
  const pending = () => items().filter((r) => r.status === "pending").length;
  await hook("UserPromptSubmit", { prompt: "carry on" }); // a new wait
  await stop();
  // 51 minutes: the earlier wait started in this same second, and the same
  // backdate would land on its (dismissed) ref.
  age(3060);
  await setMinutes(60);
  try {
    await sweep();
    assert.equal(pending(), 0, "51 minutes is under a 60-minute bar");
  } finally {
    await setMinutes(30);
  }
  await sweep();
  assert.equal(pending(), 1, "and over the default 30");
  setColumn("pending_done");
});
