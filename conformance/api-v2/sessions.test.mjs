/**
 * The v2 session resources (M0-F11, D8 + D12): terminals, aux-sessions, chats,
 * the Manager pool and Manager runs.
 *
 * End-to-end against the isolated harness host, which is what makes these
 * assertions worth anything: the kit validates every response against its
 * declared schema before shipping it, so a 200 here means the live payload
 * satisfied the schema — a drift between the schema and what the route returns
 * is a 500, not a quietly wrong body.
 *
 * Determinism, and what it costs:
 *   - a terminal and a 'shell' aux session spawn the user's LOGIN SHELL, which
 *     is local, offline and exits on `exit`. Both are used, and the message
 *     round-trip is asserted by sending `exit` and watching the session die —
 *     bytes that never reached the PTY cannot do that.
 *   - a CHAT and a MANAGER spawn a real `claude`: network, a seat, and no
 *     determinism at all. Those two families are covered on their reads and
 *     their error paths only, deliberately. Spawning an agent to satisfy a test
 *     would make the suite flaky for every later card.
 *   - the Manager-run bridge IS exercised, by writing a `manager_decision` row
 *     straight into the temp DB — the same trick test/helpers/seed.mjs uses for
 *     a run row, and the only way to reach that read without a live Manager.
 */
import assert from "node:assert/strict";
import Database from "better-sqlite3";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { after, before, describe, it } from "node:test";
import { BASE_URL, DB_PATH, startHost, stopHost } from "../helpers/host.mjs";
import { seedRepo, seedTask } from "../helpers/seed.mjs";

/** The full declared surface of each resource — pinned so a field cannot appear
 *  on the wire without this test being updated to say why. */
const TERMINAL_KEYS = ["cwd", "id", "repo_id", "repo_name", "started_at", "task_id", "title"];
const CHAT_KEYS = [...TERMINAL_KEYS, "agent", "launcher_name", "claude_session_id", "last_user_prompt"].sort();
const AUX_KEYS = [
  "activity",
  "claude_session_id",
  "crashed",
  "created_at",
  "cwd",
  "ended_at",
  "id",
  "kind",
  "label",
  "last_user_prompt",
  "launcher_name",
  "live",
  "remote_host",
  "status",
  "task_id",
];
const MANAGER_RUN_KEYS = ["created_at", "session_id", "task_id"];

/** A v2 request that does NOT throw on a non-2xx — the error shape is part of
 *  what is under test. */
async function v2(pathname, init = {}) {
  const res = await fetch(`${BASE_URL}${pathname}`, {
    ...init,
    headers: { "content-type": "application/json", ...init.headers },
  });
  const text = await res.text();
  let body;
  try {
    body = JSON.parse(text);
  } catch {
    body = text;
  }
  return { status: res.status, body };
}

/** A 2xx, or a failure that says what came back instead. */
async function ok(pathname, init) {
  const { status, body } = await v2(pathname, init);
  assert.equal(status, 200, `${init?.method ?? "GET"} ${pathname} → ${status}: ${JSON.stringify(body)}`);
  return body;
}

/**
 * Poll until `fn` returns something truthy. A bounded poll, never a sleep: a
 * PTY dies when it dies, and the harness's own readiness checks work the same
 * way.
 */
async function until(fn, what, timeoutMs = 30_000) {
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    const value = await fn();
    if (value) return value;
    if (Date.now() > deadline) throw new Error(`timed out after ${timeoutMs}ms waiting for ${what}`);
    await new Promise((r) => setTimeout(r, 100));
  }
}

const keysOf = (o) => Object.keys(o).sort();
const findTerminal = (items, id) => items.find((t) => t.id === id);

/**
 * A throwaway git repo in a tmpdir.
 *
 * Uploads land in `<session cwd>/.stackboard-drops/`, and every other fixture
 * here runs in the StackBoard checkout itself — so the upload tests get a repo
 * of their own rather than dropping files into the working tree of whoever is
 * running the suite.
 */
