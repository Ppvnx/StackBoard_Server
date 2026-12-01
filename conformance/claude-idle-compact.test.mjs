/**
 * Claude Code's own idle compaction (lib/auto_compact `isClaudeIdleCompaction`)
 * is governed by StackBoard's auto-compact: the PreCompact hook BLOCKS it where
 * the sweep would never compact (here: a task set to Off), and an allowed one is
 * as quiet as the sweep's — no "Compacted" ping. A context-full auto-compact
 * (seconds after a hook) is never blocked.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import Database from "better-sqlite3";
import { after, before, describe, it } from "node:test";
import { BASE_URL, DB_PATH, api, startHost, stopHost } from "./helpers/host.mjs";
import { seedFixture } from "./helpers/seed.mjs";

let fixture;

const hook = async (event, body) =>
  (
    await fetch(`${BASE_URL}/api/agent-hooks/${event}?run=${fixture.runId}`, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ hook_event_name: event, ...body }),
    })
  ).json();

const sql = (query, ...args) => {
  const db = new Database(DB_PATH);
  try {
    return db.prepare(query)[query.startsWith("SELECT") ? "get" : "run"](...args);
  } finally {
    db.close();
  }
};

/** Last hook `idleSec` ago — 1h is Claude's idle compaction, 0 a context-full one. */
const idleFor = (idleSec) =>
  sql(
    "UPDATE agent_run SET last_activity_at = unixepoch() - ?, compacted_at = NULL, auto_compact_at = NULL WHERE id = ?",
    idleSec,
    fixture.runId
  );

const autoCompactMode = (mode) =>
  api(`/api/v2/tasks/${fixture.task.id}`, {
    method: "PATCH",
    headers: { "content-type": "application/json" },
    body: JSON.stringify({ auto_compact_mode: mode }),
  });

before(async () => {
  await startHost();
  fixture = await seedFixture({ title: "Claude idle compaction fixture" });
});

after(() => stopHost());

describe("Claude Code's idle compaction under StackBoard's auto-compact", () => {
  it("is blocked for a task whose Auto-compact is Off", async () => {
    await autoCompactMode("off");
    idleFor(3600);
    const reply = await hook("PreCompact", { trigger: "auto", custom_instructions: null });
    assert.equal(reply.decision, "block", JSON.stringify(reply));
    const run = sql("SELECT compacted_at FROM agent_run WHERE id = ?", fixture.runId);
    assert.equal(run.compacted_at, null, "a blocked compaction records nothing");
  });

  it("never blocks a context-full auto-compact", async () => {
    idleFor(0);
    const reply = await hook("PreCompact", { trigger: "auto", custom_instructions: null });
    assert.equal(reply.decision, undefined, JSON.stringify(reply));
  });

  it("records which cache the last turn wrote — a 5m Claude session goes back to the sweep", async () => {
    // Claude Code picks the TTL per request (1h within plan usage, 5m on extra
    // usage) and only idle-compacts a 1h cache; the sweep reads cache_ttl.
    const transcript = path.join(os.tmpdir(), `sb-cache-ttl-${process.pid}.jsonl`);
    const turn = (m5, h1, extra = {}) =>
      JSON.stringify({
        type: "assistant",
        ...extra,
        message: { usage: { cache_creation: { ephemeral_5m_input_tokens: m5, ephemeral_1h_input_tokens: h1 } } },
      });
    const ttl = () => sql("SELECT cache_ttl FROM agent_run WHERE id = ?", fixture.runId).cache_ttl;
    try {
      fs.writeFileSync(transcript, [turn(0, 900), turn(700, 0)].join("\n") + "\n");
      await hook("Stop", { transcript_path: transcript });
      assert.equal(ttl(), "5m", "the LAST request decides");
      fs.writeFileSync(transcript, [turn(700, 0), turn(0, 900), turn(500, 0, { isSidechain: true })].join("\n") + "\n");
      await hook("Stop", { transcript_path: transcript });
      assert.equal(ttl(), "1h", "a subagent's 5m write is not the session's");
    } finally {
      fs.rmSync(transcript, { force: true });
    }
  });

  it("runs quietly when allowed — no Compacted ping", async () => {
    await autoCompactMode("default");
    idleFor(3600);
    const reply = await hook("PreCompact", { trigger: "auto", custom_instructions: null });
    assert.equal(reply.decision, undefined, JSON.stringify(reply));
    await hook("PostCompact", { trigger: "auto", compact_summary: "" });
    const { n } = sql(
      "SELECT COUNT(*) AS n FROM notification WHERE task_id = ? AND type = 'compacted'",
      fixture.task.id
    );
    assert.equal(n, 0);
  });
});
