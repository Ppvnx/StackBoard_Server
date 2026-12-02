/**
 * `GET /api/v2/events` — the v2 realtime stream (M0-F17, D13).
 *
 * ONE subscriber, opened once, asserts the whole division of labour this card
 * exists to draw:
 *
 *   - a board move on an ordinary task arrives as `resource: "task"`;
 *   - the SAME bus event on an Orchestrator card arrives as `resource: "card"`
 *     carrying the `project_id` a client needs to refetch it, because a card is
 *     a task on the bus and is NOT a task in the v2 URL space;
 *   - the run's terminal output never appears on this stream at all. It rides
 *     M0-F1's WebSocket, which is asserted here against the same PTY at the
 *     same moment, so "no duplication" is proven by both halves being watched
 *     together rather than by one of them being absent.
 *
 * And, throughout, a second subscriber on the untouched `/api/events/stream`:
 * the React UI's stream has to keep emitting exactly what it emitted before
 * this card, terminal firehose included. That legacy subscriber is opened with
 * `?pty=1` — the query the browser's Terminal uses — so the assertion is the
 * automated form of "the UI's terminal still streams live output".
 *
 * Determinism: the fixture PTY is `printf …; exec cat` on the test daemon (see
 * test/helpers/seed.mjs) — a real session with real all-time byte offsets that
 * echoes instead of thinking. The Orchestrator project stays in `discovery`,
 * where `isCascadeActive` is false, so moving a card dispatches no worker. Every
 * wait is a bounded poll on a predicate; there is not a sleep in the file.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import Database from "better-sqlite3";
import { after, before, describe, it } from "node:test";
import { WebSocket } from "ws";
import { BASE_URL, DB_PATH, PORT, api, startHost, stopHost } from "./helpers/host.mjs";
import { PTY_READY_MARKER, seedFixture } from "./helpers/seed.mjs";

const WAIT_MS = 30_000;

/** A recording SSE client: every frame, plus a bounded predicate wait. */
function subscribe(url) {
  const controller = new AbortController();
  const frames = [];
  const listeners = new Set();

  const opened = fetch(url, {
    signal: controller.signal,
    headers: { accept: "text/event-stream" },
  }).then(async (res) => {
    assert.equal(res.status, 200, `${url} answered ${res.status}`);
    assert.match(res.headers.get("content-type") ?? "", /text\/event-stream/);
    // Pump in the background; the reader ends when the request is aborted.
    void (async () => {
      const decoder = new TextDecoder();
      let buffered = "";
      for await (const chunk of res.body) {
        buffered += decoder.decode(chunk, { stream: true });
        let split;
        while ((split = buffered.indexOf("\n\n")) !== -1) {
          const raw = buffered.slice(0, split);
          buffered = buffered.slice(split + 2);
          const type = /^event: (.*)$/m.exec(raw)?.[1];
          const data = /^data: (.*)$/m.exec(raw)?.[1];
          // A `: heartbeat` comment has neither, and is not a frame.
          if (type === undefined || data === undefined) continue;
          frames.push({ type, data: JSON.parse(data) });
          for (const fn of [...listeners]) fn();
        }
      }
    })().catch(() => {});
    return res;
  });

  return {
    frames,
    opened,
    close: () => controller.abort(),
    /** Resolve with the first frame satisfying `predicate`. Never a sleep. */
    waitFor(predicate, what, timeoutMs = WAIT_MS) {
      return new Promise((resolve, reject) => {
        const cleanup = () => {
          clearTimeout(timer);
          listeners.delete(check);
        };
        const check = () => {
          const hit = frames.find(predicate);
          if (!hit) return;
          cleanup();
          resolve(hit);
        };
        const timer = setTimeout(() => {
          cleanup();
          reject(new Error(`timed out waiting for ${what} (${frames.length} frames seen)`));
        }, timeoutMs);
        listeners.add(check);
        check();
      });
    },
  };
}

