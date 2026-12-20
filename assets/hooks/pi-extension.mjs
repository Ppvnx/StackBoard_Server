/**
 * StackBoard's bridge into a pi (pi.dev) session, loaded with `-e` (lib/pi.ts
 * `piLaunchArgs`). Pi has no hook config file — an extension is how it reports —
 * so this maps pi's events onto the Claude-shaped hook POSTs the host already
 * consumes (`/api/agent-hooks/<ClaudeEvent>?run=<id>`, see that route), registers
 * the task's MCP servers, and is the outbound guard's gate on tool calls.
 *
 *   session_start            → SessionStart  (source: startup | resume | clear)
 *   input (typed, not ext.)  → UserPromptSubmit
 *   tool_call  bash / mcp__* → PreToolUse    (awaited; a deny BLOCKS the call)
 *   tool_result bash         → PostToolUse   (stdout + exit code: PR urls)
 *   (pi's powershell tool, its shell on Windows, is bash to the host)
 *   agent_settled            → Stop, or StopFailure when the run ended on an error
 *   session_before_compact   → PreCompact,  session_compact → PostCompact
 *   session_shutdown         → SessionEnd
 *   model_select / turn_end  → /api/runs/model, /api/runs/context (on change)
 *
 * `agent_settled`, never `agent_end`: agent_end fires before a retry, a
 * compaction retry or a queued follow-up, so it would announce an idle agent
 * that is about to keep going. An aborted run (Escape) still sends Stop, marked
 * `aborted: true`: the host only reads a run as idle on Stop/StopFailure, and
 * with nothing sent it reads "working" until the heartbeat lapses — which PTY
 * repaints keep extending. (Claude sends nothing on an interrupt.)
 *
 * GUARD-ONLY mode (`guardOnly`, lib/pi.ts `writePiGuardConfig`) is for a session
 * that is not a task run — a Terminal-page chat, an aux pane — and mirrors
 * hooks/{chat,aux}-settings.json: only the bash PreToolUse, to
 * `/api/agent-hooks/PreToolUse?guard=1` (blocking, failing closed the same way),
 * plus each of `activityEvents` to `/api/aux-hooks/<Event>?<activityScope>`.
 * No mcp__ gate, no model/context reports, no other event.
 *
 * Config: `$STACKBOARD_PI_CONFIG` (lib/pi.ts `writePiRunConfig`), falling back to
 * `$STACKBOARD_RUN_ID` / `$HOOK_BASE_URL`. Every request is best-effort with a
 * timeout: nothing here may crash pi or hold up its startup. Plain ESM with
 * node: builtins only — pi loads it from this tree, outside any bundle.
 */
import { execFile } from "node:child_process";
import { existsSync, readFileSync } from "node:fs";
import { homedir, userInfo } from "node:os";

const noop = () => {};

/** pi's session_start reason → Claude's SessionStart `source`. `new` is pi's
 *  /new — what Claude calls /clear. `reload` (/reload) is the same session with
 *  the extension re-loaded, so it reports nothing. A `startup` that reopened an
 *  existing conversation (`--session-id` of one on disk) is a resume. */
const SOURCE = { startup: "startup", resume: "resume", fork: "resume", new: "clear" };

function loadConfig(env) {
  let cfg = {};
  try {
    if (env.STACKBOARD_PI_CONFIG) cfg = JSON.parse(readFileSync(env.STACKBOARD_PI_CONFIG, "utf8"));
  } catch {
    // unreadable: run on the env alone (no MCP servers)
  }
  return {
    // A guard-only session is not a run, whatever its env inherited.
    runId: cfg.guardOnly === true ? "" : String(cfg.runId ?? env.STACKBOARD_RUN_ID ?? ""),
    hookBaseUrl: String(cfg.hookBaseUrl || env.HOOK_BASE_URL || "http://localhost:8442").replace(/\/+$/, ""),
    mcpServers: Array.isArray(cfg.mcpServers) ? cfg.mcpServers : [],
    addDirs: Array.isArray(cfg.addDirs) ? cfg.addDirs : [],
    disabled: new Set(Array.isArray(cfg.disabledHooks) ? cfg.disabledHooks : []),
    guardOnly: cfg.guardOnly === true,
    activityScope: typeof cfg.activityScope === "string" ? cfg.activityScope : "",
    activityEvents: new Set(Array.isArray(cfg.activityEvents) ? cfg.activityEvents : []),
    stackboardBin: typeof cfg.stackboardBin === "string" ? cfg.stackboardBin : "",
    title: typeof cfg.title === "string" ? cfg.title : "",
  };
}

