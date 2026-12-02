// Regenerates internal/langfuse's golden from lib/langfuse.ts + the three trace builders (read-only:
// jiti with the fs cache off; settings in a temp dir). Fixtures are the TS tests' own.
//
//   STACKBOARD_TS=/path/to/StackBoard node internal/langfuse/testdata/gen/gen.mjs
import { mkdtempSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const TS = process.env.STACKBOARD_TS;
if (!TS) throw new Error("set STACKBOARD_TS to the TypeScript host checkout");
const here = dirname(fileURLToPath(import.meta.url));
const tmp = mkdtempSync(join(tmpdir(), "sb-langfuse-gen-"));
process.env.STACKBOARD_DB = join(tmp, "db.sqlite");
process.env.STACKBOARD_SETTINGS = join(tmp, "settings.json");
writeFileSync(process.env.STACKBOARD_SETTINGS, JSON.stringify({ extensions: { disabled: [], config: { langfuse: {
  url: "https://lf.example.invalid/", public_key: "pk-lf-1", secret_key: "sk-lf-it's", user_id: "u-test" } } } }));
const { createJiti } = await import(join(TS, "node_modules/jiti/lib/jiti.mjs"));
const jiti = createJiti(join(TS, "lib/"), { fsCache: false, moduleCache: true, interopDefault: true, alias: { "@/": join(TS, "/") } });
const lf = await jiti.import(join(TS, "lib/langfuse.ts"));
const { codexRolloutTraces } = await import(join(TS, "lib/langfuse_codex.mjs"));
const { agyTraces } = await import(join(TS, "lib/langfuse_agy.mjs"));
const { piTraces } = await import(join(TS, "lib/langfuse_pi.mjs"));
const str = (xs) => xs.map((x) => (typeof x === "string" ? x : JSON.stringify(x)));

// codex (test/langfuse-codex.test.mjs)
const cts = (s) => `2026-11-20T04:00:${String(s).padStart(2, "0")}.000Z`;
const row = (s, type, payload) => ({ timestamp: cts(s), type, payload });
const usage = (input, cached, output) => ({ input_tokens: input, cached_input_tokens: cached, output_tokens: output });
const codex = str([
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
  row(10, "event_msg", { type: "task_started" }),
  row(10, "response_item", { type: "custom_tool_call", input: "x".repeat(25000), status: "failed", call_id: "c9" }),
  row(11, "response_item", { type: "custom_tool_call_output", call_id: "c9", output: { content: "ok", success: false } }),
]);

// agy (test/langfuse-agy.test.mjs)
const aat = (s) => `2026-11-20T03:35:${String(s).padStart(2, "0")}Z`;
const agy = str([
  { step_index: 0, source: "SYSTEM_SDK", type: "SYSTEM_MESSAGE", created_at: aat(0), content: "injected" },
  { step_index: 1, source: "USER_EXPLICIT", type: "USER_INPUT", created_at: aat(1), content: "<USER_REQUEST>\nlist files\n</USER_REQUEST>\n<ADDITIONAL_METADATA>t</ADDITIONAL_METADATA>" },
  { step_index: 2, source: "MODEL", type: "PLANNER_RESPONSE", created_at: aat(3), model: "gemini-x", input_tokens: 100, cache_read_tokens: 0, output_tokens: 20, thinking: "hmm",
    tool_calls: [{ name: "run_command", args: { CommandLine: "ls" } }, { name: "read_file", args: { Path: "/nope" } }] },
  { step_index: 3, source: "MODEL", type: "GENERIC", status: "DONE", created_at: aat(4), content: "Created At: x\nCompleted At: y\na.txt" },
  { step_index: 4, source: "MODEL", type: "GENERIC", status: "ERROR", error: "no such file", created_at: aat(5), content: "Created At: x\nboom" },
  { step_index: 5, source: "MODEL", type: "PLANNER_RESPONSE", created_at: aat(7), input_tokens: 30, cache_read_tokens: 100, output_tokens: 5, content: "a.txt" },
  JSON.stringify({ step_index: 6, source: "USER_EXPLICIT", type: "USER_INPUT", created_at: aat(9), content: "<USER_REQUEST>thanks</USER_REQUEST>" }),
  "not json",
  { step_index: 7, source: "SYSTEM", type: "ERROR_MESSAGE", created_at: aat(10), error: "API error" },
  { step_index: 8, source: "MODEL", type: "PLANNER_RESPONSE", created_at: aat(11), input_tokens: 1, output_tokens: 1, content: "welcome" },
]);

// pi (test/langfuse-pi.test.mjs)
const pat = (s) => `2026-11-21T04:40:${String(s).padStart(2, "0")}.000Z`;
const pts = (s) => Date.parse(pat(s));
const pusage = { input: 1234, output: 56, cacheRead: 7, cacheWrite: 0, totalTokens: 1297 };
const m = (id, parentId, s, message, start = s) => ({ type: "message", id, parentId, timestamp: pat(s), message: { timestamp: pts(start), ...message } });
const pi = str([
  JSON.stringify({ type: "session", version: 3, id: "sid", timestamp: pat(0), cwd: "/p" }),
  { type: "model_change", id: "mc", parentId: null, timestamp: pat(0), provider: "mock", modelId: "mock-0" },
  m("sys", "mc", 0, { role: "system", content: "", sections: { preamble: "…" } }),
  m("u1", "sys", 1, { role: "user", content: [{ type: "text", text: "RUN: echo hi" }] }),
  m("a1", "u1", 3, { role: "assistant", model: "mock-1", usage: pusage, stopReason: "toolUse", content: [
    { type: "thinking", thinking: "hmm" }, { type: "text", text: "Running it." },
    { type: "toolCall", id: "call_1", name: "bash", arguments: { command: "echo hi" } },
    { type: "toolCall", id: "call_2", name: "read", arguments: { path: "/nope" } }] }, 2),
  m("t1", "a1", 4, { role: "toolResult", toolCallId: "call_1", toolName: "bash", content: [{ type: "text", text: "hi\n" }], isError: false }),
  m("t2", "t1", 5, { role: "toolResult", toolCallId: "call_2", toolName: "read", content: [{ type: "text", text: "ENOENT" }], isError: true }),
  m("a2", "t2", 6, { role: "assistant", model: "mock-1", usage: pusage, stopReason: "stop", content: [{ type: "text", text: "All done" }] }),
  JSON.stringify(m("u2", "a2", 7, { role: "user", content: "abandoned" })),
  m("a3", "u2", 8, { role: "assistant", model: "mock-1", usage: pusage, stopReason: "stop", content: [{ type: "text", text: "x" }] }),
  "not json",
  m("u3", "a2", 9, { role: "user", content: "again" }),
  m("c1", "u3", 9, { role: "custom", content: "ext says" }),
  m("b1", "c1", 9, { role: "bashExecution", command: "ls", output: "a" }),
  m("a4", "b1", 10, { role: "assistant", model: "mock-1", usage: pusage, stopReason: "error", errorMessage: "529 overloaded", content: [] }),
]);

// one-shot (lib/oneshot_log.ts traceOneshot's shape, for a failed call with usage)
const start = 1795000000 * 1000;
const oneshot = { key: `oneshot:judge:${start}:1234`, name: "judge", service: "stackboard-oneshot", sessionId: "task-7",
  tags: ["oneshot", "judge"], input: "user text", output: "raw answer",
  observations: [{ key: "gen", name: "judge", type: "generation", start, end: start + 1234,
    input: [{ role: "system", content: "sys" }, { role: "user", content: "user text" }], output: "raw answer", model: "claude-haiku-4-5",
    usage: { input: 10, output: 2, cache_read: 0, cache_write: 5 }, level: "ERROR", statusMessage: "bad json",
    metadata: { launcher: "api", flow_id: "f1", task_id: 7 } }] };

const bodies = (ts) => ts.map((t) => lf.otlpBodies({ ...t, userId: "u-test", tags: [...(t.tags ?? []), "SB-7", "app"] }));
// A trace past the 700 000-char request cap splits across bodies.
const big = { key: "big", name: "big", service: "codex", observations: Array.from({ length: 50 }, (_, i) => ({
  key: `o${i}`, ...(i ? { parentKey: "o0" } : {}), name: "x", type: "span", start: 1, end: 0.6, input: "y".repeat(19000 + i) })) };
writeFileSync(join(here, "..", "golden.json"), JSON.stringify({
  codex: { lines: codex, bodies: bodies(codexRolloutTraces(codex, { taskId: 42 })) },
  agy: { lines: agy, bodies: bodies(agyTraces(agy, { conversationId: "c1", taskId: 7 })), from2: agyTraces(agy, { conversationId: "c1", fromStep: 2 }).map((t) => t.key) },
  pi: { lines: pi, bodies: bodies(piTraces(pi, { sessionId: "s1", taskId: 9 })), fromU3: piTraces(pi, { sessionId: "s1", fromEntry: "u3" }).map((t) => t.key) },
  oneshot: bodies([oneshot])[0],
  big: lf.otlpBodies(big).map((b) => b.length),
  hook: lf.langfuseHookGroup(),
  env: lf.langfuseClaudeEnv(),
}, null, 1) + "\n");
