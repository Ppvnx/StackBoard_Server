/**
 * Proves the test harness itself works: an isolated host on the test ports,
 * reachable both directly and through the TLS proxy, running against a temp
 * database, with the seed fixtures landing in it.
 *
 * Everything else in `test/` builds on these two helpers — if this file is red,
 * no other failure in the suite means anything.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { after, before, describe, it } from "node:test";
import Database from "better-sqlite3";
import { BASE_URL, DB_PATH, TLS_URL, api, startHost, stopHost, tlsGet } from "./helpers/host.mjs";
import { PTY_READY_MARKER, seedFixture } from "./helpers/seed.mjs";

const REAL_DB = path.join(os.homedir(), ".stackboard", "db.sqlite");

/**
 * Poll `fn` until it is truthy. The fixture's PTY output reaches the host
 * asynchronously — `seedRun` returns once the daemon has SPAWNED the session,
 * not once its first line has replayed — so reading the buffer straight after
 * seeding races the seeding. Every other file that asserts on the marker polls
 * for it; this one asserted immediately and went red under the gate's load.
 */
async function until(fn, what, timeoutMs = 10_000) {
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    if (await fn()) return;
    if (Date.now() > deadline) throw new Error(`timed out after ${timeoutMs}ms waiting for ${what}`);
    await new Promise((r) => setTimeout(r, 50));
  }
}

describe("test harness", () => {
  let host;
  let fixture;

  before(async () => {
    host = await startHost();
    fixture = await seedFixture({ title: "Smoke fixture" });
  });

  after(async () => {
    await stopHost(host);
  });

  it(`answers on the plain test port (${BASE_URL})`, async () => {
    const res = await fetch(`${BASE_URL}/api/v2/version`);
    assert.equal(res.status, 200);
    assert.equal(typeof (await res.json()).comparable, "boolean");
  });

  it(`answers through the TLS proxy (${TLS_URL})`, async () => {
    const res = await tlsGet("/api/v2/version");
    assert.equal(res.status, 200);
    assert.equal(typeof JSON.parse(res.body).comparable, "boolean");
  });

  it("runs against a temp database, not the user's real board", () => {
    assert.notEqual(path.resolve(DB_PATH), path.resolve(REAL_DB));
    assert.ok(fs.existsSync(DB_PATH), `${DB_PATH} should exist once the host has booted`);

    // The seeded task is in the TEMP file — proof the host wrote there and not
    // to ~/.stackboard/db.sqlite.
    const db = new Database(DB_PATH, { readonly: true });
    try {
      const row = db.prepare("SELECT title, column_id FROM task WHERE id = ?").get(fixture.task.id);
      assert.equal(row?.title, "Smoke fixture");
    } finally {
      db.close();
    }
  });

  it("seeds a repo, a task, a column move and a live run", async () => {
    const { items: repos } = await api("/api/v2/repos");
    assert.ok(
      repos.some((r) => r.id === fixture.repo.id),
      "seeded repo should be registered"
    );

    const { items: tasks } = await api("/api/v2/tasks");
    const task = tasks.find((t) => t.id === fixture.task.id);
    assert.equal(task?.column_id, fixture.column, "seeded task should sit in the moved-to column");

    await until(
      async () => (await api(`/api/runs/${fixture.runId}/buffer`)).data.includes(PTY_READY_MARKER),
      "the fixture session's replay to reach the host"
    );
    const buffer = await api(`/api/runs/${fixture.runId}/buffer`);
    assert.equal(buffer.running, true, "the fixture run's PTY should be live");
    assert.match(buffer.data, new RegExp(PTY_READY_MARKER));
  });
});
