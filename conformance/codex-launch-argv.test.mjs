/**
 * No spawn site may hand Claude's argv to a Codex launcher. `codex --settings
 * <file>` dies at parse time ("unexpected argument '--settings' found", then a
 * usage dump), so with settings.default_launcher pointing at a Codex launcher
 * an untracked agent pane and a Toolbox chat never opened at all.
 *
 * Three sites build a launch from a user-chosen launcher; each answers this
 * differently and all three must answer it:
 *   lib/pty.ts          managed run  — full Codex support (profile + resume)
 *   lib/aux_sessions.ts agent pane   — bare launch, no profile (see below)
 *   lib/chat.ts         toolbox chat — bare launch, it has no hooks anyway
 *   lib/manager.ts      manager pool — Claude-only, refused with the fix in it
 *
 * Source pins — none of these import outside Next (same convention as
 * test/codex-hook-trust.test.mjs).
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const read = (rel) => fs.readFileSync(path.join(ROOT, rel), "utf8");
const code = (s) => s.replace(/^\s*\/\/.*$/gm, ""); // a comment may name a flag

describe("codex launches carry no claude argv", () => {
  it("aux pane: the codex branch returns before --settings is built", () => {
    const aux = read("lib/aux_sessions.ts");
    const codexAt = aux.indexOf('if (kind === "codex") {');
    const settingsAt = aux.indexOf('const baseArgs = [');
    assert.ok(codexAt > 0, "no codex branch in buildLaunchFor");
    assert.ok(settingsAt > codexAt, "--settings must be unreachable for codex");
    const branch = code(aux.slice(codexAt, settingsAt));
    assert.match(branch, /return \{ file: launch\.file/, "codex branch must return");
    assert.doesNotMatch(branch, /--settings|--session-id|--resume/);
  });

  it("aux pane: launches codex bare — no run-pinned stackboard profile", () => {
    // `-p stackboard` would install hooks that curl /api/agent-hooks with no
    // STACKBOARD_RUN_ID, i.e. an untracked pane moving a task's column.
    assert.doesNotMatch(read("lib/aux_sessions.ts"), /codexLaunchArgs|CODEX_PROFILE_NAME/);
  });

  it("toolbox chat: every claude flag sits inside the claude-only branch", () => {
    // Three flags to keep off codex now, not one: a chat owns a --session-id
    // so it can be --resume'd, and codex takes neither.
    const chat = code(read("lib/chat.ts"));
    const at = chat.indexOf('if (kind !== "codex") {');
    assert.ok(at > 0, "no claude-only branch around the argv");
    const end = chat.indexOf("const launch = buildLaunch(", at);
    assert.ok(end > at, "the branch must close before the launch is built");
    assert.match(chat.slice(0, at), /let args: string\[\] = \[\];/, "codex keeps the empty default");
    // The quoted forms, so the prose above them can name the same flags.
    for (const flag of ['"--settings"', '"--session-id"', '"--resume"']) {
      assert.ok(chat.includes(flag), `${flag} is not passed at all`);
      for (let i = chat.indexOf(flag); i !== -1; i = chat.indexOf(flag, i + 1)) {
        assert.ok(i > at && i < end, `${flag} must sit inside the claude-only branch`);
      }
    }
  });

  it("manager pool: refuses a codex launcher with the fix in the message", () => {
    const mgr = read("lib/manager.ts");
    // Either the named guard or the Claude-only one that covers every harness.
    const at = Math.max(mgr.indexOf('launcherKind(launcher) === "codex"'), mgr.indexOf('launcherKind(launcher) !== "claude"'));
    assert.ok(at > 0, "no codex guard in spawn()");
    assert.ok(at < mgr.indexOf('"--settings"'), "the guard must precede the claude argv");
    assert.match(mgr.slice(at, at + 400), /Claude launcher in \/agents/);
  });

  it("every one of them decides with launcherKind, not by sniffing cmd", () => {
    for (const f of ["lib/aux_sessions.ts", "lib/chat.ts", "lib/manager.ts"]) {
      assert.match(read(f), /launcherKind\(launcher\)/, `${f} must use launcherKind`);
    }
  });
});
