// The PTY daemon must HAND OFF to a live incumbent, never displace it.
//
// scripts/pty-daemon.mjs used to unlink the socket path unconditionally and
// trust listen() to fail with EADDRINUSE if a daemon was live. On POSIX it does
// not fail: the incumbent keeps its now-unnamed inode, the newcomer binds the
// freed path, and every session the incumbent holds is stranded — the board
// writes them off as stale-on-restart while the claude processes keep running.
// This pins the three startup cases against a REAL daemon on a temp socket:
//   live incumbent  → newcomer exits 0, incumbent still answers `list`
//   stale inode     → (incumbent SIGKILLed) newcomer unlinks it and listens
//   absent          → newcomer listens
import { test, before, after } from "node:test";
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import net from "node:net";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { daemonCommand } from "./helpers/host.mjs";

// The daemon under test: `node scripts/pty-daemon.mjs`, or `stackboard pty-daemon` (helpers/host.mjs).
const [DAEMON, ...DAEMON_ARGS] = daemonCommand();
const DIR = fs.mkdtempSync(path.join(os.tmpdir(), "sb-daemon-handoff-"));
const SOCK = path.join(DIR, "pty.sock");
const spawned = [];

function startDaemon() {
  const child = spawn(DAEMON, DAEMON_ARGS, {
    env: { ...process.env, STACKBOARD_PTY_SOCK: SOCK },
    stdio: ["ignore", "pipe", "pipe"],
  });
  child.out = "";
  child.stdout.on("data", (d) => (child.out += d));
  child.stderr.on("data", (d) => (child.out += d));
  child.done = new Promise((r) => child.once("exit", (code) => r(code)));
  spawned.push(child);
  return child;
}

/** One `list` round-trip over the socket; resolves the daemon's reply. */
function list() {
  return new Promise((resolve, reject) => {
    const s = net.connect(SOCK);
    let buf = "";
    s.on("error", reject);
    s.on("data", (d) => {
      buf += d;
      const i = buf.indexOf("\n");
      if (i >= 0) {
        s.destroy();
        resolve(JSON.parse(buf.slice(0, i)));
      }
    });
    s.on("connect", () => s.write(JSON.stringify({ t: "list", reqId: 1 }) + "\n"));
  });
}

async function until(fn, what, ms = 5000) {
  const t0 = Date.now();
  for (;;) {
    try {
      const v = await fn();
      if (v) return v;
    } catch {
      /* not yet */
    }
    if (Date.now() - t0 > ms) throw new Error(`timed out waiting for ${what}`);
    await new Promise((r) => setTimeout(r, 50));
  }
}

after(() => {
  for (const c of spawned) {
    try {
      c.kill("SIGKILL");
    } catch {
      /* gone */
    }
  }
  fs.rmSync(DIR, { recursive: true, force: true });
});

let incumbent;
before(async () => {
  incumbent = startDaemon();
  await until(list, "incumbent to listen");
});

test("a newcomer exits and leaves a live incumbent on the socket", async () => {
  const newcomer = startDaemon();
  const code = await Promise.race([
    newcomer.done,
    new Promise((r) => setTimeout(() => r("still running"), 5000)),
  ]);
  assert.equal(code, 0, `newcomer should exit 0, got ${code}: ${newcomer.out}`);
  assert.match(newcomer.out, /already live/);
  assert.equal(incumbent.exitCode, null, "incumbent must still be alive");
  const reply = await list();
  assert.equal(reply.t, "sessions", "incumbent still answers on the socket");
  assert.doesNotMatch(incumbent.out, /EADDRINUSE|server error/);
});

test("a stale inode (SIGKILLed incumbent) is unlinked and the newcomer listens", async () => {
  incumbent.kill("SIGKILL");
  await incumbent.done;
  assert.ok(fs.existsSync(SOCK), "SIGKILL leaves the socket file behind");
  const next = startDaemon();
  await until(list, "newcomer to take over the stale socket");
  assert.equal(next.exitCode, null);
  assert.match(next.out, /listening on/);
  next.kill("SIGTERM");
  await next.done;
});

test("an absent socket is simply bound", async () => {
  assert.ok(!fs.existsSync(SOCK), "SIGTERM shutdown removed the socket file");
  const fresh = startDaemon();
  await until(list, "daemon to listen on an absent path");
  assert.match(fresh.out, /listening on/);
  fresh.kill("SIGTERM");
  await fresh.done;
});
