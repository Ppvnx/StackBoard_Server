/**
 * No spawn site may hand Claude's argv to an agy launcher.
 *
 * Checks that agy launches are kept clean of claude-specific flags:
 *   lib/pty.ts          managed run  — agyLaunchArgs (--add-dir, --conversation)
 *   lib/aux_sessions.ts agent pane   — agy branch, no --settings
 *   lib/chat.ts         toolbox chat — agy branch, no --settings
 *   lib/manager.ts      manager pool — Claude-only, refused with the fix in it
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const read = (rel) => fs.readFileSync(path.join(ROOT, rel), "utf8");
const code = (s) => s.replace(/^\s*\/\/.*$/gm, "");

describe("agy launches carry no claude argv", () => {
  it("aux pane: the agy branch returns before --settings is built", () => {
    const aux = read("lib/aux_sessions.ts");
    const agyAt = aux.indexOf('if (kind === "agy") {');
    const settingsAt = aux.indexOf('const baseArgs = [');
    assert.ok(agyAt > 0, "no agy branch in buildLaunchFor");
    assert.ok(settingsAt > agyAt, "--settings must be unreachable for agy");
    const branch = code(aux.slice(agyAt, settingsAt));
    assert.match(branch, /return \{ file: launch\.file/, "agy branch must return");
    assert.doesNotMatch(branch, /--settings|--session-id|--resume/);
  });

  it("toolbox chat: agy uses --conversation instead of claude flags", () => {
    const chat = code(read("lib/chat.ts"));
    const at = chat.indexOf('if (kind === "agy") {');
    assert.ok(at > 0, "no agy branch in chat");
    const elseAt = chat.indexOf("} else {", at);
    assert.ok(elseAt > at, "else branch must follow agy branch");
    const branch = chat.slice(at, elseAt);
    assert.match(branch, /--conversation/);
    assert.doesNotMatch(branch, /--settings|--session-id/);
  });

  it("manager pool: refuses an agy launcher with the fix in the message", () => {
    const mgr = read("lib/manager.ts");
    // Either the named guard or the Claude-only one that covers every harness.
    const at = Math.max(mgr.indexOf('launcherKind(launcher) === "agy"'), mgr.indexOf('launcherKind(launcher) !== "claude"'));
    assert.ok(at > 0, "no agy guard in spawn()");
    assert.ok(at < mgr.indexOf('"--settings"'), "the guard must precede the claude argv");
    assert.match(mgr.slice(at, at + 400), /Claude launcher in \/agents/);
  });

  it("managed run in pty.ts: has agy branch with agyLaunchArgs", () => {
    const pty = read("lib/pty.ts");
    assert.match(pty, /kind === "agy"/);
    assert.match(pty, /agyLaunchArgs/);
    assert.match(pty, /writeAgyWorkspaceConfig/);
  });
});
