/**
 * StackBoard's bridge into an OpenCode (opencode.ai) session, loaded through the
 * session's own config ($OPENCODE_CONFIG, internal/harness/opencode). OpenCode has
 * no hook config file — a plugin is how it reports — so this maps its events onto
 * the Claude-shaped hook POSTs the host already consumes
 * (`/api/agent-hooks/<ClaudeEvent>?run=<id>`), and is the outbound guard's gate on
 * tool calls. It is pi-extension.mjs's twin; keep the two in step.
 *
 *   plugin load                       → SessionStart (startup, or resume with its id)
 *   chat.message                      → UserPromptSubmit; in another top-level session first
 *                                       SessionStart (resume: /sessions, /fork) — opencode reports no switch
 *   chat.message / idle of a child    → SubagentStart / SubagentStop (the task tool's sessions)
 *   tool.execute.before bash / mcp    → PreToolUse (awaited; a deny THROWS, failing the call)
 *   tool.execute.after bash / mcp     → PostToolUse (stdout + exit code: PR urls; an MCP write's documents)
 *   the question tool                 → AskUserQuestion's PreToolUse / PostToolUse
 *   permission.asked                  → Notification (permission_prompt)
 *   session.idle (after a busy)       → Stop, or StopFailure when the turn ended on an error
 *   experimental.session.compacting   → PreCompact,  session.compacted → PostCompact
 *   message.updated (assistant)       → /api/runs/model, /api/runs/context (on change)
 *
 * Only the TOP-LEVEL session reports its lifecycle: a subagent (the task tool) is
 * a child session whose idle is not the run's. Every tool call is still gated, a
 * child's under the parent's session id with its own as `agent_id`, as Claude's.
 * opencode's /new (/clear) creates its session only with the next prompt, so the
 * clear is the PTY's to see typed (pty renameAfterClear); here it is just the new
 * session, named after the task. An aborted turn (Escape) sends Stop marked
 * `aborted: true`, as pi's does; a turn with no prompt (/compact, a `!` command) none.
 *
 * A session has no transcript FILE (opencode keeps them in SQLite), so its id is
 * sent as `transcript_path`: the judge reads it back by id.
 *
 * GUARD-ONLY mode (`guardOnly`) is a session that is not a task run — a
 * Terminal-page chat, an aux pane: only the bash PreToolUse, to
 * `/api/agent-hooks/PreToolUse?guard=1`, plus each of `activityEvents` to
 * `/api/aux-hooks/<Event>?<activityScope>`; MCP calls are gated there too (the Jira
 * deny). No model/context reports.
 *
 * Config: `$STACKBOARD_OPENCODE_CONFIG`. The module exports ONE function: opencode
 * runs every export as a plugin. Every request is best-effort with a
 * timeout: nothing here may crash opencode or hold up its startup. Plain ESM with
 * node: builtins only — opencode loads it from this tree, outside any bundle.
 */
import { execFile } from "node:child_process";
import { readFileSync } from "node:fs";

const noop = () => {};

function loadConfig(env) {
  let cfg = {};
  try {
    if (env.STACKBOARD_OPENCODE_CONFIG) cfg = JSON.parse(readFileSync(env.STACKBOARD_OPENCODE_CONFIG, "utf8"));
  } catch {
    // unreadable: run on the env alone
  }
  return {
    // A guard-only session is not a run, whatever its env inherited.
    runId: cfg.guardOnly === true ? "" : String(cfg.runId ?? env.STACKBOARD_RUN_ID ?? ""),
    resume: typeof cfg.resume === "string" ? cfg.resume : "",
    hookBaseUrl: String(cfg.hookBaseUrl || env.HOOK_BASE_URL || "http://localhost:8442").replace(/\/+$/, ""),
    mcpServers: Array.isArray(cfg.mcpServers) ? cfg.mcpServers : [],
    disabled: new Set(Array.isArray(cfg.disabledHooks) ? cfg.disabledHooks : []),
    guardOnly: cfg.guardOnly === true,
    activityScope: typeof cfg.activityScope === "string" ? cfg.activityScope : "",
    activityEvents: new Set(Array.isArray(cfg.activityEvents) ? cfg.activityEvents : []),
    stackboardBin: typeof cfg.stackboardBin === "string" ? cfg.stackboardBin : "",
    title: typeof cfg.title === "string" ? cfg.title : "",
  };
}

