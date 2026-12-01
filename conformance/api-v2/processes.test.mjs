/**
 * The v2 processes group: the hosts and PTY daemons StackBoard started, off the
 * process ledger, and the one manual way to stop a stray.
 *
 * Against the isolated harness host — whose supervisor and daemon register in
 * the ledger beside the harness's temp STACKBOARD_DB, exactly as the real board's
 * do beside ~/.stackboard/db.sqlite — so "this host lists itself as `self` and
 * its daemon as `connected`" is asserted against a REAL supervisor and a REAL
 * daemon, not a fixture. Strays are stood up as throwaway node processes with
 * hand-written rows, which is the only way to have one deterministically.
 */
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { after, before, describe, it } from "node:test";
import { BASE_URL, api, startHost, stopHost } from "../helpers/host.mjs";
import { processesDir } from "../../lib/paths.mjs";

let host;
let dir;
const strays = [];

before(async () => {
  host = await startHost();
  dir = processesDir({ STACKBOARD_DB: host.dbPath });
});
after(async () => {
  for (const c of strays) {
    try {
      c.kill("SIGKILL");
    } catch {
      /* gone */
    }
  }
  await stopHost(host);
});

async function status(method, pathname) {
  const res = await fetch(`${BASE_URL}${pathname}`, { method });
  const body = await res.json().catch(() => null);
  return { status: res.status, body };
}

/** A process that lives until signalled, plus its exit promise. */
function idle() {
  const c = spawn(process.execPath, ["-e", "setInterval(() => {}, 1e6)"], { stdio: "ignore" });
  strays.push(c);
  c.done = new Promise((r) => c.once("exit", (code, sig) => r(sig ?? code)));
  return c;
}
const writeRow = (kind, rec) =>
  fs.writeFileSync(path.join(dir, `${kind}-${rec.pid}.json`), JSON.stringify({ kind, started_at: Date.now(), ...rec }));

async function until(fn, what, ms = 8000) {
  const t0 = Date.now();
  for (;;) {
    const v = await fn();
    if (v) return v;
    if (Date.now() - t0 > ms) throw new Error(`timed out waiting for ${what}`);
    await new Promise((r) => setTimeout(r, 100));
  }
}

describe("GET /api/v2/processes", () => {
  it("lists this host as self and its daemon as connected", async () => {
    const { hosts, pty_daemons } = await api("/api/v2/processes");
    const me = hosts.filter((h) => h.self);
    assert.equal(me.length, 1, JSON.stringify(hosts));
    assert.equal(me[0].mode, "dev");
    assert.equal(me[0].port, host.port);
    assert.equal(me[0].pid, host.hostPid, "the supervisor the harness spawned");
    const mine = pty_daemons.filter((d) => d.connected);
    assert.equal(mine.length, 1, JSON.stringify(pty_daemons));
    assert.equal(mine[0].pid, host.daemonPid);
    assert.equal(mine[0].sock, host.ptySock);
  });

  it("prunes a row whose process is gone", async () => {
    const dead = spawn(process.execPath, ["-e", ""], { stdio: "ignore" });
    await new Promise((r) => dead.once("exit", r));
    writeRow("pty_daemon", { pid: dead.pid, sock: "/nowhere.sock", sessions: [] });
    const { pty_daemons } = await api("/api/v2/processes");
    assert.ok(!pty_daemons.some((d) => d.pid === dead.pid), "dead row not listed");
    assert.ok(!fs.existsSync(path.join(dir, `pty_daemon-${dead.pid}.json`)), "and its file is gone");
  });
});