/** A recording terminal WebSocket — M0-F1's transport, the other half of D13. */
function connectWs(url) {
  const frames = [];
  const listeners = new Set();
  const ws = new WebSocket(url);
  ws.on("error", () => {});
  ws.on("message", (raw) => {
    frames.push(JSON.parse(raw.toString()));
    for (const fn of [...listeners]) fn();
  });
  return {
    frames,
    opened: new Promise((resolve, reject) => {
      ws.once("open", resolve);
      ws.once("error", reject);
    }),
    send: (frame) => ws.send(JSON.stringify(frame)),
    close: () => ws.close(),
    waitFor(predicate, what, timeoutMs = WAIT_MS) {
      return new Promise((resolve, reject) => {
        const cleanup = () => {
          clearTimeout(timer);
          listeners.delete(check);
        };
        const check = () => {
          const hit = frames.find(predicate);
          if (!hit) return;
          cleanup();
          resolve(hit);
        };
        const timer = setTimeout(() => {
          cleanup();
          reject(new Error(`timed out waiting for ${what} (${frames.length} frames seen)`));
        }, timeoutMs);
        listeners.add(check);
        check();
      });
    },
  };
}

/** Poll `fn` to a deadline. Bounded; no fixed sleeps. */
async function until(fn, what, timeoutMs = WAIT_MS) {
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    const value = await fn();
    if (value) return value;
    if (Date.now() > deadline) throw new Error(`timed out waiting for ${what}`);
    await new Promise((r) => setTimeout(r, 100));
  }
}

/**
 * A card, built by the Planner's own `create_subtask` call — the same fixture
 * the orchestrator group uses. The endpoint resolves its project from a run
 * row, so one is written straight to SQLite, already `exited` so nothing
 * downstream mistakes it for a live session. No PTY is spawned.
 */
async function seedCard(projectId, card) {
  const db = new Database(DB_PATH);
  let runId;
  try {
    runId = Number(
      db.prepare("INSERT INTO agent_run (task_id, status) VALUES (?, 'exited')").run(projectId)
        .lastInsertRowid
    );
  } finally {
    db.close();
  }
  const created = await api(`/api/mcp/plan?run=${runId}`, {
    method: "POST",
    body: JSON.stringify({ action: "create_subtask", ...card }),
  });
  assert.ok(created.id, `create_subtask failed: ${JSON.stringify(created)}`);
  return created;
}

/** Move a task through the v2 write path — `moveTask()` is what emits. */
const moveTo = (taskId, column) =>
  api(`/api/v2/tasks/${taskId}`, {
    method: "PATCH",
    body: JSON.stringify({ column_id: column }),
  });

/** Every field the v2 envelope declares, so a new one cannot appear unnoticed. */
const FRAME_KEYS = ["change", "data", "event", "id", "project_id", "resource"];

