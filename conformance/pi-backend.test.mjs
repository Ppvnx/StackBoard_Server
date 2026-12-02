/**
 * The pi backend (lib/pi.ts) and its in-session bridge (hooks/pi-extension.mjs),
 * no host: the extension runs against a fake `pi` and a local HTTP server that
 * records what it POSTs.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import http from "node:http";
import os from "node:os";
import path from "node:path";
import { after, before, describe, it } from "node:test";
import {
  extractPiExchange,
  findPiTranscript,
  piLaunchArgs,
  piSessionDir,
  piSessionFile,
  writePiGuardConfig,
  writePiPromptFile,
  writePiRunConfig,
} from "../lib/pi.ts";
import stackboard, { statusLines } from "../hooks/pi-extension.mjs";

const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "pi-backend-"));
// A run of this suite inside a StackBoard session inherits that session's ids.
delete process.env.STACKBOARD_RUN_ID;
delete process.env.HOOK_BASE_URL;
after(() => fs.rmSync(tmp, { recursive: true, force: true }));

describe("piLaunchArgs", () => {
  it("opens-or-creates by --session-id and loads the extension, prompt file and skills", () => {
    assert.deepEqual(piLaunchArgs({ sessionId: "s1", extensionPath: "/x/pi-extension.mjs" }), [
      "--session-id", "s1", "-e", "/x/pi-extension.mjs",
    ]);
    assert.deepEqual(
      piLaunchArgs({ sessionId: "s1", extensionPath: "/e.mjs", promptFile: "/p.md", skillPaths: ["/a", "/b"] }),
      ["--session-id", "s1", "-e", "/e.mjs", "--append-system-prompt", "/p.md", "--skill", "/a", "--skill", "/b"]
    );
  });
});

describe("run config files", () => {
  before(() => {
    process.env.STACKBOARD_DB = path.join(tmp, "db", "db.sqlite");
  });
  const server = { id: "stackboard", transport: "stdio", command: "node", args: ["/s.mjs"] };

  it("writes the run config beside the database, private", () => {
    const p = writePiRunConfig(7, { hookBaseUrl: "http://h", mcpServers: [server], disabledHooks: ["stop-report"] });
    assert.equal(p, path.join(tmp, "db", "pi-runs", "7.json"));
    assert.deepEqual(JSON.parse(fs.readFileSync(p, "utf8")), {
      runId: 7, hookBaseUrl: "http://h", mcpServers: [server], disabledHooks: ["stop-report"],
    });
    assert.equal(fs.statSync(p).mode & 0o777, 0o600);
    assert.equal(fs.readFileSync(writePiPromptFile(7, "PROMPT"), "utf8"), "PROMPT");
  });

  it("writes a guard-only config keyed by name, with no run id", () => {
    const p = writePiGuardConfig("chat/3", { hookBaseUrl: "http://h", activityScope: "chat=3", activityEvents: ["SessionStart"] });
    assert.equal(path.basename(p), "chat_3.json");
    assert.deepEqual(JSON.parse(fs.readFileSync(p, "utf8")), {
      guardOnly: true, hookBaseUrl: "http://h", activityScope: "chat=3", activityEvents: ["SessionStart"],
    });
  });

  it("prunes run files a fortnight old", () => {
    const old = path.join(tmp, "db", "pi-runs", "1.json");
    fs.writeFileSync(old, "{}");
    const t = (Date.now() - 15 * 86400_000) / 1000;
    fs.utimesSync(old, t, t);
    writePiRunConfig(8, { hookBaseUrl: "http://h", mcpServers: [] });
    assert.equal(fs.existsSync(old), false);
  });
});

describe("session files and the judge's exchange", () => {
  const agent = path.join(tmp, "agent");
  const cwd = path.join(tmp, "proj");
  before(() => {
    process.env.PI_CODING_AGENT_DIR = agent;
    fs.mkdirSync(cwd, { recursive: true });
  });

  const msg = (id, parentId, role, content, extra = {}) =>
    JSON.stringify({ type: "message", id, parentId, timestamp: "2026-11-21T00:00:00Z", message: { role, content, timestamp: 1, ...extra } });

  it("follows the active branch, not line order", () => {
    const dir = piSessionDir(cwd);
    // pi encodes the REAL cwd (macOS tmpdir is a symlink into /private).
    assert.ok(dir.endsWith(`--${fs.realpathSync(cwd).slice(1).replaceAll("/", "-")}--`), dir);
    fs.mkdirSync(dir, { recursive: true });
    const file = path.join(dir, "2026-11-21T00-00-00-000Z_s1.jsonl");
    fs.writeFileSync(
      file,
      [
        JSON.stringify({ type: "session", version: 3, id: "s1", cwd }),
        msg("a1", null, "system", ""),
        msg("u1", "a1", "user", [{ type: "text", text: "first ask" }]),
        msg("r1", "u1", "assistant", [{ type: "text", text: "first answer" }]),
        // the abandoned branch: a second ask under r1…
        msg("u2", "r1", "user", "abandoned ask"),
        msg("r2", "u2", "assistant", [{ type: "text", text: "abandoned answer" }]),
        // …and the live one, branched from r1 by /tree
        msg("u3", "r1", "user", [{ type: "text", text: "live ask" }]),
        msg("r3", "u3", "assistant", [{ type: "text", text: "running" }, { type: "toolCall", id: "c", name: "bash", arguments: {} }]),
        msg("t3", "r3", "toolResult", [{ type: "text", text: "out" }], { toolCallId: "c", toolName: "bash" }),
        msg("r4", "t3", "assistant", [{ type: "text", text: "live answer" }]),
        "{not json",
      ].join("\n") + "\n"
    );
    assert.equal(piSessionFile(cwd, "s1"), file);
    assert.equal(findPiTranscript(cwd), file);
    assert.deepEqual(extractPiExchange(file), { user: "live ask", assistant: "running\nlive answer" });
  });

  it("answers null without a user turn or a file", () => {
    const f = path.join(tmp, "empty.jsonl");
    fs.writeFileSync(f, msg("a", null, "system", "") + "\n");
    assert.equal(extractPiExchange(f), null);
    assert.equal(extractPiExchange(path.join(tmp, "nope.jsonl")), null);
    assert.equal(findPiTranscript(path.join(tmp, "elsewhere")), null);
  });
});

// ── the extension ────────────────────────────────────────────────────────────

/** A local fake host: records POSTs; denies a PreToolUse whose command says DENYME. */
function fakeHost() {
  const posts = [];
  const server = http.createServer((req, res) => {
    let body = "";
    req.on("data", (d) => (body += d));
    req.on("end", () => {
      const json = JSON.parse(body || "{}");
      posts.push({ url: req.url, body: json });
      res.setHeader("content-type", "application/json");
      const deny = req.url.startsWith("/api/agent-hooks/PreToolUse") && /DENYME/.test(JSON.stringify(json.tool_input));
      res.end(JSON.stringify(deny ? { hookSpecificOutput: { hookEventName: "PreToolUse", permissionDecision: "deny", permissionDecisionReason: "nope" } } : { ok: true }));
    });
  });
  return new Promise((r) => server.listen(0, "127.0.0.1", () => r({ posts, server, url: `http://127.0.0.1:${server.address().port}` })));
}

