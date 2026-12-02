/**
 * When a quiet fleet says so — the `oneshot` status probe and the rule behind
 * the notification.
 *
 * The outage both exist for is silent by construction: every one-shot consumer
 * fails safe and retries on its next cron pass, so a dead gateway looks exactly
 * like a quiet board. `gateway.acme.dev` went NXDOMAIN on 2026-10-24 and
 * nothing proposed an action item for two days.
 *
 * The THRESHOLD is what the probe is about: one or two failures are a flake the
 * in-call retry already covered and must not raise an alarm; three in a row is
 * the gateway, and a success resets it. How often it SAYS so is no longer here —
 * one unread row per outage, `createNotification`'s `once` (test/notify-once).
 */
import assert from "node:assert/strict";
import { after, before, describe, it } from "node:test";
import Database from "better-sqlite3";
import { api, DB_PATH, startHost, stopHost } from "./helpers/host.mjs";
import { ONESHOT_FAIL_THRESHOLD } from "../lib/oneshot_health.mjs";

/** One run row. `ok: false` carries a reason, as the real writer does. Written
 *  straight to the table (`seedNotification`'s precedent): no HTTP route writes
 *  an `oneshot_run`, and the alternative is billing real model calls to fail. */
function seedOneshotRun(ok, reason = null) {
  const db = new Database(DB_PATH);
  try {
    db.prepare(
      `INSERT INTO oneshot_run (agent_id, started_at, duration_ms, ok, reason, launcher, model)
       VALUES ('harness_probe', unixepoch(), 8, ?, ?, 'api-sonnet', 'test-model')`
    ).run(ok ? 1 : 0, ok ? null : reason);
  } finally {
    db.close();
  }
}

const probe = async () =>
  (await api("/api/v2/status?refresh=oneshot")).items.find((c) => c.id === "oneshot");

before(async () => {
  await startHost();
});

after(async () => {
  await stopHost();
});

describe("the oneshot status probe", () => {
  it("reads ok until the failures pile up, then names the reason", async () => {
    seedOneshotRun(true);
    assert.equal((await probe()).ok, true, "a successful call is not an outage");

    seedOneshotRun(false, "fetch error: fetch failed");
    seedOneshotRun(false, "fetch error: fetch failed");
    assert.equal((await probe()).ok, true, "two failures are a flake, not the gateway");

    seedOneshotRun(false, "fetch error: fetch failed");
    const down = await probe();
    assert.equal(down.ok, false, "three in a row is the gateway");
    assert.match(down.detail, /3 consecutive failures/);
    assert.match(down.detail, /fetch failed/, "the probe must carry WHY");
    assert.ok(down.hint, "a failing probe without a next step is half a probe");

    seedOneshotRun(true);
    assert.equal((await probe()).ok, true, "one answer clears the streak");
  });
});
