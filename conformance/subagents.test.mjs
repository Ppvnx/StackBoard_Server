/**
 * Subagents: SubagentStart/SubagentStop record a row, and the two v2 routes
 * serve the list (description from Claude Code's meta file) and the parsed
 * transcript.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { after, before, describe, it } from "node:test";
import { BASE_URL, api, startHost, stopHost } from "./helpers/host.mjs";
import { seedFixture } from "./helpers/seed.mjs";

let fixture;
let dir;

const hook = (event, body) =>
  fetch(`${BASE_URL}/api/agent-hooks/${event}?run=${fixture.runId}`, {
    method: "POST",
    headers: { "content-type": "application/json" },
    body: JSON.stringify(body),
  });

const list = async () => (await api(`/api/v2/tasks/${fixture.task.id}/subagents`)).items;

before(async () => {
  await startHost();
  fixture = await seedFixture({ title: "Subagents fixture" });
  // Claude Code's layout: <parent>.jsonl, and <parent>/subagents/agent-<id>.{jsonl,meta.json}.
  dir = fs.mkdtempSync(path.join(os.tmpdir(), "sb-subagents-"));
  const sub = path.join(dir, "parent", "subagents");
  fs.mkdirSync(sub, { recursive: true });
  fs.writeFileSync(
    path.join(sub, "agent-a1.meta.json"),
    JSON.stringify({ agentType: "Explore", description: "Find the hooks", model: "sonnet" })
  );
  const lines = [
    { type: "user", message: { role: "user", content: "Find every hook." } },
    { type: "attachment", attachment: { type: "hook_success" } },
    { type: "assistant", message: { content: [{ type: "thinking", thinking: "hm" }] } },
    { type: "assistant", message: { content: [{ type: "tool_use", name: "Grep", input: { pattern: "hook" } }] } },
    { type: "user", message: { content: [{ type: "tool_result", content: [{ type: "text", text: "lib/hooks.ts" }] }] } },
    { type: "assistant", message: { content: [{ type: "text", text: "Found one." }] } },
  ];
  fs.writeFileSync(path.join(sub, "agent-a1.jsonl"), lines.map((l) => JSON.stringify(l)).join("\n") + "\n");
});

after(async () => {
  if (dir) fs.rmSync(dir, { recursive: true, force: true });
  await stopHost();
});

describe("subagents", () => {
  it("records a subagent at SubagentStart, deriving its transcript from the parent's", async () => {
    const res = await hook("SubagentStart", {
      transcript_path: path.join(dir, "parent.jsonl"),
      agent_id: "a1",
      agent_type: "Explore",
    });
    assert.equal(res.status, 200);
    const [row] = await list();
    assert.equal(row.agent_id, "a1");
    assert.equal(row.agent_type, "Explore");
    assert.equal(row.status, "running");
    assert.equal(row.finished, false);
    assert.equal(row.has_transcript, true);
    assert.equal(row.description, "Find the hooks", "read from agent-<id>.meta.json");
    assert.equal(row.model, "sonnet");
  });

  it("finishes it at SubagentStop", async () => {
    await hook("SubagentStop", {
      agent_id: "a1",
      agent_type: "Explore",
      agent_transcript_path: path.join(dir, "parent", "subagents", "agent-a1.jsonl"),
    });
    const row = (await list()).find((r) => r.agent_id === "a1");
    assert.equal(row.status, "completed");
    assert.equal(row.finished, true);
  });

  it("serves the transcript as prompt, tool calls, results and replies — no thinking or bookkeeping", async () => {
    const t = await api(`/api/v2/tasks/${fixture.task.id}/subagents/transcript?agent=a1`);
    assert.equal(t.truncated, false);
    assert.deepEqual(
      t.entries.map((e) => [e.kind, e.tool, e.text]),
      [
        ["prompt", null, "Find every hook."],
        ["tool_use", "Grep", '{"pattern":"hook"}'],
        ["tool_result", null, "lib/hooks.ts"],
        ["text", null, "Found one."],
      ]
    );
  });

  it("ignores Claude Code's internal agents: a typeless SubagentStop", async () => {
    // Session titling and the like fire SubagentStop (never Start) with an
    // empty agent_type and no transcript — not something the session spawned.
    await hook("SubagentStop", {
      agent_id: "internal1",
      agent_type: "",
      agent_transcript_path: path.join(dir, "parent", "subagents", "agent-internal1.jsonl"),
    });
    assert.equal((await list()).some((r) => r.agent_id === "internal1"), false);
  });

  it("says a swept transcript is gone rather than offering it", async () => {
    await hook("SubagentStart", { transcript_path: path.join(dir, "gone.jsonl"), agent_id: "a2", agent_type: "Explore" });
    const row = (await list()).find((r) => r.agent_id === "a2");
    assert.equal(row.has_transcript, false);
  });

  it("404s an agent this task never spawned", async () => {
    const res = await fetch(`${BASE_URL}/api/v2/tasks/${fixture.task.id}/subagents/transcript?agent=nope`);
    assert.equal(res.status, 404);
  });
});