function fakePi() {
  const handlers = {};
  const mcp = [];
  const commands = {};
  let sessionName;
  return {
    mcp,
    commands,
    on: (ev, h) => (handlers[ev] ??= []).push(h),
    registerMcpServer: (name, config) => mcp.push([name, config]),
    registerCommand: (name, opts) => (commands[name] = opts),
    setSessionName: (n) => (sessionName = n),
    getSessionName: () => sessionName,
    emit: async (ev, e, ctx) => {
      let r;
      for (const h of handlers[ev] ?? []) r = await h(e, ctx);
      return r;
    },
  };
}

const ctx = {
  cwd: "/w",
  hasUI: false,
  model: { id: "m-1", name: "Model One" },
  sessionManager: { getSessionId: () => "s1", getSessionFile: () => "/f.jsonl" },
  getContextUsage: () => ({ tokens: 12_345 }),
};
const base = { session_id: "s1", transcript_path: "/f.jsonl", cwd: "/w" };

function load(cfg) {
  const file = path.join(tmp, `cfg-${Math.random()}.json`);
  fs.writeFileSync(file, JSON.stringify(cfg));
  process.env.STACKBOARD_PI_CONFIG = file;
  const pi = fakePi();
  stackboard(pi);
  return pi;
}

describe("pi-extension: a task run", () => {
  let host;
  before(async () => (host = await fakeHost()));
  after(() => host.server.close());

  it("maps pi's events onto the Claude-shaped hooks, in order", async () => {
    host.posts.length = 0;
    const pi = load({
      runId: 42,
      hookBaseUrl: host.url,
      mcpServers: [
        { id: "stackboard", transport: "stdio", command: "node", args: ["/s.mjs"], env: { A: "1" } },
        { id: "docs", transport: "http", url: "https://d/mcp", headers: { X: "y" }, oauth: { clientId: "c", callbackPort: 9 } },
      ],
    });
    assert.deepEqual(pi.mcp, [
      ["stackboard", { command: "node", args: ["/s.mjs"], env: { A: "1", STACKBOARD_RUN_ID: "42", HOOK_BASE_URL: host.url }, exposure: "direct" }],
      ["docs", { url: "https://d/mcp", headers: { X: "y" }, oauth: { clientId: "c", callbackPort: 9 }, exposure: "direct" }],
    ]);

    await pi.emit("session_start", { reason: "startup" }, ctx);
    await pi.emit("input", { text: "do it", source: "interactive" }, ctx);
    await pi.emit("input", { text: "from an extension", source: "extension" }, ctx);
    assert.equal(await pi.emit("tool_call", { toolName: "bash", input: { command: "ls" } }, ctx), undefined);
    assert.deepEqual(await pi.emit("tool_call", { toolName: "bash", input: { command: "echo DENYME" } }, ctx), { block: true, reason: "nope" });
    assert.deepEqual(await pi.emit("tool_call", { toolName: "mcp__docs__edit", input: { page: "DENYME" } }, ctx), { block: true, reason: "nope" });
    assert.equal(await pi.emit("tool_call", { toolName: "read", input: { path: "/x" } }, ctx), undefined);
    await pi.emit("tool_result", {
      toolName: "bash", input: { command: "gh pr view" }, content: [{ type: "text", text: "cut…" }],
      structuredContent: { output: "https://github.com/o/r/pull/1\n", exit_code: 0 }, isError: false,
    }, ctx);
    await pi.emit("tool_result", { toolName: "bash", input: { command: "false" }, content: [{ type: "text", text: "boom" }], isError: true }, ctx);
    await pi.emit("turn_end", {}, ctx);
    // A retried run: only the LAST low-level run's answer is the turn's.
    await pi.emit("agent_end", { messages: [{ role: "assistant", stopReason: "error", errorMessage: "529", content: [] }] }, ctx);
    await pi.emit("agent_end", { messages: [{ role: "user", content: "x" }, { role: "assistant", stopReason: "stop", content: [{ type: "text", text: "done" }] }] }, ctx);
    await pi.emit("agent_settled", { aborted: false }, ctx);
    await pi.emit("agent_end", { messages: [{ role: "assistant", stopReason: "error", errorMessage: "401 Unauthorized: invalid api key", content: [] }] }, ctx);
    await pi.emit("agent_settled", { aborted: false }, ctx);
    await pi.emit("agent_end", { messages: [{ role: "assistant", stopReason: "aborted", content: [{ type: "text", text: "half" }] }] }, ctx);
    await pi.emit("agent_settled", { aborted: true }, ctx);
    await pi.emit("session_before_compact", { reason: "threshold" }, ctx);
    await pi.emit("session_compact", { reason: "manual", compactionEntry: { summary: "sum" } }, ctx);
    await pi.emit("session_start", { reason: "new" }, ctx);
    await pi.emit("session_start", { reason: "reload" }, ctx);
    await pi.emit("session_shutdown", { reason: "reload" }, ctx);
    await pi.emit("session_shutdown", { reason: "quit" }, ctx);

    const hooks = host.posts.filter((p) => p.url.startsWith("/api/agent-hooks/"));
    assert.ok(hooks.every((p) => p.url.endsWith("?run=42")));
    assert.deepEqual(
      hooks.map((p) => [p.url.split("?")[0].slice(17), p.body]),
      [
        ["SessionStart", { ...base, source: "startup" }],
        ["UserPromptSubmit", { ...base, prompt: "do it" }],
        ["PreToolUse", { ...base, tool_name: "Bash", tool_input: { command: "ls" } }],
        ["PreToolUse", { ...base, tool_name: "Bash", tool_input: { command: "echo DENYME" } }],
        ["PreToolUse", { ...base, tool_name: "mcp__docs__edit", tool_input: { page: "DENYME" } }],
        ["PostToolUse", { ...base, tool_name: "Bash", tool_input: { command: "gh pr view" }, tool_response: { stdout: "https://github.com/o/r/pull/1\n", stderr: "", exit_code: 0 } }],
        ["PostToolUse", { ...base, tool_name: "Bash", tool_input: { command: "false" }, tool_response: { stdout: "boom", stderr: "", exit_code: 1 } }],
        ["Stop", { ...base, last_assistant_message: "done" }],
        ["StopFailure", { ...base, error: "authentication_failed", error_details: "401 Unauthorized: invalid api key" }],
        ["Stop", { ...base, last_assistant_message: "half", aborted: true }],
        ["PreCompact", { ...base, trigger: "auto", custom_instructions: "" }],
        ["PostCompact", { ...base, trigger: "manual", compact_summary: "sum" }],
        ["SessionStart", { ...base, source: "clear" }],
        ["SessionEnd", { ...base, reason: "quit" }],
      ]
    );
    const runs = host.posts.filter((p) => p.url.startsWith("/api/runs/"));
    assert.deepEqual(runs.map((p) => [p.url, p.body]).sort(), [
      ["/api/runs/context?run=42", { cwd: "/w", tokens: 12_345 }],
      ["/api/runs/model?run=42", { cwd: "/w", modelId: "m-1", modelName: "Model One" }],
    ]);
  });

  it("honours Settings → Hooks switches", async () => {
    host.posts.length = 0;
    const pi = load({ runId: 1, hookBaseUrl: host.url, disabledHooks: ["pretool-bash", "stop-report", "user-prompt"] });
    await pi.emit("input", { text: "x", source: "interactive" }, ctx);
    assert.equal(await pi.emit("tool_call", { toolName: "bash", input: { command: "echo DENYME" } }, ctx), undefined);
    await pi.emit("agent_settled", { aborted: false }, ctx);
    await pi.emit("session_shutdown", { reason: "quit" }, ctx);
    assert.deepEqual(host.posts.filter((p) => p.url.includes("agent-hooks")).map((p) => p.url), ["/api/agent-hooks/SessionEnd?run=1"]);
  });
});

