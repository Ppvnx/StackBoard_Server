#!/usr/bin/env node
/**
 * StackBoard's report hook — what
 * `cat | curl … --data-binary @- "$HOOK_BASE_URL/api/…" >/dev/null 2>&1 || true`
 * does, without a shell.
 *
 * Claude Code spawns this directly (exec form: `command: "node"`, `args: [this,
 * <url template>]`), so nothing tokenizes the arguments and nothing expands the
 * environment — see `lib/platform/hooks.mjs` for why that is the only portable
 * shape on Windows. The URL template arrives verbatim, e.g.
 *
 *     $HOOK_BASE_URL/api/agent-hooks/Stop?run=$STACKBOARD_RUN_ID
 *
 * and the `$VAR` references are expanded here from this process's own
 * environment, which it inherits from the session exactly as a shell would have.
 *
 * ## Why PreToolUse uses this on POSIX too
 *
 * Failure here is silent and the exit code is always 0 — a hook that can't reach
 * the host must never fail a turn. That is right for every event but ONE.
 *
 * PreToolUse is the outbound guard (lib/outbound_guard): it is what denies a
 * `gh pr create`/`merge`/`comment` typed into a shell and points the agent at
 * the `pr` MCP tool, which is what ATTACHES the pull request to its task. Fail
 * that open and a host which is merely restarting hands the agent a window in
 * which it can open a PR that nothing will ever record — which is exactly how
 * one infra PR ended up owned by no task at all.
 *
 * So the guard fails CLOSED, and it decides that locally: `prBashAction` is a
 * pure function in a dependency-free `.mjs`, so this process can classify the
 * command with no host and no network and emit the deny itself. Narrowly:
 * ONLY a PreToolUse Bash command that would mutate a pull request. Every other
 * event, and every other command, still fails open exactly as before — a board
 * that stops moving because the host blinked is a far worse failure than a
 * retried `gh` call.
 */
/**
 * Loaded dynamically, and allowed to be absent. The file sits beside this one in
 * every tree that ships it (`lib/` next to `hooks/`, locally and in the remote
 * runtime bundle), but a static import would make a missing or unreadable copy
 * kill the ENTIRE PreToolUse hook — no deny, and no `in_review` transition
 * either. Degrading to "report, but decide nothing locally" is today's
 * behaviour; taking the hook out with it is not.
 */
async function prActions() {
  try {
    return await import("../lib/pr_actions.mjs");
  } catch {
    return null;
  }
}

const template = process.argv[2] ?? "";
// `--retry-refused`: the task Stop's `until … [ $? -ne 7 ] || [ $n -ge 30 ]`
// loop — re-POST once a second, up to 30 more times, while the host REFUSES the
// connection (a bounce). Refused means it never saw the request, so a retry
// cannot run the judge twice.
const retryRefused = process.argv[3] === "--retry-refused";
const url = template.replace(/\$([A-Za-z_][A-Za-z0-9_]*)/g, (_, name) => process.env[name] ?? "");

/**
 * Claude Code writes the hook payload to stdin. Drain it to EOF — which is
 * exactly what the `cat` in the POSIX command does, and the reason this must
 * not be a synchronous `readFileSync(0)`: fd 0 is a non-blocking pipe, so a
 * sync read issued before the writer has written raises EAGAIN. Swallowing that
 * posts an EMPTY BODY under exactly the timing where the hook matters, and
 * StackBoard learns a session's state ONLY from hooks — a dropped payload is a
 * board that silently stops moving. Caught by M0-F23's integration run, where it
 * surfaced as a test failing about one run in three under parallel load.
 *
 * A TTY means nobody is piping (someone ran it by hand), so don't block forever
 * waiting for one.
 */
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

/** The PR action this payload's Bash command would perform, or null. Parsed
 *  defensively: a payload we can't read is not a reason to block a turn. */
async function prWriteInPayload(body) {
  if (!/\/agent-hooks\/PreToolUse\b/.test(url)) return null;
  const mod = await prActions();
  if (!mod) return null;
  try {
    const payload = JSON.parse(body);
    if (payload?.tool_name !== "Bash") return null;
    return mod.prBashAction(payload?.tool_input?.command ?? "");
  } catch {
    return null;
  }
}

/** Claude Code's PreToolUse deny shape (mirrors `preToolUseDeny` in
 *  lib/outbound_guard — duplicated rather than imported because that module is
 *  TypeScript and this process has no compiler). */
function deny(reason) {
  process.stdout.write(
    JSON.stringify({
      hookSpecificOutput: {
        hookEventName: "PreToolUse",
        permissionDecision: "deny",
        permissionDecisionReason: reason,
      },
    })
  );
}

async function post(body) {
  for (let n = 0; ; n++) {
    try {
      return await fetch(url, {
        method: "POST",
        headers: { "content-type": "application/json" },
        body,
        signal: AbortSignal.timeout(10_000), // --max-time 10
      });
    } catch (err) {
      if (!retryRefused || n >= 30 || err?.cause?.code !== "ECONNREFUSED") throw err;
      await new Promise((r) => setTimeout(r, 1000));
    }
  }
}

const body = await readStdin();
try {
  const res = await post(body);
  // Relay a PreToolUse deny (lib/outbound_guard) or a PreCompact block (Claude's
  // idle compaction, lib/auto_compact) to Claude Code, and nothing else — the
  // POSIX commands' `| grep -F …`. Anything more would be read as hook output
  // (a PreCompact's stdout becomes the compaction's instructions).
  const reply = await res.text();
  if (reply.includes("hookSpecificOutput") || reply.includes('"decision":"block"')) {
    process.stdout.write(reply);
  } else if (!res.ok) {
    // The host answered, but not with a verdict. Treat it as unreachable for
    // the one case that must not proceed unrecorded.
    const action = await prWriteInPayload(body);
    if (action) deny((await prActions()).prHostDownDenyReason(action));
  }
} catch {
  // Unreachable — restarting, not yet listening, or the socket died mid-flight.
  const action = await prWriteInPayload(body);
  if (action) deny((await prActions()).prHostDownDenyReason(action));
}
