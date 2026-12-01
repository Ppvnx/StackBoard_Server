/**
 * A Codex rollout → Langfuse traces (lib/langfuse_codex.mjs), with no host.
 */
import assert from "node:assert/strict";
import { describe, it } from "node:test";
import { codexRolloutTraces } from "../lib/langfuse_codex.mjs";

const ts = (s) => `2026-11-20T04:00:${String(s).padStart(2, "0")}.000Z`;
const row = (s, type, payload) => ({ timestamp: ts(s), type, payload });
const usage = (input, cached, output) => ({ input_tokens: input, cached_input_tokens: cached, output_tokens: output });

const rollout = [
  row(0, "session_meta", { id: "sess-1", cwd: "/repo" }),
  row(1, "event_msg", { type: "task_started", turn_id: "turn-a" }),
  row(1, "turn_context", { turn_id: "turn-a", model: "gpt-x" }),
  row(1, "response_item", { type: "message", role: "user", content: [{ type: "input_text", text: "list files" }] }),
  row(1, "event_msg", { type: "item_completed", item: { type: "UserMessage", content: [{ type: "text", text: "list files" }] } }),
  row(2, "response_item", { type: "reasoning", summary: [{ type: "summary_text", text: "use ls" }] }),
  row(2, "response_item", { type: "function_call", name: "shell", arguments: '{"cmd":"ls"}', call_id: "c1" }),
  row(3, "token_usage_record", { usage: usage(100, 40, 10) }),
  row(4, "response_item", { type: "function_call_output", call_id: "c1", output: "Process exited with code 2\nnope" }),
  row(5, "response_item", { type: "message", role: "assistant", content: [{ type: "output_text", text: "ls failed" }] }),
  row(6, "token_usage_record", { usage: usage(120, 100, 5) }),
  row(6, "event_msg", { type: "task_complete", last_agent_message: "ls failed" }),
  row(7, "event_msg", { type: "task_started", turn_id: "turn-b" }),
  row(7, "event_msg", { type: "user_message", message: "thanks" }),
  row(8, "response_item", { type: "message", role: "assistant", content: [{ type: "output_text", text: "welcome" }] }),
  row(8, "event_msg", { type: "token_count", info: { last_token_usage: usage(9, 0, 1) } }),
  row(9, "event_msg", { type: "turn_aborted", reason: "interrupted" }),
];

describe("codexRolloutTraces", () => {
  const traces = codexRolloutTraces(rollout.map((r) => JSON.stringify(r)), { taskId: 42 });

  it("makes one trace per turn, keyed by session + turn id", () => {
    assert.deepEqual(traces.map((t) => t.key), ["codex:sess-1:turn-a", "codex:sess-1:turn-b"]);
    for (const t of traces) {
      assert.equal(t.sessionId, "sess-1");
      assert.equal(t.service, "codex");
      assert.deepEqual(t.tags, ["codex"]);
    }
    assert.deepEqual(codexRolloutTraces(rollout, { taskId: 42 }), traces, "re-processing is identical");
  });

  it("roots the turn on the prompt and final answer", () => {
    const [a] = traces;
    const root = a.observations[0];
    assert.equal(root.type, "agent");
    assert.equal(root.parentKey, undefined);
    assert.equal(root.input, "list files");
    assert.equal(root.output, "ls failed");
    assert.equal(root.metadata.task_id, 42);
    assert.equal(a.input, "list files");
  });

  it("splits generations at each usage record, with model and usage", () => {
    const gens = traces[0].observations.filter((o) => o.type === "generation");
    assert.equal(gens.length, 2);
    assert.equal(gens[0].model, "gpt-x");
    assert.deepEqual(gens[0].usage, { input: 60, output: 10, cache_read: 40, cache_write: undefined });
    assert.equal(gens[0].output.reasoning, "use ls");
    assert.deepEqual(gens[0].output.tool_calls, [{ id: "c1", name: "shell", arguments: { cmd: "ls" } }]);
    assert.deepEqual(gens[0].input, [{ role: "user", content: "list files" }]);
    assert.equal(gens[1].input[0].role, "tool");
    assert.equal(gens[1].output.text, "ls failed");
  });

  it("records the tool call with its output and failure", () => {
    const tools = traces[0].observations.filter((o) => o.type === "tool");
    assert.equal(tools.length, 1);
    assert.equal(tools[0].name, "shell");
    assert.deepEqual(tools[0].input, { cmd: "ls" });
    assert.match(tools[0].output, /nope/);
    assert.equal(tools[0].level, "ERROR");
    assert.equal(tools[0].parentKey, "turn");
  });

  it("handles the older token_count shape and an aborted turn", () => {
    const b = traces[1];
    assert.equal(b.input, "thanks");
    assert.equal(b.observations[0].level, "WARNING");
    const gens = b.observations.filter((o) => o.type === "generation");
    assert.equal(gens.length, 1);
    assert.equal(gens[0].usage.input, 9);
  });
});
