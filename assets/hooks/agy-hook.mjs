#!/usr/bin/env node
/**
 * StackBoard lifecycle hook handler for Google Antigravity CLI (`agy`).
 *
 * Implements:
 *   - SessionStart: reports model, reports session start, and injects STACKBOARD_SYSTEM_PROMPT
 *   - PreInvocation: reports model, debounced context tokens to /api/runs/context,
 *     and reports UserPromptSubmit to /api/agent-hooks/UserPromptSubmit
 *   - PreToolUse: outbound guard (direct PR comment / Slack / email deny) + auto-transitions
 *   - PostToolUse: captures command outputs for PR tracking + auto-resumes on ask_question
 *   - Stop: reports Stop to /api/agent-hooks/Stop (runs Haiku judge, notifies user, emits run.idle),
 *     or StopFailure when the turn ended on an error
 *
 * The session is named by $STACKBOARD_RUN_ID, which a hook inherits from the agy
 * process StackBoard spawned. Without it this is not a StackBoard session — the
 * user's own agy in a checkout StackBoard once wrote `.agents/hooks.json` into —
 * and the script answers the neutral default without reporting anything.
 */

import {
  closeSync,
  existsSync,
  fstatSync,
  mkdirSync,
  openSync,
  readFileSync,
  readSync,
  writeFileSync,
} from "node:fs";
import { createHash } from "node:crypto";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const event = process.argv[2] || "";
const arg3 = process.argv[3] || "";
const arg4 = process.argv[4] || "";

const targetUrlArg = arg3.startsWith("http") ? arg3 : "";
const toolArg = targetUrlArg ? arg4 : arg3;

// A URL argument is the older hooks.json form, which baked `?run=` in; the env
// decides now, so a stale file can't send a session's events to another run.
let derivedBaseUrl = (process.env.HOOK_BASE_URL || "http://localhost:8442").replace(/\/+$/, "");
if (targetUrlArg) {
  try {
    derivedBaseUrl = new URL(targetUrlArg).origin;
  } catch {
    // ignore
  }
}

const HOOK_BASE_URL = derivedBaseUrl;
const RUN_ID = process.env.STACKBOARD_RUN_ID || "";
const hookUrl = (name) => `${HOOK_BASE_URL}/api/agent-hooks/${name}?run=${encodeURIComponent(RUN_ID)}`;

async function readStdin() {
  if (process.stdin.isTTY) return "";
  try {
    process.stdin.setEncoding("utf8");
    let body = "";
    for await (const chunk of process.stdin) body += chunk;
    return body;
  } catch {
    return "";
  }
}

async function prActions() {
  try {
    const here = dirname(fileURLToPath(import.meta.url));
    return await import(join(here, "..", "lib", "pr_actions.mjs"));
  } catch {
    return null;
  }
}

/**
 * Debounced background report helper (mirrors hooks/statusline-command.mjs).
 * Debounces per key/bucket on disk so we fire once per real change without adding latency.
 */
function reportOnce(bucket, key, signature, urlPath, payload) {
  if (!RUN_ID && !key) return;
  const dir = join(tmpdir(), `stackboard-${bucket}`);
  const state = join(dir, createHash("sha1").update(key).digest("hex"));
  try {
    if (readFileSync(state, "utf8") === signature) return;
  } catch {
    // first report of this session
  }
  try {
    mkdirSync(dir, { recursive: true });
    writeFileSync(state, signature);
  } catch {
    return;
  }
  fetch(`${HOOK_BASE_URL}${urlPath}?run=${encodeURIComponent(RUN_ID)}`, {
    method: "POST",
    headers: { "content-type": "application/json" },
    body: JSON.stringify(payload),
    signal: AbortSignal.timeout(1500),
  }).catch(() => {});
}

/** Extract context tokens from the latest PLANNER_RESPONSE in transcript.jsonl. */
function extractTokensFromTranscript(transcriptPath) {
  if (!transcriptPath || !existsSync(transcriptPath)) return null;
  const TAIL_BYTES = 64 * 1024;
  let fd;
  try {
    fd = openSync(transcriptPath, "r");
  } catch {
    return null;
  }
  try {
    const size = fstatSync(fd).size;
    const start = Math.max(0, size - TAIL_BYTES);
    const len = size - start;
    const buf = Buffer.allocUnsafe(len);
    let off = 0;
    while (off < len) {
      const n = readSync(fd, buf, off, len - off, start + off);
      if (n <= 0) break;
      off += n;
    }
    const text = buf.subarray(0, off).toString("utf8");
    const lines = text.split("\n");
    for (let i = lines.length - 1; i >= 0; i--) {
      const line = lines[i].trim();
      if (!line) continue;
      try {
        const obj = JSON.parse(line);
        if (typeof obj.input_tokens === "number") {
          return obj.input_tokens + (obj.cache_read_tokens || 0);
        }
      } catch {
        // ignore parse errors
      }
    }
    return null;
  } catch {
    return null;
  } finally {
    closeSync(fd);
  }
}

