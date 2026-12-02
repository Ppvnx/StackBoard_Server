/**
 * The /api/v2 runs group (M0-F10, D8): runs + session state, the replay
 * buffer, the pending question, the tool-call log, and the session lifecycle
 * writes.
 *
 * Every assertion here is against real behaviour, not HTTP status alone: the
 * buffer is compared BYTE FOR BYTE with the legacy route's for the same live
 * PTY, and each mutation is checked against the run row and the PTY it acted
 * on. A 200 already means the route wrapper validated the payload against its
 * declared schema — a mismatch would have surfaced as a 500 — so these check
 * the things a schema cannot: that the effect happened.
 *
 * Determinism: the lifecycle suite starts a session through the REAL
 * `ptyManager.start` path, which means a real launcher. Spawning `claude`
 * would need network, a seat and a worktree, so the fixture registers a
 * launcher whose `cmd` is a shell that prints a marker and then `exec cat` —
 * a genuine PTY that echoes instead of thinking. StackBoard appends its own
 * argv (`--settings`, `--resume`, …) to a launcher's cmd, so the cmd ends in
 * `#` and those flags are commented out by the shell.
 *
 * One endpoint is deliberately NOT exercised: `POST /api/v2/runs/restart-all`
 * acts on every live session on the host, and `node --test` shares ONE host
 * across test files — calling it would restart a sibling file's fixture, and
 * respawn it through the real launcher. Its blast radius is the whole suite.
 */
import assert from "node:assert/strict";
import { randomUUID } from "node:crypto";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { after, before, describe, it } from "node:test";
import Database from "better-sqlite3";
import { BASE_URL, DB_PATH, REPO_ROOT, api, startHost, stopHost } from "../helpers/host.mjs";
import { PTY_READY_MARKER, moveTask, seedFixture, seedRepo, seedTask } from "../helpers/seed.mjs";

/** The presentation check's pattern, applied to LIVE payload keys. */
const PRESENTATION = /display|formatted|_html|_text/i;

/** Marker the lifecycle fixture's launcher prints before it becomes `cat`. */
const LAUNCHER_MARKER = "STACKBOARD_V2_RUNS_READY";
const TEST_LAUNCHER = "stackboard-v2-runs-test";
/** Prints the argv StackBoard appends (TEST_LAUNCHER comments it out). */
const ARGV_LAUNCHER = "stackboard-v2-runs-argv";

