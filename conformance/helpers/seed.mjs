/**
 * Deterministic fixtures on the isolated test host (see host.mjs).
 *
 * Repo / task / column move go through the host's own `/api/v2` routes, so the
 * fixtures can't drift from lib/'s model the way hand-written INSERTs would. The
 * live run is the one exception: POST /api/v2/tasks/<id>/start would launch the real
 * `claude` launcher in a provisioned worktree — network, seats, git, and no
 * determinism at all — so the run row is written directly and its PTY is a
 * plain shell spawned on the test daemon. That is a real daemon session with a
 * real replay buffer and real all-time byte offsets; it just echoes instead of
 * thinking.
 */
import Database from "better-sqlite3";
import net from "node:net";
import os from "node:os";
import { api, DB_PATH, PTY_SOCK, SEED_REPO } from "./host.mjs";

/** First line the fixture PTY emits — a stable anchor for buffer/replay tests. */
export const PTY_READY_MARKER = "STACKBOARD_TEST_PTY_READY";

/** Register a repo. Defaults to this checkout — a real git repo, no network
 *  (SEED_REPO: the checkout on the TypeScript target, a throwaway repo on Go). */
export async function seedRepo(repoPath = SEED_REPO) {
  return api("/api/v2/repos", {
    method: "POST",
    body: JSON.stringify({ path: repoPath }),
  });
}

/**
 * Create a task. Attached repos run WITHOUT a worktree (cwd = repo root) so a
 * fixture never provisions — and never garbage-collects — a real worktree.
 */
export async function seedTask({ title = "Harness fixture", description = "", repoIds = [] } = {}) {
  return api("/api/v2/tasks", {
    method: "POST",
    body: JSON.stringify({
      title,
      description,
      repo_ids: repoIds,
      no_worktree_repo_ids: repoIds,
    }),
  });
}

/** Move a task between board columns (lib/columns.ts COLUMN_IDS). */
export async function moveTask(taskId, column = "in_progress") {
  return api(`/api/v2/tasks/${taskId}`, {
    method: "PATCH",
    body: JSON.stringify({ column_id: column }),
  });
}

/**
 * Stamp a task's `claude_session_id` directly. No HTTP route writes it (a real
 * session id is minted at spawn), but the `/clear` rename fence in the
 * agent-hooks route is gated on it — so a test that drives that fence has to set
 * it, and does so the way `seedNotification` writes its row: straight to the DB.
 */
export function setClaudeSessionId(taskId, sessionId) {
  const db = new Database(DB_PATH);
  try {
    db.prepare("UPDATE task SET claude_session_id = ? WHERE id = ?").run(sessionId, taskId);
  } finally {
    db.close();
  }
}

/**
 * One unread hub row, carrying a title nothing else on the host can produce.
 *
 * NOT `POST /api/v2/notifications/test`, the obvious route: `createNotification`
 * DEDUPS on (type, task_id, run_id, title) within 30 seconds and that route's
 * title is a constant, so on the shared host every file calling it is handed
 * THE SAME ROW — and one file's mark-read then silently undoes another's
 * mark-unread. Both directions of that collision have failed the suite. A
 * unique title cannot collide; no HTTP route takes one, which is why this is
 * written directly, for the same reason `seedRun` is. `unreadCount()` is a live
 * `SELECT COUNT(*)`, so the row counts towards the badge the moment it lands.
 */
let notificationSeq = 0;
export function seedNotification({ taskId = null, actionItemId = null } = {}) {
  const title = `harness notification ${process.pid}x${++notificationSeq}`;
  const db = new Database(DB_PATH);
  try {
    const id = db
      .prepare(
        "INSERT INTO notification (task_id, type, title, action_item_id) VALUES (?, 'test', ?, ?)"
      )
      .run(taskId, title, actionItemId).lastInsertRowid;
    return { id: Number(id), title };
  } finally {
    db.close();
  }
}

/**
 * One pending action item, written straight to the DB for `seedNotification`'s
 * reason: the only route that files one (`POST /api/v2/action-items?run=`) has
 * to resolve a LIVE session, and a test about the row does not want a PTY.
 */
let actionItemSeq = 0;
export function seedActionItem({ kind = "other" } = {}) {
  const title = `harness action item ${process.pid}x${++actionItemSeq}`;
  const db = new Database(DB_PATH);
  try {
    const id = db
      .prepare(
        `INSERT INTO action_item (kind, title, source, source_ref)
         VALUES (?, ?, 'session', ?)`
      )
      .run(kind, title, `harness:${process.pid}:${actionItemSeq}`).lastInsertRowid;
    return { id: Number(id), title };
  } finally {
    db.close();
  }
}

