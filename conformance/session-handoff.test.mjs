/**
 * Cross-harness session transfer (lib/session_handoff.{mjs,ts}): every ordered
 * pair of claude / codex / agy / pi keeps the conversation, and a chain of hops
 * carries it FLAT — the first leg still there at the end, nothing twice. Pure:
 * temp dirs for every harness's home, no host.
 */
import assert from "node:assert/strict";
import { randomUUID } from "node:crypto";
import fs from "node:fs";
import { register } from "node:module";
import os from "node:os";
import path from "node:path";
import { describe, it } from "node:test";
import { pathToFileURL } from "node:url";
import {
  HANDOFF_ACK,
  HANDOFF_HEADING,
  codexMessages,
  handoffText,
  newSince,
  parseHandoff,
  piMessages,
  tailMessages,
  unwrapHandoffs,
} from "../lib/session_handoff.mjs";
import { claudeMessages, messagesToRollout } from "../lib/claude_to_codex.mjs";
import { claudeHandoffRows, handoffText as agyHandoffText } from "../lib/agy.ts";

// lib/session_handoff.ts imports ./agy and ./pi extensionless, which the
// bundler resolves (moduleResolution: bundler) and Node doesn't: retry a
// failed extensionless relative specifier as `.ts`.
register(
  "data:text/javascript," +
    encodeURIComponent(`export async function resolve(spec, ctx, next) {
  try { return await next(spec, ctx); }
  catch (e) { if (/^\\.\\.?\\//.test(spec) && !/\\.[a-z]+$/.test(spec)) return next(spec + ".ts", ctx); throw e; }
}`)
);

const TMP = fs.mkdtempSync(path.join(os.tmpdir(), "sb-handoff-"));
process.env.CODEX_HOME = path.join(TMP, "codex");
process.env.AGY_HOME = path.join(TMP, "agy");
process.env.PI_CODING_AGENT_DIR = path.join(TMP, "pi");
process.env.STACKBOARD_DB = path.join(TMP, "sb", "db.sqlite");
const { transferSession, readSession, saveHandoffCarry } = await import("../lib/session_handoff.ts");
const { piSessionDir, piSessionFile } = await import("../lib/pi.ts");

const CWD = path.join(TMP, "wt");
const POOL = path.join(TMP, "claude-pool");
fs.mkdirSync(CWD, { recursive: true });
const KINDS = ["claude", "codex", "agy", "pi"];
const ts = "2026-11-20T10:00:00.000Z";
const append = (file, rows) => fs.appendFileSync(file, rows.map((r) => JSON.stringify(r)).join("\n") + "\n");
const read = (kind, sessionId, runIds) => readSession({ kind, sessionId, label: kind, runIds }, CWD, POOL);

// ── fixtures: a session of each harness holding one ask + one reply ─────────
// Each also carries the noise its reader must drop and a tool call it keeps.

function claudeLeaf(file) {
  const rows = fs.readFileSync(file, "utf8").trim().split("\n").map((l) => JSON.parse(l));
  return rows.findLast((r) => r.uuid)?.uuid ?? null;
}

function addClaude(id, ask, reply) {
  const file = path.join(POOL, `${id}.jsonl`);
  fs.mkdirSync(POOL, { recursive: true });
  let parentUuid = fs.existsSync(file) ? claudeLeaf(file) : null;
  const row = (type, content, extra = {}) => {
    const uuid = randomUUID();
    const r = { type, uuid, parentUuid, sessionId: id, isSidechain: false, message: { role: type, content }, ...extra };
    parentUuid = uuid;
    return r;
  };
  append(file, [
    row("user", ask),
    row("assistant", [
      { type: "thinking", thinking: "private", signature: "sig" },
      { type: "tool_use", id: "t1", name: "Bash", input: { command: "ls" } },
    ]),
    row("user", [{ type: "tool_result", tool_use_id: "t1", content: "a.txt" }]),
    row("user", "local-command plumbing", { isMeta: true }),
    row("assistant", [{ type: "text", text: reply }]),
  ]);
  return id;
}

function codexFile(id) {
  const root = path.join(process.env.CODEX_HOME, "sessions");
  const f = fs.readdirSync(root, { recursive: true }).find((p) => p.endsWith(`-${id}.jsonl`));
  return path.join(root, f);
}

const ri = (payload) => ({ timestamp: ts, type: "response_item", payload });
const cmsg = (role, text) => ri({ type: "message", role, content: [{ type: role === "assistant" ? "output_text" : "input_text", text }] });