/** Extract the last command output from transcript.jsonl for PR URL extraction. */
function extractLastCommandOutput(transcriptPath) {
  if (!transcriptPath || !existsSync(transcriptPath)) return null;
  const TAIL_BYTES = 32 * 1024;
  let fd;
  try {
    fd = openSync(transcriptPath, "r");
  } catch {
    return null;
  }
  try {
    const size = fstatSync(fd).size;
    const start = Math.max(0, size - TAIL_BYTES);
    const len = size - start;
    const buf = Buffer.allocUnsafe(len);
    let off = 0;
    while (off < len) {
      const n = readSync(fd, buf, off, len - off, start + off);
      if (n <= 0) break;
      off += n;
    }
    const text = buf.subarray(0, off).toString("utf8");
    const lines = text.split("\n");
    for (let i = lines.length - 1; i >= 0; i--) {
      const line = lines[i].trim();
      if (!line) continue;
      try {
        const obj = JSON.parse(line);
        if (obj.type === "GENERIC" && typeof obj.content === "string") {
          return obj.content;
        }
      } catch {
        // ignore
      }
    }
    return null;
  } catch {
    return null;
  } finally {
    closeSync(fd);
  }
}

/**
 * An agy MCP call in Claude's shape — `tool_name: mcp__<server>__<tool>` and the
 * call's own arguments as `tool_input` — so the document gate (lib/tasks
 * docWriteDenyReason) reads it as it reads Claude's. The model's tool is
 * `call_mcp_tool {ServerName, ToolName, Arguments}`, and agy's transcript stores
 * each value JSON-encoded once more; both spellings are accepted.
 */
function mcpToolShape(toolCall) {
  const a = toolCall?.args ?? {};
  const unq = (v) => {
    if (typeof v !== "string") return v;
    try {
      const p = JSON.parse(v);
      return typeof p === "string" || (p && typeof p === "object") ? p : v;
    } catch {
      return v;
    }
  };
  const server = unq(a.ServerName ?? a.serverName ?? a.server_name);
  const tool = unq(a.ToolName ?? a.toolName ?? a.tool_name);
  if (typeof server !== "string" || typeof tool !== "string") return null;
  const input = unq(unq(a.Arguments ?? a.arguments ?? {}));
  return { tool_name: `mcp__${server}__${tool}`, tool_input: input && typeof input === "object" ? input : {} };
}

/** agy's free-text Stop `error` as the API-error class the route's StopFailure
 *  takes (lib/orchestrator_dispatch recoverFromStopFailure): a login problem is
 *  unrecoverable, anything else is retried. */
function stopFailureClass(error) {
  const e = String(error || "");
  if (/unauthenticated|unauthori[sz]ed|not logged in|\b40[13]\b|permission.?denied/i.test(e)) return "authentication_failed";
  if (/resource.?exhausted|quota|rate.?limit|\b429\b/i.test(e)) return "rate_limit";
  return "server_error";
}