/** opencode names an MCP tool `<server>_<tool>`, anything outside [A-Za-z0-9_-]
 *  turned to `_`; read back as Claude's `mcp__<server>__<tool>` against the
 *  servers StackBoard handed the session (longest id first). null for any other tool. */
function mcpName(tool, ids) {
  for (const id of [...ids].sort((a, b) => b.length - a.length)) {
    const prefix = `${id.replace(/[^A-Za-z0-9_-]/g, "_")}_`;
    if (tool.startsWith(prefix)) return `mcp__${id}__${tool.slice(prefix.length)}`;
  }
  return null;
}

/** A provider error as the StopFailure class the host acts on (pi-extension.mjs's). */
function errorClass(msg) {
  if (/\b40[13]\b|unauthori[sz]ed|forbidden|invalid.{0,20}(api.?key|token)|authenticat/i.test(msg)) return "authentication_failed";
  if (/billing|insufficient|quota|credit balance/i.test(msg)) return "billing_error";
  if (/\b429\b|rate.?limit|overloaded/i.test(msg)) return "rate_limit";
  return "unknown";
}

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

const textOf = (parts) =>
  (parts ?? [])
    .filter((p) => p?.type === "text" && !p.synthetic && !p.ignored && typeof p.text === "string")
    .map((p) => p.text)
    .join("\n");

