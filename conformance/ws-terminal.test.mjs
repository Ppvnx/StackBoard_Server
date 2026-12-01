/**
 * The terminal WebSocket (lib/ws_terminal.ts) — one bidirectional socket per
 * live session at /api/<family>/<id>/ws, beside the untouched SSE path.
 *
 * What matters here is the `offset` the PTY daemon mints on every frame: it is
 * what lets a client that drops mid-session and reconnects splice the fresh
 * replay onto what it already had with no gap and no duplicated region. The
 * reconnect case is exercised for real — the socket is closed, more output is
 * driven into the same PTY through the legacy feedback route while nothing is
 * listening, and the reassembled stream is compared byte-for-byte against the
 * server's own authoritative replay.
 */
import assert from "node:assert/strict";
import { after, before, describe, it } from "node:test";
import { WebSocket } from "ws";
import { PORT, TLS_PORT, api, startHost, stopHost } from "./helpers/host.mjs";
import {
  PTY_READY_MARKER,
  moveTask,
  seedFixture,
  seedRepo,
  seedRun,
  seedTask,
  setClaudeSessionId,
} from "./helpers/seed.mjs";
import { seedGitRepo } from "./helpers/fixtures.mjs";

const WAIT_MS = 30_000;
const POLL_MS = 100;

