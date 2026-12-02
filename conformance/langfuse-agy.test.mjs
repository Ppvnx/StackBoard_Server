/**
 * An agy transcript as Langfuse traces (lib/langfuse_agy.mjs), no host.
 * The synthetic transcript is shaped like a real transcript_full.jsonl.
 */
import assert from "node:assert/strict";
import { describe, it } from "node:test";
import { agyTraces } from "../lib/langfuse_agy.mjs";

const at = (s) => `2026-11-20T03:35:${String(s).padStart(2, "0")}Z`;
const lines = [
  { step_index: 0, source: "SYSTEM_SDK", type: "SYSTEM_MESSAGE", created_at: at(0), content: "injected" },
  { step_index: 1, source: "USER_EXPLICIT", type: "USER_INPUT", created_at: at(1), content: "<USER_REQUEST>\nlist files\n</USER_REQUEST>\n<ADDITIONAL_METADATA>t</ADDITIONAL_METADATA>" },
  { step_index: 2, source: "MODEL", type: "PLANNER_RESPONSE", created_at: at(3), model: "gemini-x", input_tokens: 100, cache_read_tokens: 0, output_tokens: 20, thinking: "hmm",
    tool_calls: [{ name: "run_command", args: { CommandLine: "ls" } }, { name: "read_file", args: { Path: "/nope" } }] },
  { step_index: 3, source: "MODEL", type: "GENERIC", status: "DONE", created_at: at(4), content: "Created At: x\nCompleted At: y\na.txt" },
  { step_index: 4, source: "MODEL", type: "GENERIC", status: "ERROR", error: "no such file", created_at: at(5), content: "Created At: x\nboom" },
  { step_index: 5, source: "MODEL", type: "PLANNER_RESPONSE", created_at: at(7), input_tokens: 30, cache_read_tokens: 100, output_tokens: 5, content: "a.txt" },
  JSON.stringify({ step_index: 6, source: "USER_EXPLICIT", type: "USER_INPUT", created_at: at(9), content: "<USER_REQUEST>thanks</USER_REQUEST>" }),
  "not json",
  { step_index: 7, source: "SYSTEM", type: "ERROR_MESSAGE", created_at: at(10), error: "API error" },
  { step_index: 8, source: "MODEL", type: "PLANNER_RESPONSE", created_at: at(11), input_tokens: 1, output_tokens: 1, content: "welcome" },
];

describe("agyTraces", () => {
  const traces = agyTraces(lines, { conversationId: "c1", taskId: 7 });

  it("makes one trace per user turn, keyed by conversation and prompt step", () => {
    assert.deepEqual(traces.map((t) => t.key), ["agy:c1:1", "agy:c1:6"]);
    assert.deepEqual(traces.map((t) => [t.sessionId, t.service, t.tags[0]]), [["c1", "agy", "agy"], ["c1", "agy", "agy"]]);
    assert.equal(traces[0].input, "list files");
    assert.equal(traces[0].output, "a.txt");
  });

  it("builds root, generations and tools with content, model and usage", () => {
    const [root, gen1, ls, read, gen2] = traces[0].observations;
    assert.deepEqual([root.type, root.input, root.output, root.metadata.task_id], ["agent", "list files", "a.txt", 7]);
    assert.equal(root.end, Date.parse(at(7)));
    assert.equal(gen1.type, "generation");
    assert.equal(gen1.model, "gemini-x");
    assert.deepEqual(gen1.usage, { input: 100, output: 20, cache_read: 0 });
    assert.deepEqual(gen1.output.tool_calls.map((c) => c.name), ["run_command", "read_file"]);
    assert.equal(gen1.output.thinking, "hmm");
    assert.deepEqual([ls.type, ls.input, ls.output, ls.level, ls.parentKey], ["tool", { CommandLine: "ls" }, "a.txt", undefined, "turn"]);
    assert.deepEqual([read.output, read.level, read.statusMessage], ["boom", "ERROR", "no such file"]);
    // The model carries forward; the next call's input is the tool results.
    assert.equal(gen2.model, "gemini-x");
    assert.deepEqual(gen2.input.map((m) => m.content), ["a.txt", "boom"]);
    assert.equal(gen2.output.content, "a.txt");
  });

  it("records an API error as an ERROR event, and skips turns below fromStep", () => {
    assert.ok(traces[1].observations.some((o) => o.type === "event" && o.level === "ERROR"));
    assert.deepEqual(agyTraces(lines, { conversationId: "c1", fromStep: 6 }).map((t) => t.key), ["agy:c1:6"]);
  });

  it("is deterministic, so a re-send replaces rather than duplicates", () => {
    assert.deepEqual(agyTraces(lines, { conversationId: "c1", taskId: 7 }), traces);
  });
});
