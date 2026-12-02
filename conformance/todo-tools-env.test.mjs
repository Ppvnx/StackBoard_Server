/**
 * claude 2.1.251 removed TodoWrite/Task* from Opus 4.8, Sonnet 5, Fable 5 and
 * newer models unless CLAUDE_CODE_ENABLE_TODO_TOOLS=1 is in the session env.
 * StackBoard sets it in stackboardLauncherEnv — the ONE env builder every
 * interactive spawn shares (task runs, orchestrator workers, Manager, aux
 * panes, Toolbox chats) and the one buildLaunch/buildRemoteLaunch re-export
 * inside the bash login shell, so local and ssh sessions agree.
 *
 * lib/pty.ts can't be imported outside Next (node-pty + the DB), so this is
 * pinned as source, like test/launcher-auth.test.mjs.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const pty = fs.readFileSync(path.join(ROOT, "lib/pty.ts"), "utf8");

describe("spawned sessions keep the todo list", () => {
  it("exports CLAUDE_CODE_ENABLE_TODO_TOOLS from stackboardLauncherEnv", () => {
    const body = pty.slice(pty.indexOf("export function stackboardLauncherEnv"));
    assert.match(body.slice(0, body.indexOf("\n}")), /CLAUDE_CODE_ENABLE_TODO_TOOLS: "1",/);
  });

  it("sets it unconditionally — not behind a settings toggle", () => {
    const hits = pty.match(/CLAUDE_CODE_ENABLE_TODO_TOOLS/g) ?? [];
    assert.equal(hits.length, 1, "exactly one, unguarded, assignment");
  });
});
