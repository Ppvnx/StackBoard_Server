/**
 * A launcher's token must actually authenticate the session it launches.
 *
 * Precedence in claude: ANTHROPIC_AUTH_TOKEN > stored /login (macOS keychain,
 * ~/.claude/.credentials.json) > CLAUDE_CODE_OAUTH_TOKEN. So "use the token the
 * user put in Settings" can only mean exporting ANTHROPIC_AUTH_TOKEN — and it
 * has to happen for local sessions too, not just remote ones.
 *
 * Local sessions used to DELETE the token and lean entirely on the stored login,
 * which bought them the claude.ai-backed features (Artifacts, connectors, Fable)
 * for as long as that login stayed alive. When its subscription lapsed, every
 * local session spawned with no credential at all — "Not logged in · Please run
 * /login" — while a working token sat unused in Settings. These pins keep the
 * fallback a fallback.
 *
 * stackboardLauncherEnv can't be imported outside Next (lib/pty.ts pulls in
 * node-pty, the DB and extensionless relative imports), so its two rules are
 * pinned as source.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const read = (rel) => fs.readFileSync(path.join(ROOT, rel), "utf8");

describe("launcher token authenticates the session", () => {
  const pty = read("lib/pty.ts");

  it("mirrors the token into ANTHROPIC_AUTH_TOKEN for local sessions too", () => {
    assert.match(
      pty,
      /if \(env\.CLAUDE_CODE_OAUTH_TOKEN && !env\.ANTHROPIC_AUTH_TOKEN\)\s*\n\s*env\.ANTHROPIC_AUTH_TOKEN = env\.CLAUDE_CODE_OAUTH_TOKEN;/
    );
    // no remoteHost gate on the mirror — that gate is what broke local auth
    assert.doesNotMatch(pty, /if \(remoteHost && env\.CLAUDE_CODE_OAUTH_TOKEN/);
  });

  it("never strips the token out of a local session's env", () => {
    assert.doesNotMatch(pty, /delete env\.CLAUDE_CODE_OAUTH_TOKEN/);
  });

  it("reset_local_env drops the AMBIENT auth vars, keeping the launcher's", () => {
    // The server (and the PTY daemon) inherit the user's shell exports — an
    // `export CLAUDE_CODE_OAUTH_TOKEN=…` in ~/.zshrc rode `{ ...process.env }`
    // into every session, so a launcher with reset_local_env and no token of
    // its own was still pinned to the shell's token instead of the stored
    // /login. spawnProcessEnv deletes only from the process.env COPY and every
    // call site spreads launcherEnv over it, so a launcher-provided credential
    // always survives (the rule above stays true).
    assert.match(pty, /export function spawnProcessEnv/);
    assert.match(pty, /if \(launcher\.reset_local_env\)/); // opt-in, never unconditional
    for (const key of ["CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY"])
      assert.match(pty, new RegExp(`"${key}"`));
    // every local claude spawn path starts from it, not raw process.env
    for (const file of [
      "lib/pty.ts",
      "lib/chat.ts",
      "lib/manager.ts",
      "lib/aux_sessions.ts",
      "lib/llm.ts",
      "lib/llm_backends.ts",
    ])
      assert.match(
        read(file),
        /\.\.\.spawnProcessEnv\(launcher\),\s*\.\.\.launcherEnv/,
        `${file} spawns from raw process.env`
      );
  });

  it("still sets nothing when the launcher carries no token", () => {
    // Both rules are guarded on the token being present, so a tokenless
    // launcher exports neither var and falls through to the stored login.
    const guarded = pty.match(/env\.ANTHROPIC_AUTH_TOKEN = env\.CLAUDE_CODE_OAUTH_TOKEN;/g);
    assert.equal(guarded?.length, 1, "exactly one, guarded, assignment");
  });

  it("gates the keychain alarms on a provider that actually needs the login", () => {
    // Both alarms predate the local token promotion above and claim "sessions
    // will spawn logged out" — false on a board whose providers carry their own
    // credential, where they fire on every restart and every 5-min probe.
    const oauth = read("lib/claude_oauth.ts");
    assert.match(oauth, /export function sessionsNeedStoredLogin/);
    // keyed on the ABSENCE of a credential, so a new auth env var can't silently
    // slip past it as "needs the stored login"
    for (const key of ["CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY"])
      assert.match(oauth, new RegExp(`!p\\.env\\.${key}\\?\\.trim\\(\\)`));

    assert.match(read("app/api/internal/restore/route.ts"), /if \(!sessionsNeedStoredLogin\(\)\) return;/);
    assert.match(read("lib/cron.ts"), /const ok = readable \|\| !sessionsNeedStoredLogin\(\);/);
  });

  it("splices the launcher's env-reset into EVERY Claude session's --settings", () => {
    // The user-scope ~/.claude/settings.json `env` block outranks a launcher's
    // own env, so a spawn that doesn't blank it runs on whatever that block
    // pins — not on the launcher the pane names. Chat was the one surface that
    // never did: a Terminal-page agent pane on the Claude subscription came up
    // on Bedrock ("API error · Retrying") with the classic renderer, while its
    // seed still reported `fullscreen: true` and the client switched local
    // scrolling off for an alt screen that was never entered.
    for (const file of ["lib/pty.ts", "lib/manager.ts", "lib/aux_sessions.ts", "lib/chat.ts"])
      assert.match(
        read(file),
        /resolve\w*HooksConfigPath\(\s*(?:settings,\s*)?buildResetEnv\(launcher\)/,
        `${file} spawns claude without the launcher's env-reset`
      );
  });

  it("keeps the judge's --safe-mode keyed on the API key, not the token", () => {
    // Swapping to --bare for a subscription launcher would break the judge.
    const backends = read("lib/llm_backends.ts");
    assert.match(backends, /!launcherEnv\.ANTHROPIC_API_KEY\?\.trim\(\) &&/);
  });

  it("resolves a one-shot's launcher through the API-typed fallback", () => {
    // runOneShot's CLI path is `claude -p --bare`, which an OAuth seat cannot
    // auth — so a launcher NAME nothing carries must not fall through to
    // `default_launcher` (a CLI one on most installs). It did, and every
    // builtin naming "api-sonnet" failed with "Not logged in · Please run
    // /login": Slack and Gmail action items, the Jira update draft, the
    // PR-feedback triage.
    const llm = read("lib/llm.ts");
    assert.match(llm, /const launcher = resolveOneshotLauncher\(/);
    assert.doesNotMatch(llm, /resolveLauncher\(\s+opts\.launcherName \?\?/);
  });
});