export const StackBoard = async ({ directory, client }) => {
  const cfg = loadConfig(process.env);
  if (!cfg.runId && !cfg.guardOnly) return {};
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

  // The top-level session: the resumed one, else the first opencode creates; then whichever top-level
  // session the user prompts (/new, /sessions, /fork). A child (a subagent's) never is.
  let current = cfg.resume;
  const loadedAt = Date.now();
  const known = new Map(); // id → opencode's Session info: session.created's, or read back
  const children = new Set();
  const base = (sessionID) => {
    const id = sessionID ?? current;
    // A subagent's call is the session's, as Claude's are: its own id would become the resume key.
    return children.has(id)
      ? { session_id: current, transcript_path: current, cwd: directory, agent_id: id }
      : { session_id: id, transcript_path: id, cwd: directory };
  };

  /** A session's info; one this process did not create (/sessions' older ones) is read back. */
  async function infoOf(id) {
    if (!known.has(id) && typeof client?.session?.get === "function") {
      for (const args of [{ path: { id } }, { sessionID: id }]) {
        const res = await client.session.get(args).catch(() => null);
        if (res?.data?.id === id) {
          known.set(id, res.data);
          break;
        }
      }
    }
    return known.get(id) ?? null;
  }

  // Every MCP server the session has — StackBoard's and the user's own opencode config's (a Jira server
  // there meets the guard too): opencode's merged config, read once.
  let mcpIdsP = null;
  const mcpIds = () =>
    (mcpIdsP ??= (async () => {
      let ids = [];
      try {
        const res = await Promise.race([client.config.get(), new Promise((r) => setTimeout(r, 2000))]);
        ids = Object.keys(res?.data?.mcp ?? {});
      } catch {
        // no config read: StackBoard's own servers only
      }
      return [...new Set([...cfg.mcpServers, ...ids])];
    })());

  /** Names a new top-level session after the task: opencode has no /rename, and titles
   *  only a default-named session itself. The SDK's v2 call shape first, then v1's. */
  async function nameSession(id) {
    if (!cfg.title || typeof client?.session?.update !== "function") return;
    for (const args of [{ sessionID: id, title: cfg.title }, { path: { id }, body: { title: cfg.title } }]) {
      const res = await client.session.update(args).catch(() => ({ error: true }));
      if (!res?.error) return;
    }
  }

  let lastModel = "";
  function reportModel(model) {
    if (cfg.guardOnly || !model || model === lastModel) return;
    lastModel = model;
    void send(`/api/runs/model?run=${encodeURIComponent(cfg.runId)}`, { cwd: directory, modelId: model, modelName: model }, 1500).catch(noop);
  }
  let lastCtxK = -1;
  function reportContext(tokens) {
    if (cfg.guardOnly || !(tokens > 0)) return;
    const k = Math.floor(tokens / 1000); // the statusline's 1k debounce
    if (k === lastCtxK) return;
    lastCtxK = k;
    void send(`/api/runs/context?run=${encodeURIComponent(cfg.runId)}`, { cwd: directory, tokens }, 1500).catch(noop);
  }

  if (on("session-start-report")) report("SessionStart", { ...base(cfg.resume), source: cfg.resume ? "resume" : "startup" });

  // The turn's error, read when the session goes idle: opencode sends it first.
  const errors = new Map();
  let busy = false;
  // A /compact or a `!` shell command runs the session loop (busy → idle) with no prompt: Claude sends no Stop for one.
  let prompted = false;

  /** Makes id the session reported. "resume": another conversation (/sessions, /fork), Claude's
   *  SessionStart resume. "": a new one — the first, or /new's (whose clear the PTY saw typed). */
  function adopt(id, source) {
    current = id;
    busy = false;
    lastCtxK = -1;
    if (!source) void nameSession(id).catch(noop);
    else if (on("session-start-report")) report("SessionStart", { ...base(id), source });
  }
  const fork = (info) => /\(fork #\d+\)$/.test(info.title ?? "");
  const subagent = (id) => ({ ...base(id), agent_type: known.get(id)?.agent || "task", agent_transcript_path: id });
  // opencode's question tool says `multiple`; Claude's AskUserQuestion (what the board decodes) `multiSelect`.
  const askInput = (args) => ({
    ...args,
    questions: Array.isArray(args?.questions) ? args.questions.map((q) => ({ ...q, multiSelect: q?.multiple === true })) : args?.questions,
  });

  return {
    // A nested `opencode` run from the shell must not load this run's config.
    "shell.env": async (_input, output) => {
      output.env.OPENCODE_CONFIG = "";
    },

    "chat.message": async (input, output) => {
      const id = input.sessionID;
      if (id !== current) {
        // A fresh start's first prompt may beat its session.created: it is the session either way.
        const info = current === "" ? { id } : await infoOf(id);
        if (!info) return;
        if (info.parentID) {
          children.add(id);
          if (on("subagent-start")) report("SubagentStart", subagent(id));
          return;
        }
        adopt(id, current === "" || (info.time?.created >= loadedAt && !fork(info)) ? "" : "resume");
      }
      prompted = true;
      if (!on("user-prompt")) return;
      report("UserPromptSubmit", { ...base(input.sessionID), prompt: textOf(output.parts) });
    },

    "tool.execute.before": async (input, output) => {
      const bash = input.tool === "bash";
      const ask = input.tool === "question";
      const mcp = !bash && !ask ? mcpName(input.tool, await mcpIds()) : null;
      if (bash ? !on("pretool-bash") : ask ? cfg.guardOnly || !on("pretool-ask") : !mcp) return;
      const command = bash ? String(output.args?.command ?? "") : "";
      const body = {
        ...base(input.sessionID),
        tool_name: bash ? "Bash" : ask ? "AskUserQuestion" : mcp,
        tool_input: bash ? { command } : ask ? askInput(output.args) : output.args,
      };
      let reason = "";
      try {
        const r = await hook("PreToolUse", body, 5000);
        if (r.ok) {
          const verdict = r.data?.hookSpecificOutput;
          if (verdict?.permissionDecision === "deny") reason = verdict.permissionDecisionReason || "Blocked by StackBoard.";
          else if (r.data?.decision === "block") reason = r.data.reason || "Blocked by StackBoard.";
        } else if (bash) {
          reason = await prDenyReason(cfg.stackboardBin, command);
        }
      } catch {
        // No verdict (the host is down). Fail OPEN, except a PR write: that must go
        // through the `pr` MCP tool, which is what attaches it to the task.
        if (bash) reason = await prDenyReason(cfg.stackboardBin, command);
      }
      if (reason) throw new Error(reason);
    },

    "tool.execute.after": async (input, output) => {
      if (input.tool === "question") {
        if (!cfg.guardOnly && on("posttool-ask")) report("PostToolUse", { ...base(input.sessionID), tool_name: "AskUserQuestion", tool_input: askInput(input.args), tool_response: output?.output ?? "" });
        return;
      }
      const mcp = input.tool !== "bash" ? mcpName(input.tool, await mcpIds()) : null;
      // An MCP call's result: the documents a task changed are recorded off it (Claude's mcp__.* PostToolUse).
      if (mcp) {
        report("PostToolUse", { ...base(input.sessionID), tool_name: mcp, tool_input: input.args, tool_response: { content: String(output?.output ?? "") } });
        return;
      }
      if (input.tool !== "bash" || !on("posttool-bash")) return;
      const meta = output?.metadata ?? {};
      report("PostToolUse", {
        ...base(input.sessionID),
        tool_name: "Bash",
        tool_input: { command: String(input.args?.command ?? "") },
        tool_response: {
          // metadata.output is the untruncated text (output may be cut).
          stdout: typeof meta.output === "string" ? meta.output : String(output?.output ?? ""),
          stderr: "",
          exit_code: typeof meta.exit === "number" ? meta.exit : 0,
        },
      });
    },

    "experimental.session.compacting": async (input) => {
      if (input.sessionID === current && on("pre-compact")) report("PreCompact", { ...base(input.sessionID), trigger: "auto", custom_instructions: "" });
    },

    event: async ({ event }) => {
      const p = event.properties ?? {};
      switch (event.type) {
        case "session.created": {
          const info = p.info ?? {};
          if (!info.id) return;
          known.set(info.id, info);
          // A fresh start's first session (its startup went at load); any later one waits for its first prompt.
          if (!info.parentID && current === "") adopt(info.id, "");
          return;
        }
        case "message.updated": {
          const info = p.info ?? {};
          if (info.role !== "assistant" || info.sessionID !== current) return;
          if (info.modelID) reportModel(info.modelID);
          const t = info.tokens;
          // A compaction's summary message counts the old history it summarized, not what is left.
          if (t && info.time?.completed && !info.summary) reportContext((t.input ?? 0) + (t.cache?.read ?? 0) + (t.cache?.write ?? 0));
          return;
        }
        case "permission.asked": // a subagent's ask holds up the turn too
          if (on("permission-prompt")) report("Notification", { ...base(current), notification_type: "permission_prompt", message: `OpenCode needs your permission: ${p.permission ?? "a tool call"}` });
          return;
        case "session.error":
          if (p.sessionID && p.error) errors.set(p.sessionID, p.error);
          return;
        case "session.status":
          if (p.sessionID === current && p.status?.type === "busy" && !busy) {
            busy = true;
            errors.delete(current); // an abort's error can arrive again after its idle
          }
          return;
        case "session.idle": {
          if (children.has(p.sessionID)) {
            if (on("subagent-stop")) report("SubagentStop", subagent(p.sessionID));
            return;
          }
          // One Stop per turn: an aborted turn goes idle twice.
          if (p.sessionID !== current || !busy) return;
          busy = false;
          const hadPrompt = prompted;
          prompted = false;
          if (!hadPrompt) return;
          const err = errors.get(p.sessionID);
          errors.delete(p.sessionID);
          const aborted = err?.name === "MessageAbortedError";
          // Guard mode has no StopFailure: an aux pane only needs to read "idle".
          if (err && !aborted && !cfg.guardOnly) {
            if (!on("stop-failure")) return;
            const msg = String(err.data?.message || err.name || "error");
            report("StopFailure", { ...base(p.sessionID), error: errorClass(msg), error_details: msg });
            return;
          }
          if (!on("stop-report")) return;
          report("Stop", { ...base(p.sessionID), ...(aborted ? { aborted: true } : {}) });
          return;
        }
        case "session.compacted":
          if (p.sessionID === current) lastCtxK = -1; // the host reset it: the next turn reports afresh
          if (p.sessionID === current && on("post-compact")) report("PostCompact", { ...base(p.sessionID), trigger: "auto", compact_summary: "" });
          return;
      }
    },
  };
};
