/**
 * Agent teams are OFF in every session StackBoard spawns.
 *
 * A named subagent must stay a SUBAGENT. With
 * CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS=1 it launches as a peer teammate — its
 * own session, with its own lifetime — which the board never spawned, does not
 * track and cannot stop, while the run's column, hooks, worktree and cost row
 * all hang off the one PTY StackBoard owns.
 *
 * The opt-in lives in the user-scope ~/.claude/settings.json `env` block, which
 * OUTRANKS the spawn env (the whole reason buildResetEnv exists) — so the only
 * place that can beat it is the `--settings` file each session is handed, and
 * the only way to keep that true is for every spawn site to route its env block
 * through sessionEnvOverrides. These pins are what makes a FIFTH spawn site
 * fail the gate instead of silently opting the fleet back in.
 *
 * lib/hooks.ts can't be imported outside Next (extensionless relative imports),
 * so it's pinned as source — same as test/launcher-auth.test.mjs.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const read = (rel) => fs.readFileSync(path.join(ROOT, rel), "utf8");

describe("agent teams are off in every spawned session", () => {
  const hooks = read("lib/hooks.ts");

  it("forces the flag off, as a string claude reads as disabled", () => {
    assert.match(hooks, /CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS: "0"/);
  });

  it("spreads the opt-out LAST, so no launcher env can re-enable it", () => {
    assert.match(
      hooks,
      /return \{ \.\.\.resetEnv, \.\.\.langfuseClaudeEnv\(\), \.\.\.AGENT_TEAMS_OFF \};/,
      "AGENT_TEAMS_OFF must win over the launcher's env-reset"
    );
  });

  it("writes an env block even when there is nothing to reset", () => {
    // The old form was `...(resetEnv ? { env: resetEnv } : {})` — a launcher
    // without reset_local_env got NO env block at all, and inherited the
    // user-scope opt-in.
    assert.match(hooks, /\n {6}env: sessionEnvOverrides\(resetEnv\),\n/);
    assert.doesNotMatch(hooks, /\{ env: resetEnv \}/);
  });

  it("routes every --settings spawn site through it", () => {
    // Two shapes are allowed: a hooks file built by buildSessionSettingsFile
    // (which splices the env block in), or an inline JSON env for the headless
    // one-shots, which load no hooks.
    // agy.ts is exempt BY NAME: its `--settings` is agy's OWN settings file
    // (`.agents/settings.json`), and agent teams is a Claude Code setting.
    const NOT_CLAUDE = new Set(["agy.ts"]);
    const files = fs
      .readdirSync(path.join(ROOT, "lib"))
      .filter((f) => f.endsWith(".ts") && !NOT_CLAUDE.has(f))
      .filter((f) => read(`lib/${f}`).includes('"--settings"'));
    assert.ok(files.length >= 6, `expected the known spawn sites, found ${files}`);
    for (const f of files) {
      const lines = read(`lib/${f}`).split("\n");
      lines.forEach((line, i) => {
        if (!line.includes('"--settings"')) return;
        // Wide enough that the hooks file can be resolved into a local a few
        // lines up (aux_sessions), tight enough that a new spawn site fails.
        const near = lines.slice(Math.max(0, i - 12), i + 5).join("\n");
        assert.match(
          near,
          /HooksConfigPath|sessionEnvOverrides/,
          `lib/${f}:${i + 1} passes --settings without an env block that disables agent teams`
        );
      });
    }
  });
});
