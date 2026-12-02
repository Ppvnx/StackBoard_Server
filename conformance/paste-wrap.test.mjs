/**
 * A queued message longer than ONE tty read is delivered as a bracketed paste.
 *
 * The tty hands a reader at most 1022 bytes per read, so a single write past
 * that reaches the TUI as several reads; while the TUI is busy (booting, or
 * repainting right after `/rename` submits — where every kickoff lands) they
 * queue up, arrive back-to-back, and Claude Code's composer keeps only the LAST
 * one. SB-122's reviewer received the final 174 bytes of its 1196-byte kickoff.
 * Wrapping the write in `ESC[200~ … ESC[201~` — what a real terminal does for
 * a paste — makes the TUI accumulate every read into one paste (measured
 * against a live `claude`; lib/pty.ts `pasteWrap`).
 *
 * The fixture PTY is a RAW-mode `cat` with echo off, so the replay buffer holds
 * exactly the bytes the host wrote and the markers are asserted verbatim.
 */
import assert from "node:assert/strict";
import { after, before, describe, it } from "node:test";
import { api, startHost, stopHost } from "./helpers/host.mjs";
import { PTY_READY_MARKER, moveTask, seedRepo, seedRun, seedTask } from "./helpers/seed.mjs";

const RAW_ECHO = `stty raw -echo; printf '%s\\n' ${PTY_READY_MARKER}; exec cat`;

async function until(fn, what, timeoutMs = 20_000) {
  const t0 = Date.now();
  for (;;) {
    if (await fn()) return;
    if (Date.now() - t0 > timeoutMs) throw new Error(`timed out waiting for ${what}`);
    await new Promise((r) => setTimeout(r, 200));
  }
}

describe("queued-message delivery past one tty read", () => {
  let host;
  let task;
  let runId;

  before(async () => {
    host = await startHost();
    const repo = await seedRepo();
    task = await seedTask({ title: "paste-wrap fixture", repoIds: [repo.id] });
    await moveTask(task.id, "in_progress");
    ({ runId } = await seedRun(task.id, { script: RAW_ECHO }));
    await until(
      async () => (await api(`/api/runs/${runId}/buffer`)).data.includes(PTY_READY_MARKER),
      "the fixture session's replay to reach the host"
    );
  });

  after(async () => {
    await stopHost(host);
  });

  /** Queue `message`, flush it now, and return the PTY buffer once it holds it. */
  async function send(message) {
    await api(`/api/v2/tasks/${task.id}/queue`, {
      method: "POST",
      body: JSON.stringify({ message }),
    });
    await api(`/api/v2/tasks/${task.id}/queue/flush`, { method: "POST" });
    await until(
      async () => (await api(`/api/runs/${runId}/buffer`)).data.includes(message),
      `"${message.slice(0, 24)}…" to reach the PTY`
    );
    return (await api(`/api/runs/${runId}/buffer`)).data;
  }

  it("wraps a multi-read message in bracketed-paste markers", async () => {
    // Multibyte on purpose: the gate is BYTES (what the tty counts), not chars.
    const kickoff = `Review this pull request — ${"a casual reviewer — ".repeat(60)}end`;
    assert.ok(Buffer.byteLength(kickoff) > 1022, "fixture must span two tty reads");
    const buffer = await send(kickoff);
    assert.ok(
      buffer.includes(`\x1b[200~${kickoff}\x1b[201~`),
      "the whole message should sit between ESC[200~ and ESC[201~"
    );
  });

  it("types a one-read message as-is, so slash commands keep their semantics", async () => {
    const short = `/goal ${"keep going ".repeat(80)}until done`;
    assert.ok(Buffer.byteLength(short) < 1000);
    const buffer = await send(short);
    assert.ok(!buffer.includes(`\x1b[200~${short}`), "a one-read message is not pasted");
  });
});