describe("/api/v2/events", () => {
  let host;
  let fixture;
  let v2Stream;
  let legacyStream;
  let terminal;
  let project;
  let card;

  before(async () => {
    host = await startHost();
    fixture = await seedFixture({ title: "M0-F17 events fixture", column: "backlog" });
    // The host re-attaches to daemon sessions asynchronously behind
    // /api/internal/restore, so wait for the fixture's replay to land before
    // asserting anything about its output.
    await until(
      async () => (await api(`/api/runs/${fixture.runId}/buffer`)).data.includes(PTY_READY_MARKER),
      "the fixture session's replay to reach the host"
    );

    project = await api("/api/v2/projects", {
      method: "POST",
      body: JSON.stringify({ title: "M0-F17 events project", goal: "prove D13 end to end" }),
    });
    card = await seedCard(project.id, {
      feature_id: "F1",
      title: "a card that moves",
      description: "delivers D13",
      verification: "the v2 stream names it a card",
    });

    v2Stream = subscribe(`${BASE_URL}/api/v2/events`);
    // `?pty=1` is what the browser's Terminal opens with — the legacy stream
    // has to keep carrying the firehose exactly as it did.
    legacyStream = subscribe(`${BASE_URL}/api/events/stream?pty=1`);
    terminal = connectWs(`ws://127.0.0.1:${PORT}/api/runs/${fixture.runId}/ws`);
    await Promise.all([v2Stream.opened, legacyStream.opened, terminal.opened]);
  });

  after(async () => {
    v2Stream?.close();
    legacyStream?.close();
    terminal?.close();
    await stopHost(host);
  });

  it("opens with a readiness handshake", async () => {
    const ping = await v2Stream.waitFor((f) => f.type === "ping", "the readiness ping");
    assert.deepEqual(ping.data, { ready: true });
  });

  it("names the changed v2 resource when a task moves column", async () => {
    await moveTo(fixture.task.id, "in_progress");

    const frame = await v2Stream.waitFor(
      (f) => f.data?.event === "task.column_changed" && f.data?.id === fixture.task.id,
      "the task's column change"
    );
    // The SSE event NAME is the resource, so a client subscribes by what it
    // renders instead of parsing a discriminator out of the payload.
    assert.equal(frame.type, "task");
    assert.deepEqual(Object.keys(frame.data).sort(), FRAME_KEYS);
    assert.equal(frame.data.resource, "task");
    assert.equal(frame.data.id, fixture.task.id);
    assert.equal(frame.data.change, "updated");
    assert.equal(frame.data.project_id, null, "an ordinary task belongs to no project");
    // The bus payload rides along verbatim, so a client that wants the finer
    // detail has it without a second request.
    assert.equal(frame.data.data.column, "in_progress");
    assert.equal(frame.data.data.from, "backlog");

    // And the resource it named is the one that actually changed.
    assert.equal((await api(`/api/v2/tasks/${fixture.task.id}`)).column_id, "in_progress");
  });

  it("names an orchestrator card a card, with the project needed to refetch it", async () => {
    await moveTo(card.id, "in_progress");

    const frame = await v2Stream.waitFor(
      (f) => f.data?.event === "task.column_changed" && f.data?.id === card.id,
      "the card's state change"
    );
    assert.equal(frame.type, "card", "a card is not addressable as a task in v2");
    assert.equal(frame.data.resource, "card");
    assert.equal(frame.data.id, card.id);
    assert.equal(frame.data.change, "updated");
    assert.equal(frame.data.project_id, project.id);

    // `project_id` is load-bearing: it is the ONLY v2 URL that answers for a
    // card, so a frame without it would be unactionable.
    const detail = await api(`/api/v2/projects/${frame.data.project_id}`);
    const moved = detail.cards.find((c) => c.id === card.id);
    assert.ok(moved, "the project the frame named does not hold the card");
    assert.equal(moved.column, "in_progress");
  });

  it("fans a newly recorded PR out as BOTH a task frame and a pr frame", async () => {
    // `recordTaskPr` emits ONE bus event (`ci.snapshot_changed`, kind "pr")
    // that changes TWO v2 resources: the task's /ci sub-resource and the
    // /api/v2/prs collection. The `pr` frame is what lets an already-open
    // board/sessions screen surface the PR chip the moment the agent opens a
    // PR — without it, the first `pr` frame in a PR's life was `pr.merged`,
    // and the chip stayed missing until an app restart.
    const url = "https://github.com/Acme/StackBoard/pull/999999";
    await api(`/api/v2/tasks/${fixture.task.id}/prs`, {
      method: "POST",
      body: JSON.stringify({ url }),
    });

    const prFrame = await v2Stream.waitFor(
      (f) => f.data?.event === "ci.snapshot_changed" && f.data?.resource === "pr",
      "the pr frame for the recorded PR"
    );
    assert.equal(prFrame.type, "pr");
    assert.equal(prFrame.data.id, url, "a pr frame is identified by the PR's URL");
    assert.deepEqual(Object.keys(prFrame.data).sort(), FRAME_KEYS);

    const taskFrame = await v2Stream.waitFor(
      (f) =>
        f.data?.event === "ci.snapshot_changed" &&
        f.data?.resource === "task" &&
        f.data?.id === fixture.task.id,
      "the task frame for the same bus emit"
    );
    assert.equal(taskFrame.type, "task", "the task's /ci pane still hears the change");
  });

  it("carries the same task change to the legacy stream, unchanged", async () => {
    // The React UI keeps its own vocabulary: the bus event name is the SSE
    // event, and the payload is the raw bus payload — which is exactly what the
    // v2 frame's `data` carries, one level in.
    const legacy = await legacyStream.waitFor(
      (f) => f.type === "task.column_changed" && f.data?.taskId === fixture.task.id,
      "the legacy stream's copy of the task move"
    );
    const typed = v2Stream.frames.find(
      (f) => f.data?.event === "task.column_changed" && f.data?.id === fixture.task.id
    );
    assert.deepEqual(legacy.data, typed.data.data, "both streams carry the same domain payload");
    assert.deepEqual(legacy.data, {
      taskId: fixture.task.id,
      column: "in_progress",
      from: "backlog",
    });
  });

  it("leaves PTY output to the terminal WebSocket and off the v2 stream", async () => {
    const marker = "M0F17_EVENTS_MARKER";
    terminal.send({ t: "input", data: `${marker}\n` });

    // M0-F1's transport carries it, with the all-time byte offset a client
    // needs to splice a dropped stream back together.
    const frame = await terminal.waitFor(
      (f) => f.t === "data" && f.data.includes(marker),
      "the run's output on the terminal WebSocket"
    );
    assert.equal(typeof frame.offset, "number");

    // The legacy stream still carries it too — the React UI's terminal is
    // undisturbed by this card, which is the whole reason /api/events/stream
    // was left alone instead of retyped in place.
    await legacyStream.waitFor(
      (f) => f.type === "pty.data" && f.data?.data?.includes(marker),
      "the legacy stream's pty.data for the same output"
    );

    // The v2 stream carries none of it. Asserted after the other two have
    // ALREADY seen the bytes, so this is "it was published and did not arrive
    // here", not "nothing had happened yet".
    const leaked = v2Stream.frames.filter(
      (f) => f.type === "pty.data" || JSON.stringify(f.data).includes(marker)
    );
    assert.deepEqual(
      leaked.map((f) => f.type),
      [],
      "PTY output must not be duplicated onto /api/v2/events"
    );
  });

  it("never emits a resource it did not declare", () => {
    // The enum in lib/api_v2/schemas/events.ts is the contract — so READ it
    // rather than keeping a second copy here. The copy that used to live here
    // had drifted six members behind (chat, jira_update, priority, gmail,
    // gmail_queue, extension), which turns this check from "the wire matches
    // the contract" into "the wire matches whatever was true when someone last
    // edited this list" — and it fails on a resource that is perfectly legal.
    const source = fs.readFileSync(
      new URL("../lib/api_v2/schemas/events.ts", import.meta.url),
      "utf8"
    );
    const block = source.match(/export const eventResource = z\.enum\(\[([^\]]*)\]/);
    assert.ok(block, "lib/api_v2/schemas/events.ts still declares eventResource");
    const declared = new Set([...block[1].matchAll(/"([a-z_]+)"/g)].map((m) => m[1]));
    assert.ok(declared.size > 10, "the enum parsed to something plausible");
    const bad = v2Stream.frames.filter((f) => f.type !== "ping" && !declared.has(f.type));
    assert.deepEqual(bad.map((f) => f.type), [], "undeclared resource(s) on the wire");

    for (const f of v2Stream.frames) {
      if (f.type === "ping") continue;
      assert.equal(f.type, f.data.resource, "the SSE event name must be the frame's resource");
      assert.deepEqual(Object.keys(f.data).sort(), FRAME_KEYS, `frame for ${f.type}`);
    }
  });
});
