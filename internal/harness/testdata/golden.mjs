// What the TypeScript host's harness leaves answer over fixed inputs — the Go port's golden
// (golden.json beside this file). Run against a TypeScript checkout, read-only:
//
//   STACKBOARD_TS=/path/to/StackBoard node internal/harness/testdata/golden.mjs > internal/harness/testdata/golden.json
//
// lib/codex.ts imports ./ssh and ./langfuse extensionless; a resolve hook stubs those two (nothing
// rendered here reaches them) and retries every other extensionless relative import as .ts.
import { register } from "node:module";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { pathToFileURL } from "node:url";

const TS = process.env.STACKBOARD_TS;
if (!TS) throw new Error("set STACKBOARD_TS to a TypeScript checkout");
const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "sb-golden-"));
process.env.HOME = tmp;
process.env.CODEX_HOME = path.join(tmp, "codex");
process.env.STACKBOARD_DB = path.join(tmp, "db", "db.sqlite");
delete process.env.STACKBOARD_HOOKS_DIR;

register(
  "data:text/javascript," +
    encodeURIComponent(`export async function resolve(spec, ctx, next) {
  if (spec === "./ssh") return { url: "data:text/javascript,export const readRemoteFileTail=()=>null", shortCircuit: true };
  if (spec === "./langfuse") return { url: "data:text/javascript,export const sendLangfuseTrace=()=>{}", shortCircuit: true };
  try { return await next(spec, ctx); }
  catch (e) { if (/^\\.\\.?\\//.test(spec) && !/\\.[a-z]+$/.test(spec)) return next(spec + ".ts", ctx); throw e; }
}`)
);
const lib = (f) => import(pathToFileURL(path.join(TS, "lib", f)).href);
const codex = await lib("codex.ts");
const cmcp = await lib("codex_mcp.mjs");
const agy = await lib("agy.ts");
const sh = await lib("session_handoff.mjs");
const c2c = await lib("claude_to_codex.mjs");

const L = (...rows) => rows.map((r) => (typeof r === "string" ? r : JSON.stringify(r)));
const big = "x".repeat(2500);
const emoji = "🎉".repeat(1500); // 3000 UTF-16 units: clips mid-budget by code units, not bytes

// ── codex ──
const settings = (web, sum) => ({ codex: { web_search: web, reasoning_summary: sum } });
const servers = [
  { id: "stackboard", transport: "stdio", command: "node", args: ["/r/server.mjs", 'a "q"'], env: { STACKBOARD_RUN_ID: "42" } },
  { id: "docs", transport: "http", url: "https://d/mcp", headers: { "X-Team": "a\tb" }, oauth: { clientId: "c1", callbackPort: 3100 } },
  { id: "bare", transport: "http", url: "u" },
  { id: "has.dot", transport: "stdio", command: "x", args: [] },
  { id: "portstr", transport: "http", url: "u", oauth: { callbackPort: "9" } },
];
const base = `model = "gpt"
[mcp_servers.docs]
command = "/x/sync.sh"
[mcp_servers."has.dot"]
[ mcp_servers.other ]  # c
[mcp_servers.other.env]
[mcp_servers."quo\\"ted"]
`;

