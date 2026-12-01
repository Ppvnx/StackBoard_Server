/**
 * An EMOJI is a reply. A `reply` action item the user answered with a 👍 in
 * Slack closes itself, exactly as one they typed an answer to does
 * (`reactedSince` / `sweepRepliedSlackItems`, lib/action_items) — and the DM
 * carrying it is re-read even on a minute where nothing new was indexed, which
 * is the only way the reaction ever reaches the stored messages the sweep reads
 * (step 4's hot tier, lib/slack_activity).
 *
 * Both halves are mirrored here — the predicate as a copy, the query verbatim
 * against an in-memory DB (the test/slack-repoll-order.test.mjs precedent) —
 * because a reaction leaves no message behind: get either wrong and the item
 * just sits pending, with nothing in a log to say why.
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import Database from "better-sqlite3";

// lib/action_items reactedSince
const reactedSince = (msgs, ts) => msgs.some((m) => m.reacted && Number(m.ts) >= ts);

const HOT_DM_SQL = `SELECT channel FROM slack_activity a
                WHERE kind = 'dm'
                  AND EXISTS (
                        SELECT 1 FROM action_item i
                         WHERE i.status = 'pending' AND i.source = 'slack'
                           AND i.kind = 'reply'
                           AND CAST(i.source_ref AS INTEGER) = a.id
                      )
                ORDER BY fetched_at ASC
                LIMIT ?`;

test("a reaction on the asking message answers it; one before does not", () => {
  const asked = 1781804052.238179;
  const msgs = [
    { ts: "1781804000.000100", reacted: true }, // an older message of theirs
    { ts: String(asked), reacted: true }, // 👍 on the ask itself
  ];
  assert.equal(reactedSince(msgs, asked), true);
  assert.equal(reactedSince([msgs[0]], asked), false, "an earlier 👍 is not this answer");
  assert.equal(reactedSince([{ ts: String(asked) }], asked), false, "nobody reacted");
});

test("a DM with a pending item is hot; stalest first, bounded", () => {
  const db = new Database(":memory:");
  db.exec(`
    CREATE TABLE slack_activity (id INTEGER PRIMARY KEY, kind TEXT, channel TEXT, fetched_at INTEGER);
    CREATE TABLE action_item (id INTEGER PRIMARY KEY, status TEXT, kind TEXT, source TEXT, source_ref TEXT);
  `);
  const row = db.prepare(`INSERT INTO slack_activity VALUES (?, ?, ?, ?)`);
  row.run(1, "dm", "D1", 90); // freshest, HOT (ref carries the message ts)
  row.run(2, "dm", "D2", 10); // stalest, HOT (legacy bare ref)
  row.run(3, "dm", "D3", 20); // cold: its item is done
  row.run(4, "mention", "C4", 5); // not a DM — step 3 owns it
  row.run(5, "dm", "D5", 1); // cold: its pending item is a `task`, not a `reply`
  const item = db.prepare(
    `INSERT INTO action_item (status, kind, source, source_ref) VALUES (?, ?, ?, ?)`
  );
  item.run("pending", "reply", "slack", "1:1781804052.238179");
  item.run("pending", "reply", "slack", "2");
  item.run("done", "reply", "slack", "3:1781804052.238179");
  item.run("pending", "reply", "slack", "4:1781804052.238179");
  item.run("pending", "task", "slack", "5:1781804052.238179");

  const hot = (limit) => db.prepare(HOT_DM_SQL).all(limit).map((r) => r.channel);
  assert.deepEqual(hot(10), ["D2", "D1"]);
  assert.deepEqual(hot(1), ["D2"], "the cap takes the stalest");
  db.close();
});