/** What codex itself writes around a turn — the reader keeps only the turn. */
const codexTurn = (ask, reply) => [
  { timestamp: ts, type: "turn_context", payload: { cwd: CWD } },
  cmsg("developer", "<permissions instructions>sandboxed</permissions instructions>"),
  cmsg("user", "<environment_context>\n  <cwd>/x</cwd>\n</environment_context>"),
  cmsg("user", "# AGENTS.md instructions for /x\n\n<INSTRUCTIONS>\nbe nice\n</INSTRUCTIONS>"),
  cmsg("user", ask),
  { timestamp: ts, type: "event_msg", payload: { type: "user_message", message: ask } },
  ri({ type: "reasoning", summary: [], encrypted_content: "gAAAA" }),
  ri({ type: "function_call", name: "shell", arguments: '{"cmd":"ls"}', call_id: "c1" }),
  ri({ type: "function_call_output", call_id: "c1", output: [{ type: "input_text", text: "a.txt" }] }),
  cmsg("assistant", reply),
  { timestamp: ts, type: "event_msg", payload: { type: "agent_message", message: reply } },
];

function addCodex(id, ask, reply) {
  const dir = path.join(process.env.CODEX_HOME, "sessions", "2026", "11", "20");
  fs.mkdirSync(dir, { recursive: true });
  const file = path.join(dir, `rollout-2026-11-20T10-00-00-${id}.jsonl`);
  append(file, [{ timestamp: ts, type: "session_meta", payload: { id, session_id: id, cwd: CWD } }, ...codexTurn(ask, reply)]);
  return id;
}

function addAgy(id, ask, reply) {
  const dir = path.join(process.env.AGY_HOME, "brain", id, ".system_generated", "logs");
  fs.mkdirSync(dir, { recursive: true });
  append(path.join(dir, "transcript.jsonl"), [
    { type: "USER_INPUT", content: `<USER_REQUEST>${ask}</USER_REQUEST>` },
    { type: "PLANNER_RESPONSE", content: "", tool_calls: [{ name: "run_command", args: { cmd: "ls" } }] },
    { type: "GENERIC", content: "a.txt" },
    { type: "PLANNER_RESPONSE", content: reply },
  ]);
  return id;
}

const pmsg = (id, parentId, message) => ({ type: "message", id, parentId, timestamp: ts, message });
const assistant = (content) => ({
  role: "assistant",
  content,
  api: "anthropic-messages",
  provider: "anthropic",
  model: "claude-x",
  usage: {},
  stopReason: "stop",
  timestamp: 1,
});

/** A pi turn chained onto `parentId`: ask, a thinking+toolCall reply, its result, the answer. */
function piTurn(parentId, ask, reply) {
  const n = randomUUID().slice(0, 6);
  return [
    pmsg(`${n}u`, parentId, { role: "user", content: [{ type: "text", text: ask }], timestamp: 1 }),
    pmsg(`${n}a`, `${n}u`, assistant([
      { type: "thinking", thinking: "private" },
      { type: "toolCall", id: "t1", name: "bash", arguments: { command: "ls" } },
    ])),
    pmsg(`${n}r`, `${n}a`, { role: "toolResult", toolCallId: "t1", toolName: "bash", content: [{ type: "text", text: "a.txt" }], isError: false, timestamp: 1 }),
    pmsg(`${n}b`, `${n}r`, assistant([{ type: "text", text: reply }])),
  ];
}

function addPi(id, ask, reply) {
  let file = piSessionFile(CWD, id);
  if (!file) {
    file = path.join(piSessionDir(CWD), `2026-11-20T10-00-00-000Z_${id}.jsonl`);
    fs.mkdirSync(path.dirname(file), { recursive: true });
    append(file, [
      { type: "session", version: 3, id, timestamp: ts, cwd: CWD },
      pmsg("sys00001", null, { role: "system", content: "", sections: { preamble: "You are pi" }, timestamp: 1 }),
    ]);
  }
  const last = fs.readFileSync(file, "utf8").trim().split("\n").map((l) => JSON.parse(l)).at(-1).id;
  append(file, piTurn(last, ask, reply));
  return id;
}

const ADD = { claude: addClaude, codex: addCodex, agy: addAgy, pi: addPi };

const texts = (msgs) => msgs.map((m) => m.text);
const count = (msgs, needle) => msgs.filter((m) => m.text.includes(needle)).length;