function makeTmpRepo() {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "sb-v2-sessions-repo-"));
  const git = (...args) => execFileSync("git", args, { cwd: dir, stdio: "pipe" });
  git("init", "-b", "trunk");
  git("config", "user.email", "harness@stackboard.test");
  git("config", "user.name", "Harness");
  git("commit", "--allow-empty", "-m", "root");
  return dir;
}

/** A multipart POST — the upload routes read the form themselves, so this one
 *  must NOT carry the JSON content-type `v2()` forces. */
async function upload(pathname, filename, contents) {
  const form = new FormData();
  form.append("file", new File([contents], filename, { type: "text/plain" }));
  const res = await fetch(`${BASE_URL}${pathname}`, { method: "POST", body: form });
  const text = await res.text();
  let body;
  try {
    body = JSON.parse(text);
  } catch {
    body = text;
  }
  return { status: res.status, body };
}

describe("api/v2 sessions", () => {
  let host;
  let repo;
  let task;

  before(async () => {
    host = await startHost();
    repo = await seedRepo();
    task = await seedTask({ title: "M0-F11 sessions fixture", repoIds: [repo.id] });
  });

  after(async () => {
    await stopHost(host);
  });

  // ── terminals ───────────────────────────────────────────────────────────

  describe("terminals", () => {
    it("creates a free-standing terminal, lists it, and stops it", async () => {
      const created = await ok("/api/v2/terminals", {
        method: "POST",
        body: JSON.stringify({ repo_id: repo.id, title: "Harness 1" }),
      });
      assert.deepEqual(keysOf(created), TERMINAL_KEYS);
      assert.equal(created.repo_id, repo.id);
      assert.equal(created.repo_name, repo.name);
      assert.equal(created.cwd, repo.path);
      assert.equal(created.task_id, null, "a repo_id terminal is not a task pane");
      assert.equal(created.title, "Harness 1");
      assert.ok(created.started_at > 1_700_000_000_000, "started_at is epoch MILLISECONDS");

      const listed = findTerminal((await ok("/api/v2/terminals")).items, created.id);
      assert.deepEqual(listed, created, "the collection and the create answer the same facts");

      assert.deepEqual(await ok(`/api/v2/terminals/${created.id}/stop`, { method: "POST" }), {
        ok: true,
      });
      await until(
        async () => !findTerminal((await ok("/api/v2/terminals")).items, created.id),
        "the stopped terminal to leave the collection"
      );

      // Unlike the legacy route's `{ ok: false }` with a 200.
      const gone = await v2(`/api/v2/terminals/${created.id}/stop`, { method: "POST" });
      assert.equal(gone.status, 404);
      assert.equal(gone.body.error.code, "not_found");
    });

    it("delivers a whole message into the shell", async () => {
      const t = await ok("/api/v2/terminals", {
        method: "POST",
        body: JSON.stringify({ repo_id: repo.id }),
      });
      assert.deepEqual(
        await ok(`/api/v2/terminals/${t.id}/messages`, {
          method: "POST",
          body: JSON.stringify({ text: "exit" }),
        }),
        { ok: true }
      );
      // The shell acting on the message is the proof it arrived — an ok that
      // wrote nowhere could not end the session.
      await until(
        async () => !findTerminal((await ok("/api/v2/terminals")).items, t.id),
        "the shell to exit on the delivered message"
      );
    });

    it("opens a terminal in a task's workspace and filters by task", async () => {
      const pane = await ok("/api/v2/terminals", {
        method: "POST",
        body: JSON.stringify({ task_id: task.id }),
      });
      assert.equal(pane.task_id, task.id);
      assert.equal(pane.cwd, repo.path, "the fixture task runs in the repo root, no worktree");

      const scoped = (await ok(`/api/v2/terminals?task_id=${task.id}`)).items;
      assert.deepEqual(
        scoped.map((t) => t.id),
        [pane.id],
        "?task_id= returns that task's panes and nothing else"
      );
      // The whole collection carries both kinds; the legacy route's no-param
      // case returns only the free-standing ones, which v2 leaves to the client.
      const all = (await ok("/api/v2/terminals")).items;
      assert.ok(findTerminal(all, pane.id), "an unfiltered list includes task panes");

      await ok(`/api/v2/terminals/${pane.id}/stop`, { method: "POST" });
      await until(
        async () => !findTerminal((await ok("/api/v2/terminals")).items, pane.id),
        "the task pane to stop"
      );
    });

    it("rejects a create with neither repo_id nor task_id", async () => {
      const { status, body } = await v2("/api/v2/terminals", {
        method: "POST",
        body: JSON.stringify({}),
      });
      assert.equal(status, 400);
      assert.equal(body.error.code, "invalid_request");
    });

    it("rejects a non-integer id in the path", async () => {
      const { status, body } = await v2("/api/v2/terminals/abc/stop", { method: "POST" });
      assert.equal(status, 400);
      assert.equal(body.error.code, "invalid_request");
    });

    it("rejects a resize that is not a pair of dimensions", async () => {
      const { status, body } = await v2("/api/v2/terminals/1/resize", {
        method: "POST",
        body: JSON.stringify({ cols: "wide" }),
      });
      assert.equal(status, 400);
      assert.equal(body.error.code, "invalid_request");
      assert.ok(Array.isArray(body.error.details), "zod issues ride along as details");
    });
  });

  // ── aux sessions ────────────────────────────────────────────────────────

  describe("aux-sessions", () => {
    let aux;

    // `task_id` was REQUIRED here until M1-F7 needed the whole board's panes for
    // the Sessions tab; it filters now (docs/api_v2/sessions.md § M1 gap fixes).
    it("lists every task's panes when task_id is omitted", async () => {
      const { status, body } = await v2("/api/v2/aux-sessions");
      assert.equal(status, 200);
      assert.ok(Array.isArray(body.items));
    });

    it("still rejects a task_id that is not an integer", async () => {
      const { status, body } = await v2("/api/v2/aux-sessions?task_id=nope");
      assert.equal(status, 400);
      assert.equal(body.error.code, "invalid_request");
    });

    it("opens a pane and returns it live", async () => {
      aux = await ok("/api/v2/aux-sessions", {
        method: "POST",
        body: JSON.stringify({ task_id: task.id, kind: "shell", label: "Harness pane" }),
      });
      assert.deepEqual(keysOf(aux), AUX_KEYS);
      assert.equal(aux.task_id, task.id);
      assert.equal(aux.kind, "shell");
      assert.equal(aux.label, "Harness pane");
      assert.equal(aux.status, "running");
      assert.equal(aux.live, true);
      assert.equal(aux.crashed, false);
      assert.equal(aux.launcher_name, null, "a shell pane has no launcher");
      assert.equal(aux.ended_at, null);
      assert.ok(aux.created_at > 1_700_000_000_000, "the row's unixepoch SECONDS reach the wire as ms");
    });

    it("records the pane's own last prompt from the aux UserPromptSubmit hook", async () => {
      assert.equal(aux.last_user_prompt, null, "a fresh pane has no prompt yet");
      // The hook Claude Code fires for THIS pane (?aux=), body carrying `prompt`.
      const { status } = await v2(`/api/aux-hooks/UserPromptSubmit?aux=${aux.id}`, {
        method: "POST",
        body: JSON.stringify({ prompt: "refactor the parser" }),
      });
      assert.equal(status, 200);
      const row = await ok(`/api/v2/aux-sessions/${aux.id}`);
      assert.equal(row.last_user_prompt, "refactor the parser", "the pane's own bar, not the task's");
    });

    it("lists and reads the same facts, collection and member", async () => {
      const items = (await ok(`/api/v2/aux-sessions?task_id=${task.id}`)).items;
      assert.deepEqual(items.map((s) => s.id), [aux.id]);
      assert.deepEqual(await ok(`/api/v2/aux-sessions/${aux.id}`), items[0]);
      // …and against what the create returned, so the read is not just
      // self-consistent. (Until M1-F22 this compared against the legacy
      // `GET /api/aux-sessions?taskId=`, which is retired.)
      for (const key of ["task_id", "kind", "label", "cwd", "status", "activity", "live", "crashed"]) {
        assert.deepEqual(items[0][key], aux[key], `${key} changed between write and read`);
      }
      assert.equal(items[0].created_at, aux.created_at, "created_at changed between write and read");
    });

    it("delivers message-level feedback, asserted against the session row", async () => {
      assert.deepEqual(
        await ok(`/api/v2/aux-sessions/${aux.id}/messages`, {
          method: "POST",
          body: JSON.stringify({ text: "exit" }),
        }),
        { ok: true }
      );
      // The row flipping to stopped is the PTY having ACTED on the message —
      // the same effect `POST /api/aux-sessions/{id}/feedback` has, and one an
      // ok that wrote nowhere could not produce.
      const dead = await until(async () => {
        const row = await ok(`/api/v2/aux-sessions/${aux.id}`);
        return row.status === "stopped" && !row.live ? row : null;
      }, "the pane's shell to exit on the delivered message");
      assert.ok(dead.ended_at > 1_700_000_000_000, "ended_at is stamped, in milliseconds");
    });

    it("refuses a message to a dormant pane", async () => {
      const { status, body } = await v2(`/api/v2/aux-sessions/${aux.id}/messages`, {
        method: "POST",
        body: JSON.stringify({ text: "hello" }),
      });
      assert.equal(status, 409);
      assert.equal(body.error.code, "conflict");
    });

    it("resumes a dormant pane, then stops it again", async () => {
      const resumed = await ok(`/api/v2/aux-sessions/${aux.id}/resume`, { method: "POST" });
      assert.equal(resumed.status, "running");
      assert.equal(resumed.live, true);

      assert.deepEqual(await ok(`/api/v2/aux-sessions/${aux.id}/stop`, { method: "POST" }), {
        ok: true,
      });
      await until(async () => {
        const row = await ok(`/api/v2/aux-sessions/${aux.id}`);
        return row.status === "stopped" && !row.live;
      }, "the resumed pane to park again");
    });

    it("removes the pane for good", async () => {
      assert.deepEqual(await ok(`/api/v2/aux-sessions/${aux.id}`, { method: "DELETE" }), {
        deleted: true,
      });
      const gone = await v2(`/api/v2/aux-sessions/${aux.id}`);
      assert.equal(gone.status, 404);
      assert.equal(gone.body.error.code, "not_found");
      const items = (await ok(`/api/v2/aux-sessions?task_id=${task.id}`)).items;
      assert.deepEqual(items, [], "and it is out of the collection");
    });

    it("rejects a create for a task with no provisioned workspace", async () => {
      const bare = await seedTask({ title: "M0-F11 unprovisioned" });
      const { status, body } = await v2("/api/v2/aux-sessions", {
        method: "POST",
        body: JSON.stringify({ task_id: bare.id, kind: "shell", label: "nope" }),
      });
      assert.equal(status, 400);
      assert.equal(body.error.code, "invalid_request");
    });

    it("rejects a create with a blank label", async () => {
      const { status, body } = await v2("/api/v2/aux-sessions", {
        method: "POST",
        body: JSON.stringify({ task_id: task.id, kind: "shell", label: "   " }),
      });
      assert.equal(status, 400);
      assert.equal(body.error.code, "invalid_request");
    });
  });

  // ── chats ───────────────────────────────────────────────────────────────

  describe("chats", () => {
    // Reads and error paths only: creating a chat spawns a real `claude`.
    it("lists chats, every row carrying the declared shape", async () => {
      const body = await ok("/api/v2/chats");
      assert.ok(Array.isArray(body.items));
      for (const chat of body.items) assert.deepEqual(keysOf(chat), CHAT_KEYS);
    });

    it("rejects a create with neither repo_id nor task_id", async () => {
      const { status, body } = await v2("/api/v2/chats", {
        method: "POST",
        body: JSON.stringify({ title: "nowhere" }),
      });
      assert.equal(status, 400);
      assert.equal(body.error.code, "invalid_request");
    });

    it("rejects an agent a chat cannot be spawned as", async () => {
      const { status, body } = await v2("/api/v2/chats", {
        method: "POST",
        body: JSON.stringify({ agent: "nobody" }),
      });
      assert.equal(status, 400);
      assert.equal(body.error.code, "invalid_request");
    });

    // BBot Chat is `POST {agent: "bbot"}` — spawning it is a real `claude`, so
    // what is pinned is the definition it spawns from: the prompt IS its CLI
    // context, and it may edit StackBoard's checkout when asked.
    it("the bbot agent is a builtin session agent that knows the stackboard CLI", async () => {
      const agent = await ok("/api/v2/agents/bbot");
      assert.equal(agent.builtin, "bbot");
      assert.equal(agent.mode, "session");
      for (const verb of ["task list", "task show", "task conversation", "task inject"]) {
        assert.ok(agent.system_prompt.includes(`stackboard ${verb}`), `the prompt never names \`${verb}\``);
      }
      assert.deepEqual(agent.disallowed_tools ?? [], []);
    });

    it("404s a stop for a chat that is not live", async () => {
      const { status, body } = await v2("/api/v2/chats/424242/stop", { method: "POST" });
      assert.equal(status, 404);
      assert.equal(body.error.code, "not_found");
    });

    it("409s a message to a chat that is not live", async () => {
      const { status, body } = await v2("/api/v2/chats/424242/messages", {
        method: "POST",
        body: JSON.stringify({ text: "hi" }),
      });
      assert.equal(status, 409);
      assert.equal(body.error.code, "conflict");
    });
  });

  // ── manager pool ────────────────────────────────────────────────────────

  describe("manager", () => {
    it("reports the pool with the cap the Manager agent configures", async () => {
      const pool = await ok("/api/v2/manager");
      assert.deepEqual(keysOf(pool), ["items", "max_concurrent", "queued"]);
      assert.ok(Array.isArray(pool.items));
      // The cap is the Manager AGENT's `max_concurrent`, not a number this
      // route invents — `managerSession.maxConcurrent()` resolves it from the
      // agent definitions, which v2 serves too. (Until M1-F22 this compared
      // against the legacy `GET /api/manager`, which is retired.)
      const manager = (await ok("/api/v2/agents")).items.find((a) => a.builtin === "manager");
      assert.ok(manager, "the Manager builtin agent must be resolvable");
      assert.equal(pool.max_concurrent, manager.max_concurrent ?? 1);
      assert.equal(typeof pool.queued, "number");
    });

    it("stops the whole pool idempotently", async () => {
      assert.deepEqual(await ok("/api/v2/manager", { method: "DELETE" }), { stopped: 0 });
    });

    it("404s an id that is not in the pool", async () => {
      const { status, body } = await v2("/api/v2/manager/424242");
      assert.equal(status, 404);
      assert.equal(body.error.code, "not_found");
    });
  });

  // ── manager runs ────────────────────────────────────────────────────────

  describe("manager-runs", () => {
    const SESSION = "0f9f4f8e-1c2b-4a3d-8e7f-000000000f11";

    it("bridges a logged decision to its run", async () => {
      // The decision log is the only durable link from a task to a Manager
      // transcript, and a real Manager is a real `claude`. Write the row.
      const db = new Database(DB_PATH);
      try {
        db.prepare(
          `INSERT INTO manager_decision (task_id, summary, manager_session_id) VALUES (?, ?, ?)`
        ).run(task.id, "harness decision", SESSION);
      } finally {
        db.close();
      }

      const mine = (await ok("/api/v2/manager-runs")).items.find((r) => r.session_id === SESSION);
      assert.ok(mine, "the run shows up for its still-active task");
      assert.deepEqual(keysOf(mine), MANAGER_RUN_KEYS);
      assert.equal(mine.task_id, task.id);
      assert.ok(mine.created_at > 1_700_000_000_000, "unixepoch SECONDS reach the wire as ms");

      // The task's title and key were joined in by the legacy route for one
      // screen; a v2 client looks them up from /api/v2/tasks, so they must NOT
      // be here. (That route was retired by M1-F22; the join is the client's.)
      assert.equal(mine.title, undefined);
      assert.equal(mine.jira_key, undefined);
      const task_ = await ok(`/api/v2/tasks/${mine.task_id}`);
      assert.ok(task_.title, "…and the lookup a client makes instead still works");
    });

    it("keeps every spawn on record, decision or not (manager-runs/history)", async () => {
      // The log is written by the pool around a real `claude`; the rows are
      // seeded straight into the table the route reads.
      const db = new Database(DB_PATH);
      let ids;
      try {
        const ins = db.prepare(
          `INSERT INTO manager_run
             (claude_session_id, launcher, started_at, ended_at, status, task_id, notification_id)
           VALUES (?, ?, ?, ?, ?, ?, ?)`
        );
        ids = [
          ins.run(null, "sonnet", 1_700_000_000, null, "running", null, null),
          ins.run(SESSION, "sonnet", 1_700_000_100, 1_700_000_200, "completed", task.id, 7),
          ins.run("1b2c3d4e-0000-4000-8000-000000000f12", "sonnet", 1_700_000_300, 1_700_000_301, "killed", null, 8),
        ].map((r) => Number(r.lastInsertRowid));
      } finally {
        db.close();
      }
      const { items } = await ok("/api/v2/manager-runs/history");
      const mine = items.filter((r) => ids.includes(r.id));
      assert.deepEqual(mine.map((r) => r.id), [...ids].reverse(), "newest first");

      const done = mine.find((r) => r.id === ids[1]);
      assert.deepEqual(Object.keys(done).sort(), [
        "ended_at", "id", "launcher", "notification_id", "session_id", "started_at", "status", "task_id",
      ]);
      assert.equal(done.session_id, SESSION);
      assert.equal(done.started_at, 1_700_000_100_000, "seconds in the table, ms on the wire");
      assert.equal(done.ended_at, 1_700_000_200_000);
      assert.equal(done.status, "completed");
      assert.equal(done.task_id, task.id);
      assert.equal(done.notification_id, 7);

      // A run that died before its first hook has no session id and is STILL listed.
      const live = mine.find((r) => r.id === ids[0]);
      assert.equal(live.session_id, null);
      assert.equal(live.ended_at, null);
      assert.equal(live.status, "running");
      // A task-less one too — the decision-keyed summary route can never show it.
      assert.equal(mine.find((r) => r.id === ids[2]).task_id, null);

      const bad = await v2("/api/v2/manager-runs/history?limit=0");
      assert.equal(bad.status, 400);
    });

    it("404s a transcript that is not on disk, and a malformed session id", async () => {
      for (const id of [SESSION, "../escape"]) {
        const { status, body } = await v2(`/api/v2/manager-runs/${encodeURIComponent(id)}`);
        assert.equal(status, 404, `${id} should 404`);
        assert.equal(body.error.code, "not_found");
      }
    });
  });

  // ── uploads and resize ──────────────────────────────────────────────────

  describe("uploads and resize", () => {
    let dropRepo;
    let dropTask;

    before(async () => {
      dropRepo = await seedRepo(makeTmpRepo());
      dropTask = await seedTask({ title: "M0-F11 drops fixture", repoIds: [dropRepo.id] });
    });

    it("drops a file into a terminal's own cwd and answers with where it landed", async () => {
      const t = await ok("/api/v2/terminals", {
        method: "POST",
        body: JSON.stringify({ repo_id: dropRepo.id, title: "Drops" }),
      });
      const { status, body } = await upload(
        `/api/v2/terminals/${t.id}/uploads`,
        "note.txt",
        "dropped by the harness"
      );
      assert.equal(status, 200, `expected 200, got ${status}: ${JSON.stringify(body)}`);
      assert.deepEqual(keysOf(body), ["paths"]);
      assert.equal(body.paths.length, 1);
      // The path it returned is where the file actually is — an `ok` that wrote
      // nowhere, or wrote somewhere else, could not satisfy this.
      assert.ok(body.paths[0].startsWith(dropRepo.path), "the drop is inside the session's cwd");
      assert.equal(fs.readFileSync(body.paths[0], "utf8"), "dropped by the harness");

      // And the drop dir is kept out of the repo's `git status` — through
      // `info/exclude`, never `.gitignore`, so a screenshot cannot become a diff
      // and an agent's `git add -A` cannot pick it up.
      const git = (...args) => execFileSync("git", ["-C", dropRepo.path, ...args], { encoding: "utf8" });
      const exclude = path.resolve(dropRepo.path, git("rev-parse", "--git-path", "info/exclude").trim());
      assert.ok(
        fs.readFileSync(exclude, "utf8").split("\n").includes(".stackboard-drops/"),
        "info/exclude lists the drop dir"
      );
      assert.equal(git("status", "--porcelain").includes(".stackboard-drops"), false, "invisible to git status");

      // A second drop of the same name is a second file, never an overwrite.
      const again = await upload(`/api/v2/terminals/${t.id}/uploads`, "note.txt", "the second one");
      assert.equal(again.status, 200);
      assert.notEqual(again.body.paths[0], body.paths[0]);
      assert.equal(fs.readFileSync(body.paths[0], "utf8"), "dropped by the harness");

      await ok(`/api/v2/terminals/${t.id}/stop`, { method: "POST" });
    });

    it("refuses an upload with no file rather than writing an empty drop", async () => {
      const t = await ok("/api/v2/terminals", {
        method: "POST",
        body: JSON.stringify({ repo_id: dropRepo.id }),
      });
      const res = await fetch(`${BASE_URL}/api/v2/terminals/${t.id}/uploads`, {
        method: "POST",
        body: new FormData(),
      });
      assert.equal(res.status, 400);
      assert.equal((await res.json()).error.code, "invalid_request");
      await ok(`/api/v2/terminals/${t.id}/stop`, { method: "POST" });
    });

    it("resizes a live terminal's PTY", async () => {
      const t = await ok("/api/v2/terminals", {
        method: "POST",
        body: JSON.stringify({ repo_id: dropRepo.id }),
      });
      assert.deepEqual(
        await ok(`/api/v2/terminals/${t.id}/resize`, {
          method: "POST",
          body: JSON.stringify({ cols: 100, rows: 30 }),
        }),
        { ok: true }
      );
      await ok(`/api/v2/terminals/${t.id}/stop`, { method: "POST" });

      // A dead session cannot be resized, and says so rather than pretending.
      // Stop is a SIGHUP and the manager drops the entry when the PTY EXITS, so
      // the refusal is polled for the same way the aux pane below polls for its
      // park — never slept on. On a loaded host the first resize after the stop
      // still lands on a live PTY and answers 200.
      const gone = await until(async () => {
        const res = await v2(`/api/v2/terminals/${t.id}/resize`, {
          method: "POST",
          body: JSON.stringify({ cols: 100, rows: 30 }),
        });
        return res.status === 200 ? null : res;
      }, "the terminal's PTY to exit");
      assert.equal(gone.status, 409);
      assert.equal(gone.body.error.code, "conflict");
    });

    it("resizes an aux pane and drops a file into it", async () => {
      const pane = await ok("/api/v2/aux-sessions", {
        method: "POST",
        body: JSON.stringify({ task_id: dropTask.id, kind: "shell", label: "Drops pane" }),
      });
      assert.equal(pane.cwd, dropRepo.path);

      assert.deepEqual(
        await ok(`/api/v2/aux-sessions/${pane.id}/resize`, {
          method: "POST",
          body: JSON.stringify({ cols: 90, rows: 24 }),
        }),
        { ok: true }
      );

      const drop = await upload(
        `/api/v2/aux-sessions/${pane.id}/uploads`,
        "pane.txt",
        "into the pane"
      );
      assert.equal(drop.status, 200, `expected 200, got ${drop.status}: ${JSON.stringify(drop.body)}`);
      assert.equal(fs.readFileSync(drop.body.paths[0], "utf8"), "into the pane");

      await ok(`/api/v2/aux-sessions/${pane.id}/stop`, { method: "POST" });
      // The PTY dies when it dies — poll for it, never sleep on it.
      await until(async () => {
        const row = await ok(`/api/v2/aux-sessions/${pane.id}`);
        return row.status === "stopped" && !row.live;
      }, "the pane to park");

      // Dormant, not deleted — so the refusal is a conflict, not a 404.
      const dormant = await v2(`/api/v2/aux-sessions/${pane.id}/resize`, {
        method: "POST",
        body: JSON.stringify({ cols: 90, rows: 24 }),
      });
      assert.equal(dormant.status, 409);
      assert.equal(dormant.body.error.code, "conflict");

      // An upload still lands, though, and deliberately: a dormant pane keeps
      // its cwd, so dropping a file in before resuming it is the normal way to
      // hand the session something to look at.
      const late = await upload(`/api/v2/aux-sessions/${pane.id}/uploads`, "late.txt", "for later");
      assert.equal(late.status, 200, `expected 200, got ${late.status}: ${JSON.stringify(late.body)}`);
      assert.equal(fs.readFileSync(late.body.paths[0], "utf8"), "for later");

      // Deleting the pane is what takes the cwd away with it.
      await ok(`/api/v2/aux-sessions/${pane.id}`, { method: "DELETE" });
      const gone = await upload(`/api/v2/aux-sessions/${pane.id}/uploads`, "gone.txt", "nowhere");
      assert.equal(gone.status, 409);
      assert.equal(gone.body.error.code, "conflict");
    });

    it("409s a resize and an upload for a chat that is not live", async () => {
      // Creating a chat spawns a real `claude`; the error paths are what this
      // family can assert deterministically, as everywhere else in this file.
      const resized = await v2("/api/v2/chats/424242/resize", {
        method: "POST",
        body: JSON.stringify({ cols: 80, rows: 24 }),
      });
      assert.equal(resized.status, 409);
      assert.equal(resized.body.error.code, "conflict");

      const dropped = await upload("/api/v2/chats/424242/uploads", "nowhere.txt", "no session");
      assert.equal(dropped.status, 409);
      assert.equal(dropped.body.error.code, "conflict");
    });

    it("409s a message and a resize for a Manager that is not in the pool", async () => {
      const said = await v2("/api/v2/manager/424242/messages", {
        method: "POST",
        body: JSON.stringify({ text: "anyone there?" }),
      });
      assert.equal(said.status, 409);
      assert.equal(said.body.error.code, "conflict");

      const resized = await v2("/api/v2/manager/424242/resize", {
        method: "POST",
        body: JSON.stringify({ cols: 80, rows: 24 }),
      });
      assert.equal(resized.status, 409);
      assert.equal(resized.body.error.code, "conflict");
    });

    it("rejects a resize that is not a pair of dimensions, on every family", async () => {
      for (const p of [
        "/api/v2/aux-sessions/1/resize",
        "/api/v2/chats/1/resize",
        "/api/v2/manager/1/resize",
      ]) {
        const { status, body } = await v2(p, { method: "POST", body: JSON.stringify({ rows: 0 }) });
        assert.equal(status, 400, `${p} → ${status}`);
        assert.equal(body.error.code, "invalid_request");
      }
    });
  });
});