describe("pi-extension: host unreachable", () => {
  it("fails CLOSED on a PR write and open on everything else", async () => {
    const dead = await fakeHost();
    await new Promise((r) => dead.server.close(r));
    const pi = load({ runId: 1, hookBaseUrl: dead.url });
    const r = await pi.emit("tool_call", { toolName: "bash", input: { command: "gh pr create --title t --body b" } }, ctx);
    assert.equal(r.block, true);
    assert.match(r.reason, /cannot be recorded/);
    assert.equal(await pi.emit("tool_call", { toolName: "bash", input: { command: "ls" } }, ctx), undefined);
    assert.equal(await pi.emit("tool_call", { toolName: "mcp__x__y", input: {} }, ctx), undefined);
  });
});

describe("pi-extension: guard-only (a chat / aux pane)", () => {
  let host;
  before(async () => (host = await fakeHost()));
  after(() => host.server.close());

  it("sends only the bash guard and the listed activity events", async () => {
    host.posts.length = 0;
    const pi = load({
      guardOnly: true,
      hookBaseUrl: host.url,
      activityScope: "aux=12",
      activityEvents: ["SessionStart", "UserPromptSubmit", "PostToolUse", "Stop"],
      mcpServers: [{ id: "stackboard", transport: "stdio", command: "node", args: [] }],
    });
    // No run id to pin on a guard session's MCP server.
    assert.deepEqual(pi.mcp, [["stackboard", { command: "node", args: [], env: {}, exposure: "direct" }]]);
    await pi.emit("session_start", { reason: "startup" }, ctx);
    await pi.emit("input", { text: "hi", source: "interactive" }, ctx);
    assert.deepEqual(await pi.emit("tool_call", { toolName: "bash", input: { command: "echo DENYME" } }, ctx), { block: true, reason: "nope" });
    assert.equal(await pi.emit("tool_call", { toolName: "mcp__docs__edit", input: { page: "DENYME" } }, ctx), undefined);
    await pi.emit("tool_result", { toolName: "bash", input: { command: "ls" }, content: [], structuredContent: { output: "", exit_code: 0 }, isError: false }, ctx);
    await pi.emit("turn_end", {}, ctx);
    await pi.emit("agent_end", { messages: [{ role: "assistant", stopReason: "error", errorMessage: "x", content: [] }] }, ctx);
    await pi.emit("agent_settled", { aborted: false }, ctx);
    await pi.emit("session_before_compact", { reason: "manual" }, ctx);
    await pi.emit("session_shutdown", { reason: "quit" }, ctx);
    assert.deepEqual(host.posts.map((p) => p.url), [
      "/api/aux-hooks/SessionStart?aux=12",
      "/api/aux-hooks/UserPromptSubmit?aux=12",
      "/api/agent-hooks/PreToolUse?guard=1",
      "/api/aux-hooks/PostToolUse?aux=12",
      "/api/aux-hooks/Stop?aux=12", // an errored run is just idle here
    ]);
    assert.equal(host.posts[1].body.prompt, "hi");
  });
});

