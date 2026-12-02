// The PTY daemon must RETIRE when the macOS login session it was born in dies
// under it — and stay up when it was born into a dead one.
//
// 2026-10-19: a daemon from Oct 5 outlived its login session. Every child it
// spawned from then on got getpwuid → NULL ("No user exists for uid 502"),
// "Could not resolve host: api.github.com" and a dead keychain, so every task
// session failed at `git push`/`gh` while the board looked healthy — and
// `stackboard restart`, which never touches the daemon, could not fix it. The
// probe is `id -un` (lib/platform/binaries.mjs loginSessionProbe); here a fake
// `id` on PATH answers a name until a flag file appears, then the bare uid.
//   alive, then dead → `retire` frame, an `exit` frame per session, exit 0
//   dead from birth  → keeps serving (a respawn would be born dead too), arms later
import { test, after } from "node:test";
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import net from "node:net";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { daemonCommand } from "./helpers/host.mjs";

// The daemon under test: `node scripts/pty-daemon.mjs`, or `stackboard pty-daemon` (helpers/host.mjs).
const [DAEMON, ...DAEMON_ARGS] = daemonCommand();
const DIR = fs.mkdtempSync(path.join(os.tmpdir(), "sb-daemon-retire-"));
const BIN = path.join(DIR, "bin");
const DEAD = path.join(DIR, "dead");
fs.mkdirSync(BIN);
fs.writeFileSync(
  path.join(BIN, "id"),
  `#!/bin/sh\nif [ -e "${DEAD}" ]; then echo 502; exit 1; fi\necho tester\n`,
  { mode: 0o755 }
);
const spawned = [];

function startDaemon(sock) {
  const child = spawn(DAEMON, DAEMON_ARGS, {
    env: {
      ...process.env,
      PATH: `${BIN}:${process.env.PATH}`,
      STACKBOARD_PTY_SOCK: sock,
      STACKBOARD_LOGIN_PROBE_MS: "40",
      // Keep the ledger rows (lib/process_ledger.mjs) out of ~/.stackboard —
      // keyed off STACKBOARD_DB exactly as the harness keys its own.
      STACKBOARD_DB: path.join(DIR, "db.sqlite"),
    },
    stdio: ["ignore", "pipe", "pipe"],
  });
  child.out = "";
  child.stdout.on("data", (d) => (child.out += d));
  child.stderr.on("data", (d) => (child.out += d));
  child.done = new Promise((r) => child.once("exit", (code) => r(code)));
  spawned.push(child);
  return child;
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
    await new Promise((r) => setTimeout(r, 25));
  }
}

/** A client that keeps its socket open and collects every frame the daemon sends. */
function client(sock) {
  const frames = [];
  const s = net.connect(sock);
  let buf = "";
  s.on("data", (d) => {
    buf += d;
    let i;
    while ((i = buf.indexOf("\n")) >= 0) {
      frames.push(JSON.parse(buf.slice(0, i)));
      buf = buf.slice(i + 1);
    }
  });
  const ready = new Promise((resolve, reject) => {
    s.once("connect", resolve);
    s.once("error", reject);
  });
  return { frames, ready, send: (obj) => s.write(JSON.stringify(obj) + "\n"), close: () => s.destroy() };
}

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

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

const darwinOnly = { skip: process.platform !== "darwin" && "the login-session probe exists on macOS only" };

