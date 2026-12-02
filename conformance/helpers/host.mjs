/**
 * Shared host harness for `npm test` (`node --test test/`).
 *
 * Boots ONE isolated StackBoard host for the whole suite and hands every test
 * file its base URL. Isolation is by env override, not by convention: the host
 * runs against a temp SQLite file, a temp settings.json, a temp PTY-daemon
 * socket and a temp VAPID file, so a test run never reads or writes the user's
 * real board under ~/.stackboard.
 *
 * `node --test` runs each test file in its OWN process, so ownership is
 * negotiated on disk:
 *   - `host.json`  — the boot claim, created with O_EXCL. Winner boots, losers
 *                    wait for the port. A claim whose booter pid is dead is
 *                    stale and gets reclaimed.
 *   - `clients/<pid>` — one file per attached test process. The booter's
 *                    teardown waits until it is the last one standing before
 *                    killing anything, so it can't pull the host out from under
 *                    a sibling file.
 *   - `closing`    — set while the booter is tearing down, so a late file waits
 *                    and then boots its own host instead of attaching to a
 *                    dying one.
 *
 * Readiness is always a bounded poll of GET /api/version — never a sleep.
 *
 * The temp dir and the ports are derived per RUN (see `runKey`) and are
 * env-overridable via STACKBOARD_TEST_DIR / STACKBOARD_TEST_PORT /
 * STACKBOARD_TEST_TLS_PORT. Per-run, not fixed, because two `npm test` runs at
 * once used to share both — which is not merely flaky, it is destructive:
 *   - Shared dir  → shared db.sqlite and shared `host.json`. `stopHost` kills
 *                   the pids recorded in `host.json`, so one run SIGTERMs the
 *                   other run's host — or, once those pids are recycled, an
 *                   unrelated process. Agent sessions running the suite were
 *                   killed mid-run this way.
 *   - Shared port → the loser's `waitFor(httpReady)` sees the WINNER's host as
 *                   ready and attaches to it, so a "fresh" host arrives with
 *                   another run's fixtures already in it. That is the 409 /
 *                   UNIQUE-constraint noise that reads like a real failure.
 * Unique dirs alone do not fix it: same port still means cross-run attachment.
 *
 * CONFORMANCE: one env decides which host this boots.
 *   - default — the Go binary: `$STACKBOARD_BIN`, or `go build ./cmd/stackboard`
 *     from this repo into the run dir. `stackboard serve` (no upstream),
 *     `stackboard pty-daemon` and `stackboard https-proxy`, with the same
 *     isolation env the TypeScript host gets.
 *   - STACKBOARD_CONFORMANCE_TS=<checkout> — the TypeScript host, booted exactly
 *     as its own harness boots it. `run.sh` lays this tree into a mirror of that
 *     checkout as its `test/`, so REPO_ROOT below IS the (mirrored) checkout.
 */
import { spawn, spawnSync } from "node:child_process";
import fs from "node:fs";
import https from "node:https";
import os from "node:os";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

export const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..", "..");
/** Which host the suite runs against: "ts" or "go". */
export const TARGET = process.env.STACKBOARD_CONFORMANCE_TS ? "ts" : "go";

/**
 * The key that separates one `npm test` run from another, shared by every test
 * file WITHIN a run.
 *
 * `node --test` runs each test file in its own process, all forked from the one
 * runner — so the runner's pid is the same for every file of a run and differs
 * between runs. That is exactly the scope the on-disk ownership protocol above
 * needs: files of a run must find each other's `host.json`, files of a DIFFERENT
 * run must not.
 *
 * Pure, and exported, so the derivation is testable without booting a host.
 */
export function runKey(ppid) {
  return String(ppid ?? 0);
}

/**
 * Ports for a run key. Kept clear of the real board (8442/8443) and out of the
 * low range; TLS sits directly above HTTP.
 *
 * ponytail: modulo, not a free-port probe. Two runs collide only if their runner
 * pids are congruent mod 10000, and the override env vars are the escape hatch.
 * Probing for a free port would need the winner to publish it before the losers
 * poll, which is a second rendezvous problem on top of `host.json`.
 */
export function runPorts(key) {
  const port = 10000 + ((Number(key) || 0) % 10000) * 2;
  return { port, tlsPort: port + 1 };
}

const RUN_KEY = runKey(process.ppid);
const DEFAULT_PORTS = runPorts(RUN_KEY);