/** Raw request — `api()` throws on non-2xx and these tests assert on errors. */
async function v2(pathname, init) {
  const res = await fetch(`${BASE_URL}${pathname}`, {
    ...init,
    headers: { "content-type": "application/json", ...init?.headers },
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

/**
 * Bounded poll — never a fixed sleep. Returns the first truthy result.
 *
 * 30s, matching `test/api-v2/sessions.test.mjs`'s poll for the identical wait:
 * the longest thing polled here is a SIGHUP'd PTY exiting, and on a loaded box
 * that crossed 20s. The deadline is a hang-guard — it exists so a regression
 * FAILS instead of hanging, and 20 against 30 does not change what it catches.
 */
async function until(fn, what, timeoutMs = 30_000) {
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    const got = await fn();
    if (got) return got;
    if (Date.now() > deadline) throw new Error(`timed out after ${timeoutMs}ms waiting for ${what}`);
    await new Promise((r) => setTimeout(r, 100));
  }
}

/** Direct DB access, the way seed.mjs does it — for fixtures with no route. */
function withDb(fn) {
  const db = new Database(DB_PATH);
  try {
    return fn(db);
  } finally {
    db.close();
  }
}

describe("/api/v2 runs", () => {
  let host;
  /** The seeded live PTY (a daemon-spawned `cat`) and its task. */
  let fixture;
  /** A finished run row on the same task — the "historical" half. */
  let historicalRunId;

  before(async () => {
    host = await startHost();
    fixture = await seedFixture({ title: "v2 runs fixture" });
    historicalRunId = withDb(
      (db) =>
        Number(
          db
            .prepare(
              `INSERT INTO agent_run (task_id, status, ended_at, exit_reason, duration_ms, cost_usd)
               VALUES (?, 'completed', unixepoch(), 'test-fixture', 1234, 0.5)`
            )
            .run(fixture.task.id).lastInsertRowid
        )
    );
  });

  after(async () => {
    await stopHost(host);
  });

  // ── GET /api/v2/runs ────────────────────────────────────────────────────

  describe("GET /api/v2/oneshot-runs", () => {
    // The log is written by lib/oneshot_agent inside a flow step, which needs an
    // LLM to answer; the rows are seeded straight into the table the route
    // reads, so what is asserted is the route's shape, order, filters and cap.
    const seed = (rows) =>
      withDb((db) => {
        const ins = db.prepare(
          `INSERT INTO oneshot_run
             (agent_id, flow_id, task_id, started_at, duration_ms, ok, cached, reason, outputs, launcher, model)
           VALUES (@agent_id, @flow_id, @task_id, @started_at, @duration_ms, @ok, @cached, @reason, @outputs, @launcher, @model)`
        );
        db.transaction(() => rows.forEach((r) => ins.run(r))).call();
      });
    const row = (over) => ({
      agent_id: "judge",
      flow_id: "session_stop",
      task_id: 1,
      started_at: 1_700_000_000,
      duration_ms: 42,
      ok: 1,
      cached: 0,
      reason: null,
      outputs: JSON.stringify({ column: "in_review" }),
      launcher: "test",
      model: "m",
      ...over,
    });

    it("lists the logged calls newest first, decoded", async () => {
      seed([
        row({ agent_id: "judge" }),
        row({ agent_id: "slack_title", task_id: null, ok: 0, reason: "timeout", outputs: null, cached: 1 }),
      ]);
      const { status, body } = await v2("/api/v2/oneshot-runs?limit=2");
      assert.equal(status, 200);
      const [failed, judged] = body.items;
      assert.equal(failed.agent_id, "slack_title");
      assert.equal(failed.ok, false);
      assert.equal(failed.cached, true);
      assert.equal(failed.reason, "timeout");
      assert.equal(failed.outputs, null);
      assert.equal(failed.task_id, null);
      assert.equal(judged.agent_id, "judge");
      assert.equal(judged.ok, true);
      assert.deepEqual(judged.outputs, { column: "in_review" });
      assert.equal(judged.started_at, 1_700_000_000_000, "seconds in the table, ms on the wire");
      for (const key of Object.keys(judged)) assert.doesNotMatch(key, PRESENTATION);
    });

    it("filters by agent and by task", async () => {
      const { body: byAgent } = await v2("/api/v2/oneshot-runs?agent=slack_title");
      assert.ok(byAgent.items.length >= 1);
      assert.ok(byAgent.items.every((r) => r.agent_id === "slack_title"));
      const { body: byTask } = await v2("/api/v2/oneshot-runs?task_id=1");
      assert.ok(byTask.items.length >= 1);
      assert.ok(byTask.items.every((r) => r.task_id === 1));
    });

    it("keeps only the newest 2000 rows — a read prunes the rest", async () => {
      seed(Array.from({ length: 2100 }, (_, i) => row({ agent_id: `bulk-${i}` })));
      await v2("/api/v2/oneshot-runs?limit=1");
      const n = withDb((db) => db.prepare("SELECT COUNT(*) AS n FROM oneshot_run").get().n);
      assert.equal(n, 2000);
    });

    it("400s a bad query", async () => {
      const { status, body } = await v2("/api/v2/oneshot-runs?limit=0");
      assert.equal(status, 400);
      assert.equal(body.error.code, "invalid_request");
    });
  });

  describe("GET /api/v2/runs", () => {
    it("returns live AND historical runs, each with its session state", async () => {
      const { status, body } = await v2(`/api/v2/runs?task_id=${fixture.task.id}`);
      assert.equal(status, 200, `expected 200, got ${status}: ${JSON.stringify(body)}`);

      const live = body.items.find((r) => r.id === fixture.runId);
      const done = body.items.find((r) => r.id === historicalRunId);
      assert.ok(live, "the live run is missing from the collection");
      assert.ok(done, "the historical run is missing from the collection");

      // The live run carries a session; the finished one carries null. That
      // distinction IS the endpoint's "with their session state".
      assert.notEqual(live.session, null, "a run with a live PTY must carry a session");
      assert.equal(typeof live.session.cwd, "string");
      assert.equal(live.session.remote_host, null);
      assert.equal(live.session.stopping, false);
      assert.equal(live.status, "running");

      assert.equal(done.session, null, "a finished run must carry no session");
      assert.equal(done.status, "completed");
      assert.equal(done.exit_reason, "test-fixture");
      assert.equal(done.duration_ms, 1234);
      assert.equal(done.cost_usd, 0.5);
    });

    it("returns exactly the declared fields", async () => {
      const { body } = await v2(`/api/v2/runs?task_id=${fixture.task.id}`);
      // zod strips what the schema does not declare, so the wire surface can
      // only ever be the documented one — no row internals leak through.
      assert.deepEqual(Object.keys(body).sort(), ["items", "next_cursor"]);
      assert.deepEqual(
        Object.keys(body.items[0]).sort(),
        [
          "claude_session_id",
          "cleared_at",
          "compacted_at",
          "context_tokens",
          "cost_usd",
          "duration_ms",
          "ended_at",
          "exit_reason",
          "id",
          "last_activity_at",
          "restart_for",
          "role",
          "session",
          "session_id_shared",
          "started_at",
          "status",
          "task_id",
        ]
      );
    });

    it("reports timestamps as epoch MILLISECONDS, not the stored seconds", async () => {
      const { body } = await v2(`/api/v2/runs?task_id=${fixture.task.id}`);
      const stored = withDb((db) =>
        db.prepare("SELECT started_at FROM agent_run WHERE id = ?").get(fixture.runId)
      ).started_at;
      const live = body.items.find((r) => r.id === fixture.runId);
      assert.equal(live.started_at, stored * 1000, "started_at must be the stored seconds × 1000");
      // Cheap independent check that it really is a millisecond epoch.
      assert.ok(live.started_at > 1_600_000_000_000, `${live.started_at} is not epoch ms`);
    });

    it("filters by status — the active-runs view", async () => {
      const { body } = await v2(`/api/v2/runs?task_id=${fixture.task.id}&status=running`);
      const ids = body.items.map((r) => r.id);
      assert.ok(ids.includes(fixture.runId), "the running run should be listed");
      assert.ok(!ids.includes(historicalRunId), "a completed run is not `status=running`");
    });

    it("filters by role — `any` is the Agents page's view, a value is one agent's", async () => {
      // A keeper's completed run beside the fixture's two user-driven (null-role)
      // rows; removed again so the paging test below still sees the historical
      // fixture as the newest row.
      const keeperRunId = withDb((db) =>
        Number(
          db
            .prepare(
              `INSERT INTO agent_run (task_id, status, role, ended_at) VALUES (?, 'completed', 'keeper', unixepoch())`
            )
            .run(fixture.task.id).lastInsertRowid
        )
      );
      try {
        const q = (extra) => v2(`/api/v2/runs?task_id=${fixture.task.id}${extra}`).then((r) => r.body.items.map((i) => i.id));
        assert.deepEqual(await q("&role=any"), [keeperRunId], "`any` must drop every null-role run");
        assert.deepEqual(await q("&role=keeper"), [keeperRunId]);
        assert.deepEqual(await q("&role=worker"), []);
        assert.ok((await q("")).includes(fixture.runId), "no filter still lists the user's own runs");
        const { status } = await v2(`/api/v2/runs?role=nope`);
        assert.equal(status, 400, "an unknown role is a bad query, not an empty page");
      } finally {
        withDb((db) => db.prepare("DELETE FROM agent_run WHERE id = ?").run(keeperRunId));
      }
    });

    it("pages, and the cursor resumes where the page stopped", async () => {
      const first = await v2(`/api/v2/runs?task_id=${fixture.task.id}&limit=1`);
      assert.equal(first.body.items.length, 1);
      // Ids descend, so page one is the newest run: the historical fixture.
      assert.equal(first.body.items[0].id, historicalRunId);
      assert.equal(first.body.next_cursor, String(historicalRunId));

      const second = await v2(
        `/api/v2/runs?task_id=${fixture.task.id}&limit=1&cursor=${first.body.next_cursor}`
      );
      assert.equal(second.body.items[0].id, fixture.runId, "page two must resume below the cursor");
      assert.equal(second.body.next_cursor, null, "that was the last page");
    });

    it("rejects a query parameter it cannot parse", async () => {
      const { status, body } = await v2("/api/v2/runs?status=nonsense");
      assert.equal(status, 400);
      assert.equal(body.error.code, "invalid_request");
    });

    it("carries no presentation-shaped field", async () => {
      const { body } = await v2(`/api/v2/runs?task_id=${fixture.task.id}`);
      const keys = [
        ...Object.keys(body.items[0]),
        ...Object.keys(body.items.find((r) => r.session)?.session ?? {}),
      ];
      const bad = keys.filter((k) => PRESENTATION.test(k));
      assert.deepEqual(bad, [], `presentation-shaped key(s) on a live v2 payload: ${bad}`);
    });
  });

  // ── GET /api/v2/runs/{id} ───────────────────────────────────────────────

  describe("GET /api/v2/runs/{id}", () => {
    it("returns the run", async () => {
      const { status, body } = await v2(`/api/v2/runs/${fixture.runId}`);
      assert.equal(status, 200);
      assert.equal(body.id, fixture.runId);
      assert.equal(body.task_id, fixture.task.id);
    });

    it("404s an id that is not a run", async () => {
      const { status, body } = await v2("/api/v2/runs/99999999");
      assert.equal(status, 404);
      assert.equal(body.error.code, "not_found");
    });

    it("400s an id that is not a number", async () => {
      const { status, body } = await v2("/api/v2/runs/not-an-id");
      assert.equal(status, 400);
      assert.equal(body.error.code, "invalid_request");
    });
  });

  // ── GET /api/v2/runs/{id}/buffer ────────────────────────────────────────

  describe("GET /api/v2/runs/{id}/buffer", () => {
    it("returns byte-for-byte what the legacy route returns for the same run", async () => {
      // Wait for the fixture PTY's first output so the comparison is over a
      // buffer with real content, not two empty strings.
      await until(async () => {
        const { body } = await v2(`/api/v2/runs/${fixture.runId}/buffer`);
        return body.data?.includes(PTY_READY_MARKER);
      }, "the fixture PTY's ready marker");

      // Both reads hit the same in-process buffer; fetch them back to back so
      // a live chunk landing in between can't be mistaken for a difference.
      const [next, legacy] = await Promise.all([
        v2(`/api/v2/runs/${fixture.runId}/buffer`),
        v2(`/api/runs/${fixture.runId}/buffer`),
      ]);
      assert.equal(next.status, 200);
      assert.equal(legacy.status, 200);
      assert.equal(
        next.body.data,
        legacy.body.data,
        "v2's replay buffer must be byte-identical to the legacy route's"
      );
      assert.equal(next.body.offset, legacy.body.offset, "the all-time byte offset must match");
      assert.equal(next.body.running, true);
      assert.equal(next.body.cols, 120);
      assert.equal(next.body.rows, 40);
    });

    it("covers [offset - data.length, offset)", async () => {
      const { body } = await v2(`/api/v2/runs/${fixture.runId}/buffer`);
      assert.ok(
        body.offset >= body.data.length,
        `offset ${body.offset} cannot be behind the buffer it ends`
      );
    });

    it("answers an unknown run with an empty buffer, not a 404", async () => {
      // PtyManager retains dead buffers and legitimately knows nothing about
      // an id it never saw — "no output" is the honest answer, not an error.
      const { status, body } = await v2("/api/v2/runs/99999999/buffer");
      assert.equal(status, 200);
      assert.equal(body.data, "");
      assert.equal(body.running, false);
    });

    it("drops the settings values that rode along on the legacy response", async () => {
      const { body } = await v2(`/api/v2/runs/${fixture.runId}/buffer`);
      for (const k of ["bottomPaddingRows", "scrollSensitivity"]) {
        assert.ok(!(k in body), `${k} is a Settings → Terminal value, not run data`);
      }
    });
  });

  // ── GET /api/v2/runs/{id}/question ──────────────────────────────────────

  describe("GET /api/v2/runs/{id}/question", () => {
    it("returns null when the agent is not blocked", async () => {
      const { status, body } = await v2(`/api/v2/runs/${historicalRunId}/question`);
      assert.equal(status, 200);
      assert.equal(body.question, null);
    });

    it("passes the AskUserQuestion payload through, extra fields and all", async () => {
      const payload = {
        questions: [
          {
            question: "Which cache backend?",
            header: "Cache",
            multiSelect: false,
            options: [{ label: "Redis", description: "Already deployed" }],
            // A field v2 does not declare: the schema is loose precisely so a
            // newer Claude Code can add one without it being stripped here.
            preview: "redis://",
          },
        ],
      };
      withDb((db) =>
        db
          .prepare("UPDATE agent_run SET pending_question = ? WHERE id = ?")
          .run(JSON.stringify(payload), historicalRunId)
      );
      const { status, body } = await v2(`/api/v2/runs/${historicalRunId}/question`);
      assert.equal(status, 200);
      assert.deepEqual(body.question, payload);
    });

    it("treats a corrupt payload as no question rather than failing", async () => {
      withDb((db) =>
        db.prepare("UPDATE agent_run SET pending_question = ? WHERE id = ?").run("{not json", historicalRunId)
      );
      const { status, body } = await v2(`/api/v2/runs/${historicalRunId}/question`);
      assert.equal(status, 200);
      assert.equal(body.question, null);
      withDb((db) =>
        db.prepare("UPDATE agent_run SET pending_question = NULL WHERE id = ?").run(historicalRunId)
      );
    });
  });

  // ── GET /api/v2/tool-calls ──────────────────────────────────────────────

  describe("GET /api/v2/tool-calls", () => {
    const older = "npm run typecheck";
    const newer = "npm test";

    before(() => {
      withDb((db) => {
        const insert = db.prepare(
          "INSERT INTO tool_call (task_id, run_id, session, cwd, tool, command) VALUES (?, ?, ?, ?, 'Bash', ?)"
        );
        insert.run(fixture.task.id, fixture.runId, "sess-1", REPO_ROOT, older);
        insert.run(fixture.task.id, fixture.runId, "sess-1", REPO_ROOT, newer);
      });
    });

    it("returns the log newest-first with the live total", async () => {
      const { status, body } = await v2("/api/v2/tool-calls");
      assert.equal(status, 200);
      assert.equal(body.items[0].command, newer);
      assert.equal(body.items[0].tool, "Bash");
      assert.equal(body.items[0].run_id, fixture.runId);
      assert.ok(body.total >= 2, `total should count every retained row, got ${body.total}`);
      assert.ok(
        body.items[0].created_at > 1_600_000_000_000,
        "created_at must be epoch milliseconds"
      );
    });

    it("pages by cursor", async () => {
      const first = await v2("/api/v2/tool-calls?limit=1");
      assert.equal(first.body.items.length, 1);
      assert.equal(first.body.items[0].command, newer);
      assert.ok(first.body.next_cursor, "there is more than one row, so a cursor is expected");

      const second = await v2(`/api/v2/tool-calls?limit=1&cursor=${first.body.next_cursor}`);
      assert.equal(second.body.items[0].command, older, "page two must resume below the cursor");
    });
  });

  // ── the session lifecycle ───────────────────────────────────────────────

  describe("session lifecycle", () => {
    /** The task started through v2, on the echo launcher. */
    let task;
    /** The run POST /api/v2/runs created, then whatever restart replaced it. */
    let runId;

    before(async () => {
      // Register the deterministic launcher ALONGSIDE the configured ones and
      // pin it on this task only, so nothing else on the shared host changes.
      const settings = await api("/api/v2/settings");
      await api("/api/v2/settings", {
        method: "PATCH",
        body: JSON.stringify({
          launchers: [
            ...settings.launchers,
            {
              name: TEST_LAUNCHER,
              provider: settings.providers.find((p) => p.type === "claude-code").id,
              // Trailing `#` comments out the argv StackBoard appends.
              cmd: `sh -c 'echo ${LAUNCHER_MARKER}; exec cat' #`,
            },
            {
              name: ARGV_LAUNCHER,
              provider: settings.providers.find((p) => p.type === "claude-code").id,
              cmd: `sh -c 'echo "ARGV $*"; exec cat' argv`,
            },
          ],
        }),
      });

      const repo = await seedRepo();
      task = await seedTask({ title: "v2 lifecycle fixture", repoIds: [repo.id] });
      await moveTask(task.id, "in_progress");
      await api(`/api/v2/tasks/${task.id}`, {
        method: "PATCH",
        body: JSON.stringify({ launcher_name: TEST_LAUNCHER }),
      });
    });

    after(async () => {
      // Never leave a PTY running for the next test file to trip over.
      if (runId) await v2(`/api/v2/runs/${runId}/stop`, { method: "POST", body: "{}" });
    });

    it("starts a session for a task and returns the live run", async () => {
      // The task's history: a worker's run, then a verifier's — the transient
      // visitor that took the slot after it. A start that names no role (this
      // POST, an Auto Start wake) must come up as the WORKER's, or the card
      // falls off the Agents page's Runs tab and out of the board's
      // service-agent filter. lib/runs createRun's inheritedRole.
      withDb((db) => {
        const ins = db.prepare(
          `INSERT INTO agent_run (task_id, status, role, ended_at) VALUES (?, 'completed', ?, unixepoch())`
        );
        ins.run(task.id, "worker");
        ins.run(task.id, "verifier");
      });
      const { status, body } = await v2("/api/v2/runs", {
        method: "POST",
        body: JSON.stringify({ task_id: task.id }),
      });
      assert.equal(status, 200, `expected 200, got ${status}: ${JSON.stringify(body)}`);
      runId = body.id;
      assert.equal(body.task_id, task.id);
      assert.equal(body.status, "running");
      assert.equal(body.role, "worker", "a role-less start inherits the latest NON-transient role");
      assert.notEqual(body.session, null, "a just-started run must carry a live session");
      assert.equal(body.session.launcher, TEST_LAUNCHER, "the spawn's launcher is recorded");

      // The row is real, and so is the PTY behind it.
      const row = withDb((db) =>
        db.prepare("SELECT * FROM agent_run WHERE id = ?").get(runId)
      );
      assert.equal(row.status, "running");
      assert.equal(row.task_id, task.id);
      await until(async () => {
        const { body: buf } = await v2(`/api/v2/runs/${runId}/buffer`);
        return buf.running && buf.data.includes(LAUNCHER_MARKER);
      }, "the started session's PTY to produce output");
    });

    it("refuses a second session for a task that already has one", async () => {
      const { status, body } = await v2("/api/v2/runs", {
        method: "POST",
        body: JSON.stringify({ task_id: task.id }),
      });
      assert.equal(status, 409);
      assert.equal(body.error.code, "conflict");
      assert.match(body.error.message, new RegExp(String(runId)));
    });

    it("404s a start for a task that does not exist", async () => {
      const { status, body } = await v2("/api/v2/runs", {
        method: "POST",
        body: JSON.stringify({ task_id: 99999999 }),
      });
      assert.equal(status, 404);
      assert.equal(body.error.code, "not_found");
    });

    it("400s a body that misses the schema", async () => {
      const { status, body } = await v2("/api/v2/runs", {
        method: "POST",
        body: JSON.stringify({ task_id: "twenty-seven" }),
      });
      assert.equal(status, 400);
      assert.equal(body.error.code, "invalid_request");
      assert.ok(Array.isArray(body.error.details), "a rejected body reports the failing paths");
    });

    it("delivers a message to the run, and the PTY receives it", async () => {
      const before = (await v2(`/api/v2/runs/${runId}/buffer`)).body.offset;
      const message = `v2-feedback-${Date.now()}`;
      const { status, body } = await v2(`/api/v2/runs/${runId}/feedback`, {
        method: "POST",
        body: JSON.stringify({ text: message }),
      });
      assert.equal(status, 200);
      assert.deepEqual(body, { ok: true });

      // The fixture PTY echoes, so the message appearing in the buffer AFTER
      // the write offset proves the bytes reached the process — not just that
      // the route answered.
      const buf = await until(async () => {
        const { body: b } = await v2(`/api/v2/runs/${runId}/buffer`);
        return b.data.includes(message) ? b : null;
      }, "the PTY to echo the delivered message");
      assert.ok(buf.offset > before, "delivering a message must advance the stream offset");
    });

    it("409s feedback for a run with no live session", async () => {
      const { status, body } = await v2(`/api/v2/runs/${historicalRunId}/feedback`, {
        method: "POST",
        body: JSON.stringify({ text: "nobody is listening" }),
      });
      assert.equal(status, 409);
      assert.equal(body.error.code, "conflict");
    });

    it("resizes the PTY", async () => {
      const { status, body } = await v2(`/api/v2/runs/${runId}/resize`, {
        method: "POST",
        body: JSON.stringify({ cols: 96, rows: 24 }),
      });
      assert.equal(status, 200);
      assert.deepEqual(body, { ok: true });

      // Asserted against the PTY's own geometry, which the buffer reports.
      const buf = await until(async () => {
        const { body: b } = await v2(`/api/v2/runs/${runId}/buffer`);
        return b.cols === 96 && b.rows === 24 ? b : null;
      }, "the PTY to adopt the new size");
      assert.equal(buf.cols, 96);
      assert.equal(buf.rows, 24);
    });

    it("409s a resize for a run with no live session", async () => {
      const { status } = await v2(`/api/v2/runs/${historicalRunId}/resize`, {
        method: "POST",
        body: JSON.stringify({ cols: 80, rows: 24 }),
      });
      assert.equal(status, 409);
    });

    it("takes an upload and lands it where the agent can read it", async () => {
      const form = new FormData();
      const name = `v2-upload-${Date.now()}.txt`;
      form.append("file", new Blob(["hello from the api"]), name);
      const res = await fetch(`${BASE_URL}/api/v2/runs/${runId}/uploads`, {
        method: "POST",
        body: form,
      });
      const body = await res.json();
      assert.equal(res.status, 200, JSON.stringify(body));
      assert.equal(body.paths.length, 1);
      assert.equal(path.basename(body.paths[0]), name);
      assert.equal(
        fs.readFileSync(body.paths[0], "utf8"),
        "hello from the api",
        "the bytes must actually be on disk at the returned path"
      );
      fs.rmSync(body.paths[0]);
    });

    it("restarts the run, minting a new one that resumes the task", async () => {
      const previous = runId;
      // A /clear'd conversation stays cleared across a resume (Focus's IDLE).
      // A titled transcript on disk makes this restart a resume; both are
      // dropped again below.
      const title = `v2-runs-resume-${Date.now()}`;
      const { body: live } = await v2(`/api/v2/runs/${previous}`);
      const pool = path.join(os.homedir(), ".claude", "projects", live.session.cwd.replace(/[/.]/g, "-"));
      const stub = path.join(pool, `${randomUUID()}.jsonl`);
      fs.mkdirSync(pool, { recursive: true });
      fs.writeFileSync(stub, JSON.stringify({ type: "custom-title", customTitle: title }) + "\n");
      withDb((db) => {
        db.prepare("UPDATE agent_run SET cleared_at = unixepoch() WHERE id = ?").run(previous);
        db.prepare("UPDATE task SET claude_session_id = ? WHERE id = ?").run(title, task.id);
      });
      const { status, body } = await v2(`/api/v2/runs/${previous}/restart`, {
        method: "POST",
        body: "{}",
      });
      assert.equal(status, 200, JSON.stringify(body));
      assert.notEqual(body.id, previous, "a restart mints a fresh run id");
      assert.equal(body.task_id, task.id);
      assert.notEqual(body.session, null);
      runId = body.id;
      fs.rmSync(stub, { force: true });
      withDb((db) => db.prepare("UPDATE task SET claude_session_id = NULL WHERE id = ?").run(task.id));
      assert.notEqual(body.cleared_at, null, "the resume must carry the clear");

      // The old run's PTY is gone; the new one's is up.
      const old = await v2(`/api/v2/runs/${previous}`);
      assert.equal(old.body.session, null, "the replaced run must no longer hold a PTY");
      await until(async () => {
        const { body: buf } = await v2(`/api/v2/runs/${runId}/buffer`);
        return buf.running && buf.data.includes(LAUNCHER_MARKER);
      }, "the restarted session's PTY");
    });

    it("404s a restart of a run with no live PTY", async () => {
      const { status, body } = await v2(`/api/v2/runs/${historicalRunId}/restart`, {
        method: "POST",
        body: "{}",
      });
      assert.equal(status, 404);
      assert.equal(body.error.code, "not_found");
    });

    it("swaps the launcher by restarting the live session", async () => {
      const previous = runId;
      const { status, body } = await v2(`/api/v2/runs/${previous}/launcher-swap`, {
        method: "POST",
        body: JSON.stringify({ mode: "stop" }),
      });
      assert.equal(status, 200);
      assert.deepEqual(body, { mode: "stop" });

      // Fire-and-forget by design: the swap restarts in the background, so the
      // effect to assert is that the task ends up on a NEW live run.
      const fresh = await until(async () => {
        const { body: page } = await v2(`/api/v2/runs?task_id=${task.id}&status=running`);
        return page.items.find((r) => r.id !== previous && r.session) ?? null;
      }, "the launcher swap to respawn the session");
      runId = fresh.id;
      assert.equal(fresh.session.launcher, TEST_LAUNCHER);
    });

    it("404s a launcher swap for a run with no live session", async () => {
      const { status } = await v2(`/api/v2/runs/${historicalRunId}/launcher-swap`, {
        method: "POST",
        body: "{}",
      });
      assert.equal(status, 404);
    });

    it("restarts FRESH on a /clear under changed spawn settings, so the respawn re-/renames", async () => {
      // Claude Code's /clear writes a stub transcript that INHERITS the title.
      // A respawn that `--resume`d by title matched that stub, counted as a
      // resume, and never queued the `/rename` a plain /clear injects.
      await api(`/api/v2/tasks/${task.id}`, {
        method: "PATCH",
        body: JSON.stringify({ launcher_name: ARGV_LAUNCHER }),
      });
      const title = `v2-runs-clear-${Date.now()}`;
      const { body: live } = await v2(`/api/v2/runs/${runId}`);
      const cwd = live.session.cwd;
      const pool = path.join(os.homedir(), ".claude", "projects", cwd.replace(/[/.]/g, "-"));
      const stub = path.join(pool, `${randomUUID()}.jsonl`);
      fs.mkdirSync(pool, { recursive: true });
      fs.writeFileSync(stub, JSON.stringify({ type: "custom-title", customTitle: title }) + "\n");
      // A null snapshot is a run from before `restart_for` — a /clear restarts it.
      withDb((db) => {
        db.prepare("UPDATE task SET claude_session_id = ? WHERE id = ?").run(title, task.id);
        db.prepare("UPDATE agent_run SET spawn_settings = NULL WHERE id = ?").run(runId);
      });
      try {
        const previous = runId;
        const res = await fetch(`${BASE_URL}/api/agent-hooks/SessionStart?run=${previous}`, {
          method: "POST",
          headers: { "content-type": "application/json" },
          body: JSON.stringify({ source: "clear", cwd }),
        });
        assert.equal(res.status, 200);
        const fresh = await until(async () => {
          const { body: page } = await v2(`/api/v2/runs?task_id=${task.id}&status=running`);
          return page.items.find((r) => r.id !== previous && r.session) ?? null;
        }, "the /clear to respawn the session");
        runId = fresh.id;
        const buf = await until(async () => {
          const { body } = await v2(`/api/v2/runs/${runId}/buffer`);
          return body.data.includes("ARGV") ? body : null;
        }, "the respawn to print its argv");
        assert.doesNotMatch(buf.data, /--resume/, "a cleared conversation has nothing to resume");
        // The pending first-start `/rename <title>` fences input until its
        // SessionStart:startup runs renameAfterSettle — the plain /clear's path.
        assert.equal(buf.input_locked, true, "the respawn must be fenced for its /rename");
        // The respawn carries the clear, so Focus reads the card as IDLE.
        await until(async () => {
          const { body: run } = await v2(`/api/v2/runs/${runId}`);
          return run.cleared_at !== null ? run : null;
        }, "the respawn to carry cleared_at");
      } finally {
        fs.rmSync(stub, { force: true });
        try {
          fs.rmdirSync(pool);
        } catch {
          // not empty, or already gone — leave it
        }
      }
    });

    it("stops the run — the PTY dies, the row closes and the session parks", async () => {
      const stopped = runId;
      const { status, body } = await v2(`/api/v2/runs/${stopped}/stop`, {
        method: "POST",
        body: "{}",
      });
      assert.equal(status, 200);
      assert.deepEqual(body, { ok: true });

      // The PTY is really gone…
      const gone = await until(async () => {
        const { body: run } = await v2(`/api/v2/runs/${stopped}`);
        return run.session === null ? run : null;
      }, "the stopped run's PTY to exit");
      // …and the row closed with it, rather than being left `running` forever.
      assert.ok(
        ["killed", "completed", "failed"].includes(gone.status),
        `a stopped run should not stay open, got ${gone.status}`
      );
      assert.notEqual(gone.ended_at, null, "a closed run carries an end time");

      // Same side effect the legacy stop has: an explicit stop PARKS the
      // session, so nothing resumes it on its own.
      const parked = withDb((db) =>
        db.prepare("SELECT auto_resume_suppressed FROM task WHERE id = ?").get(task.id)
      );
      assert.equal(parked.auto_resume_suppressed, 1, "an explicit stop must park the session");
      runId = null;
    });

    it("409s a stop for a run with no live session", async () => {
      const { status, body } = await v2(`/api/v2/runs/${historicalRunId}/stop`, {
        method: "POST",
        body: "{}",
      });
      assert.equal(status, 409);
      assert.equal(body.error.code, "conflict");
    });
  });
});