// ── handoff fixtures ──
const ts = "2026-11-20T10:00:00.000Z";
const claudeLines = L(
  { type: "user", isSidechain: false, message: { role: "user", content: "  fix the 🎉 build  " } },
  { type: "assistant", message: { content: [{ type: "thinking", thinking: "private" }, { type: "text", text: "on it" }, { type: "tool_use", name: "Bash", input: { command: "ls", z: 1, a: [1.5, "é"] } }] } },
  { type: "user", message: { content: [{ type: "tool_result", content: big }, { type: "tool_result", content: [{ type: "text", text: "t" }, { type: "image" }] }] } },
  { type: "user", isMeta: true, message: { content: "plumbing" } },
  { type: "user", isSidechain: true, message: { content: "side" } },
  { type: "assistant", message: { content: [{ type: "thinking", thinking: "only" }] } },
  { type: "file-history-snapshot", messageId: "x" },
  "{partial",
  { type: "assistant", message: { content: [{ type: "text", text: emoji }, { type: "tool_use", name: "Write", input: { s: emoji } }] } },
);
const codexLines = L(
  { type: "session_meta", payload: { id: "x", cwd: "/w" } },
  { type: "response_item", payload: { type: "message", role: "developer", content: [{ type: "input_text", text: "perm" }] } },
  { type: "response_item", payload: { type: "message", role: "user", content: [{ type: "input_text", text: "<environment_context>\n<cwd>/x</cwd>\n</environment_context>" }] } },
  { type: "response_item", payload: { type: "message", role: "user", content: [{ type: "input_text", text: "# AGENTS.md instructions for /x" }] } },
  { type: "response_item", payload: { type: "message", role: "user", content: [{ type: "input_text", text: "<a_b>x</a_c>" }] } },
  { type: "response_item", payload: { type: "message", role: "user", content: [{ type: "input_text", text: "ask" }, { type: "image" }, { text: 5 }] } },
  { type: "event_msg", payload: { type: "user_message", message: "ask" } },
  { type: "response_item", payload: { type: "reasoning", summary: [] } },
  { type: "response_item", payload: { type: "function_call", name: "shell", arguments: '{"cmd":"ls"}' } },
  { type: "response_item", payload: { type: "function_call_output", output: { content: [{ type: "input_text", text: big }] } } },
  { type: "response_item", payload: { type: "local_shell_call", action: { type: "exec", command: ["ls"] } } },
  { type: "response_item", payload: { type: "custom_tool_call", input: "*** Begin" } },
  { type: "response_item", payload: { type: "web_search_call", arguments: null, action: { q: 1 } } },
  { type: "compacted", payload: { message: "SUMMARY" } },
  { type: "response_item", payload: { type: "message", role: "assistant", content: [{ type: "output_text", text: "reply" }] } },
  { type: "event_msg", payload: { type: "agent_message", message: "reply" } },
);
const pmsg = (id, parentId, message) => ({ type: "message", id, parentId, timestamp: ts, message });
const piLines = L(
  { type: "session", version: 3, id: "s", timestamp: ts, cwd: "/w" },
  pmsg("A", null, { role: "user", content: "A ask" }),
  pmsg("B", "A", { role: "assistant", content: [{ type: "thinking", thinking: "h" }, { type: "text", text: "B" }, { type: "toolCall", name: "bash", arguments: { cmd: big } }, { type: "image" }] }),
  pmsg("C", "B", { role: "toolResult", content: [{ type: "text", text: " out " }] }),
  pmsg("D", "C", { role: "user", content: "abandoned" }),
  { type: "compaction", id: "S", parentId: "C", summary: { k: "v" } },
  pmsg("E", "S", { role: "bashExecution", command: "make", output: null }),
  pmsg("F", "E", { role: "bashExecution", command: "skip", output: "o", excludeFromContext: true }),
  pmsg("G", "F", { role: "system", content: "sys" }),
  { type: "label", id: "L", parentId: "G" },
);
const agyLines = L(
  { type: "SYSTEM_MESSAGE", content: "sys" },
  { type: "USER_INPUT", source: "USER_EXPLICIT", content: "<USER_REQUEST>\n fix it \n</USER_REQUEST>\n<ADDITIONAL_METADATA>t</ADDITIONAL_METADATA>" },
  { type: "PLANNER_RESPONSE", content: "  Looking.  ", thinking: "p", tool_calls: [{ name: "read_file", args: { Path: '"/a"' } }, null] },
  { type: "GENERIC", content: big },
  { type: "ERROR_MESSAGE", error: "e" },
  { type: "CHECKPOINT", content: "# Resuming" },
  { type: "PLANNER_RESPONSE", content: "Done." },
  "{bad",
);
const msgs = [
  { role: "user", text: "ANCIENT ".repeat(50) },
  { role: "assistant", text: "middle 🎉" },
  { role: "user", text: "newest" },
];
const now = new Date("2026-11-21T08:09:10.123Z");