describe("DELETE /api/v2/processes/{kind}/{pid}", () => {
  it("stops a stray host through its supervisor and the row goes once it is dead", async () => {
    const sup = idle();
    writeRow("host", { pid: sup.pid, worker_pid: sup.pid, port: 1, mode: "prod", root: "/nowhere" });
    const listed = (await api("/api/v2/processes")).hosts.find((h) => h.pid === sup.pid);
    assert.ok(listed, "stray listed");
    assert.equal(listed.self, false);

    const stopped = await api(`/api/v2/processes/host/${sup.pid}`, { method: "DELETE" });
    assert.deepEqual(stopped, { kind: "host", pid: sup.pid, signalled: [sup.pid] });
    assert.equal(await sup.done, "SIGTERM");
    await until(async () => !(await api("/api/v2/processes")).hosts.some((h) => h.pid === sup.pid), "row pruned");
  });

  it("signals an orphaned worker directly when its supervisor is already gone", async () => {
    const worker = idle();
    const deadSup = spawn(process.execPath, ["-e", ""], { stdio: "ignore" });
    await new Promise((r) => deadSup.once("exit", r));
    writeRow("host", { pid: deadSup.pid, worker_pid: worker.pid, port: 2, mode: "dev", root: "/nowhere" });
    const stopped = await api(`/api/v2/processes/host/${deadSup.pid}`, { method: "DELETE" });
    assert.deepEqual(stopped.signalled, [worker.pid]);
    assert.equal(await worker.done, "SIGTERM");
  });

  it("stops a stray daemon", async () => {
    const d = idle();
    writeRow("pty_daemon", { pid: d.pid, sock: "/stray.sock", sessions: [] });
    const stopped = await api(`/api/v2/processes/pty_daemon/${d.pid}`, { method: "DELETE" });
    assert.deepEqual(stopped.signalled, [d.pid]);
    assert.equal(await d.done, "SIGTERM");
  });

  it("409s this host and the connected daemon — those are `stackboard stop`'s", async () => {
    const mine = await api("/api/v2/processes");
    const me = mine.hosts.find((h) => h.self);
    const daemon = mine.pty_daemons.find((d) => d.connected);
    assert.equal((await status("DELETE", `/api/v2/processes/host/${me.pid}`)).status, 409);
    assert.equal((await status("DELETE", `/api/v2/processes/pty_daemon/${daemon.pid}`)).status, 409);
    assert.equal((await api("/api/v2/version")).comparable !== undefined, true, "host still answering");
  });

  it("404s a pid the ledger does not hold, and an unknown kind", async () => {
    // An alive pid that is NOT in the ledger must never be signalled.
    const bystander = idle();
    assert.equal((await status("DELETE", `/api/v2/processes/host/${bystander.pid}`)).status, 404);
    assert.equal(bystander.exitCode, null, "bystander untouched");
    assert.equal((await status("DELETE", `/api/v2/processes/cron/${bystander.pid}`)).status, 404);
    assert.equal((await status("DELETE", `/api/v2/processes/host/abc`)).status, 400);
  });
});

describe("GET /api/v2/processes/activity", () => {
  it("lists this host's own tree with CPU and memory", async () => {
    const first = await api("/api/v2/processes/activity");
    assert.equal(first.window_ms, null, "the first read of the process has nothing to be a delta against");
    assert.ok(first.cpu_cores > 0);
    assert.ok(first.total_mem > 0, "what an rss is a share of");

    // The harness host IS a supervisor + a worker in the ledger, so both are
    // rows here — and the supervisor is a root with the worker under it.
    const me = first.rows.find((r) => r.kind === "host" && r.self);
    assert.ok(me, `no self host row among ${first.rows.length} rows`);
    assert.equal(me.depth, 0);
    const worker = first.rows.find((r) => r.kind === "server" && r.ppid === me.pid);
    assert.ok(worker, "the worker is not under its supervisor");
    assert.ok(worker.depth > me.depth);
    assert.ok(worker.rss > 0, "a live next-server has resident memory");

    // A second read covers the span since the first, so the percentages exist.
    const second = await api("/api/v2/processes/activity");
    assert.ok(second.window_ms > 0);
    assert.ok(second.sampled_at >= first.sampled_at);
    const workerAgain = second.rows.find((r) => r.pid === worker.pid);
    assert.equal(typeof workerAgain.cpu, "number");
    assert.ok(workerAgain.cpu >= 0);
  });

  it("answers a closed tree — every row is a root or hangs off one listed above it", async () => {
    // What keeps an unrelated `claude` in somebody's own terminal off this page
    // is that a row is only here if a root reached it. (Which processes ARE
    // roots is the pure leaf's half: test/process-activity.test.mjs.)
    const { rows } = await api("/api/v2/processes/activity");
    const seen = new Set();
    for (const r of rows) {
      if (r.depth > 0) assert.ok(seen.has(r.ppid), `pid ${r.pid} (${r.name}) has no parent above it`);
      seen.add(r.pid);
    }
    assert.ok(rows.some((r) => r.depth === 0), "no roots at all");
  });
});
