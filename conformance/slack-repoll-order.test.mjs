/**
 * The late-reply re-poll's HOT TIER (step 3 of `fetchActivity`,
 * lib/slack_activity): within the one per-minute slice, a thread an action item
 * is pending on is re-read before the rotation's stalest.
 *
 * Why this is the thing pinned: everything downstream of the poll reads the
 * row's STORED messages — `sweepRepliedSlackItems` closes a pending `reply`
 * item off a message of the user's own — so a thread that isn't re-read cannot
 * close its item however fast the user answered in Slack. The ordering is the
 * whole mechanism, and it is one ORDER BY, so it is mirrored here verbatim
 * against an in-memory DB (the test/jira-sync-candidates.test.mjs precedent).
 * A divergence here means the query moved.
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import Database from "better-sqlite3";

const REPOLL_SQL = `SELECT channel, thread_ts, channel_name, kind FROM slack_activity a
          WHERE kind IN ('mention', 'participating', 'channel') AND thread_ts IS NOT NULL
            AND created_at >= ?
          ORDER BY EXISTS (
                     SELECT 1 FROM action_item i
                      WHERE i.status = 'pending' AND i.source = 'slack'
                        AND CAST(i.source_ref AS INTEGER) = a.id
                   ) DESC,
                   fetched_at ASC
          LIMIT ?`;

function seed() {
  const db = new Database(":memory:");
  db.exec(`
    CREATE TABLE slack_activity (
      id INTEGER PRIMARY KEY, kind TEXT, channel TEXT, channel_name TEXT,
      thread_ts TEXT, created_at INTEGER, fetched_at INTEGER);
    CREATE TABLE action_item (
      id INTEGER PRIMARY KEY, status TEXT, source TEXT, source_ref TEXT);
  `);
  const row = db.prepare(
    `INSERT INTO slack_activity (id, kind, channel, channel_name, thread_ts, created_at, fetched_at)
     VALUES (?, ?, ?, NULL, ?, 1000, ?)`
  );
  //  id  kind             channel  thread_ts   fetched_at (lower = staler)
  row.run(1, "mention", "C1", "1.1", 10); // stalest, cold
  row.run(2, "mention", "C2", "2.2", 90); // freshest, HOT (ref carries the message ts)
  row.run(3, "channel", "C3", "3.3", 50); // mid, HOT (legacy bare ref)
  row.run(4, "participating", "C4", "4.4", 20); // cold: its item is resolved
  row.run(5, "mention", "C5", "5.5", 30); // cold: the matching ref is a GMAIL item
  const item = db.prepare(
    `INSERT INTO action_item (status, source, source_ref) VALUES (?, ?, ?)`
  );
  item.run("pending", "slack", "2:1781804052.238179");
  item.run("pending", "slack", "3");
  item.run("done", "slack", "4:1781804052.238179");
  item.run("pending", "gmail", "5:198f2c0a1b2c3d4e");
  return db;
}

const order = (db, limit) =>
  db.prepare(REPOLL_SQL).all(0, limit).map((r) => r.channel);

test("a thread with a pending action item is re-polled before the stalest cold one", () => {
  const db = seed();
  // Hot first (stalest hot first within the tier), then the cold rotation.
  assert.deepEqual(order(db, 10), ["C3", "C2", "C1", "C4", "C5"]);
});

test("the hot tier comes out of the same slice — a small cap spends it on the items", () => {
  const db = seed();
  assert.deepEqual(order(db, 2), ["C3", "C2"]);
});

test("only a PENDING slack item makes a thread hot", () => {
  const db = seed();
  // C4's item is resolved and C5's belongs to Gmail (whose ref prefix collides
  // with a slack_activity id) — both stay in the cold stalest-first rotation.
  const cold = order(db, 10).slice(2);
  assert.deepEqual(cold, ["C1", "C4", "C5"]);
});

test("a resolved item stops keeping its thread hot", () => {
  const db = seed();
  db.prepare(`UPDATE action_item SET status = 'done' WHERE source_ref = '3'`).run();
  assert.deepEqual(order(db, 2), ["C2", "C1"]);
});