test("a daemon whose login session dies retires: retire frame, exit per session, exit 0", darwinOnly, async () => {
  const sock = path.join(DIR, "a.sock");
  const daemon = startDaemon(sock);
  await until(() => fs.existsSync(sock), "daemon listening");
  const c = client(sock);
  await c.ready;
  c.send({ t: "spawn", key: 7, file: "/bin/sh", args: ["-c", "sleep 60"], cwd: os.tmpdir(), env: process.env, cols: 80, rows: 24, meta: null });
  await until(() => c.frames.some((f) => f.t === "spawned" && f.key === 7), "spawned frame");
  // The watchdog only acts on a session it SAW alive — wait for that, don't
  // guess a sleep (under the parallel runner the first probe can land late).
  await until(() => /watchdog armed/.test(daemon.out), "first healthy probe");
  fs.writeFileSync(DEAD, "");
  const code = await Promise.race([
    daemon.done,
    sleep(8000).then(() => {
      throw new Error(`daemon outlived the deadline:\n${daemon.out}`);
    }),
  ]);
  assert.equal(code, 0, daemon.out);
  assert.match(daemon.out, /retiring: login session ended/);
  const retire = c.frames.find((f) => f.t === "retire");
  assert.ok(retire, `no retire frame in ${JSON.stringify(c.frames)}`);
  assert.equal(retire.reason, "login session ended");
  const exit = c.frames.find((f) => f.t === "exit" && f.key === 7);
  assert.ok(exit, `no exit frame for the session in ${JSON.stringify(c.frames)}`);
  assert.ok(c.frames.indexOf(retire) < c.frames.indexOf(exit), "retire is announced before the sessions go");
  assert.equal(fs.existsSync(sock), false, "socket unlinked so the client respawns rather than reconnects");
  c.close();
  fs.rmSync(DEAD);
});

test("a session that traps SIGTERM is SIGKILLed after the grace — its exit frame still goes out", darwinOnly, async () => {
  const sock = path.join(DIR, "c.sock");
  const daemon = startDaemon(sock);
  await until(() => fs.existsSync(sock), "daemon listening");
  const c = client(sock);
  await c.ready;
  // What Claude Code's TUI does for longer than the grace. The retire used to
  // exit without this session's frame, and next-server kept the run live: a
  // frozen terminal that ate keystrokes, with no Resume and no notification.
  c.send({ t: "spawn", key: 9, file: "/bin/sh", args: ["-c", 'trap "" TERM; exec sleep 60'], cwd: os.tmpdir(), env: process.env, cols: 80, rows: 24, meta: null });
  await until(() => c.frames.some((f) => f.t === "spawned" && f.key === 9), "spawned frame");
  await until(() => /watchdog armed/.test(daemon.out), "first healthy probe");
  fs.writeFileSync(DEAD, "");
  const code = await Promise.race([
    daemon.done,
    sleep(10000).then(() => {
      throw new Error(`daemon outlived the deadline:\n${daemon.out}`);
    }),
  ]);
  assert.equal(code, 0, daemon.out);
  assert.match(daemon.out, /1 session\(s\) ignored SIGTERM — SIGKILL/);
  const exit = c.frames.find((f) => f.t === "exit" && f.key === 9);
  assert.ok(exit, `no exit frame for the session in ${JSON.stringify(c.frames)}`);
  assert.ok(exit.signal === 9 || exit.exitCode === 137, `not reported as a kill: ${JSON.stringify(exit)}`);
  c.close();
  fs.rmSync(DEAD);
});

test("a daemon born into a dead login session stays up and says so once", darwinOnly, async () => {
  fs.writeFileSync(DEAD, "");
  const sock = path.join(DIR, "b.sock");
  const daemon = startDaemon(sock);
  await until(() => fs.existsSync(sock), "daemon listening");
  // Wait for the notice rather than sleeping a fixed span at it: under the gate's
  // parallel load 300ms is not reliably the 7 probe ticks it reads as, and the
  // test then fails on a daemon that was merely slow to say its line. The sleep
  // AFTER it is the part that has to be a sleep — "says so ONCE" is a claim about
  // what does not happen next.
  await until(() => /probe failing since start/.test(daemon.out), "the start-probe notice");
  await sleep(300); // ≥ 7 more probe ticks — far past three strikes
  assert.equal(await Promise.race([daemon.done, sleep(0).then(() => "alive")]), "alive", daemon.out);
  assert.equal((daemon.out.match(/probe failing since start/g) ?? []).length, 1, daemon.out);
  const c = client(sock);
  await c.ready;
  c.send({ t: "list", reqId: 1 });
  const reply = await until(() => c.frames.find((f) => f.t === "sessions"), "list reply");
  assert.equal(reply.pid, daemon.pid);
  // ...and keeps probing: the first failures may be a boot-time hiccup, so the
  // watchdog arms as soon as the session reads alive.
  fs.rmSync(DEAD);
  await until(() => /watchdog armed/.test(daemon.out), "late arming");
  c.close();
});