/** A recording WebSocket client: every frame, plus a bounded predicate wait. */
function connect(url, options) {
  const frames = [];
  const listeners = new Set();
  const ws = new WebSocket(url, options);
  // A WebSocket can error at any point (a reset while the host is torn down,
  // say), and an unhandled 'error' takes the whole test process with it — so
  // keep a listener attached for the socket's entire life, not just the
  // handshake.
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
    close: () =>
      new Promise((resolve) => {
        ws.once("close", resolve);
        ws.close();
      }),
    /** Resolve once `predicate(frames)` holds. Never a fixed sleep. */
    waitFor(predicate, what, timeoutMs = WAIT_MS) {
      return new Promise((resolve, reject) => {
        const cleanup = () => {
          clearTimeout(timer);
          listeners.delete(check);
        };
        const check = () => {
          if (!predicate(frames)) return;
          cleanup();
          resolve();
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

/** Poll `fn` until it returns something truthy. Bounded; no fixed sleeps. */
async function until(fn, what, timeoutMs = WAIT_MS) {
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    const value = await fn();
    if (value) return value;
    if (Date.now() > deadline) throw new Error(`timed out waiting for ${what}`);
    await new Promise((r) => setTimeout(r, POLL_MS));
  }
}

/** Text of every `data`/`buffer` frame so far, joined. */
const seen = (frames) =>
  frames.filter((f) => f.t === "data" || f.t === "buffer").map((f) => f.data).join("");

/**
 * Reassemble the byte stream a client would hold, exactly as a client would:
 * a `buffer` frame covers [offset - data.length, offset), a `data` frame starts
 * AT its offset, and any overlap between the two is trimmed by offset alone.
 * Asserts as it goes that the frames leave no hole.
 */
function assemble(frames) {
  let base = null;
  let text = "";
  for (const f of frames) {
    if (f.t !== "data" && f.t !== "buffer") continue;
    const start = f.t === "buffer" ? f.offset - f.data.length : f.offset;
    if (base === null) {
      base = start;
      text = f.data;
      continue;
    }
    const end = base + text.length;
    assert.ok(
      start <= end,
      `gap in the stream: a ${f.t} frame starts at ${start} but the assembled stream ends at ${end}`
    );
    text += f.data.slice(end - start);
  }
  return { base: base ?? 0, text, end: (base ?? 0) + text.length };
}

describe("terminal WebSocket", () => {
  let host;
  let fixture;
  let wsUrl;
  let client;

  before(async () => {
    host = await startHost();
    fixture = await seedFixture({ title: "WS terminal fixture" });
    // The host re-attaches to daemon sessions asynchronously (reattachAll is
    // fire-and-forget behind /api/internal/restore), so wait for the fixture's
    // replay to have landed before opening a socket — otherwise the assertions
    // below race the seeding rather than testing the transport.
    await until(
      async () => (await api(`/api/runs/${fixture.runId}/buffer`)).data.includes(PTY_READY_MARKER),
      "the fixture session's replay to reach the host"
    );
    wsUrl = `ws://127.0.0.1:${PORT}/api/runs/${fixture.runId}/ws`;
    client = connect(wsUrl);
    await client.opened;
  });

  after(async () => {
    await stopHost(host);
  });

  it("opens with a buffer frame carrying the session's replay", async () => {
    await client.waitFor((f) => f.length > 0, "the first frame");
    const first = client.frames[0];
    assert.equal(first.t, "buffer", "the first frame must be the replay buffer");
    assert.equal(first.key, fixture.runId);
    assert.equal(first.running, true);
    assert.equal(typeof first.offset, "number");
    assert.match(first.data, new RegExp(PTY_READY_MARKER), "replay should hold the session's output");
    assert.equal(
      first.offset,
      first.data.length,
      "this session is well under the replay cap, so the buffer covers [0, offset)"
    );
    // The two facts a WebSocket client cannot learn any other way. Without
    // `fullscreen` it has no way to know the TUI's mouse-tracking enables sit
    // beyond the replay window, so it never re-asserts them and the terminal
    // cannot be scrolled at all (the alt screen has no scrollback either).
    assert.equal(typeof first.fullscreen, "boolean", "the seed must state it");
    assert.equal(typeof first.scrollSensitivity, "number");
    assert.ok(first.scrollSensitivity >= 1, "lines per notch, never zero");
    // The input fence, so a client mounting MID-`/rename` starts disabled rather
    // than typing into the injected command. Always present; false here because
    // nothing has fenced this idle session.
    assert.equal(first.input_locked, false, "an unfenced session seeds unlocked");
    assert.equal(typeof first.lock_reason, "string");
  });

  it("delivers typed input to the PTY and echoes it back in a data frame", async () => {
    client.send({ t: "input", data: "WS_ROUNDTRIP_1\n" });
    await client.waitFor(
      (f) => f.some((x) => x.t === "data" && x.data.includes("WS_ROUNDTRIP_1")),
      "the echo of WS_ROUNDTRIP_1 in a data frame"
    );
  });

  it("accepts a resize frame", async () => {
    client.send({ t: "resize", cols: 100, rows: 30 });
    const state = await until(
      async () => {
        const s = await api(`/api/runs/${fixture.runId}/buffer`);
        return s.cols === 100 && s.rows === 30 ? s : null;
      },
      "the PTY to report the resized geometry"
    );
    assert.equal(state.cols, 100);
    assert.equal(state.rows, 30);
  });

  it("carries a monotonically increasing offset on every buffer and data frame", () => {
    const stream = client.frames.filter((f) => f.t === "buffer" || f.t === "data");
    assert.ok(stream.length >= 2, "expected a buffer frame plus live output");
    let previous = -1;
    let end = null;
    for (const f of stream) {
      assert.equal(typeof f.offset, "number", `${f.t} frame is missing its offset`);
      assert.ok(f.offset >= previous, `offset went backwards: ${f.offset} after ${previous}`);
      previous = f.offset;
      if (f.t === "data") {
        if (end !== null) {
          assert.equal(f.offset, end, "consecutive data frames must be contiguous, never overlapping");
        }
        end = f.offset + f.data.length;
      } else {
        end = f.offset;
      }
    }
  });

  it("reconnects gap-free after dropping mid-session", async () => {
    const before = [...client.frames];
    const droppedAt = assemble(before).end;
    await client.close();

    // Output continues while nothing is listening on the WebSocket. Driven
    // through the legacy feedback route, which this card leaves untouched — the
    // point is that the PTY keeps producing while the socket is gone.
    await api(`/api/runs/${fixture.runId}/feedback`, {
      method: "POST",
      body: JSON.stringify({ data: "WS_WHILE_OFFLINE\n" }),
    });
    await until(
      async () => (await api(`/api/runs/${fixture.runId}/buffer`)).data.includes("WS_WHILE_OFFLINE"),
      "the offline output to reach the session"
    );

    const resumed = connect(wsUrl);
    await resumed.opened;
    await resumed.waitFor((f) => f.length > 0, "the replay frame on the reconnected socket");
    const replay = resumed.frames[0];
    assert.equal(replay.t, "buffer");
    const replayStart = replay.offset - replay.data.length;
    assert.ok(
      replayStart <= droppedAt,
      `the replay starts at ${replayStart}, past where the old socket stopped (${droppedAt}) — that is a gap`
    );
    assert.ok(
      replay.offset > droppedAt,
      "the session should have produced output while the socket was closed"
    );

    resumed.send({ t: "input", data: "WS_AFTER_RECONNECT\n" });
    await resumed.waitFor(
      (f) => seen(f).includes("WS_AFTER_RECONNECT"),
      "the echo of WS_AFTER_RECONNECT after reconnecting"
    );

    // Splice the two sockets' frames and hold the result against the server's
    // own replay: equal means no gap AND no duplicated region.
    const authoritative = await until(async () => {
      const state = await api(`/api/runs/${fixture.runId}/buffer`);
      const merged = assemble([...before, ...resumed.frames]);
      return state.offset === merged.end ? { state, merged } : null;
    }, "the client's assembled stream to reach the server's offset");

    assert.equal(authoritative.merged.base, 0, "the first socket's replay covered the whole session");
    assert.equal(
      authoritative.state.offset,
      authoritative.state.data.length,
      "this session is under the replay cap, so the server's buffer is the whole stream"
    );
    assert.equal(
      authoritative.merged.text,
      authoritative.state.data,
      "the reassembled stream must match the session's output exactly"
    );
    assert.ok(authoritative.merged.text.includes("WS_WHILE_OFFLINE"), "output produced while offline must survive");

    await resumed.close();
  });

  it("round-trips through the LAN TLS proxy as well as plain HTTP", async () => {
    const tls = connect(`wss://127.0.0.1:${TLS_PORT}/api/runs/${fixture.runId}/ws`, {
      rejectUnauthorized: false, // the LAN cert is mkcert/self-signed — see host.mjs
    });
    await tls.opened;
    await tls.waitFor((f) => f.length > 0, "the replay frame over TLS");
    assert.equal(tls.frames[0].t, "buffer");
    assert.match(tls.frames[0].data, new RegExp(PTY_READY_MARKER));

    tls.send({ t: "input", data: "WS_OVER_TLS\n" });
    await tls.waitFor(
      (f) => f.some((x) => x.t === "data" && x.data.includes("WS_OVER_TLS")),
      "the echo of WS_OVER_TLS over TLS"
    );
    await tls.close();
  });
});

/**
 * The input fence, end to end (the `/rename`-after-`/clear` window in lib/pty.ts).
 *
 * The host does not BLOCK writes — it broadcasts `run.input_locked` and the
 * client is what must stop typing. So the transport's whole job is to carry the
 * fence: on the seed for a client mounting mid-window, and on a `lock` frame for
 * every change after. Driven through the REAL production trigger — the
 * `SessionEnd:clear` agent hook, which calls `ptyManager.fenceForClearReinject`
 * and nothing else — deliberately NOT the launcher-swap path, whose fence ends
 * by RESTARTING the run: a restart on a launcher-less fixture destabilises the
 * shared host and cascades into every later test file. This fence is pure
 * `lockInput` and self-heals after ~30s, so it touches only this run.
 *
 * Its own fixture, so even that self-heal window cannot bleed into a sibling.
 */
describe("terminal WebSocket — the input fence", () => {
  let host;
  let fixture;

  before(async () => {
    host = await startHost();
    fixture = await seedFixture({ title: "WS fence fixture" });
    await until(
      async () => (await api(`/api/runs/${fixture.runId}/buffer`)).data.includes(PTY_READY_MARKER),
      "the fence fixture's replay to reach the host"
    );
    // The `/clear` fence is gated on the task carrying a claude_session_id (the
    // title it restores) and on a claude-kind launcher — the fixture's default,
    // `anthropic-opus`, is one. No HTTP route writes the id, so stamp it.
    setClaudeSessionId(fixture.task.id, "ws-fence-fixture");
    // …and wait until the HOST reads it back. The stamp is a write from THIS
    // process, which the host's 50 ms task-list memo (`listTasksMemo`, what
    // `getTask` answers from) is never told about: on a hot host — the whole
    // suite, where every route is compiled and a sibling file has just listed
    // tasks — the hook below landed inside that window, read a task with no
    // session id, armed no fence, and this test timed out. It passed alone only
    // because a cold route takes longer than the memo lives. Once one read shows
    // the stamp, every later one does: a memo can only be rebuilt from the DB.
    await until(
      async () => (await api(`/api/v2/tasks/${fixture.task.id}`)).claude_session_id === "ws-fence-fixture",
      "the host to read the stamped claude_session_id"
    );
  });

  after(async () => {
    await stopHost(host);
  });

  it("carries a lock frame live, and the fence on the seed for a mid-window attach", async () => {
    const client = connect(`ws://127.0.0.1:${PORT}/api/runs/${fixture.runId}/ws`);
    await client.opened;
    await client.waitFor((f) => f.length > 0, "the replay frame");
    assert.equal(client.frames[0].input_locked, false, "seeds unlocked before any fence");

    // Fence the session the way a real `/clear` does: the SessionEnd:clear hook,
    // stamped to this run. `transcript_path`/`session_id` are omitted so the
    // transcript-archival branch is skipped — only fenceForClearReinject runs.
    await api(`/api/agent-hooks/SessionEnd?run=${fixture.runId}`, {
      method: "POST",
      body: JSON.stringify({ hook_event_name: "SessionEnd", reason: "clear" }),
    });

    await client.waitFor(
      (f) => f.some((x) => x.t === "lock" && x.locked === true),
      "a lock frame once the host fences input"
    );
    const lock = client.frames.find((x) => x.t === "lock" && x.locked);
    assert.equal(lock.key, fixture.runId);
    assert.equal(typeof lock.reason, "string");
    assert.ok(lock.reason.length > 0, "the fence carries the label to show over the terminal");

    // A SECOND client attaching mid-fence must start locked from the seed alone —
    // it missed the live event, and this is the whole reason the seed carries it.
    const late = connect(`ws://127.0.0.1:${PORT}/api/runs/${fixture.runId}/ws`);
    await late.opened;
    await late.waitFor((f) => f.length > 0, "the late client's seed");
    assert.equal(late.frames[0].input_locked, true, "a mid-fence attach seeds LOCKED");
    assert.equal(late.frames[0].lock_reason, lock.reason, "and carries the same reason");

    await client.close();
    await late.close();
  });
});

/**
 * The SECOND family the endpoint serves: a task's secondary panes, keyed by
 * `aux_session.id` at /api/aux-sessions/<id>/ws.
 *
 * Its bytes come from a different manager with a different event, so the shape
 * of the frames — and above all the all-time `offset` a reconnect splices on —
 * is what has to hold. `AuxManager` emits chunks already deduped against its own
 * mirror, so the socket assigns their offsets rather than trusting them; the
 * assertion below is that a client can still reassemble the stream from the
 * numbers alone, exactly as it can for a run.
 */
describe("terminal WebSocket — aux sessions", () => {
  let host;
  let repo;
  let task;
  let pane;
  let client;

  before(async () => {
    host = await startHost();
    repo = await seedGitRepo();
    // Repo ROOT, not a worktree: a pane only needs a resolvable cwd, and
    // provisioning one would be a real `git worktree add` for nothing.
    task = await api("/api/v2/tasks", {
      method: "POST",
      body: JSON.stringify({
        title: "WS aux fixture",
        repo_ids: [repo.repo.id],
        no_worktree_repo_ids: [repo.repo.id],
      }),
    });
    pane = await api("/api/v2/aux-sessions", {
      method: "POST",
      body: JSON.stringify({ task_id: task.id, kind: "shell", label: "WS aux" }),
    });
    client = connect(`ws://127.0.0.1:${PORT}/api/aux-sessions/${pane.id}/ws`);
    await client.opened;
  });

  after(async () => {
    await stopHost(host);
  });

  it("opens with a buffer frame for the pane", async () => {
    await client.waitFor((f) => f.length > 0, "the first frame");
    const first = client.frames[0];
    assert.equal(first.t, "buffer");
    assert.equal(first.key, pane.id);
    assert.equal(first.running, true);
    assert.equal(typeof first.offset, "number");
  });

  it("delivers typed input to the pane's shell and streams what it prints", async () => {
    // `%s` keeps the marker out of the tty's own echo of the command: the echo
    // carries the format string, only the shell's OUTPUT carries the assembled
    // word. That is what lets the count assertion below mean something.
    client.send({ t: "input", data: "printf 'WS_AUX_%s\\n' ROUNDTRIP\n" });
    await client.waitFor(
      (f) => f.some((x) => x.t === "data" && x.data.includes("WS_AUX_ROUNDTRIP")),
      "the pane's output in a data frame"
    );
  });

  it("carries contiguous offsets a client can reassemble the stream from", async () => {
    const stream = client.frames.filter((f) => f.t === "buffer" || f.t === "data");
    assert.ok(stream.length >= 2, "expected a buffer frame plus live output");
    const merged = assemble(stream);
    // `assemble` fails on a hole; this pins the other half — the frames must
    // also not overlap, or the client would paint the same bytes twice.
    let end = null;
    for (const f of stream) {
      const start = f.t === "buffer" ? f.offset - f.data.length : f.offset;
      if (end !== null) assert.equal(start, end, `${f.t} frame is not contiguous`);
      end = start + f.data.length;
    }
    assert.equal(merged.end, end);
    assert.ok(merged.text.includes("WS_AUX_ROUNDTRIP"));
  });

  it("splices a reconnect onto what the first socket already had", async () => {
    const before = [...client.frames];
    const droppedAt = assemble(before).end;
    await client.close();

    // Output while nothing is listening, driven through the pane's own v2 route.
    await api(`/api/v2/aux-sessions/${pane.id}/messages`, {
      method: "POST",
      body: JSON.stringify({ text: "printf 'WS_AUX_%s\\n' OFFLINE" }),
    });

    const resumed = connect(`ws://127.0.0.1:${PORT}/api/aux-sessions/${pane.id}/ws`);
    await resumed.opened;
    await resumed.waitFor(
      (f) => seen(f).includes("WS_AUX_OFFLINE"),
      "the offline output in the reconnected socket's replay"
    );
    const replay = resumed.frames[0];
    assert.equal(replay.t, "buffer");
    assert.ok(
      replay.offset - replay.data.length <= droppedAt,
      `the replay starts past where the old socket stopped — that is a gap`
    );
    assert.ok(replay.offset > droppedAt, "the pane produced output while the socket was closed");

    // The whole point: splicing the two sockets by offset alone leaves neither a
    // hole nor a duplicated region.
    const merged = assemble([...before, ...resumed.frames]);
    assert.equal(
      merged.text.match(/WS_AUX_ROUNDTRIP/g).length,
      1,
      "a marker printed once must appear once in the reassembled stream"
    );
    assert.ok(merged.text.includes("WS_AUX_OFFLINE"));
    await resumed.close();
  });

  it("404s nothing and simply reports a pane that is not live", async () => {
    // A stopped pane still has a socket; it just has no bytes and says so, which
    // is what lets a client render a dormant entry instead of an error.
    await api(`/api/v2/aux-sessions/${pane.id}/stop`, { method: "POST", body: "{}" });
    // `stop` returns before the PTY is gone — the route says so, and the row
    // does not flip until the exit lands. Poll the resource for the state this
    // asserts on rather than racing the kill.
    await until(
      async () => !(await api(`/api/v2/aux-sessions/${pane.id}`)).live,
      "the pane's PTY to actually exit"
    );
    const dead = connect(`ws://127.0.0.1:${PORT}/api/aux-sessions/${pane.id}/ws`);
    await dead.opened;
    await dead.waitFor((f) => f.length > 0, "the buffer frame for a dead pane");
    assert.equal(dead.frames[0].t, "buffer");
    assert.equal(dead.frames[0].running, false);
    await dead.close();
  });
});

/**
 * The FOURTH and FIFTH families: the Toolbox's ad-hoc `claude` chats and its
 * ad-hoc login shells, at /api/chats/<id>/ws and /api/terminals/<id>/ws.
 *
 * Added by M2-F27 because the Toolbox is the screen that renders them. Both go
 * through ONE `subscribeAdHoc` and one `getBufferState` shape, so a login shell
 * — which needs nothing but a registered repo to exist — exercises the code path
 * a chat uses too, without spawning an agent launcher for it.
 *
 * The claim under test is the family's, not the transport's: a socket on a
 * process-local id that is not an `agent_run` still opens with a replay, still
 * carries contiguous offsets a client can reassemble from, and still delivers
 * typed input to the process on the other end.
 */
describe("terminal WebSocket — the Toolbox's login shells", () => {
  let host;
  let repo;
  let shell;
  let client;

  before(async () => {
    host = await startHost();
    repo = await seedGitRepo();
    shell = await api("/api/v2/terminals", {
      method: "POST",
      body: JSON.stringify({ repo_id: repo.repo.id }),
    });
    client = connect(`ws://127.0.0.1:${PORT}/api/terminals/${shell.id}/ws`);
    await client.opened;
  });

  after(async () => {
    await stopHost(host);
  });

  it("opens with a buffer frame for the shell", async () => {
    await client.waitFor((f) => f.length > 0, "the first frame");
    const first = client.frames[0];
    assert.equal(first.t, "buffer");
    assert.equal(first.key, shell.id);
    assert.equal(first.running, true);
    assert.equal(typeof first.offset, "number");
  });

  it("delivers typed input to the shell and streams what it prints", async () => {
    // `%s` keeps the marker out of the tty's own echo of the command: the echo
    // carries the format string, only the shell's OUTPUT carries the assembled
    // word.
    client.send({ t: "input", data: "printf 'WS_SHELL_%s\\n' ROUNDTRIP\n" });
    await client.waitFor(
      (f) => seen(f).includes("WS_SHELL_ROUNDTRIP"),
      "the shell's output in a data frame"
    );
  });

  it("carries contiguous offsets a client can reassemble the stream from", () => {
    const stream = client.frames.filter((f) => f.t === "buffer" || f.t === "data");
    assert.ok(stream.length >= 2, "expected a buffer frame plus live output");
    // `assemble` fails on a hole; this pins the other half — the frames must
    // also not overlap, or the client would paint the same bytes twice.
    let end = null;
    for (const f of stream) {
      const start = f.t === "buffer" ? f.offset - f.data.length : f.offset;
      if (end !== null) assert.equal(start, end, `${f.t} frame is not contiguous`);
      end = start + f.data.length;
    }
    assert.equal(assemble(stream).end, end);
  });

  it("reports a shell that is no longer live rather than 404ing", async () => {
    await api(`/api/v2/terminals/${shell.id}/stop`, { method: "POST" });
    // A stopped shell leaves the collection when its PTY exits; poll for that
    // rather than racing the kill.
    await until(
      async () =>
        !(await api("/api/v2/terminals")).items.some((t) => t.id === shell.id),
      "the shell's PTY to actually exit"
    );
    const dead = connect(`ws://127.0.0.1:${PORT}/api/terminals/${shell.id}/ws`);
    await dead.opened;
    await dead.waitFor((f) => f.length > 0, "the buffer frame for a dead shell");
    assert.equal(dead.frames[0].t, "buffer");
    assert.equal(dead.frames[0].running, false);
    await dead.close();
  });
});

/**
 * The SessionStart re-render nudge (lib/pty.ts rerender + the agent-hooks
 * SessionStart handler). A resumed/started session spawns a fresh PTY at the
 * 120-col SPAWN width; if the client's real-size resize lands during Claude's
 * startup — before its SIGWINCH handler is up — it is swallowed and the
 * transcript stays wrapped at the spawn width in a wider terminal. The hook
 * fires a nudge (cols-1 → cols) once the TUI is provably up, forcing a repaint.
 *
 * A plain `cat` fixture can't show a SIGWINCH; this one reports its width on
 * every one, so the nudge is observable as a data frame the idle PTY would
 * never otherwise emit — re-sending the SAME size is what does nothing, which
 * is the whole reason the nudge changes the size and back.
 */
describe("terminal WebSocket — SessionStart re-render nudge", () => {
  const WINCH_READY = "WINCH_PTY_READY";
  // Announce, then report cols on every SIGWINCH. process.on("SIGWINCH")
  // (not stdout's deduped "resize" event) so a nudge back to the same width is
  // still observed as a delivery.
  // Node announces readiness ITSELF, after installing the handler — not `sh`
  // before `exec`. SIGWINCH's default disposition is to discard it, so a resize
  // that lands in the gap between the marker and the handler is gone for good
  // and nothing re-sends it: the test then waited out its whole 30s budget for a
  // WINCH line that could never arrive. The marker has to mean "handler armed".
  const winchScript =
    `exec node -e 'process.on("SIGWINCH",()=>process.stdout.write("WINCH "+process.stdout.columns+"\\n"));` +
    `process.stdout.write("${WINCH_READY}\\n");setInterval(()=>{},1e9)'`;
  const winches = (frames) => [...seen(frames).matchAll(/WINCH \d+/g)];

  let host;
  let run;
  let client;

  before(async () => {
    host = await startHost();
    const repo = await seedRepo();
    const task = await seedTask({ title: "WINCH nudge fixture", repoIds: [repo.id] });
    await moveTask(task.id, "in_progress");
    run = await seedRun(task.id, { script: winchScript });
    await until(
      async () => (await api(`/api/runs/${run.runId}/buffer`)).data.includes(WINCH_READY),
      "the winch fixture's replay to reach the host"
    );
    client = connect(`ws://127.0.0.1:${PORT}/api/runs/${run.runId}/ws`);
    await client.opened;
    await client.waitFor((f) => f.length > 0, "the first frame");
  });

  after(async () => {
    await client.close();
    await stopHost(host);
  });

  it("a resume SessionStart forces the live session to repaint at its real width", async () => {
    // Drive the PTY to a known width; the child reports the SIGWINCH. (Assert on
    // DELIVERY, not the reported value — node may run the handler before it
    // refreshes `columns`; the authoritative width is checked via the buffer.)
    const priorResize = winches(client.frames).length;
    client.send({ t: "resize", cols: 100, rows: 30 });
    await client.waitFor(
      (f) => winches(f).length > priorResize,
      "the child to report the resize SIGWINCH"
    );
    await until(
      async () => (await api(`/api/runs/${run.runId}/buffer`)).cols === 100,
      "the PTY to report its resized width"
    );
    const before = winches(client.frames).length;

    // Fire the resume hook the way Claude Code's SessionStart:resume does. The
    // PTY is already at 100, so ONLY the nudge (100 → 99 → 100) can produce
    // another SIGWINCH — re-sending the same size is the no-op the nudge exists
    // to get around.
    await api(`/api/agent-hooks/SessionStart?run=${run.runId}`, {
      method: "POST",
      body: JSON.stringify({ hook_event_name: "SessionStart", source: "resume" }),
    });
    await client.waitFor(
      (f) => winches(f).length > before,
      "the resume nudge to deliver a fresh SIGWINCH"
    );

    // ...and it lands back at the real width, never stranded one column narrow.
    const state = await api(`/api/runs/${run.runId}/buffer`);
    assert.equal(state.cols, 100, "the nudge returns to the client's real width");
  });
});
