/**
 * A pi session file as Langfuse traces (lib/langfuse_pi.mjs), no host. The
 * fixture is shaped like a real pi 1.6.0 session (captured against a mock
 * provider), plus a /tree branch.
 */
import assert from "node:assert/strict";
import { describe, it } from "node:test";
import { piTraces } from "../lib/langfuse_pi.mjs";

const at = (s) => `2026-11-21T04:40:${String(s).padStart(2, "0")}.000Z`;
const ts = (s) => Date.parse(at(s));
const usage = { input: 1234, output: 56, cacheRead: 7, cacheWrite: 0, totalTokens: 1297 };
const m = (id, parentId, s, message, start = s) => ({ type: "message", id, parentId, timestamp: at(s), message: { timestamp: ts(start), ...message } });
const lines = [
  JSON.stringify({ type: "session", version: 3, id: "sid", timestamp: at(0), cwd: "/p" }),
  { type: "model_change", id: "mc", parentId: null, timestamp: at(0), provider: "mock", modelId: "mock-0" },
  m("sys", "mc", 0, { role: "system", content: "", sections: { preamble: "…" } }),
  m("u1", "sys", 1, { role: "user", content: [{ type: "text", text: "RUN: echo hi" }] }),
  // An assistant message is stamped when the call STARTS; its entry when written.
  m("a1", "u1", 3, {
    role: "assistant", model: "mock-1", usage, stopReason: "toolUse",
    content: [
      { type: "thinking", thinking: "hmm" },
      { type: "text", text: "Running it." },
      { type: "toolCall", id: "call_1", name: "bash", arguments: { command: "echo hi" } },
      { type: "toolCall", id: "call_2", name: "read", arguments: { path: "/nope" } },
    ],
  }, 2),
  m("t1", "a1", 4, { role: "toolResult", toolCallId: "call_1", toolName: "bash", content: [{ type: "text", text: "hi\n" }], isError: false }),
  m("t2", "t1", 5, { role: "toolResult", toolCallId: "call_2", toolName: "read", content: [{ type: "text", text: "ENOENT" }], isError: true }),
  m("a2", "t2", 6, { role: "assistant", model: "mock-1", usage, stopReason: "stop", content: [{ type: "text", text: "All done" }] }),
  // An abandoned branch off a2 …
  JSON.stringify(m("u2", "a2", 7, { role: "user", content: "abandoned" })),
  m("a3", "u2", 8, { role: "assistant", model: "mock-1", usage, stopReason: "stop", content: [{ type: "text", text: "x" }] }),
  "not json",
  // … and the live one, which ended on an API error.
  m("u3", "a2", 9, { role: "user", content: "again" }),
  m("a4", "u3", 10, { role: "assistant", model: "mock-1", usage, stopReason: "error", errorMessage: "529 overloaded", content: [] }),
];

describe("piTraces", () => {
  const traces = piTraces(lines, { sessionId: "sid", taskId: 7 });

  it("makes one trace per user turn on the active branch, keyed by session and entry", () => {
    assert.deepEqual(traces.map((t) => t.key), ["pi:sid:u1", "pi:sid:u3"]);
    assert.deepEqual(traces.map((t) => [t.sessionId, t.service, t.tags[0]]), [["sid", "pi", "pi"], ["sid", "pi", "pi"]]);
    assert.deepEqual([traces[0].input, traces[0].output], ["RUN: echo hi", "All done"]);
  });

  it("builds root, generations and tools with content, model and usage", () => {
    const [root, gen1, bash, read, gen2] = traces[0].observations;
    assert.deepEqual([root.type, root.input, root.output, root.metadata.task_id, root.metadata.entry], ["agent", "RUN: echo hi", "All done", 7, "u1"]);
    assert.deepEqual([root.start, root.end], [ts(1), ts(6)]);
    assert.deepEqual([gen1.type, gen1.model, gen1.start, gen1.end], ["generation", "mock-1", ts(2), ts(3)]);
    assert.deepEqual(gen1.usage, { input: 1234, output: 56, cache_read: 7, cache_write: 0 });
    assert.deepEqual(gen1.input, [{ role: "user", content: "RUN: echo hi" }]);
    assert.deepEqual(gen1.output, {
      content: "Running it.", thinking: "hmm",
      tool_calls: [{ name: "bash", args: { command: "echo hi" } }, { name: "read", args: { path: "/nope" } }],
    });
    assert.deepEqual([bash.type, bash.name, bash.input, bash.output, bash.level, bash.end], ["tool", "bash", { command: "echo hi" }, "hi\n", undefined, ts(4)]);
    assert.deepEqual([read.output, read.level, read.statusMessage], ["ENOENT", "ERROR", "ENOENT"]);
    assert.deepEqual(gen2.input.map((x) => x.content), ["hi\n", "ENOENT"]);
  });

  it("marks an errored call, and skips turns before fromEntry", () => {
    const gen = traces[1].observations[1];
    assert.deepEqual([gen.level, gen.statusMessage], ["ERROR", "529 overloaded"]);
    assert.deepEqual(piTraces(lines, { sessionId: "sid", fromEntry: "u3" }).map((t) => t.key), ["pi:sid:u3"]);
    // A watermark off the branch (it was abandoned) sends the whole branch again.
    assert.deepEqual(piTraces(lines, { sessionId: "sid", fromEntry: "u2" }).map((t) => t.key), ["pi:sid:u1", "pi:sid:u3"]);
  });

  it("is deterministic, so a re-send replaces rather than duplicates", () => {
    assert.deepEqual(piTraces(lines, { sessionId: "sid", taskId: 7 }), traces);
  });
});