const claudeMsgs = c2c.claudeMessages(claudeLines.flatMap((l) => { try { return [JSON.parse(l)]; } catch { return []; } }));
console.log(JSON.stringify({
  codex: {
    profiles: [["default", "default"], ["live", "concise"]].map(([w, s]) => ({ web: w, summary: s, out: codex.renderCodexProfile(settings(w, s)) })),
    inline: servers.map((s) => ({ server: s, out: cmcp.mcpServerInline(s) })),
    ids: { text: base, out: cmcp.tomlMcpServerIds(base) },
    overrides: [false, true].map((strict) => ({ strict, out: cmcp.codexMcpOverrides(servers, { baseConfig: base, strict }) })),
    toml: ['a\\b\n"c"\t\r', "é 🎉"].map((s) => [s, cmcp.tomlStr(s)]),
    exchange: { lines: codexLines, out: codex.exchangeFromRolloutLines(codexLines) },
  },
  agy: {
    hooks: [[], ["pretool-bash", "stop-report", "posttool-bash", "posttool-ask"], ["session-start-report", "user-prompt"]].map((d) => ({
      disabled: d,
      out: agy.renderAgyHooksJson({ disabledHooks: d, hookScriptPath: "/h/agy-hook.mjs" }),
    })),
    settings: [{}, { fullscreen: true }, { terminalSandbox: true, disabledHooks: ["status-line"] }, { statusLineCommand: "x > y && z" }].map((o) => ({
      in: o,
      out: agy.renderAgySettingsJson(o),
    })),
    exchange: { lines: agyLines, out: agy.exchangeFromAgyLines(agyLines) },
    usage: {
      text: "Quota:\nGemini Models\tWeekly Limit Remaining\t95%\t2026-11-14T05:17:52Z\nGemini Models  Five Hour Limit Remaining  84%  2026-11-07T10:17:52Z\nOther\tweekly\tn/a\nClaude and GPT models\tWeekly\t0%\n",
      out: agy.parseAgyUsageOutput(
        "Quota:\nGemini Models\tWeekly Limit Remaining\t95%\t2026-11-14T05:17:52Z\nGemini Models  Five Hour Limit Remaining  84%  2026-11-07T10:17:52Z\nOther\tweekly\tn/a\nClaude and GPT models\tWeekly\t0%\n",
        "a@example.com"
      ),
    },
  },
  handoff: {
    claude: { lines: claudeLines, out: claudeMsgs },
    codex: { lines: codexLines, out: sh.codexMessages(codexLines) },
    pi: { lines: piLines, out: sh.piMessages(piLines) },
    agy: { lines: agyLines, out: agy.agyMessages(agyLines) },
    tail: [10, 40, 70, 200, 5].map((n) => ({ max: n, out: sh.tailMessages(msgs, n) })),
    text: [120000, 40, 20].map((n) => ({ max: n, msgs, out: sh.handoffText(msgs, "gpt (codex)", n) })),
    textClaude: sh.handoffText(claudeMsgs, "opus (claude)"),
    parse: [sh.handoffText(msgs, "x"), "lead\n" + sh.HANDOFF_HEADING, sh.HANDOFF_HEADING + "\n\n<prior_conversation>\nstray\n\n[user]\na\n\n[assistant]\nb\n</prior_conversation>"].map((t) => ({ text: t, out: sh.parseHandoff(t) })),
    rollout: { msgs, out: c2c.messagesToRollout(msgs, { cwd: "/w", sessionId: "sid", sourceName: "pi", sourceLabel: "abc", now }) },
    piEntries: sh.piHandoffEntries("THE TEXT", { sessionId: "sid", cwd: "/w", now }),
    claudeRows: agy.claudeHandoffRows("line one\nline two", { sessionId: "s-1", cwd: "/w", title: "T", now }),
    leaf: [
      L({ type: "assistant", uuid: "a1" }, { type: "last-prompt", leafUuid: "att1" }, { type: "user", uuid: "late" }),
      L({ type: "user", uuid: "u1" }, { type: "assistant", uuid: "side", isSidechain: true }, { type: "custom-title" }),
      [],
    ].map((lines) => ({ lines, out: agy.claudeLeafUuid(lines) })),
  },
}, null, 1));
fs.rmSync(tmp, { recursive: true, force: true });