// ── every ordered pair ───────────────────────────────────────────────────────

describe("every ordered pair carries the conversation", () => {
  for (const from of KINDS) {
    for (const to of KINDS) {
      if (from === to) continue;
      it(`${from} → ${to}`, () => {
        const ask = `ASK ${from}->${to}`;
        const reply = `REPLY ${from}->${to}`;
        const src = ADD[from](from === "agy" ? `conv-${from}-${to}` : randomUUID(), ask, reply);
        const before = read(from, src);
        assert.deepEqual(before.slice(0, 1), [{ role: "user", text: ask }], `${from} reader`);
        assert.equal(before.at(-1).text, reply);

        const r = transferSession({ from: { kind: from, sessionId: src, label: `${from}-launcher (${from})` }, to, cwd: CWD, claudePoolDir: POOL, title: "My task" });
        assert.ok(r, "a conversation was there to carry");
        assert.deepEqual(r.carried, before);
        if (to === "agy") {
          assert.equal(r.resumeKey, undefined);
          assert.ok(r.systemPrompt.startsWith(HANDOFF_HEADING));
          assert.match(r.systemPrompt, new RegExp(`under ${from}-launcher`));
          assert.deepEqual(parseHandoff(r.systemPrompt), before);
          return;
        }
        assert.equal(r.systemPrompt, undefined);
        // The target, read back the way the NEXT hop will read it: the same turns, flat.
        assert.deepEqual(read(to, r.resumeKey), before);
      });
    }
  }

  it("lands each new session where its CLI resumes it from", () => {
    const src = addClaude(randomUUID(), "where", "here");
    const from = { kind: "claude", sessionId: src, label: "c" };
    const codex = transferSession({ from, to: "codex", cwd: CWD, claudePoolDir: POOL });
    assert.match(codexFile(codex.resumeKey), /sessions\/\d{4}\/\d{2}\/\d{2}\/rollout-[\dT-]+-[\da-f-]{36}\.jsonl$/);
    const rollout = fs.readFileSync(codexFile(codex.resumeKey), "utf8").split("\n").filter(Boolean).map((l) => JSON.parse(l));
    assert.match(rollout[1].payload.content[0].text, /^\[Imported Claude Code session /, "the preamble names the real source");

    const pi = transferSession({ from, to: "pi", cwd: CWD, claudePoolDir: POOL });
    const file = piSessionFile(CWD, pi.resumeKey);
    assert.match(path.basename(file), new RegExp(`^\\d{4}-\\d{2}-\\d{2}T[\\d-]+Z_${pi.resumeKey}\\.jsonl$`));
    const [header] = fs.readFileSync(file, "utf8").split("\n").map((l) => l && JSON.parse(l));
    assert.equal(header.id, pi.resumeKey, "`pi --session-id` finds a session by its header id");
    assert.equal(header.cwd, fs.realpathSync(CWD));

    const claude = transferSession({ from: { kind: "pi", sessionId: pi.resumeKey, label: "p" }, to: "claude", cwd: CWD, claudePoolDir: POOL, title: "T" });
    const rows = fs.readFileSync(path.join(POOL, `${claude.resumeKey}.jsonl`), "utf8").split("\n").filter(Boolean).map((l) => JSON.parse(l));
    assert.ok(rows.some((r) => r.type === "custom-title" && r.customTitle === "T"));
  });

  it("returns null when there is nothing to carry", () => {
    for (const to of KINDS.filter((k) => k !== "codex")) {
      assert.equal(transferSession({ from: { kind: "codex", sessionId: randomUUID(), label: "x" }, to, cwd: CWD, claudePoolDir: POOL }), null);
    }
  });
});

// ── the chain ────────────────────────────────────────────────────────────────

describe("claude → codex → agy → pi → claude", () => {
  const LEGS = ["LEG1", "LEG2", "LEG3", "LEG4"];
  const P = addClaude(randomUUID(), "LEG1 ask: fix the build", "LEG1 reply: fixed");

  // claude → codex, and codex works a turn
  const toCodex = transferSession({ from: { kind: "claude", sessionId: P, label: "opus (claude)" }, to: "codex", cwd: CWD, claudePoolDir: POOL });
  append(codexFile(toCodex.resumeKey), codexTurn("LEG2 ask: add a test", "LEG2 reply: added"));

  // codex → agy: the prompt, and the sidecar the integrator saves for the new run
  const toAgy = transferSession({ from: { kind: "codex", sessionId: toCodex.resumeKey, label: "gpt (codex)" }, to: "agy", cwd: CWD, claudePoolDir: POOL });
  saveHandoffCarry(101, toAgy.carried);
  saveHandoffCarry(103, [{ role: "user", text: "STALE sidecar of a later run" }]);
  addAgy("conv-chain", "LEG3 ask: ship it", "LEG3 reply: shipped");

  // agy → pi (runs 103 and 101 both belong to it; the EARLIEST sidecar wins), and pi works a turn
  const toPi = transferSession({ from: { kind: "agy", sessionId: "conv-chain", label: "gemini (agy)", runIds: [103, 101] }, to: "pi", cwd: CWD, claudePoolDir: POOL });
  addPi(toPi.resumeKey, "LEG4 ask: write the notes", "LEG4 reply: written");

  const order = (msgs) => LEGS.map((l) => msgs.findIndex((m) => m.text.startsWith(`${l} ask`)));
  const assertFlat = (msgs, legs) => {
    for (const l of legs) {
      assert.equal(count(msgs, `${l} ask`), 1, `${l} ask once`);
      assert.equal(count(msgs, `${l} reply`), 1, `${l} reply once`);
    }
    assert.equal(count(msgs, HANDOFF_HEADING), 0, "no handoff left nested");
    assert.equal(count(msgs, HANDOFF_ACK), 0);
    assert.equal(count(msgs, "[Imported "), 0);
    assert.equal(count(msgs, "STALE"), 0);
  };

  it("every hop reads the whole chain so far, flat", () => {
    assertFlat(read("codex", toCodex.resumeKey), ["LEG1", "LEG2"]);
    assert.match(toAgy.systemPrompt, /LEG1 ask[\s\S]*LEG2 reply/);
    assertFlat(read("agy", "conv-chain", [103, 101]), ["LEG1", "LEG2", "LEG3"]);
    assertFlat(read("pi", toPi.resumeKey), LEGS);
  });

  it("hands back to the original Claude session with only the new turns appended", () => {
    const before = read("claude", P);
    const r = transferSession({ from: { kind: "pi", sessionId: toPi.resumeKey, label: "pi (pi)" }, to: "claude", cwd: CWD, claudePoolDir: POOL, claudeContinueId: P });
    assert.equal(r.resumeKey, P, "resumes the session the chain started in");
    const after = read("claude", P);
    assert.deepEqual(after.slice(0, before.length), before, "the native first leg is untouched");
    assertFlat(after, LEGS);
    assert.deepEqual(order(after), [...order(after)].sort((a, b) => a - b), "in order");
    assert.deepEqual(after, read("pi", toPi.resumeKey), "exactly the chain — nothing lost, nothing twice");
    // `claude --resume` continues from the appended turn: the last last-prompt names the ack.
    const rows = fs.readFileSync(path.join(POOL, `${P}.jsonl`), "utf8").trim().split("\n").map((l) => JSON.parse(l));
    const leaf = rows.findLast((x) => x.type === "last-prompt").leafUuid;
    assert.equal(rows.find((x) => x.uuid === leaf).message.content[0].text, HANDOFF_ACK);
  });

  it("without a Claude session to continue, a new one carries the whole chain", () => {
    const r = transferSession({ from: { kind: "pi", sessionId: toPi.resumeKey, label: "pi (pi)" }, to: "claude", cwd: CWD, claudePoolDir: POOL });
    assert.notEqual(r.resumeKey, P);
    assertFlat(read("claude", r.resumeKey), LEGS);
  });
});

describe("→claude with a session to continue", () => {
  it("resumes it untouched when the other leg added nothing", () => {
    const P = addClaude(randomUUID(), "only ask", "only reply");
    const size = fs.statSync(path.join(POOL, `${P}.jsonl`)).size;
    const toAgy = transferSession({ from: { kind: "claude", sessionId: P, label: "c" }, to: "agy", cwd: CWD, claudePoolDir: POOL });
    saveHandoffCarry(201, toAgy.carried);
    const r = transferSession({ from: { kind: "agy", sessionId: "conv-empty", label: "a", runIds: [201] }, to: "claude", cwd: CWD, claudePoolDir: POOL, claudeContinueId: P });
    assert.equal(r.resumeKey, P);
    assert.equal(fs.statSync(path.join(POOL, `${P}.jsonl`)).size, size);
  });

  it("appends the whole leg when nothing overlaps (an agy session from before the sidecar)", () => {
    const P = addClaude(randomUUID(), "old ask", "old reply");
    addAgy("conv-legacy", "agy ask", "agy reply");
    const r = transferSession({ from: { kind: "agy", sessionId: "conv-legacy", label: "a" }, to: "claude", cwd: CWD, claudePoolDir: POOL, claudeContinueId: P });
    assert.equal(r.resumeKey, P);
    const after = read("claude", P);
    assert.deepEqual([count(after, "old ask"), count(after, "agy ask"), count(after, "agy reply")], [1, 1, 1]);
  });
});

// ── pi accepts what we write ─────────────────────────────────────────────────

// pi's own loader, from the managed install (`~/.pi/agent/install`), with
// PI_CODING_AGENT_DIR still pointed at the temp dir above.
const PI_PKG = (() => {
  try {
    const install = path.join(os.homedir(), ".pi", "agent", "install");
    const v = fs.readFileSync(path.join(install, "current-version"), "utf8").trim();
    const p = path.join(install, "releases", v, "node_modules", "@earendil-works", "pi-coding-agent", "dist", "index.js");
    return fs.existsSync(p) ? p : null;
  } catch {
    return null;
  }
})();

describe("pi's own SessionManager", () => {
  it("finds, opens and extends the session the way `pi --session-id` does", { skip: !PI_PKG && "pi is not installed" }, async () => {
    const src = addCodex(randomUUID(), "pi check ask", "pi check reply");
    const r = transferSession({ from: { kind: "codex", sessionId: src, label: "gpt (codex)" }, to: "pi", cwd: CWD, claudePoolDir: POOL });
    const { SessionManager } = await import(pathToFileURL(PI_PKG).href);
    // pi passes process.cwd() — the real path.
    const file = SessionManager.findById(fs.realpathSync(CWD), r.resumeKey);
    assert.equal(file, piSessionFile(CWD, r.resumeKey));
    const sm = SessionManager.open(file);
    const { messages } = sm.buildSessionContext();
    assert.deepEqual(messages.map((m) => m.role), ["user", "assistant"]);
    assert.deepEqual(parseHandoff(messages[0].content), read("codex", src));
    assert.equal(messages[1].content[0].text, HANDOFF_ACK);
    sm.appendMessage({ role: "user", content: "next turn", timestamp: Date.now() });
    assert.equal(read("pi", r.resumeKey).at(-1).text, "next turn");
  });
});

// ── readers and the handoff block ────────────────────────────────────────────

describe("codexMessages", () => {
  it("keeps the turns and drops what codex injects", () => {
    const lines = [
      { type: "session_meta", payload: { id: "x" } },
      ...codexTurn("ask", "reply"),
      { type: "compacted", payload: { message: "SUMMARY of earlier turns" } },
      ri({ type: "custom_tool_call", name: "apply_patch", input: "*** Begin Patch" }),
      ri({ type: "custom_tool_call_output", output: "Done" }),
      ri({ type: "local_shell_call", call_id: "c2", status: "completed", action: { type: "exec", command: ["ls"] } }),
      cmsg("user", "<recommended_plugins>\n- GitHub\n</recommended_plugins>"),
      cmsg("system", "system prompt"),
    ].map((o) => JSON.stringify(o));
    assert.deepEqual(codexMessages(["{partial", ...lines]), [
      { role: "user", text: "ask" },
      { role: "assistant", text: '[tool: shell] {"cmd":"ls"}' },
      { role: "user", text: "[tool result] a.txt" },
      { role: "assistant", text: "reply" },
      { role: "user", text: "SUMMARY of earlier turns" },
      { role: "assistant", text: "[tool: apply_patch] *** Begin Patch" },
      { role: "user", text: "[tool result] Done" },
      { role: "assistant", text: '[tool: local_shell] {"type":"exec","command":["ls"]}' },
    ]);
  });
});

describe("piMessages", () => {
  it("reads only the active branch of the tree", () => {
    // root: A → B ┬→ C → D   (abandoned)
    //             └→ summary → E → label   (the last entry, so the active leaf)
    const lines = [
      { type: "session", version: 3, id: "s", timestamp: ts, cwd: CWD },
      pmsg("A", null, { role: "user", content: "A ask", timestamp: 1 }),
      pmsg("B", "A", assistant([{ type: "thinking", thinking: "hidden" }, { type: "text", text: "B reply" }])),
      pmsg("C", "B", { role: "user", content: "C abandoned", timestamp: 1 }),
      pmsg("D", "C", assistant([{ type: "text", text: "D abandoned" }])),
      { type: "branch_summary", id: "S", parentId: "B", timestamp: ts, fromId: "D", summary: "tried C, dropped it" },
      { type: "custom", id: "X", parentId: "S", timestamp: ts, customType: "stackboard", data: {} },
      pmsg("E", "X", { role: "bashExecution", command: "make", output: "ok", exitCode: 0, cancelled: false, truncated: false, timestamp: 1 }),
      { type: "label", id: "L", parentId: "E", timestamp: ts, targetId: "A", label: "start" },
    ].map((o) => JSON.stringify(o));
    assert.deepEqual(piMessages(lines), [
      { role: "user", text: "A ask" },
      { role: "assistant", text: "B reply" },
      { role: "user", text: "tried C, dropped it" },
      { role: "user", text: "[tool: bash] make\n\n[tool result] ok" },
    ]);
  });

  it("survives a parent cycle and a missing root (a tail read)", () => {
    const lines = [pmsg("A", "B", { role: "user", content: "a", timestamp: 1 }), pmsg("B", "A", { role: "user", content: "b", timestamp: 1 })];
    assert.deepEqual(texts(piMessages(lines.map((o) => JSON.stringify(o)))), ["a", "b"]);
    assert.deepEqual(texts(piMessages([JSON.stringify(pmsg("Z", "gone", { role: "user", content: "z", timestamp: 1 }))])), ["z"]);
  });
});

describe("the handoff block", () => {
  const msgs = [
    { role: "user", text: "do X" },
    { role: "assistant", text: "on it\n\n[tool: Bash] {\"command\":\"ls\"}" },
    { role: "user", text: "[tool result] a.txt" },
  ];

  it("parses back into exactly the turns it carried", () => {
    assert.deepEqual(parseHandoff(handoffText(msgs, "x")), msgs);
    // lib/agy.ts's rendering is the same format, so sessions written before this read too.
    assert.deepEqual(parseHandoff(agyHandoffText(msgs, "x")), msgs);
    assert.equal(parseHandoff("# a heading the user typed"), null);
  });

  it("unwraps a Claude handoff session and drops its acknowledgement", () => {
    const rows = claudeHandoffRows(handoffText(msgs, "x"), { sessionId: "s", cwd: CWD });
    const read = claudeMessages(rows);
    assert.deepEqual(read.map((m) => m.role), ["user", "assistant"]);
    assert.equal(read[1].text, HANDOFF_ACK, "agy.ts's acknowledgement is the one unwrap drops");
    assert.deepEqual(unwrapHandoffs([...read, { role: "user", text: "next" }]), [...msgs, { role: "user", text: "next" }]);
  });

  it("drops the codex import preamble, whatever the source", () => {
    const rows = messagesToRollout(msgs, { cwd: CWD, sessionId: "s", sourceName: "pi", sourceLabel: "abc" });
    assert.match(rows[1].payload.content[0].text, /^\[Imported pi session abc\./);
    assert.deepEqual(unwrapHandoffs(codexMessages(rows.map((r) => JSON.stringify(r)))), msgs);
  });

  it("keeps the newest turns within budget, the newest whole-or-its-end", () => {
    const big = [{ role: "user", text: "a".repeat(50) }, { role: "assistant", text: "b".repeat(50) }];
    assert.deepEqual(tailMessages(big, 70), [big[1]]);
    const [cut] = tailMessages([{ role: "user", text: `head${"z".repeat(100)}` }], 40);
    assert.ok(cut.text.startsWith("…") && !cut.text.includes("head") && cut.text.length <= 40);
    assert.match(handoffText(big, "x", 70), /the 1 earliest messages are cut/);
  });
});

describe("newSince", () => {
  const m = (...t) => t.map((text) => ({ role: "user", text }));
  it("is what carried adds past the end of prev", () => {
    assert.deepEqual(newSince(m("a", "b", "c"), m("b", "c", "d")), m("d"));
    assert.deepEqual(newSince(m("a", "b"), m("a", "b", "x")), m("x"));
    assert.deepEqual(newSince(m("a", "b"), m("b")), []);
    assert.equal(newSince(m("a", "b"), m("x", "b")), null);
    assert.equal(newSince(m("a", "b", "c"), m("a", "b")), null, "prev moved on past carried: no overlap at its end");
    assert.equal(newSince([], m("a")), null);
  });
});