const RUN_DIR_PREFIX = "stackboard-test-";
const DIR = process.env.STACKBOARD_TEST_DIR || path.join(os.tmpdir(), `${RUN_DIR_PREFIX}${RUN_KEY}`);
export const PORT = Number(process.env.STACKBOARD_TEST_PORT || DEFAULT_PORTS.port);
export const TLS_PORT = Number(process.env.STACKBOARD_TEST_TLS_PORT || DEFAULT_PORTS.tlsPort);
export const BASE_URL = `http://127.0.0.1:${PORT}`;
export const TLS_URL = `https://127.0.0.1:${TLS_PORT}`;
export const DB_PATH = path.join(DIR, "db.sqlite");
/** The process ledger: beside the database, as lib/paths.mjs `processesDir`
 *  derives it from STACKBOARD_DB — a frozen on-disk location both hosts share. */
export const PROCESSES_DIR = path.join(DIR, "processes");
export const PTY_SOCK = path.join(DIR, "pty.sock");

// Our own Next build dir, inside the project (distDir may not leave it) and so
// NOT beside the rest of this run's state in DIR. Next's dev lock lives in here,
// and sharing `.next` with the dev server the developer already has up made THIS
// host lose that lock, crash-loop and leave the suite waiting out its whole boot
// timeout having run nothing — `stackboard test` was unusable while developing.
// Stable rather than per-run so Turbopack's persistent dev cache survives between
// runs (measured: ~45s a run); `reapLeakedHost` below is what keeps that safe.
const NEXT_DIST_DIR = ".next-test";
const NEXT_DEV_LOCK = path.join(REPO_ROOT, NEXT_DIST_DIR, "dev", "lock");

const LOCK = path.join(DIR, "host.json");
const CLIENTS = path.join(DIR, "clients");
const CLOSING = path.join(DIR, "closing");
// A file that flips HOST-GLOBAL state other files read — a bundled extension's
// switch withdraws routes and rows for everyone — runs ALONE: it holds this
// marker, waits for the attached files to finish, and every file that starts
// meanwhile waits here until it is done (`startHost({ solo: true })`).
const SOLO = path.join(DIR, "solo");
const SOLO_TIMEOUT_MS = 20 * 60_000;
const ME = () => path.join(CLIENTS, String(process.pid));

// `next dev` compiles routes on demand, so a cold boot of this 149-route app is
// minutes, not seconds. Generous, but still bounded — a hung host fails the run
// instead of hanging it forever. The Go binary compiles nothing on demand.
const BOOT_TIMEOUT_MS = Number(
  process.env.STACKBOARD_TEST_BOOT_TIMEOUT_MS || (TARGET === "ts" ? 300_000 : 15_000)
);

/** The fixture repo `seedRepo()` registers by default. The TypeScript harness
 *  registers its own checkout (a gate mirror: its own throwaway git repo). Go's
 *  REPO_ROOT is this real repo, and a test that cuts a branch or adds a worktree
 *  must not do it here — so the booter makes a throwaway repo in the run dir. */
export const SEED_REPO = TARGET === "ts" ? REPO_ROOT : path.join(DIR, "seed-repo");

/** The `stackboard` binary under test (Go target): the booter builds it here. */
export const STACKBOARD_BIN = path.resolve(process.env.STACKBOARD_BIN || path.join(DIR, "stackboard"));

/**
 * How to run the CLI under test: [command, ...leading args]. The TypeScript CLI
 * is `node cli/stackboard.mjs` (or `$STACKBOARD_CLI`); the Go one is the binary.
 */
export function cliCommand() {
  if (TARGET === "go") return [STACKBOARD_BIN];
  return [process.execPath, process.env.STACKBOARD_CLI || path.join(REPO_ROOT, "cli", "stackboard.mjs")];
}
/**
 * How to run the PTY daemon under test, for the files that stand up their own:
 * [command, ...args]. The TypeScript one is `node scripts/pty-daemon.mjs`; the Go
 * one is `stackboard pty-daemon`, building the binary first when no booter has
 * (those files never call startHost). Built to a temp name and renamed, so a
 * sibling file building at the same moment never runs half a binary.
 */
