/**
 * Two `npm test` runs at once must not share a temp dir or a port.
 *
 * The regression this pins was destructive, not flaky. The harness used a FIXED
 * `$TMPDIR/stackboard-test` and fixed ports 8452/8453, so a second concurrent
 * run:
 *   - read the first run's `host.json`, and `stopHost` SIGTERMs the pids it
 *     finds there — killing the other run's host, or, once the OS recycled those
 *     pids, an unrelated process. Agent sessions running the suite from a
 *     worktree were repeatedly killed mid-review this way.
 *   - saw the first run's host answering on the shared port and ATTACHED to it,
 *     inheriting its fixtures — the 409 / UNIQUE-constraint failures that look
 *     like real assertion failures and send agents chasing phantom bugs.
 *
 * Only the derivation is asserted here: booting two real hosts to prove it would
 * cost two full Next builds, and the derivation is the whole of the fix.
 */
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { spawn, spawnSync } from "node:child_process";
import { once } from "node:events";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { REPO_ROOT, reapAbandonedRuns, runKey, runPorts } from "./helpers/host.mjs";

describe("test host isolation", () => {
  it("gives every file of ONE run the same key", () => {
    // All test files of a run are forked from the same `node --test` runner, so
    // they share ppid — that is what lets them find each other's host.json.
    assert.equal(runKey(4321), runKey(4321));
  });

  it("gives two concurrent runs different keys, dirs and ports", () => {
    const a = runKey(4321);
    const b = runKey(9876);
    assert.notEqual(a, b, "different runners must not share a key");
    assert.notEqual(runPorts(a).port, runPorts(b).port, "different runs must not share a port");
  });

  it("never lands on the real board's ports", () => {
    // 8442/8443 is the live host. A test run that grabbed those would fight the
    // user's actual board.
    for (const ppid of [0, 1, 4321, 99999, 2 ** 20]) {
      const { port, tlsPort } = runPorts(runKey(ppid));
      assert.ok(port > 8443 || port < 8442, `port ${port} collides with the real board`);
      assert.notEqual(port, 8442);
      assert.notEqual(tlsPort, 8443);
      assert.ok(port >= 10000 && port <= 30000, `port ${port} out of the reserved band`);
      assert.equal(tlsPort, port + 1, "TLS sits directly above HTTP");
    }
  });

  it("is total — a missing ppid still yields a usable pair", () => {
    // process.ppid is always a number in practice, but a derivation that throws
    // or returns NaN would take down every test file at import time.
    const { port, tlsPort } = runPorts(runKey(undefined));
    assert.ok(Number.isInteger(port) && Number.isInteger(tlsPort));
    assert.equal(tlsPort, port + 1);
  });
});

describe("abandoned test runs", () => {
  // The real daemon, on a socket (and a ledger dir, via STACKBOARD_DB) inside
  // a temp root — spawned the way the harness spawns it, so the sweep meets the
  // same process group and command line it will meet in anger.
  const spawnDaemon = (dir) =>
    spawn(process.execPath, [path.join(REPO_ROOT, "scripts", "pty-daemon.mjs")], {
      cwd: REPO_ROOT,
      env: {
        ...process.env,
        STACKBOARD_PTY_SOCK: path.join(dir, "pty.sock"),
        STACKBOARD_DB: path.join(dir, "db.sqlite"),
      },
      detached: true,
      stdio: "ignore",
    });

  it("reaps the daemon a run that died without stopHost left behind, and leaves a live run alone", async () => {
    const root = fs.mkdtempSync(path.join(os.tmpdir(), "sb-reap-"));
    const dead = path.join(root, "stackboard-test-dead");
    const live = path.join(root, "stackboard-test-live");
    fs.mkdirSync(dead, { recursive: true });
    fs.mkdirSync(live, { recursive: true });
    const orphan = spawnDaemon(dead);
    const kept = spawnDaemon(live);
    const exited = once(orphan, "exit");
    try {
      // Both listening, so the orphan dies through its own SIGTERM handler (a
      // clean exit 0) rather than by default disposition mid-boot.
      const deadline = Date.now() + 10_000;
      while (![dead, live].every((d) => fs.existsSync(path.join(d, "pty.sock")))) {
        assert.ok(Date.now() < deadline, "daemons never came up");
        await new Promise((r) => setTimeout(r, 50));
      }
      // A booter pid that is certainly gone: a process we just watched exit.
      const deadBooter = spawnSync(process.execPath, ["-e", "0"]).pid;
      fs.writeFileSync(path.join(dead, "host.json"), JSON.stringify({ bootPid: deadBooter, daemonPid: orphan.pid }));
      fs.writeFileSync(path.join(live, "host.json"), JSON.stringify({ bootPid: process.pid, daemonPid: kept.pid }));

      reapAbandonedRuns(root);

      const [code] = await Promise.race([
        exited,
        new Promise((_, reject) => setTimeout(() => reject(new Error("orphan daemon survived the sweep")), 10_000)),
      ]);
      assert.equal(code, 0, "the orphan shut down through its own SIGTERM handler");
      assert.ok(!fs.existsSync(dead), "the abandoned run's dir is removed");
      assert.ok(fs.existsSync(path.join(live, "host.json")), "a run whose booter is alive is untouched");
      assert.equal(kept.exitCode, null, "its daemon keeps running");
    } finally {
      for (const d of [orphan, kept]) {
        try {
          process.kill(-d.pid, "SIGKILL");
        } catch {
          // already gone
        }
      }
      fs.rmSync(root, { recursive: true, force: true });
    }
  });
});
