#!/usr/bin/env node
/**
 * The Windows form of `hooks/statusline-command.sh` — the same two-to-three line
 * statusline, and the same two best-effort reports to `/api/runs/context` and
 * `/api/runs/model` that let the board show a session's context usage and follow
 * a native `/model` switch.
 *
 * Claude Code spawns this directly (exec form: `command: "node"`, `args: [this]`),
 * so there is no shell — which is the point. The `.sh` needs `jq`, `bc`, `awk`,
 * `perl`, `shasum` and `stty`; a default Windows box has none of them, and Git
 * Bash (when it's even installed) ships neither `jq` nor `bc`. Node has all of it
 * built in, and StackBoard already requires Node of a host.
 *
 * POSIX keeps `hooks/statusline-command.sh` — see `lib/platform/hooks.mjs`. The
 * two are a deliberate pair, not a migration: the shell version stays the macOS
 * behaviour byte-for-byte. Keep them in step when the bar changes.
 *
 * ponytail: the `.sh` backgrounds its two curls (`&`) so the bar never waits on
 * them; here they're fire-and-forget with the same 1s cap, so a re-render that
 * crosses the debounce bucket can wait up to 1s on a dead host. Detach into a
 * child process if that ever shows up as lag.
 */
import { createHash } from "node:crypto";
import { mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { homedir, tmpdir, userInfo } from "node:os";
import { join } from "node:path";

const env = process.env;

function readStdin() {
  if (process.stdin.isTTY) return "";
  try {
    return readFileSync(0, "utf8");
  } catch {
    return "";
  }
}

let input = {};
try {
  input = JSON.parse(readStdin() || "{}");
} catch {
  input = {};
}

const str = (v) => (typeof v === "string" ? v : "");
const modelDisplay = str(input.model?.display_name);
const modelId = str(input.model?.id);

/**
 * Bedrock inference-profile ARNs aren't human-readable, and on resume Claude
 * sometimes populates display_name with the raw (or truncated) ARN baked into the
 * jsonl. Resolve via the StackBoard settings file first — each provider's env
 * pairs each ARN with its friendly name. We scan every provider because at this
 * point we don't know which one spawned this session.
 */
function bedrockName(id) {
  if (!id) return "";
  let providers;
  try {
    const raw = readFileSync(env.STACKBOARD_SETTINGS || join(homedir(), ".stackboard", "settings.json"), "utf8");
    providers = JSON.parse(raw).providers;
  } catch {
    return "";
  }
  for (const provider of Array.isArray(providers) ? providers : []) {
    const e = provider?.env ?? {};
    if (e.ANTHROPIC_DEFAULT_OPUS_MODEL === id) return e.ANTHROPIC_DEFAULT_OPUS_MODEL_NAME || "Opus";
    if (e.ANTHROPIC_DEFAULT_SONNET_MODEL === id) return e.ANTHROPIC_DEFAULT_SONNET_MODEL_NAME || "Sonnet";
    if (e.ANTHROPIC_DEFAULT_HAIKU_MODEL === id) return e.ANTHROPIC_DEFAULT_HAIKU_MODEL_NAME || "Haiku";
  }
  return "";
}

const isAgy = input.product === "antigravity" || Boolean(input.conversation_id);
const lineIndent = isAgy ? "  " : "";
const rawModel = bedrockName(modelId) || modelDisplay || modelId || "unknown";
const model = rawModel.replace(/\s*\((High|Medium|Low)\)$/i, "");
const effort = str(input.effort?.level) || str(input.model?.effort) || str(input.effort);
let perm = str(input.permissions?.defaultMode);
if (isAgy && !perm) {
  perm = "bypassPermissions";
}
let used = typeof input.context_window?.used_percentage === "number" ? input.context_window.used_percentage : null;
const window = typeof input.context_window?.context_window_size === "number" ? input.context_window.context_window_size : null;
if ((used === null || used === 0) && typeof input.context_window?.total_input_tokens === "number" && window && window > 0) {
  used = (input.context_window.total_input_tokens / window) * 100;
}
const cwd = str(input.workspace?.current_dir) || str(input.cwd);

// Terminal width (Claude Code exports COLUMNS for the statusline; agy sends
// terminal_width in stdin JSON). Claude indents every line by 2 and reserves 1
// column for its own ellipsis, so the usable width is (cols − 3).
let cols = Number.parseInt(env.COLUMNS ?? "", 10);
if (!Number.isFinite(cols) || cols <= 0) {
  cols = typeof input.terminal_width === "number" ? input.terminal_width : (process.stdout.columns || 80);
}
cols = Math.max(cols, 20) - 3;

/**
 * Both reports debounce on a per-session state file so they fire once per real
 * change, not once per re-render (the bar redraws far more often than either
 * value moves). Best-effort throughout: a failed read, write or POST is a
 * statusline that still renders.
 */
function reportOnce(bucket, key, signature, path, payload) {
  const dir = join(tmpdir(), `stackboard-${bucket}`);
  const state = join(dir, createHash("sha1").update(key).digest("hex"));
  try {
    if (readFileSync(state, "utf8") === signature) return;
  } catch {
    // no state yet — first report of this session
  }
  try {
    mkdirSync(dir, { recursive: true });
    writeFileSync(state, signature);
  } catch {
    return;
  }
  fetch(`${env.HOOK_BASE_URL}${path}?run=${env.STACKBOARD_RUN_ID ?? ""}`, {
    method: "POST",
    headers: { "content-type": "application/json" },
    body: JSON.stringify(payload),
    signal: AbortSignal.timeout(1000),
  }).catch(() => {});
}

// Context usage (tokens) → the board's "session is filling up" warnings. Tokens =
// used_percentage × context_window_size, both straight from Claude Code, so this
// tracks the TUI's own context bar. Debounced to the nearest 1k tokens.
if (used !== null && window !== null && env.HOOK_BASE_URL && cwd) {
  const tokens = Math.round((used * window) / 100);
  reportOnce("ctx", env.STACKBOARD_RUN_ID || cwd, String(Math.floor(tokens / 1000)), "/api/runs/context", {
    cwd,
    tokens,
  });
}

// A model change (native /model picker) → a fresh session can adopt it as its
// launcher and Stop-and-Switch onto it. The server no-ops unless that applies.
if ((modelId || modelDisplay) && env.HOOK_BASE_URL && env.STACKBOARD_RUN_ID) {
  reportOnce("model", env.STACKBOARD_RUN_ID, `${modelId}|${modelDisplay}`, "/api/runs/model", {
    cwd,
    modelId,
    modelName: modelDisplay,
  });
}

// ── the bar ───────────────────────────────────────────────────────────────

const RESET = "\x1b[0m";
const CYAN = "\x1b[96m"; // model name
const DIM_ITALIC = "\x1b[2;3m"; // effort / window / launcher
const MAGENTA = "\x1b[95m"; // permission mode
const RED = "\x1b[91m"; // bypassPermissions
const DIM_GRAY = "\x1b[2;37m"; // separators, empty bar
const BRIGHT_BLUE = "\x1b[94m"; // cwd path
const DIM_BLUE = "\x1b[2;34m"; // leading ~
const GREEN = "\x1b[92m"; // username

/** Short token count: 1M / 200K / 50K. */
const windowStr = window === null ? "" : window >= 1e6 ? `${Math.floor(window / 1e6)}M` : window >= 1000 ? `${Math.floor(window / 1000)}K` : `${window}`;

const launcher = str(env.STACKBOARD_LAUNCHER_NAME);
let modelExtras = "";
if (effort) modelExtras += `${DIM_ITALIC}@${effort}${RESET}`;
if (windowStr) modelExtras += `${DIM_ITALIC}@${windowStr}${RESET}`;

// Visible width of line 1's fixed part, used to size the context bar so the whole
// line fits in `cols`. Every piece here is ASCII, so length equals column width.
let baseLen = model.length + lineIndent.length;
if (launcher) baseLen += launcher.length + 3;
if (effort) baseLen += effort.length + 1;
if (windowStr) baseLen += windowStr.length + 1;
// "[T] " — this session exports traces: STACKBOARD_TRACING rides in the same
// --settings env as the OTLP config (Claude Code hides OTEL_* from statuslines).
const tracing = Boolean(env.STACKBOARD_TRACING);
if (tracing) baseLen += 4;
// "[R] " — Remote Control: StackBoard passed --remote-control and the session is
// on a claude.ai login. An API key / gateway / Bedrock / Vertex session ignores
// the flag, so it draws no tag.
const remoteControl =
  Boolean(env.STACKBOARD_REMOTE_CONTROL) &&
  !["ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY"].some((k) => env[k]);
if (remoteControl) baseLen += 4;

// `printf "%.0f"`, which is what the .sh rounds with: a tie goes to the EVEN
// integer (72.5 → 72), where Math.round sends it up — the one input on which
// the two bars disagreed (test/platform/hooks.test.mjs compares them).
const roundHalfEven = (x) => {
  const r = Math.round(x);
  return Math.abs(x % 1) === 0.5 && r % 2 !== 0 ? r - 1 : r;
};

let ctxStr = "";
if (used !== null) {
  const pct = String(roundHalfEven(used));
  const barColor = used >= 90 ? RED : used >= 70 ? "\x1b[93m" : GREEN;
  // Reserve " | " (3) + space before pct (1) + pct digits + "%" (1).
  let barMax = cols - baseLen - 5 - pct.length;
  barMax = Math.min(barMax, Math.floor((cols * 15) / 100), 20);
  if (barMax >= 2) {
    const filled = Math.min(Math.max(roundHalfEven((used * barMax) / 100), 0), barMax);
    ctxStr = `${barColor}${"█".repeat(filled)}${RESET}${DIM_GRAY}${"░".repeat(barMax - filled)}${RESET} ${barColor}${pct}%${RESET}`;
  } else if (cols - baseLen - 3 - pct.length - 1 >= 0) {
    // Bar dropped; the percentage alone still fits after the " | " separator.
    ctxStr = `${barColor}${pct}%${RESET}`;
  }
}

const SEP = `${DIM_GRAY} | ${RESET}`;
let line1 = tracing ? `${GREEN}[T]${RESET} ` : "";
if (remoteControl) line1 += `${BRIGHT_BLUE}[R]${RESET} `;
if (launcher) line1 += `${DIM_ITALIC}${launcher}${RESET}${SEP}`;
line1 += `${CYAN}${model}${RESET}${modelExtras}`;
if (ctxStr) line1 += `${SEP}${ctxStr}`;

const HOME = homedir();
const tilde = (p) =>
  p.startsWith(HOME)
    ? `${DIM_BLUE}~${RESET}${BRIGHT_BLUE}${p.slice(HOME.length)}${RESET}`
    : `${BRIGHT_BLUE}${p}${RESET}`;

// Every working dir, so siblings can collapse to `~/parent/{leafA|leafB}`.
const added = Array.isArray(input.workspace?.added_dirs) ? input.workspace.added_dirs.filter(Boolean) : [];
const paths = [cwd, ...added].filter(Boolean);

let line2 = "";
if (paths.length <= 1) {
  if (paths.length === 1) line2 = tilde(paths[0]);
} else {
  // Trim the first path one component at a time until every entry sits under it.
  let common = paths[0];
  while (common && common !== "/" && !paths.every((p) => p.startsWith(`${common}/`))) {
    common = common.slice(0, common.lastIndexOf("/"));
  }
  if (common && common !== "/") {
    const leaves = paths
      .map((p) => `${BRIGHT_BLUE}${p.slice(common.length + 1)}${RESET}`)
      .join(`${DIM_GRAY}|${RESET}`);
    line2 = `${tilde(common)}${DIM_GRAY}/{${RESET}${leaves}${DIM_GRAY}}${RESET}`;
  } else {
    line2 = paths.map(tilde).join(`${DIM_GRAY}  ${RESET}`);
  }
}

const prefix = `${GREEN}${userInfo().username}${RESET}`;
line2 = line2 ? `${prefix}${DIM_GRAY}@${RESET}${line2}` : prefix;

const lines = [lineIndent + line1, lineIndent + line2];
if (perm === "bypassPermissions") lines.push(`${lineIndent}${RED}▶▶ bypass permissions on${RESET}`);
else if (perm) lines.push(`${lineIndent}${MAGENTA}▶▶ ${perm}${RESET}`);

/**
 * Hard-clip every line to the terminal width so nothing spills past the session's
 * terminal box — Claude doesn't reliably truncate multi-line custom statuslines.
 * Counts visible codepoints, skipping ANSI SGR runs, and re-emits a reset after
 * any cut so colour can't bleed.
 */
const clip = (line) => {
  let visible = 0;
  let out = "";
  for (const token of line.match(/\x1b\[[0-9;?]*[A-Za-z]|[\s\S]/g) ?? []) {
    if (token.startsWith("\x1b")) out += token;
    else if (visible < cols) {
      out += token;
      visible++;
    } else return `${out}${RESET}`;
  }
  return out;
};

process.stdout.write(lines.map(clip).join("\n"));