export function daemonCommand() {
  if (TARGET === "ts") return [process.execPath, path.join(REPO_ROOT, "scripts", "pty-daemon.mjs")];
  if (!process.env.STACKBOARD_BIN && !fs.existsSync(STACKBOARD_BIN)) {
    fs.mkdirSync(path.dirname(STACKBOARD_BIN), { recursive: true });
    const tmp = `${STACKBOARD_BIN}.${process.pid}.tmp`;
    const r = spawnSync("go", ["build", "-o", tmp, "./cmd/stackboard"], {
      cwd: REPO_ROOT,
      encoding: "utf8",
      stdio: ["ignore", "ignore", "pipe"],
    });
    if (r.status !== 0) throw new Error(`go build ./cmd/stackboard failed: ${r.error?.message ?? r.stderr}`);
    fs.renameSync(tmp, STACKBOARD_BIN);
  }
  return [STACKBOARD_BIN, "pty-daemon"];
}

/** lib/paths.mjs `processesDir`: the process ledger beside `env.STACKBOARD_DB`
 *  (STACKBOARD_PROCESSES wins) — a frozen on-disk location both hosts share. */
export function processesDir(env = process.env) {
  if (env.STACKBOARD_PROCESSES) return env.STACKBOARD_PROCESSES;
  const db = env.STACKBOARD_DB || path.join(os.homedir(), ".stackboard", "db.sqlite");
  return path.join(path.dirname(db), "processes");
}

const POLL_MS = 250;

// ── small utilities ───────────────────────────────────────────────────────

const alive = (pid) => {
  if (!pid) return false;
  try {
    process.kill(pid, 0);
    return true;
  } catch {
    return false;
  }
};

async function waitFor(fn, timeoutMs, what) {
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    if (await fn()) return;
    if (Date.now() > deadline) throw new Error(`timed out after ${timeoutMs}ms waiting for ${what}`);
    await new Promise((r) => setTimeout(r, POLL_MS));
  }
}

function readLock() {
  try {
    return JSON.parse(fs.readFileSync(LOCK, "utf8"));
  } catch {
    return null;
  }
}

/** Test processes attached under `clientsDir`, other than this one, still running. */
function liveClients(clientsDir) {
  let names = [];
  try {
    names = fs.readdirSync(clientsDir);
  } catch {
    return [];
  }
  return names
    .map(Number)
    .filter((pid) => Number.isFinite(pid) && pid !== process.pid && alive(pid));
}

/** Attached test processes of THIS run other than this one. */
const otherClients = () => liveClients(CLIENTS);

/** A live pid's process group and command line, or null once it is gone. */
function psInfo(pid) {
  const ps = spawnSync("ps", ["-o", "pgid=,command=", "-p", String(pid)], { encoding: "utf8" });
  const [, pgid, command] = (ps.stdout ?? "").trim().match(/^(\d+)\s+(.*)$/s) ?? [];
  return command ? { pgid: Number(pgid), command } : null;
}

function rm(file) {
  try {
    fs.unlinkSync(file);
  } catch {
    // already gone — fine
  }
}

/** SIGTERM/SIGKILL a detached child AND its group (npm → supervisor → next). */
function killGroup(pid, signal) {
  if (!pid) return;
  try {
    process.kill(-pid, signal);
  } catch {
    try {
      process.kill(pid, signal);
    } catch {
      // already gone — fine
    }
  }
}

// ── HTTP helpers ──────────────────────────────────────────────────────────

/** JSON request against the test host. Throws on a non-2xx with the body. */
export async function api(pathname, init = {}) {
  const res = await fetch(`${BASE_URL}${pathname}`, {
    ...init,
    headers: { "content-type": "application/json", ...init.headers },
  });
  const text = await res.text();
  if (!res.ok) {
    throw new Error(`${init.method ?? "GET"} ${pathname} → ${res.status}: ${text.slice(0, 300)}`);
  }
  try {
    return JSON.parse(text);
  } catch {
    return text;
  }
}

/**
 * GET through the TLS proxy. The LAN cert is self-signed / mkcert-local, so
 * `fetch` would reject it — go through node:https with verification off rather
 * than flipping NODE_TLS_REJECT_UNAUTHORIZED for the whole process.
 */