/** Ask the test PTY daemon to spawn a session under `key`; resolve with its pid. */
function daemonSpawn(key, payload) {
  return new Promise((resolve, reject) => {
    const sock = net.createConnection(PTY_SOCK);
    const timer = setTimeout(() => {
      sock.destroy();
      reject(new Error(`pty daemon at ${PTY_SOCK} did not answer within 15s`));
    }, 15_000);
    const done = (fn, arg) => {
      clearTimeout(timer);
      sock.end();
      fn(arg);
    };
    let buf = "";
    sock.on("error", (err) => done(reject, err));
    sock.on("connect", () => sock.write(JSON.stringify({ t: "spawn", key, ...payload }) + "\n"));
    sock.on("data", (chunk) => {
      buf += chunk.toString("utf8");
      let i;
      while ((i = buf.indexOf("\n")) >= 0) {
        const line = buf.slice(0, i);
        buf = buf.slice(i + 1);
        if (!line) continue;
        let msg;
        try {
          msg = JSON.parse(line);
        } catch {
          continue;
        }
        if (msg.key !== key) continue;
        if (msg.t === "spawned") return done(resolve, msg.pid);
        if (msg.t === "exit") {
          return done(reject, new Error(`fixture PTY exited immediately (code ${msg.exitCode})`));
        }
      }
    });
  });
}

/** Default fixture program: announce, then echo back everything written in. */
const ECHO_SCRIPT = `printf '%s\\n' ${PTY_READY_MARKER}; exec cat`;

/**
 * Start a run on `taskId` backed by a live PTY: `sh` prints PTY_READY_MARKER
 * and then execs `cat`, so the session stays up and echoes anything written to
 * it — enough to prove a terminal round-trip end to end.
 *
 * `script` swaps that program for another `sh -c` body, for a fixture that has
 * to DO something rather than echo — run a command, report the PTY's own size.
 * It is expected to announce itself on its first line, so the caller can poll
 * the replay buffer for readiness the same way.
 *
 * `cwd` defaults OUTSIDE the checkout, and that is load-bearing rather than
 * arbitrary. Stopping a session — a `/stop`, a task delete, a move to done —
 * sweeps its cwd for leftover processes (`killWorktreeProcesses`, lib/pty.ts),
 * guarded to paths containing `/.stackboard/worktrees/`. A StackBoard checkout
 * that IS a worktree (`~/.stackboard/worktrees/<key>/StackBoard` — how every
 * orchestrator card builds) satisfies that guard, so a fixture rooted at
 * REPO_ROOT makes the sweep `kill -TERM` everything rooted there: next-server,
 * the pty daemon, and the `node --test` runner itself. It reads as a random
 * mid-suite SIGTERM whose position drifts with the sweep's 2s TERM→KILL window.
 * The fixture program is `printf …; exec cat` and needs nothing from the repo;
 * a caller that genuinely needs the checkout passes `cwd` explicitly.
 */
export async function seedRun(taskId, { cwd = os.tmpdir(), script = ECHO_SCRIPT } = {}) {
  const db = new Database(DB_PATH);
  let runId;
  try {
    runId = Number(
      db.prepare("INSERT INTO agent_run (task_id, status) VALUES (?, 'running')").run(taskId)
        .lastInsertRowid
    );
  } finally {
    db.close();
  }

  const pid = await daemonSpawn(runId, {
    file: "/bin/sh",
    args: ["-c", script],
    cwd,
    // Minimal, fixed env — a fixture must not inherit whatever the runner has.
    env: { PATH: process.env.PATH, HOME: process.env.HOME, TERM: "xterm-256color" },
    cols: 120,
    rows: 40,
    meta: { taskId, cwd, remoteHost: null, fullscreen: false },
  });

  // ponytail: /api/internal/restore is the only route that calls
  // ptyManager.reattachAll(), which is what makes next-server adopt a daemon
  // session it didn't spawn. Idempotent — it already ran on boot.
  await api("/api/internal/restore", { method: "POST" });

  return { runId, pid };
}

/** repo → task → column move → live run, in one call. */
export async function seedFixture({ title = "Harness fixture", column = "in_progress" } = {}) {
  const repo = await seedRepo();
  const task = await seedTask({ title, repoIds: [repo.id] });
  await moveTask(task.id, column);
  const run = await seedRun(task.id);
  return { repo, task, column, ...run };
}
