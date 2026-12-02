// The PTY daemon keeps its row in the process ledger current — on listen, on
// every spawn and exit, and gone on shutdown — and names itself on `list`, which
// is how a host tells the daemon it is connected to from a stray. Against a
// REAL daemon on a temp socket, with the ledger keyed beside a temp
// STACKBOARD_DB exactly as the harness and the real board key theirs.
import { test, after } from "node:test";
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import net from "node:net";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { processesDir } from "../lib/paths.mjs";

const REPO = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const DIR = fs.mkdtempSync(path.join(os.tmpdir(), "sb-daemon-ledger-"));
const SOCK = path.join(DIR, "pty.sock");
const ENV = { ...process.env, STACKBOARD_PTY_SOCK: SOCK, STACKBOARD_DB: path.join(DIR, "db.sqlite") };
const LEDGER = processesDir(ENV);

const daemon = spawn(process.execPath, [path.join(REPO, "scripts", "pty-daemon.mjs")], { env: ENV, stdio: "ignore" });
const daemonDone = new Promise((r) => daemon.once("exit", r));
const ROW = path.join(LEDGER, `pty_daemon-${daemon.pid}.json`);

after(async () => {
  try {
    daemon.kill("SIGKILL");
  } catch {
    /* gone */
  }
  fs.rmSync(DIR, { recursive: true, force: true });
});

/** One request/reply over the socket; `waitFor` picks the reply type. */
function ask(msg, waitFor = "sessions") {
  return new Promise((resolve, reject) => {
    const s = net.connect(SOCK);
    let buf = "";
    s.on("error", reject);
    s.on("connect", () => s.write(JSON.stringify({ reqId: 1, ...msg }) + "\n"));
    s.on("data", (d) => {
      buf += d;
      let i;
      while ((i = buf.indexOf("\n")) >= 0) {
        const line = JSON.parse(buf.slice(0, i));
        buf = buf.slice(i + 1);
        if (line.t === waitFor) {
          s.destroy();
          resolve(line);
        }
      }
    });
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
const row = () => JSON.parse(fs.readFileSync(ROW, "utf8"));

test("registers on listen, names itself on `list`", async () => {
  const reply = await until(() => ask({ t: "list" }), "the daemon to listen");
  assert.equal(reply.pid, daemon.pid, "`list` carries the daemon's own pid");
  await until(() => fs.existsSync(ROW), "the ledger row");
  assert.deepEqual(row(), { ...row(), kind: "pty_daemon", pid: daemon.pid, sock: SOCK, sessions: [] });
  assert.equal(typeof row().started_at, "number");
});

test("a spawn and an exit each rewrite the row's sessions", async () => {
  const spawned = await ask(
    { t: "spawn", key: 7, file: "cat", args: [], cwd: DIR, env: ENV, cols: 80, rows: 24, meta: { taskId: 42, cwd: DIR } },
    "spawned"
  );
  assert.equal(spawned.key, 7);
  const held = await until(() => row().sessions.length === 1 && row(), "the session on the ledger");
  assert.deepEqual(held.sessions[0], { ...held.sessions[0], key: 7, pid: spawned.pid, task_id: 42, cwd: DIR });
  await ask({ t: "kill", key: 7 }, "exit");
  await until(() => row().sessions.length === 0, "the session off the ledger");
});

test("unregisters on SIGTERM", async () => {
  daemon.kill("SIGTERM");
  await daemonDone;
  assert.ok(!fs.existsSync(ROW), "row removed on shutdown");
});