export function tlsGet(pathname = "/api/v2/version") {
  return new Promise((resolve, reject) => {
    const req = https.request(
      {
        host: "127.0.0.1",
        port: TLS_PORT,
        path: pathname,
        method: "GET",
        rejectUnauthorized: false,
        timeout: 10_000,
      },
      (res) => {
        let body = "";
        res.setEncoding("utf8");
        res.on("data", (c) => (body += c));
        res.on("end", () => resolve({ status: res.statusCode, body }));
      }
    );
    req.on("timeout", () => req.destroy(new Error("tls request timed out")));
    req.on("error", reject);
    req.end();
  });
}

/**
 * Is a host answering on the plain test port?
 *
 * Deliberately a DB-backed route: the host opens `STACKBOARD_DB` lazily, on the
 * first call that reads it, so a probe that touches no table leaves the file
 * absent — and a test whose first act is a direct `new Database(DB_PATH)` seed
 * (`api-v2/gmail`, `action-items`, …) then creates an EMPTY one beside the host
 * and fails with `no such table`. Ready therefore means migrated, not listening.
 */
async function httpReady() {
  try {
    const res = await fetch(`${BASE_URL}/api/v2/tasks`, { signal: AbortSignal.timeout(10_000) });
    await res.text();
    return res.status === 200;
  } catch {
    return false;
  }
}

async function tlsReady() {
  try {
    return (await tlsGet()).status === 200;
  } catch {
    return false;
  }
}

// ── boot / attach / teardown ──────────────────────────────────────────────

/**
 * Kill a `next dev` a previous run leaked.
 *
 * `.next-test` is the harness's alone — the developer's server locks `.next` —
 * so whoever holds this lock is a test host that never got torn down: a run
 * SIGKILLed, or a pipeline whose reader closed early. Next does not care that it
 * is garbage; it refuses to boot and our supervisor crash-loops against it, which
 * is the "every later test host crash-loops" trap this suite has hit before.
 *
 * Next writes the holder's pid into the lock and deletes the file on a clean
 * exit. Confirm the pid is still A NEXT PROCESS before signalling it — a stale
 * lock whose pid the OS has since recycled would otherwise aim at a stranger.
 */
async function reapLeakedHost() {
  let pid;
  try {
    pid = JSON.parse(fs.readFileSync(NEXT_DEV_LOCK, "utf8"))?.pid;
  } catch {
    return; // no lock, or a shape we don't recognise — let Next arbitrate
  }
  if (!alive(pid) || pid === process.pid) return;
  // The lock names the next-server WORKER. Signalling just that one brings its
  // supervisor's crash guard down on us — it respawns and retakes the lock three
  // times before giving up — so take the group instead. Every host here is
  // spawned detached, so the group is exactly that leaked tree and nothing else.
  const info = psInfo(pid);
  if (!info || !/next/.test(info.command)) return;
  killGroup(info.pgid, "SIGTERM");
  // Best-effort: Next treats a lock whose holder is gone as stale, so a file left
  // behind by something that ignored the signal is not ours to fail the run over.
  await waitFor(() => !fs.existsSync(NEXT_DEV_LOCK), 10_000, "the leaked host to let go").catch(() => {});
}

/**
 * Reap the PTY daemon and TLS proxy of every run that died without `stopHost`.
 *
 * `reapLeakedHost` finds a leaked HOST through Next's dev lock, but the daemon
 * and the proxy of a run that was abandoned — Ctrl-C mid-boot, a SIGKILLed
 * runner, an agent session dying with the suite under it — are named only in
 * that run's own `host.json`, a dir no later run ever opens since each has its
 * own. Nineteen daemons (each still holding its fixture PTYs) and five proxies
 * had accumulated under $TMPDIR that way over two days. So: walk the sibling
 * run dirs; one whose lock names a dead booter and has no live client is
 * abandoned — signal what the lock names, each pid confirmed to still be one of
 * OUR scripts and not a recycled stranger, and remove the dir.
 *
 * Exported with `root` as a parameter so the check can run against a temp root.
 * ponytail: SIGTERM only — the daemon exits on it, the proxy dies by default
 * disposition and the supervisor escalates its own child; nothing here waits.
 */