/** A StackBoard ResolvedMcpServer as a pi `mcpServers` entry. `direct` so every
 *  tool is declared to the model like Claude's (pi's default, `codemode`, would
 *  hide the board's mark_* tools behind a script). Pi names the tools
 *  `mcp__<server>__<tool>`, as Claude does, so the route's doc-write gate matches. */
function mcpConfig(s, cfg) {
  if (s.transport === "http") {
    return {
      url: s.url,
      ...(s.headers ? { headers: s.headers } : {}),
      // StackBoard's { clientId, callbackPort } are pi's field names verbatim.
      ...(s.oauth ? { oauth: s.oauth } : {}),
      exposure: "direct",
    };
  }
  return {
    command: s.command,
    args: s.args ?? [],
    // Pinned like codex/agy do: mark_* must route by THIS run, not by cwd.
    env: { ...s.env, ...(s.id === "stackboard" && cfg.runId ? { STACKBOARD_RUN_ID: cfg.runId, HOOK_BASE_URL: cfg.hookBaseUrl } : {}) },
    exposure: "direct",
  };
}

const textOf = (content) =>
  typeof content === "string"
    ? content
    : Array.isArray(content)
      ? content.filter((b) => b?.type === "text" && typeof b.text === "string").map((b) => b.text).join("\n")
      : "";

/** A provider error as the StopFailure class the host acts on (lib/orchestrator_dispatch
 *  escalates the first two at once instead of nudging a retry that cannot work). */
function errorClass(msg) {
  if (/\b40[13]\b|unauthori[sz]ed|forbidden|invalid.{0,20}(api.?key|token)|authenticat/i.test(msg)) return "authentication_failed";
  if (/billing|insufficient|quota|credit balance/i.test(msg)) return "billing_error";
  if (/\b429\b|rate.?limit|overloaded/i.test(msg)) return "rate_limit";
  return "unknown";
}

const A = { reset: "\x1b[0m", cyan: "\x1b[96m", dimItalic: "\x1b[2;3m", dimGray: "\x1b[2;37m", blue: "\x1b[94m", dimBlue: "\x1b[2;34m", green: "\x1b[92m", yellow: "\x1b[93m", red: "\x1b[91m" };
const fmtTokens = (n) => (n >= 1e6 ? `${Math.floor(n / 1e6)}M` : n >= 1000 ? `${Math.floor(n / 1000)}K` : `${n}`);

/** Cut a line with ANSI colour to `width` visible columns, `…` marking the cut.
 *  ponytail: one column per code point — wide (CJK/emoji) path names overrun. */
