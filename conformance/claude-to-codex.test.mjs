/**
 * The claude→codex handoff's pure leaf (lib/claude_to_codex.mjs): lines in,
 * rows out, no fs and no codex installed. What matters here is not that a
 * transcript converts but that the three ways it can silently produce a WRONG
 * session are closed — a header codex refuses to read, a preamble the model
 * mistakes for its own work, and a filename `codexSessionExists` can't find
 * again (CLAUDE.md: "the filename is the resume key and a mismatch degrades
 * silently into a fresh session").
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";
import {
  MAX_TOOL_CHARS,
  claudeMessages,
  claudeTranscriptToRollout,
  flattenClaudeEntry,
} from "../lib/claude_to_codex.mjs";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const entry = (type, content, extra = {}) => ({ type, message: { content }, ...extra });
const jsonl = (...entries) => entries.map((e) => JSON.stringify(e));
const OPTS = { cwd: "/tmp/wt", sessionId: "11111111-2222-3333-4444-555555555555", sourceLabel: "/t.jsonl" };

describe("flattenClaudeEntry", () => {
  it("takes a string content verbatim", () => {
    assert.equal(flattenClaudeEntry(entry("user", "  hello  ")), "hello");
  });

  it("drops thinking blocks but keeps tool calls and results", () => {
    const text = flattenClaudeEntry(
      entry("assistant", [
        { type: "thinking", thinking: "private reasoning", signature: "sig" },
        { type: "text", text: "on it" },
        { type: "tool_use", name: "Bash", input: { command: "ls" } },
        { type: "tool_result", content: [{ type: "text", text: "a.txt" }] },
      ])
    );
    assert.doesNotMatch(text, /private reasoning|sig/);
    assert.match(text, /on it/);
    assert.match(text, /\[tool: Bash\] \{"command":"ls"\}/);
    assert.match(text, /\[tool result\] a\.txt/);
  });

  it("clips a tool payload per payload, not per message", () => {
    const big = "x".repeat(MAX_TOOL_CHARS * 2);
    const text = flattenClaudeEntry(
      entry("user", [
        { type: "tool_result", content: big },
        { type: "tool_result", content: big },
      ])
    );
    // Both survive, each clipped — a per-message budget would have eaten the second.
    assert.equal(text.match(/\[tool result\]/g).length, 2);
    // Each clipped to the budget on its own — a per-message budget would have
    // spent it all on the first and dropped the second.
    assert.deepEqual(
      text.match(/x+/g).map((r) => r.length),
      [MAX_TOOL_CHARS, MAX_TOOL_CHARS]
    );
    assert.equal(text.match(/\[\+\d+ chars\]/g).length, 2);
  });

  it("reads a string tool_result and an unknown block type", () => {
    assert.match(flattenClaudeEntry(entry("user", [{ type: "tool_result", content: "raw" }])), /\[tool result\] raw/);
    assert.match(
      flattenClaudeEntry(entry("user", [{ type: "tool_result", content: [{ type: "image" }] }])),
      /\[tool result\] \[image\]/
    );
  });

  it("survives a malformed entry", () => {
    for (const e of [undefined, null, {}, { message: {} }, entry("user", [null, { type: "text" }])]) {
      assert.equal(typeof flattenClaudeEntry(e), "string");
    }
  });
});

describe("claudeMessages", () => {
  it("keeps the conversation in file order and skips everything else", () => {
    const msgs = claudeMessages([
      entry("user", "one"),
      { type: "file-history-snapshot", messageId: "x" },
      entry("assistant", "two"),
      entry("user", "sidechain", { isSidechain: true }),
      entry("user", "plumbing", { isMeta: true }),
      entry("assistant", [{ type: "thinking", thinking: "only thinking" }]),
      entry("user", "three"),
    ]);
    assert.deepEqual(msgs, [
      { role: "user", text: "one" },
      { role: "assistant", text: "two" },
      { role: "user", text: "three" },
    ]);
  });
});

describe("claudeTranscriptToRollout", () => {
  it("returns null when there is no conversation to carry", () => {
    assert.equal(claudeTranscriptToRollout([], OPTS), null);
    assert.equal(claudeTranscriptToRollout(["", "{not json"], OPTS), null);
    assert.equal(claudeTranscriptToRollout(jsonl({ type: "summary" }), OPTS), null);
  });

  it("converts the rest when one line is a partial write", () => {
    const rows = claudeTranscriptToRollout(["{half a li", ...jsonl(entry("user", "kept"))], OPTS);
    assert.equal(rows.at(-1).payload.content[0].text, "kept");
  });

  it("writes a session_meta header codex 0.153 will read", () => {
    const now = new Date("2026-09-19T12:00:00.000Z");
    const [meta] = claudeTranscriptToRollout(jsonl(entry("user", "hi")), { ...OPTS, now });
    assert.equal(meta.type, "session_meta");
    assert.equal(meta.ordinal, 0);
    // Dropping originator or cli_version fails the read with "does not start
    // with session metadata"; the other four are what codex resolves the id by.
    for (const k of ["session_id", "id", "timestamp", "cwd", "originator", "cli_version"]) {
      assert.equal(typeof meta.payload[k], "string", `session_meta.${k}`);
      assert.ok(meta.payload[k].length, `session_meta.${k} is empty`);
    }
    assert.equal(meta.payload.session_id, OPTS.sessionId);
    assert.equal(meta.payload.id, OPTS.sessionId);
    assert.equal(meta.payload.cwd, OPTS.cwd);
    assert.equal(meta.payload.timestamp, now.toISOString());
  });

  it("labels the history as another agent's work before replaying it", () => {
    const rows = claudeTranscriptToRollout(jsonl(entry("assistant", "shipped it")), OPTS);
    const preamble = rows[1];
    assert.equal(preamble.payload.role, "user");
    assert.match(preamble.payload.content[0].text, /not as your own work/);
    assert.match(preamble.payload.content[0].text, /\/t\.jsonl/);
    // It has to come BEFORE the imported turns, or it annotates nothing.
    assert.equal(rows[2].payload.content[0].text, "shipped it");
  });

  it("numbers every row and types each role's content part", () => {
    const rows = claudeTranscriptToRollout(jsonl(entry("user", "a"), entry("assistant", "b")), OPTS);
    assert.deepEqual(rows.map((r) => r.ordinal), [0, 1, 2, 3]);
    assert.deepEqual(rows.slice(1).map((r) => r.type), ["response_item", "response_item", "response_item"]);
    const part = (r) => r.payload.content[0].type;
    assert.equal(part(rows[2]), "input_text");
    assert.equal(part(rows[3]), "output_text");
    assert.equal(new Set(rows.slice(1).map((r) => r.payload.id)).size, 3, "message ids collide");
  });
});

describe("the written filename is the resume key", () => {
  // codexSessionExists() is the ONLY way a swap finds this session again, and it
  // matches by name alone. Source pin: a rename on either side is silent — the
  // handoff just starts fresh — so nothing at runtime would ever report it.
  const codex = fs.readFileSync(path.join(ROOT, "lib", "codex.ts"), "utf8");
  // The writer is the handoff's (every crossing INTO codex), the matcher codex's.
  const writer = fs.readFileSync(path.join(ROOT, "lib", "session_handoff.ts"), "utf8");

  it("is written where and how codexSessionExists looks for it", () => {
    assert.match(writer, /join\(codexHome\(\), "sessions", y, mo, d\)/, "rollouts must land in sessions/YYYY/MM/DD");
    assert.match(writer, /`rollout-\$\{stamp\}-\$\{sessionId\}\.jsonl`/, "filename must be rollout-<stamp>-<id>.jsonl");
    assert.match(codex, /f\.startsWith\("rollout-"\) && f\.endsWith\(suffix\)/, "the matcher must still be prefix+suffix");
    assert.match(codex, /const suffix = `-\$\{id\}\.jsonl`/, "the suffix must still be -<id>.jsonl");
  });
});