async function main() {
  const rawBody = await readStdin();
  if (!RUN_ID) {
    process.stdout.write(event === "PreToolUse" ? JSON.stringify({ decision: "allow" }) : "{}");
    return;
  }
  let input = {};
  try {
    input = JSON.parse(rawBody || "{}");
  } catch {
    input = {};
  }

  // agy sends the agent's `cwd`; the hook itself runs in `.agents/`.
  const cwd =
    (typeof input.cwd === "string" && input.cwd) ||
    (Array.isArray(input.workspacePaths) && input.workspacePaths[0]) ||
    process.cwd();
  const modelName = typeof input.modelName === "string" ? input.modelName : "";
  const transcriptPath =
    typeof input.transcriptPath === "string" ? input.transcriptPath : "";

  // 1. Model reporting (debounced)
  if (modelName && RUN_ID) {
    reportOnce(
      "model",
      RUN_ID,
      modelName,
      "/api/runs/model",
      { cwd, modelId: modelName, modelName }
    );
  }

  // 2. Context tokens reporting (debounced by 1k tokens)
  if (transcriptPath && RUN_ID) {
    const tokens = extractTokensFromTranscript(transcriptPath);
    if (typeof tokens === "number" && Number.isFinite(tokens) && tokens > 0) {
      reportOnce(
        "ctx",
        RUN_ID || cwd,
        String(Math.floor(tokens / 1000)),
        "/api/runs/context",
        { cwd, tokens }
      );
    }
  }

  // 3. Dispatch by event type
  if (event === "SessionStart") {
    const postUrl = hookUrl("SessionStart");
    try {
      await fetch(postUrl, {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: rawBody || "{}",
        signal: AbortSignal.timeout(3000),
      });
    } catch {
      // best-effort
    }

    // Read injected system prompt if present in workspace .agents/system_prompt.txt
    const promptFile = join(cwd, ".agents", "system_prompt.txt");
    if (existsSync(promptFile)) {
      try {
        const promptText = readFileSync(promptFile, "utf8").trim();
        if (promptText) {
          process.stdout.write(
            JSON.stringify({
              injectSteps: [
                {
                  systemMessage: {
                    systemMessage: promptText,
                  },
                },
              ],
            })
          );
          return;
        }
      } catch {
        // ignore
      }
    }
    process.stdout.write("{}");
    return;
  }

  if (event === "PreInvocation") {
    const postUrl = hookUrl("UserPromptSubmit");
    try {
      await fetch(postUrl, {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: rawBody || "{}",
        signal: AbortSignal.timeout(3000),
      });
    } catch {
      // best-effort
    }
    process.stdout.write("{}");
    return;
  }

  if (event === "PreToolUse") {
    const postUrl = hookUrl("PreToolUse");
    let denied = false;
    let denyReason = "";
    const mcp = /mcp/i.test(String(input.toolCall?.name ?? "")) ? mcpToolShape(input.toolCall) : null;
    try {
      const res = await fetch(postUrl, {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: mcp ? JSON.stringify({ ...input, ...mcp }) : rawBody || "{}",
        signal: AbortSignal.timeout(5000),
      });
      if (res.ok) {
        const data = await res.json().catch(() => ({}));
        const verdict = data.hookSpecificOutput;
        if (verdict?.permissionDecision === "deny") {
          denied = true;
          denyReason = verdict.permissionDecisionReason || "Operation blocked by policy.";
        }
      } else {
        const mod = await prActions();
        const cmd = String(input.toolCall?.args?.CommandLine || "");
        const action = mod ? mod.prBashAction(cmd) : null;
        if (action && mod) {
          denied = true;
          denyReason = mod.prHostDownDenyReason(action);
        }
      }
    } catch {
      const mod = await prActions();
      const cmd = String(input.toolCall?.args?.CommandLine || "");
      const action = mod ? mod.prBashAction(cmd) : null;
      if (action && mod) {
        denied = true;
        denyReason = mod.prHostDownDenyReason(action);
      }
    }

    if (denied) {
      process.stdout.write(
        JSON.stringify({
          decision: "deny",
          reason: denyReason,
        })
      );
    } else {
      process.stdout.write(JSON.stringify({ decision: "allow" }));
    }
    return;
  }

  if (event === "PostToolUse") {
    let payloadToSend = rawBody || "{}";
    if (
      (toolArg === "run_command" || input.toolCall?.name === "run_command") &&
      transcriptPath
    ) {
      const lastOutput = extractLastCommandOutput(transcriptPath);
      if (lastOutput) {
        try {
          const mod = {
            ...input,
            tool_response: { content: lastOutput, stdout: lastOutput },
          };
          payloadToSend = JSON.stringify(mod);
        } catch {
          // ignore
        }
      }
    }

    const postUrl = hookUrl("PostToolUse");
    try {
      await fetch(postUrl, {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: payloadToSend,
        signal: AbortSignal.timeout(4000),
      });
    } catch {
      // best-effort
    }
    process.stdout.write("{}");
    return;
  }

  if (event === "Stop") {
    // A turn that died on an error is Claude's StopFailure, which fires INSTEAD
    // of Stop (the route's retry nudge for a cascade session hangs off it).
    const failed = input.terminationReason === "ERROR";
    try {
      await fetch(hookUrl(failed ? "StopFailure" : "Stop"), {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: failed
          ? JSON.stringify({ ...input, error: stopFailureClass(input.error), error_details: input.error || "" })
          : rawBody || "{}",
        signal: AbortSignal.timeout(5000),
      });
    } catch {
      // best-effort
    }
    process.stdout.write("{}");
    return;
  }

  process.stdout.write("{}");
}

main().catch(() => {
  if (event === "PreToolUse") {
    process.stdout.write(JSON.stringify({ decision: "allow" }));
  } else {
    process.stdout.write("{}");
  }
});