function fit(line, width) {
  const parts = line.match(/\x1b\[[0-9;?]*[A-Za-z]|[\s\S]/gu) ?? [];
  const visible = parts.filter((t) => t[0] !== "\x1b").length;
  if (visible <= width) return line;
  let out = "";
  let n = 0;
  for (const t of parts) {
    if (t[0] === "\x1b") out += t;
    else if (n < width - 1) (out += t), n++;
  }
  return `${out}…${A.reset}`;
}

/** `~` for $HOME, the leading `~` dimmer — the statusline's tilde_collapse. */
function tilde(p, home) {
  if (p === home || p.startsWith(`${home}/`)) return `${A.dimBlue}~${A.reset}${A.blue}${p.slice(home.length)}${A.reset}`;
  return `${A.blue}${p}${A.reset}`;
}

/**
 * Claude's statusline (hooks/statusline-command.sh) as pi's footer — keep them in step:
 *   [T] <launcher> | <Model>@<thinking>@<window> | ████░░░░ 26%
 *   <user>@~/{dev/StackBoard|dev/AIOnboarding}
 */
export function statusLines(s, width) {
  const SEP = `${A.dimGray} | ${A.reset}`;
  const extras = [s.effort, s.window ? fmtTokens(s.window) : ""].filter(Boolean);
  let line1 = s.tracing ? `${A.green}[T]${A.reset} ` : "";
  if (s.launcher) line1 += `${A.dimItalic}${s.launcher}${A.reset}${SEP}`;
  line1 += `${A.cyan}${s.model}${A.reset}${extras.map((e) => `${A.dimItalic}@${e}${A.reset}`).join("")}`;
  if (typeof s.percent === "number") {
    const pct = `${Math.round(s.percent)}`;
    const color = s.percent >= 90 ? A.red : s.percent >= 70 ? A.yellow : A.green;
    const base = (s.tracing ? 4 : 0) + (s.launcher ? s.launcher.length + 3 : 0) + s.model.length + extras.reduce((n, e) => n + e.length + 1, 0);
    const barMax = Math.min(width - base - 5 - pct.length, Math.floor((width * 15) / 100), 20);
    if (barMax >= 2) {
      const filled = Math.min(barMax, Math.round((s.percent * barMax) / 100));
      line1 += `${SEP}${color}${"█".repeat(filled)}${A.reset}${A.dimGray}${"░".repeat(barMax - filled)}${A.reset} ${color}${pct}%${A.reset}`;
    } else if (width - base - 4 - pct.length >= 0) {
      line1 += `${SEP}${color}${pct}%${A.reset}`;
    }
  }
  // cwd + the task's other repos: one shared parent as `parent/{a|b}`, else side by side.
  const paths = [s.cwd, ...(s.addDirs ?? [])].filter(Boolean);
  let where = paths.length === 1 ? tilde(paths[0], s.home) : "";
  if (paths.length > 1) {
    let common = paths[0];
    while (common && common !== "/" && !paths.every((p) => p.startsWith(`${common}/`))) common = common.slice(0, common.lastIndexOf("/"));
    where =
      common && common !== "/"
        ? `${tilde(common, s.home)}${A.dimGray}/{${A.reset}${paths.map((p) => `${A.blue}${p.slice(common.length + 1)}${A.reset}`).join(`${A.dimGray}|${A.reset}`)}${A.dimGray}}${A.reset}`
        : paths.map((p) => tilde(p, s.home)).join(`${A.dimGray}  ${A.reset}`);
  }
  const line2 = `${A.green}${s.user}${A.reset}${where ? `${A.dimGray}@${A.reset}${where}` : ""}`;
  return [line1, line2, ...(s.statuses ?? []).map((t) => `${A.dimGray}${t}${A.reset}`)].map((l) => fit(l, width));
}

const SHELLS = new Set(["bash", "powershell"]);

/** The host-down deny for a bash command that writes a pull request, "" for any
 *  other: `stackboard hook pr-deny` classifies it (the host's own PR table). */
function prDenyReason(bin, command) {
  if (!bin) return Promise.resolve("");
  return new Promise((resolve) => {
    const child = execFile(bin, ["hook", "pr-deny"], { timeout: 5000 }, (err, stdout) => resolve(err ? "" : String(stdout).trim()));
    child.stdin?.on("error", noop);
    child.stdin?.end(command);
  });
}

export default function stackboard(pi) {
  const cfg = loadConfig(process.env);
  const on = (hookId) => !cfg.disabled.has(hookId);

  async function send(path, body, ms) {
    const res = await fetch(`${cfg.hookBaseUrl}${path}`, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify(body),
      signal: AbortSignal.timeout(ms),
    });
    return { ok: res.ok, data: res.ok ? await res.json().catch(() => ({})) : null };
  }

  // Hook POSTs go out ONE AT A TIME, in event order: the route reads Stop as
  // "idle" and anything else as "working", so a UserPromptSubmit overtaken by
  // its own (fast) turn's Stop would leave the run reading "working".
  let chain = Promise.resolve();
  /** Where `event` goes, or null when this mode does not send it. */
  const route = (event) =>
    !cfg.guardOnly
      ? `/api/agent-hooks/${event}?run=${encodeURIComponent(cfg.runId)}`
      : event === "PreToolUse"
        ? "/api/agent-hooks/PreToolUse?guard=1"
        : cfg.activityScope && cfg.activityEvents.has(event)
          ? `/api/aux-hooks/${event}?${cfg.activityScope}`
          : null;
  function hook(event, body, ms = 4000) {
    const path = route(event);
    if (!path) return Promise.resolve({ ok: true, data: null });
    const p = chain.then(() => send(path, body, ms));
    chain = p.catch(noop);
    return p;
  }
  const report = (event, body) => void hook(event, body).catch(noop);

  const base = (ctx) => ({
    session_id: ctx.sessionManager?.getSessionId?.() ?? "",
    transcript_path: ctx.sessionManager?.getSessionFile?.() ?? "",
    cwd: ctx.cwd,
  });

  let lastModel = "";
  function reportModel(ctx, model) {
    if (cfg.guardOnly || !model?.id || model.id === lastModel) return;
    lastModel = model.id;
    void send(`/api/runs/model?run=${encodeURIComponent(cfg.runId)}`, { cwd: ctx.cwd, modelId: model.id, modelName: model.name ?? model.id }, 1500).catch(noop);
  }
  let lastCtxK = -1;
  function reportContext(ctx) {
    if (cfg.guardOnly) return;
    let tokens;
    try {
      tokens = ctx.getContextUsage?.()?.tokens;
    } catch {
      return;
    }
    if (typeof tokens !== "number" || !(tokens > 0)) return;
    const k = Math.floor(tokens / 1000); // the statusline's 1k debounce
    if (k === lastCtxK) return;
    lastCtxK = k;
    void send(`/api/runs/context?run=${encodeURIComponent(cfg.runId)}`, { cwd: ctx.cwd, tokens }, 1500).catch(noop);
  }

  // MCP: registered during load, so pi connects them at session_start beside
  // its own mcp.json servers. A rejected one must not cost the others.
  const rejected = [];
  for (const s of cfg.mcpServers) {
    try {
      pi.registerMcpServer(s.id, mcpConfig(s, cfg));
    } catch (e) {
      rejected.push(`${s.id}: ${e?.message ?? e}`);
    }
  }

  pi.on("session_start", (ev, ctx) => {
    if (rejected.length && ctx.hasUI) ctx.ui.notify(`StackBoard: MCP server rejected — ${rejected.join("; ")}`, "warning");
    // /new (or /clear) starts an unnamed session: give it the task's name, as --name gave the first.
    if (ev.reason === "new" && cfg.title) pi.setSessionName(cfg.title);
    // Re-set on every start: /new hands the footer a fresh ctx.
    if (ctx.hasUI)
      ctx.ui.setFooter((_tui, _theme, footerData) => ({
        invalidate() {},
        render(width) {
          let usage;
          try {
            usage = ctx.getContextUsage?.();
          } catch {
            // no usage yet
          }
          const effort = pi.getThinkingLevel?.();
          return statusLines(
            {
              tracing: !!process.env.STACKBOARD_TRACING,
              launcher: process.env.STACKBOARD_LAUNCHER_NAME ?? "",
              model: ctx.model?.name || ctx.model?.id || "no model",
              effort: effort && effort !== "off" ? effort : "",
              window: usage?.contextWindow ?? ctx.model?.contextWindow ?? 0,
              percent: usage?.percent ?? null,
              cwd: ctx.cwd,
              addDirs: cfg.addDirs,
              user: process.env.USER || userInfo().username,
              home: homedir(),
              statuses: [...(footerData.getExtensionStatuses?.().values() ?? [])],
            },
            width
          );
        },
      }));
    reportModel(ctx, ctx.model);
    reportContext(ctx);
    // pi writes the file only once a conversation exists, so on disk at
    // startup means `--session-id` reopened one.
    const file = ctx.sessionManager?.getSessionFile?.();
    const source = ev.reason === "startup" && file && existsSync(file) ? "resume" : SOURCE[ev.reason];
    if (source && on("session-start-report")) report("SessionStart", { ...base(ctx), source });
  });

  pi.on("input", (ev, ctx) => {
    if (ev.source !== "extension" && on("user-prompt")) report("UserPromptSubmit", { ...base(ctx), prompt: ev.text ?? "" });
  });

  pi.on("tool_call", async (ev, ctx) => {
    const bash = SHELLS.has(ev.toolName);
    // A guard-only chat sends its MCP calls too (to ?guard=1): the Jira MCP deny is chat-settings' as well.
    if (bash ? !on("pretool-bash") : !String(ev.toolName).startsWith("mcp__")) return;
    const command = bash ? String(ev.input?.command ?? "") : "";
    const body = { ...base(ctx), tool_name: bash ? "Bash" : ev.toolName, tool_input: bash ? { command } : ev.input };
    try {
      const r = await hook("PreToolUse", body, 5000);
      if (r.ok) {
        const verdict = r.data?.hookSpecificOutput;
        if (verdict?.permissionDecision === "deny") return { block: true, reason: verdict.permissionDecisionReason || "Blocked by StackBoard." };
        return;
      }
    } catch {
      // unreachable — fall through
    }
    // No verdict. Fail OPEN, except a PR write: that must go through the `pr`
    // MCP tool, which is what attaches it to the task (`stackboard hook post`).
    if (!bash) return;
    const reason = await prDenyReason(cfg.stackboardBin, command);
    if (reason) return { block: true, reason };
  });

  pi.on("tool_result", (ev, ctx) => {
    // An MCP call's result: the documents a task changed are recorded off it, as Claude's mcp__.* PostToolUse.
    if (String(ev.toolName).startsWith("mcp__")) {
      report("PostToolUse", { ...base(ctx), tool_name: ev.toolName, tool_input: ev.input, tool_response: { content: textOf(ev.content) } });
      return;
    }
    if (!SHELLS.has(ev.toolName) || !on("posttool-bash")) return;
    const sc = ev.structuredContent;
    report("PostToolUse", {
      ...base(ctx),
      tool_name: "Bash",
      tool_input: { command: String(ev.input?.command ?? "") },
      tool_response: {
        // structuredContent.output is the untruncated text (content may be cut).
        stdout: typeof sc?.output === "string" ? sc.output : textOf(ev.content),
        stderr: "",
        exit_code: typeof sc?.exit_code === "number" ? sc.exit_code : ev.isError ? 1 : 0,
      },
    });
  });

  pi.on("turn_end", (_ev, ctx) => reportContext(ctx));
  pi.on("model_select", (ev, ctx) => reportModel(ctx, ev.model));

  // The settled run's final answer: agent_end fires per low-level run (a retry
  // is a new one), so the last one before agent_settled holds it.
  let lastAssistant = null;
  pi.on("agent_end", (ev) => {
    const a = (ev.messages ?? []).findLast((m) => m?.role === "assistant");
    if (a) lastAssistant = a;
  });
  pi.on("agent_settled", (ev, ctx) => {
    const a = lastAssistant;
    lastAssistant = null;
    // Guard mode has no StopFailure: an aux pane only needs to read "idle".
    if (!cfg.guardOnly && !ev.aborted && a?.stopReason === "error") {
      if (!on("stop-failure")) return;
      const msg = String(a.errorMessage || "error");
      report("StopFailure", { ...base(ctx), error: errorClass(msg), error_details: msg });
      return;
    }
    if (!on("stop-report")) return;
    report("Stop", { ...base(ctx), last_assistant_message: textOf(a?.content), ...(ev.aborted ? { aborted: true } : {}) });
  });

  const trigger = (reason) => (reason === "manual" ? "manual" : "auto");
  pi.on("session_before_compact", (ev, ctx) => {
    if (on("pre-compact")) report("PreCompact", { ...base(ctx), trigger: trigger(ev.reason), custom_instructions: ev.customInstructions ?? "" });
  });
  pi.on("session_compact", (ev, ctx) => {
    if (on("post-compact")) report("PostCompact", { ...base(ctx), trigger: trigger(ev.reason), compact_summary: ev.compactionEntry?.summary ?? "" });
  });

  // Claude's names for pi's /new and /name, so the habit works in a pi pane.
  // Same calls the built-ins make; /new's session_start still reports "clear".
  pi.registerCommand("clear", {
    description: "Start a new session (alias of /new)",
    handler: async (_args, ctx) => {
      await ctx.newSession();
    },
  });
  pi.registerCommand("rename", {
    description: "Set the session display name (alias of /name)",
    handler: async (args, ctx) => {
      const name = String(args ?? "").trim();
      if (name) pi.setSessionName(name);
      ctx.ui.notify(name ? `Session name set: ${pi.getSessionName() ?? name}` : `Session name: ${pi.getSessionName() ?? "(none)"}`, "info");
    },
  });

  pi.on("session_shutdown", async (ev, ctx) => {
    // pi's reason verbatim — never "clear": on SessionEnd reason=clear the route
    // appends a Claude custom-title row to the transcript, which is pi's file.
    if (ev.reason !== "reload" && on("session-end")) report("SessionEnd", { ...base(ctx), reason: ev.reason });
    // Flush what is queued before the process goes (print mode exits right after).
    await Promise.race([chain, new Promise((r) => setTimeout(r, 5000).unref?.())]);
  });
}
