/**
 * Stopping a Toolbox pane actually ends its `claude`.
 *
 * A SIGTERM is a request, and Claude's TUI routinely declines it — the same
 * thing `lib/pty.ts`'s restart ladder exists for. `chatManager.stop` sent one
 * and returned true, so the session stayed in `sessions`, kept answering
 * `/api/v2/chats`, and the Terminal page's Restart left the old agent running
 * beside the new one (two live `claude --session-id` processes, 15s apart).
 *
 * A SOURCE pin for the same reason test/chat-resume-argv.test.mjs is one:
 * `lib/chat.ts` imports node-pty and the Next-resolved settings, and proving
 * the ladder for real would mean spawning an agent, which this suite never
 * does (test/api-v2/sessions.test.mjs says why).
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const chat = fs.readFileSync(path.join(ROOT, "lib/chat.ts"), "utf8");
const stop = chat.slice(chat.indexOf("  stop(id: number): boolean {"));

describe("stopping a chat escalates past a trapped SIGTERM", () => {
  it("asks first", () => {
    assert.match(stop, /s\.pty\.kill\("SIGTERM"\)/);
  });

  it("then SIGKILLs whatever is still there", () => {
    assert.match(
      stop.slice(0, stop.indexOf("\n  }")),
      /setTimeout\([\s\S]*process\.kill\(pid, "SIGKILL"\)[\s\S]*CHAT_SIGKILL_AFTER_MS\)/,
      "the SIGTERM must be followed by a SIGKILL on a timer"
    );
  });

  it("probes with the session map, which onExit is what clears", () => {
    // `pty.kill` can no-op once the leader has detached from its controlling
    // tty, so the kill goes to the pid directly — and the guard has to be
    // something the exit actually clears, or every stop SIGKILLs a pid that
    // may have been reused.
    assert.match(stop, /if \(!this\.sessions\.has\(id\)\) return;/);
    assert.match(chat, /pty\.onExit\(\(\) => \{[\s\S]*this\.sessions\.delete\(id\);/);
  });

  it("names the grace period once", () => {
    assert.match(chat, /export const CHAT_SIGKILL_AFTER_MS = \d+;/);
  });
});