describe("pi-extension: Claude's /clear and /rename", () => {
  it("are /new and /name under Claude's names", async () => {
    const pi = load({ guardOnly: true });
    let fresh = 0;
    const notes = [];
    const cmdCtx = { ...ctx, newSession: async () => (fresh++, { cancelled: false }), ui: { notify: (m) => notes.push(m) } };
    await pi.commands.clear.handler("", cmdCtx);
    assert.equal(fresh, 1);
    await pi.commands.rename.handler("  my-task  ", cmdCtx);
    assert.equal(pi.getSessionName(), "my-task");
    await pi.commands.rename.handler("", cmdCtx);
    assert.equal(pi.getSessionName(), "my-task"); // bare /rename shows, never clears
    assert.deepEqual(notes, ["Session name set: my-task", "Session name: my-task"]);
  });
});

describe("pi-extension: the footer is Claude's statusline", () => {
  const plain = (l) => l.replace(/\x1b\[[0-9;?]*[A-Za-z]/g, "");
  const s = {
    tracing: true,
    launcher: "pi-qwen",
    model: "Qwen3.6",
    effort: "medium",
    window: 65_536,
    percent: 26,
    cwd: "/Users/me/dev/StackBoard",
    addDirs: ["/Users/me/dev/OtherRepo"],
    user: "me",
    home: "/Users/me",
  };
  it("draws launcher | model@effort@window | bar %, then user@~/{repos}", () => {
    const [l1, l2] = statusLines(s, 200).map(plain);
    assert.equal(l1, "[T] pi-qwen | Qwen3.6@medium@65K | █████░░░░░░░░░░░░░░░ 26%");
    assert.equal(l2, "me@~/dev/{StackBoard|OtherRepo}");
  });
  it("shrinks the bar, then cuts with … to fit the width", () => {
    assert.equal(plain(statusLines(s, 40)[0]), "[T] pi-qwen | Qwen3.6@medium@65K | 26%");
    assert.equal(plain(statusLines(s, 20)[1]), "me@~/dev/{StackBoar…");
    assert.equal(plain(statusLines({ ...s, addDirs: [], percent: null, tracing: false }, 200)[0]), "pi-qwen | Qwen3.6@medium@65K");
  });
});