export function reapAbandonedRuns(root = os.tmpdir()) {
  let names = [];
  try {
    names = fs.readdirSync(root);
  } catch {
    return;
  }
  for (const name of names) {
    if (!name.startsWith(RUN_DIR_PREFIX)) continue;
    const dir = path.join(root, name);
    if (dir === DIR) continue;
    let lock;
    try {
      lock = JSON.parse(fs.readFileSync(path.join(dir, "host.json"), "utf8"));
    } catch {
      continue; // a finished run (lock removed) or not ours to judge
    }
    if (alive(lock.bootPid) || liveClients(path.join(dir, "clients")).length) continue;
    // The TypeScript scripts, or the Go binary's subcommands.
    for (const [pid, script] of [
      [lock.proxyPid, /https-proxy\.mjs|stackboard https-proxy\b/],
      [lock.hostPid, /dev-with-log\.mjs|stackboard serve\b/],
      [lock.daemonPid, /pty-daemon\.mjs|stackboard pty-daemon\b/],
    ]) {
      const info = alive(pid) ? psInfo(pid) : null;
      if (info && script.test(info.command)) killGroup(info.pgid, "SIGTERM");
    }
    fs.rmSync(dir, { recursive: true, force: true });
  }
}

/**
 * Go target, booter only: build the binary under test (unless $STACKBOARD_BIN
 * names one) and lay down SEED_REPO — `git init` and a staged tree, the shape
 * of the gate mirror the TypeScript harness registers as its fixture repo.
 */
function prepareGoHost() {
  if (!process.env.STACKBOARD_BIN) {
    const r = spawnSync("go", ["build", "-o", STACKBOARD_BIN, "./cmd/stackboard"], {
      cwd: REPO_ROOT,
      encoding: "utf8",
      stdio: ["ignore", "ignore", "pipe"],
    });
    if (r.status !== 0) throw new Error(`go build ./cmd/stackboard failed: ${r.error?.message ?? r.stderr}`);
  }
  fs.rmSync(SEED_REPO, { recursive: true, force: true });
  fs.mkdirSync(SEED_REPO, { recursive: true });
  fs.writeFileSync(path.join(SEED_REPO, "README.md"), "# conformance fixture repo\n");
  for (const args of [["init", "-q"], ["add", "-A"]]) {
    const r = spawnSync("git", args, { cwd: SEED_REPO, stdio: "ignore" });
    if (r.status !== 0) throw new Error(`git ${args.join(" ")} failed in ${SEED_REPO}`);
  }
}

/** Atomically claim the right to boot. Reclaims a claim whose booter is dead. */
function claim() {
  for (let attempt = 0; attempt < 2; attempt++) {
    try {
      fs.writeFileSync(LOCK, JSON.stringify({ bootPid: process.pid }), { flag: "wx" });
      return true;
    } catch {
      const held = readLock();
      if (held && !alive(held.bootPid)) {
        rm(LOCK);
        continue;
      }
      return false;
    }
  }
  return false;
}

function spawnDetached(command, args, env, logFd) {
  const child = spawn(command, args, {
    cwd: REPO_ROOT,
    env,
    detached: true,
    stdio: ["ignore", logFd, logFd],
  });
  child.unref();
  return child;
}

/**
 * Boot the isolated host (or attach to the one a sibling test file already
 * booted) and return its coordinates. `owned` is true only for the process that
 * booted it — the one stopHost() lets tear it down.
 */
/** The live pid holding [SOLO] other than this one, or null (a dead holder's
 *  marker is stale and dropped). */
function soloHolder() {
  let pid = 0;
  try {
    pid = Number(fs.readFileSync(SOLO, "utf8"));
  } catch {
    return null;
  }
  if (pid === process.pid) return null;
  if (alive(pid)) return pid;
  rm(SOLO);
  return null;
}

export async function startHost({ solo = false } = {}) {
  fs.mkdirSync(CLIENTS, { recursive: true });
  process.once("exit", () => {
    rm(ME());
    if (holdsSolo()) rm(SOLO);
  });
  for (;;) {
    // Register as an attached client BEFORE probing, so a booter mid-teardown
    // counts us and waits.
    fs.writeFileSync(ME(), String(Date.now()));

    // A teardown in flight: let it finish rather than attaching to a dying host.
    await waitFor(() => !fs.existsSync(CLOSING), BOOT_TIMEOUT_MS, "a previous host teardown to finish");

    // A solo file is running: step out (it is waiting for attached files to
    // finish, so staying registered would deadlock) and come back after it.
    if (soloHolder()) {
      rm(ME());
      await waitFor(() => !soloHolder(), SOLO_TIMEOUT_MS, "a solo test file to finish");
      continue;
    }
    if (solo) {
      try {
        fs.writeFileSync(SOLO, String(process.pid), { flag: "wx" });
      } catch {
        continue; // another solo file won the marker — the next pass waits for it
      }
    }
    break;
  }
  const host = await attachOrBoot();
  if (solo) await waitFor(() => otherClients().length === 0, SOLO_TIMEOUT_MS, "the other test files to finish");
  return host;
}

