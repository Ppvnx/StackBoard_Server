/**
 * What the four review queues do with a row nobody approved or cancelled —
 * `settings.*.on_timeout`.
 *
 * `hold` is the default: nothing leaves the queue without an approval, so a row
 * that is already overdue stays `pending` through the sweep. `post` fires it.
 * This pins `hold` and `reject`, the two branches that do NOT dial out — the
 * posting branch would reach Slack / GitHub / Jira for real.
 *
 * The settings are flipped back to `hold` (the default) afterwards: parallel
 * test files share one host, and a queue left on `reject` would silently cancel
 * their rows.
 */
import assert from "node:assert/strict";
import { after, before, describe, it } from "node:test";
import Database from "better-sqlite3";
import { BASE_URL, DB_PATH, startHost, stopHost } from "./helpers/host.mjs";
import { seedTask } from "./helpers/seed.mjs";

const onTimeout = (value) =>
  fetch(`${BASE_URL}/api/v2/settings`, {
    method: "PATCH",
    headers: { "content-type": "application/json" },
    body: JSON.stringify({
      slack: { send_on_timeout: value, pr_comment_on_timeout: value },
      jira: { update_on_timeout: value },
      gmail: { send_on_timeout: value },
    }),
  });

function withDb(fn) {
  const db = new Database(DB_PATH);
  try {
    return fn(db);
  } finally {
    db.close();
  }
}

/** Run one builtin cron job now and wait for it to leave `running`. */
async function runCron(key) {
  const jobs = await (await fetch(`${BASE_URL}/api/v2/cron-jobs`)).json();
  const job = jobs.items.find((j) => j.key === key);
  assert.ok(job, `no cron job ${key}`);
  const res = await fetch(`${BASE_URL}/api/v2/cron-jobs/${job.id}/run`, { method: "POST" });
  assert.equal(res.status, 200, `could not start ${key}`);
  for (let i = 0; i < 100; i++) {
    const now = await (await fetch(`${BASE_URL}/api/v2/cron-jobs`)).json();
    if (now.items.find((j) => j.id === job.id)?.last_status !== "running") return;
    await new Promise((r) => setTimeout(r, 100));
  }
  assert.fail(`${key} never finished`);
}

const SWEEPS = [
  "builtin:slack-queue-sweep",
  "builtin:pr-comment-queue-sweep",
  "builtin:jira-update-queue-sweep",
  "builtin:gmail-queue-sweep",
];

describe("review queues: on_timeout", () => {
  let taskId;
  /** This file's own seeded row per queue, by id: parallel files queue rows in
   *  the same three tables, so "the newest row" is not necessarily ours. */
  const ids = {};

  /** The three seeded rows' current statuses. */
  const statuses = () =>
    withDb((db) => ({
      slack: db.prepare(`SELECT status FROM slack_sent WHERE id = ?`).get(ids.slack)?.status,
      pr: db.prepare(`SELECT status FROM pr_comment WHERE id = ?`).get(ids.pr)?.status,
      jira: db.prepare(`SELECT status FROM jira_update WHERE id = ?`).get(ids.jira)?.status,
      gmail: db.prepare(`SELECT status FROM gmail_sent WHERE id = ?`).get(ids.gmail)?.status,
    }));

  before(async () => {
    await startHost();
    // `hold` FIRST, then seed: these rows go in already overdue and the
    // per-minute sweeps run on their own, so whatever policy is live between
    // the seed and the first assertion is the one that gets to them. Under
    // `post` (where a parallel file may have left them) a due row would be sent
    // for real; under `reject` it would be cancelled before this file ever
    // looked at it. `hold` is the one policy that leaves it alone.
    assert.equal((await onTimeout("hold")).status, 200);
    taskId = (await seedTask({ title: "queue timeout" })).id;
    withDb((db) => {
      const due = Math.floor(Date.now() / 1000) - 60;
      ids.slack = db
        .prepare(
          `INSERT INTO slack_sent (channel, text, status, fire_at) VALUES ('C1', 'hi', 'pending', ?)`
        )
        .run(due).lastInsertRowid;
      ids.pr = db
        .prepare(
          `INSERT INTO pr_comment (pr_url, body, action, status, fire_at)
             VALUES ('https://github.com/acme/app/pull/1', 'note', 'comment', 'pending', ?)`
        )
        .run(due).lastInsertRowid;
      ids.jira = db
        .prepare(
          `INSERT INTO jira_update (task_id, jira_key, kind, body, context_hash, status, fire_at)
             VALUES (?, 'ABC-1', 'comment', 'note', 'hash-timeout', 'pending', ?)`
        )
        .run(taskId, due).lastInsertRowid;
      ids.gmail = db
        .prepare(
          `INSERT INTO gmail_sent (thread_id, to_addr, subject, text, status, fire_at)
             VALUES ('t1', 'grace@example.com', 'Re: hi', 'note', 'pending', ?)`
        )
        .run(due).lastInsertRowid;
    });
  });

  after(async () => {
    await onTimeout("hold");
    await stopHost();
  });

  it("holds the due row in each queue when on_timeout is hold", async () => {
    for (const key of SWEEPS) await runCron(key);
    assert.deepEqual(statuses(), {
      slack: "pending",
      pr: "pending",
      jira: "pending",
      gmail: "pending",
    });
  });

  it("cancels the due row in each queue instead of sending it", async () => {
    // Flipped here and not in `before`, so the window in which an unattended
    // per-minute sweep could reach these rows is this test's own.
    assert.equal((await onTimeout("reject")).status, 200);
    for (const key of SWEEPS) await runCron(key);
    assert.deepEqual(statuses(), {
      slack: "cancelled",
      pr: "cancelled",
      jira: "cancelled",
      gmail: "cancelled",
    });
  });
});
