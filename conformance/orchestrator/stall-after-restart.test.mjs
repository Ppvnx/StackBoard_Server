/**
 * A server restart must not make every live session look stalled.
 *
 * The working heartbeat (lib/concurrency) is in-memory and can only be OPENED by
 * an agent hook — PTY output extends an open window but never opens one. So a
 * server bounce zeroes it for every session the daemon kept alive, and until each
 * one happens to fire its next hook, `stalledRun` says yes. The sweep then
 * "recovers" them by relaunching, which kills them; two of those and the card
 * parks on the user.
 *
 * This was the entire park epidemic on SB-724 — and it is self-inflicted, since
 * the hooks curl into localhost and every restart breaks them mid-flight. Deaths
 * showed as `code=143 signal=0` one to two seconds after the session's last
 * output: killed while visibly working.
 */
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { dirname, join } from "node:path";

const root = join(dirname(fileURLToPath(import.meta.url)), "..", "..");
const dispatch = readFileSync(join(root, "lib/orchestrator_dispatch.ts"), "utf8");

/** The body of `stalledRun`, to its closing brace at column 0. */
const body = (() => {
  const start = dispatch.indexOf("export function stalledRun");
  assert.ok(start > 0, "stalledRun should exist");
  const rest = dispatch.slice(start);
  return rest.slice(0, rest.indexOf("\n}\n"));
})();

describe("stall detection across a restart", () => {
  it("judges nothing stalled for a grace period after this process booted", () => {
    assert.match(
      body,
      /process\.uptime\(\)\s*\*\s*1000\s*<\s*RESTART_HEARTBEAT_GRACE_MS/,
      "stalledRun must hold off judgement right after boot — the heartbeat is in-memory"
    );
  });

  it("gives that grace more room than a cold spawn gets", () => {
    // A freshly spawned agent opens its window on its first hook, seconds in. A
    // RE-ATTACHED one is mid-turn and re-opens on its next tool hook, which can
    // be materially later — so the restart grace must be the longer of the two.
    const restart = /RESTART_HEARTBEAT_GRACE_MS\s*=\s*([\d_ *]+);/.exec(dispatch);
    const boot = /STAGE_BOOT_GRACE_MS\s*=\s*([\d_ *]+);/.exec(dispatch);
    assert.ok(restart && boot, "both grace constants should be declared");
    const val = (m) => eval(m[1].replaceAll("_", ""));
    assert.ok(
      val(restart) > val(boot),
      `restart grace (${val(restart)}ms) must exceed the spawn grace (${val(boot)}ms)`
    );
  });

  it("still protects a session that has not fired its first hook", () => {
    assert.match(
      body,
      /started_at\s*\*\s*1000\s*<\s*STAGE_BOOT_GRACE_MS/,
      "the kill paths call stalledRun directly, so the boot grace has to hold inside it"
    );
  });

  it("never returns false for a genuinely idle, long-lived run", () => {
    // The grace clauses must be the ONLY new escapes. If stalledRun stopped
    // keying off the working set entirely, a wedged session would be
    // unrecoverable — the opposite failure, and the worse one.
    assert.match(
      body,
      /workingRunIds\(\)\.includes\(runId\)/,
      "stalledRun must still consult the working heartbeat"
    );
    assert.match(body, /return !run\?\.pending_question/, "and still end on the pending-question check");
  });
});