const holdsSolo = () => {
  try {
    return Number(fs.readFileSync(SOLO, "utf8")) === process.pid;
  } catch {
    return false;
  }
};

async function attachOrBoot() {
  if (await httpReady()) {
    const held = readLock();
    // Adopt an orphan (its booter was killed) so it doesn't leak past this run.
    if (held && !alive(held.bootPid)) {
      const adopted = { ...held, bootPid: process.pid };
      fs.writeFileSync(LOCK, JSON.stringify(adopted));
      return { ...adopted, owned: true };
    }
    return { ...(held ?? {}), baseUrl: BASE_URL, tlsUrl: TLS_URL, dbPath: DB_PATH, ptySock: PTY_SOCK, owned: false };
  }

  if (!claim()) {
    await waitFor(httpReady, BOOT_TIMEOUT_MS, `a sibling test file to boot the host on :${PORT}`);
    return { ...(readLock() ?? {}), baseUrl: BASE_URL, tlsUrl: TLS_URL, dbPath: DB_PATH, ptySock: PTY_SOCK, owned: false };
  }

  // Ours to boot — so clear the way before spawning anything.
  reapAbandonedRuns();
  if (TARGET === "ts") {
    await reapLeakedHost();
    // NEXT_DIST_DIR is kept stable so Turbopack's dev cache survives between runs
    // (the ~45s above) — but that cache never compacts, and unattended it reached
    // 26 GB here: 548 segments written in ONE session and never read again. The
    // ceiling is what makes "stable" safe to keep; over it, the next run pays the
    // 45s once and starts clean.
    const { pruneTurbopackCache } = await import(pathToFileURL(path.join(REPO_ROOT, "lib", "build_dir.mjs")).href);
    const freed = pruneTurbopackCache(path.join(REPO_ROOT, NEXT_DIST_DIR, "dev", "cache"));
    if (freed) console.log(`[host] dropped ${(freed / 1024 ** 3).toFixed(1)}GB of stale Turbopack cache`);
  } else {
    try {
      prepareGoHost();
    } catch (err) {
      rm(LOCK);
      throw err;
    }
  }

  // Fresh DB every boot — WAL/SHM included, or the old pages come back with it.
  for (const f of [DB_PATH, `${DB_PATH}-wal`, `${DB_PATH}-shm`]) rm(f);

  // A throwaway host is SILENT. Its settings would otherwise default to
  // nag_enabled, and seedFullFixture deliberately seeds an unread notification
  // — so the Flutter client's integration tests, which launch the REAL app
  // against this host, sat in a simulator looping the nag audibly on the
  // developer's machine for as long as the run lasted (and longer, when the run
  // stalled with the app still up). Muting the host rather than the client keeps
  // D19's audio a shipped capability: its checks assert on calls to an injected
  // fake player, never on audible output.
  fs.writeFileSync(
    path.join(DIR, "settings.json"),
    JSON.stringify({ notifications: { nag_enabled: false, notification_sound: "silent" } })
  );

  const logFd = fs.openSync(path.join(DIR, "host.log"), "a");
  const env = {
    ...process.env,
    PORT: String(PORT),
    // Every ~/.stackboard path the host would otherwise touch, redirected.
    STACKBOARD_DB: DB_PATH,
    STACKBOARD_SETTINGS: path.join(DIR, "settings.json"),
    STACKBOARD_PTY_SOCK: PTY_SOCK,
    STACKBOARD_VAPID: path.join(DIR, "vapid.json"),
    STACKBOARD_MEET_DIR: path.join(DIR, "meet"),
    // The FCM service account, for the same reason as the VAPID keypair: the
    // default is ~/.stackboard/fcm-service-account.json, and a suite that reads
    // it would pass or fail on whether the DEVELOPER happens to have set up
    // Firebase. Pointed at a path inside the throwaway dir that never exists,
    // so lib/fcm.ts is provably inert here and the assertions are about the
    // code rather than about this machine.
    STACKBOARD_FCM: path.join(DIR, "fcm-service-account.json"),
    // Worktrees especially: gcOrphanWorktrees reconciles this root against the
    // host's DB, and the host's DB is empty, so pointing it at the real
    // ~/.stackboard/worktrees makes every live worktree read as an orphan —
    // processes killed, directory removed. `npm test` would take out the board.
    STACKBOARD_WORKTREES: path.join(DIR, "worktrees"),
    // Installed extensions (lib/extensions.ts): the real root is the user's
    // ~/.stackboard/extensions, and the extensions test clones INTO the root
    // and deletes from it — a suite pointed at the real one would uninstall
    // whatever the developer has installed.
    STACKBOARD_EXTENSIONS: path.join(DIR, "extensions"),
    // gflow-cli (lib/google_flow.ts), pinned to a file that is not there: the
    // real one opens Chrome on a sign-in, or spends a minute driving Flow.
    STACKBOARD_GFLOW: path.join(DIR, "no-gflow"),
    // Claude Code's transcripts, for the same reason: `builtin:cost-scan` and
    // GET /api/v2/costs walk this tree, and the real one is the developer's
    // whole Claude history — hundreds of megabytes of unrelated spend that
    // would make every cost assertion depend on whose laptop ran the suite. A
    // test writes its own fixture transcripts in here.
    STACKBOARD_CLAUDE_PROJECTS: path.join(DIR, "claude-projects"),
    // Forced Break's clock reads this Mac's keyboard/mouse idle time
    // (lib/forced_break.ts); off, so its test does not depend on whether
    // somebody is touching the laptop that runs the suite.
    STACKBOARD_FORCED_BREAK_HID: "0",
    // And our own log dir. Both supervisors keep only the last 5 `dev-*.log`,
    // so a suite logging into the repo's own `logs/` rotated away the running
    // dev server's log — the one the developer reads to see what the host is
    // doing — within a single run.
    STACKBOARD_LOGS: path.join(DIR, "logs"),
    // The hook scripts the host materialises on boot. A suite started from inside
    // a StackBoard session inherits that session's STACKBOARD_HOOKS_DIR — the LIVE
    // board's hooks dir — and the test host wrote into it.
    STACKBOARD_HOOKS_DIR: path.join(DIR, "hooks"),
  };
  if (TARGET === "ts") {
    // The dev supervisor's RSS watchdog would recycle next-server mid-suite.
    env.STACKBOARD_NEXT_RSS_LIMIT_MB = "0";
    // Our own Next build dir — see NEXT_DIST_DIR.
    env.NEXT_DIST_DIR = NEXT_DIST_DIR;
  } else {
    // The Go host under test answers alone: nothing is forwarded to a
    // TypeScript host, whatever the runner's environment says.
    delete env.STACKBOARD_UPSTREAM;
    delete env.STACKBOARD_LEGACY_ROOT;
    delete env.STACKBOARD_ADDR;
    // The TS kit validated every 200 against its declared schema, so a 2xx in this suite IS a
    // schema assertion; the Go host does the same against schema/v2 only when asked to.
    env.STACKBOARD_VALIDATE_RESPONSES = "1";
  }

  // The daemon is started eagerly (rather than lazily by next-server on first
  // PTY) so seed.mjs can spawn a fixture session over the socket without
  // racing next-server for who boots it — and so ONE teardown owns all three.
  let daemon, host, proxy;
  const proxyEnv = { ...env, HTTPS_PORT: String(TLS_PORT), TARGET_PORT: String(PORT) };
  if (TARGET === "go") {
    // One binary, three subcommands, standing in for the three scripts below.
    daemon = spawnDetached(STACKBOARD_BIN, ["pty-daemon"], env, logFd);
    // --dev: the TS harness runs the DEV supervisor, so the ledger row says mode "dev".
    host = spawnDetached(STACKBOARD_BIN, ["serve", "--dev", "--addr", `127.0.0.1:${PORT}`], env, logFd);
    proxy = spawnDetached(STACKBOARD_BIN, ["https-proxy"], proxyEnv, logFd);
  } else {
    daemon = spawnDetached(process.execPath, [path.join(REPO_ROOT, "scripts", "pty-daemon.mjs")], env, logFd);
    // Spawn the supervisor DIRECTLY, like the daemon and the proxy either side of
    // it — this was the one child that went through `npm run dev`, and npm does
    // NOT put its own Node on PATH for a run-script (measured: nvm 22's npm runs
    // `node scripts/dev-with-log.mjs` as Homebrew's v25). better-sqlite3 and
    // node-pty are compiled for the even-major LTS that installed them, so the
    // host booted under an odd major and every DB read answered
    // `NODE_MODULE_VERSION 127 … requires 141` — the whole suite red, pointing at
    // nothing. Same reasoning, same fix as `stackboard start` in cli/stackboard.mjs.
    // Doing it ourselves means running npm's `predev` port-free hook ourselves too.
    spawnSync(process.execPath, [path.join(REPO_ROOT, "scripts", "free-port.mjs")], { env, stdio: "ignore" });
    host = spawnDetached(process.execPath, [path.join(REPO_ROOT, "scripts", "dev-with-log.mjs")], env, logFd);
    proxy = spawnDetached(process.execPath, [path.join(REPO_ROOT, "scripts", "https-proxy.mjs")], proxyEnv, logFd);
  }

  const info = {
    bootPid: process.pid,
    hostPid: host.pid,
    daemonPid: daemon.pid,
    proxyPid: proxy.pid,
    port: PORT,
    tlsPort: TLS_PORT,
    baseUrl: BASE_URL,
    tlsUrl: TLS_URL,
    dbPath: DB_PATH,
    ptySock: PTY_SOCK,
  };
  fs.writeFileSync(LOCK, JSON.stringify(info));

  try {
    // Liveness, not just readiness: the supervisor exits when `next dev` crash-loops
    // (a lost dist-dir lock, a broken tree), and polling a dead host for five
    // minutes reports a timeout for what is really a startup error with the reason
    // sitting in host.log. Throwing here lands in the teardown below.
    await waitFor(
      () => {
        if (!alive(host.pid))
          throw new Error(`the test host died while booting — see ${path.join(DIR, "host.log")}`);
        return httpReady();
      },
      BOOT_TIMEOUT_MS,
      `GET ${BASE_URL}/api/v2/version (see ${path.join(DIR, "host.log")})`
    );
    // ponytail: a Go binary that has no `https-proxy` yet exits at once — that
    // fails the TLS checks, not every file. Strict again once the proxy is ported.
    const proxyGone = () => TARGET === "go" && (proxy.exitCode !== null || proxy.signalCode !== null);
    await waitFor(
      () => proxyGone() || tlsReady(),
      60_000,
      `GET ${TLS_URL}/api/v2/version (see ${path.join(DIR, "host.log")})`
    );
  } catch (err) {
    // A host that never came up is still three detached processes we spawned
    // — and the daemon and proxy outlive a supervisor that crash-loops and
    // gives up (a `next dev` lock held by the developer's own server did
    // exactly that: eleven leaked pty-daemons in one morning). Nobody else
    // knows these pids, so the teardown is ours or it never happens.
    for (const pid of [proxy.pid, host.pid, daemon.pid]) killGroup(pid, "SIGTERM");
    await new Promise((r) => setTimeout(r, 2000));
    for (const pid of [proxy.pid, host.pid, daemon.pid]) killGroup(pid, "SIGKILL");
    rm(LOCK);
    throw err;
  }
  return { ...info, owned: true };
}

/**
 * Detach this test process. Only the booter actually stops anything, and only
 * once every sibling test file has detached.
 */
export async function stopHost(host) {
  rm(ME());
  if (holdsSolo()) rm(SOLO);
  if (!host?.owned) return;

  for (;;) {
    await waitFor(() => otherClients().length === 0, BOOT_TIMEOUT_MS, "sibling test files to finish");
    fs.writeFileSync(CLOSING, String(process.pid));
    // Re-check: a file that attached in the gap above is now blocked by CLOSING,
    // but one that attached just before it isn't — let it run.
    if (otherClients().length === 0) break;
    rm(CLOSING);
  }

  const pids = [host.proxyPid, host.hostPid, host.daemonPid];
  for (const pid of pids) killGroup(pid, "SIGTERM");
  // The dev supervisor escalates its own child after 8s; give it room, then
  // make sure nothing survives us.
  await waitFor(async () => !(await httpReady()), 15_000, "the host to stop").catch(() => {});
  for (const pid of pids) killGroup(pid, "SIGKILL");

  rm(LOCK);
  rm(CLOSING);
}
