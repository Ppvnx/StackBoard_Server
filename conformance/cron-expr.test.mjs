/**
 * lib/cron_expr `cronDue` — the engine's "did a scheduled second occur since
 * the last start?" check. Pinned because the scan now rejects a non-matching
 * second on integer arithmetic (no Date per second); the 5-field (seconds=0)
 * and 6-field forms must still agree with a plain clock match.
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { cronDue, firesSubMinute, nextRuns } from "../lib/cron_expr.ts";

// A local-time minute boundary, as unix seconds.
const minute0 = (() => {
  const d = new Date();
  d.setSeconds(0, 0);
  return Math.floor(d.getTime() / 1000);
})();

test("5-field: due once per minute, deduped on last_started_at", () => {
  assert.equal(cronDue("* * * * *", minute0 - 30, minute0 + 5), true);
  assert.equal(cronDue("* * * * *", minute0, minute0 + 5), false);
  assert.equal(cronDue("* * * * *", minute0 + 1, minute0 + 59), false);
  assert.equal(cronDue("* * * * *", null, minute0 + 59), true);
});

test("6-field: */30 fires at :00 and :30 only", () => {
  assert.equal(cronDue("*/30 * * * * *", minute0 + 1, minute0 + 29), false);
  assert.equal(cronDue("*/30 * * * * *", minute0 + 1, minute0 + 30), true);
  assert.equal(cronDue("*/30 * * * * *", minute0 + 30, minute0 + 59), false);
  assert.equal(firesSubMinute("*/30 * * * * *"), true);
  assert.equal(firesSubMinute("* * * * *"), false);
});

test("clock fields still gate: an hourly job is not due mid-hour", () => {
  const d = new Date(minute0 * 1000);
  const expr = `${(d.getMinutes() + 30) % 60} * * * *`;
  assert.equal(cronDue(expr, minute0 - 60, minute0 + 59), false);
  // and nextRuns agrees on what the next fire is
  const [next] = nextRuns(expr, 1, d);
  assert.equal(cronDue(expr, minute0, Math.floor(next.getTime() / 1000) + 1), true);
});
