/**
 * Codex hook trust must survive a profile respawn — and the rename injection
 * must not be gated to Claude.
 *
 * Codex 0.151 installs a configured hook but leaves it INACTIVE until trusted:
 * `/hooks` reports "N hooks need review before they can run", and an untrusted
 * hook simply never fires. Trusting writes
 * `[hooks.state."<profile path>:<event>:<group>:<hook>"] trusted_hash =
 * "sha256:…"` into the profile file ITSELF — the very file writeCodexProfile
 * regenerates on every spawn. So every trust the user granted was destroyed by
 * the next session, and NOT ONE StackBoard hook ever fired under a Codex
 * launcher: no SessionStart (hence no `/rename` injection, the reported
 * symptom), no Stop (no judge, no column moves), no UserPromptSubmit, no
 * PreCompact. `--dangerously-bypass-hook-trust` does NOT cover this in the TUI —
 * only `codex exec` runs untrusted hooks, which is what made the wiring look
 * fine in non-interactive testing.
 *
 * The digest is undocumented and is not any plain hash of the command, so we
 * preserve what Codex wrote rather than minting it. Measured against
 * codex-cli 0.151.0; lib/codex.ts is not importable outside Next (it imports
 * ./ssh extensionless), so these are source pins — same convention as
 * test/codex-usage.test.mjs.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const read = (rel) => fs.readFileSync(path.join(ROOT, rel), "utf8");

describe("codex hook trust survives profile regeneration", () => {
  const codex = read("lib/codex.ts");

  it("reads the carried trust BEFORE overwriting the file, and appends it", () => {
    // Order matters: the trust lives in the file being replaced, so the read
    // must happen before writeFileSync.
    const readAt = codex.indexOf("const trust = carriedHookTrust(outPath);");
    const writeAt = codex.indexOf("writeFileSync(tmp, renderCodexProfile");
    assert.ok(readAt !== -1, "carried trust is never read");
    assert.ok(writeAt !== -1, "profile write not found");
    assert.ok(readAt < writeAt, "trust must be read before the profile is rewritten");
    assert.match(codex, /renderCodexProfile\(settings\) \+ trust/);
  });

  it("carries ONLY the [hooks.state] tables, never the trailing tables", () => {
    // Regression: slicing from the first `[hooks.state` to EOF dragged a
    // trailing [mcp_servers.*] along, so the next render emitted it twice and
    // every Codex session died at startup with
    //   Error loading config.toml: … duplicate key … [mcp_servers.stackboard]
    // Codex does NOT reliably append the state block last.
    assert.ok(
      !/existing\.slice\(at\)/.test(codex),
      "still slicing to EOF — a trailing table will be duplicated"
    );
    assert.match(codex, /line\.trimStart\(\)\.startsWith\("\["\)/);
    assert.match(codex, /\/\^\\s\*\\\[\\s\*hooks\\\.state\\b\//);
    // A missing profile (first ever spawn) must not throw.
    assert.match(codex, /return ""; \/\/ no previous profile/);
  });

  it("the live profile has no duplicate table headers", () => {
    // Cheap guard against the exact corruption above, on the real file when one
    // exists — a duplicate header is what Codex refuses to load.
    const live = path.join(process.env.CODEX_HOME || path.join(process.env.HOME || "", ".codex"),
      "stackboard.config.toml");
    if (!fs.existsSync(live)) return; // no Codex profile on this machine
    const headers = fs.readFileSync(live, "utf8").split("\n")
      .filter((l) => l.trimStart().startsWith("[") && !l.trimStart().startsWith("[["))
      .map((l) => l.trim());
    assert.equal(new Set(headers).size, headers.length,
      "duplicate table header in the generated Codex profile");
  });
});

describe("the /rename injection is not Claude-only", () => {
  const pty = read("lib/pty.ts");
  const hooks = read("app/api/agent-hooks/[event]/route.ts");

  it("no longer skips codex at spawn", () => {
    assert.ok(
      !/kind === "claude" && autoTitle && !resumeTitle/.test(pty),
      "first-start rename is still gated to claude"
    );
    assert.match(pty, /if \(autoTitle && !resumeTitle && kind === "codex"\)/);
    assert.match(pty, /this\.renameOnCodexComposer\(run\.id, autoTitle\)/);
  });

  it("anchors the codex rename on the composer, NOT on SessionStart", () => {
    // Measured on codex-cli 0.151.0: the TUI creates its thread lazily, so
    // SessionStart fires on the first SUBMIT. Anchoring there deadlocks — the
    // spawn fence blocks the kickoff (canSendKickoffNow) that would submit.
    assert.match(pty, /const CODEX_COMPOSER_READY = \/Ask Codex to do anything\/i;/);
    assert.match(pty, /CODEX_COMPOSER_READY\.test\(stripAnsiForScan\(fresh\)\)/);
    // And a boot that never paints must release the fence, not hang the terminal.
    assert.match(pty, /skipping auto-rename/);
    assert.match(pty, /return this\.unlockInput\(runId\);/);
  });

  it("re-renames after a codex /clear off the banner, NOT off SessionStart", () => {
    // Measured on codex-cli 0.151.0: `/clear` swaps an unnamed thread into the
    // same PTY and repaints the welcome banner immediately, but its
    // SessionStart (which DOES carry source:"clear") fires as lazily as the
    // thread — not until the next submit. Renaming from the hook therefore
    // typed `/rename` on top of the user's prompt, minutes late; the banner is
    // the signal that lands at the moment of the clear.
    assert.match(pty, /const CODEX_NEW_THREAD = \/>_\\s\*OpenAI Codex \\\(v\//);
    assert.match(pty, /this\.detectCodexNewThread\(session, chunk\);/);
    // The title is the task slug: claude_session_id holds Codex's session UUID,
    // which must never be typed in as a name.
    assert.match(pty, /renameOnCodexComposer\(session\.runId, sessionTitleFor\(task\)\)/);
    // ...and the hook path must no longer fire a codex rename.
    assert.ok(
      !/codexClearedConversation\s*\n?\s*\? sessionTitleFor\(task\)/.test(hooks),
      "the SessionStart path still renames codex — it fires a submit too late"
    );
    assert.match(hooks, /if \(clearedTitle\) \{/);
    assert.match(hooks, /ptyManager\.renameAfterSettle\(runId, clearedTitle, 2500\)/);
  });

  it("ignores the boot banner burst so a resumed session isn't renamed", () => {
    // Boot paints the same banner (measured: 4× inside 230ms). start() owns the
    // rename there; a codex `resume` arms none and holds no fence, so without
    // the age gate it would rename itself on its own boot banner.
    assert.match(pty, /Date\.now\(\) - session\.startedAt < CODEX_BOOT_BANNER_MS/);
    assert.match(pty, /if \(this\.lockedInput\.has\(session\.runId\)\) return;/);
  });

  it("ignores the banner a resize replays", () => {
    // Measured: a viewer attaching mid-session resized the PTY, codex
    // re-rendered its scrollback at the new width — banner included — and the
    // already-named thread got renamed a second time. resize() is the only
    // thing that replays old frames (re-attach is offset-deduped), so it has to
    // stamp the session for the detector to skip.
    assert.match(pty, /s\.lastResizeAt = Date\.now\(\);/);
    assert.match(
      pty,
      /Date\.now\(\) - \(session\.lastResizeAt \?\? 0\) < CODEX_RESIZE_REPLAY_MS/
    );
  });

  it("accepts codex's confirmation line as proof the rename applied", () => {
    // Codex's OSC 0 is the cwd basename, never the thread name, so the
    // Claude-only OSC gate would burn the full apply timeout every session.
    assert.match(pty, /const confirmed = `sessionrenamedto\$\{flat\}`\.toLowerCase\(\);/);
    assert.match(pty, /osc\.test\(fresh\) \|\|/);
  });
});

describe("codex status line", () => {
  const codex = read("lib/codex.ts");

  it("puts the context items first so truncation can't eat them", () => {
    // Codex renders status_line items in order and truncates the whole line with
    // an ellipsis when it doesn't fit. Measured on 0.151.0 at cols=56:
    //   context last  -> "… · gpt-5.6-terra high · Context 0% us…"
    //   context first -> "Context 0% used · ~/dev/StackBoard · gpt-5.6-terra high"
    // StackBoard terminals are often narrow, so context must not be at the tail.
    const items = /const CODEX_STATUS_LINE_ITEMS = \[([\s\S]*?)\];/.exec(codex);
    assert.ok(items, "CODEX_STATUS_LINE_ITEMS not found");
    const order = [...items[1].matchAll(/"([^"]+)"/g)].map((m) => m[1]);
    assert.equal(order[0], "context-used");
    assert.ok(order.includes("current-dir") && order.includes("model-with-reasoning"));
  });

  it("uses only tokens codex 0.151 accepts", () => {
    // An unknown token is rejected by `codex --strict-config`.
    const VALID = new Set([
      "project-name", "current-dir", "run-state", "thread-title", "git-branch",
      "context-remaining", "context-used", "five-hour-limit", "weekly-limit",
      "codex-version", "used-tokens", "total-input-tokens", "total-output-tokens",
      "thread-credits", "estimated-thread-cost", "model-with-reasoning",
    ]);
    const items = /const CODEX_STATUS_LINE_ITEMS = \[([\s\S]*?)\];/.exec(codex)[1];
    for (const m of items.matchAll(/"([^"]+)"/g)) {
      assert.ok(VALID.has(m[1]), `unknown status_line token: ${m[1]}`);
    }
  });
});

describe("claude and codex register the same hooks", () => {
  it("no event is wired for one backend and missing on the other", () => {
    // Both backends POST to the same /api/agent-hooks/<event> route, so an event
    // registered for only one is a feature that silently doesn't work there.
    const claude = new Set(
      Object.keys(JSON.parse(read("hooks/settings.json")).hooks ?? {})
    );
    const codex = new Set(
      [...read("lib/codex.ts").matchAll(/hookBlock\("([A-Za-z]+)"/g)].map((m) => m[1])
    );
    // Subagent hooks are Claude-only (lib/subagents.ts): Codex's payload for
    // them is unverified, and each new Codex hook costs every user a re-trust.
    // StopFailure and Notification are Claude Code events Codex never emits: a
    // turn that ends on an API error, and a session parked at a permission dialog.
    const CLAUDE_ONLY = new Set(["SubagentStart", "SubagentStop", "StopFailure", "Notification"]);
    const missingInCodex = [...claude].filter((e) => !codex.has(e) && !CLAUDE_ONLY.has(e));
    const missingInClaude = [...codex].filter((e) => !claude.has(e));
    assert.deepEqual(missingInCodex, [], "events Claude has that Codex lacks");
    assert.deepEqual(missingInClaude, [], "events Codex has that Claude lacks");
  });

  it("only AskUserQuestion is allowed to differ, and only by matcher", () => {
    // Codex has no AskUserQuestion tool, so those matchers are deliberately not
    // mirrored — this pins that as the ONLY tolerated asymmetry, beside the
    // Claude-only Notification event's own matcher.
    const hooks = JSON.parse(read("hooks/settings.json")).hooks ?? {};
    const claudeMatchers = new Set();
    for (const groups of Object.values(hooks)) {
      for (const g of groups) if (g.matcher) claudeMatchers.add(g.matcher);
    }
    const codexMatchers = new Set(
      [...read("lib/codex.ts").matchAll(/hookBlock\("[A-Za-z]+", "([^"]+)"\)/g)].map((m) => m[1])
    );
    const onlyClaude = [...claudeMatchers].filter((m) => !codexMatchers.has(m));
    assert.deepEqual(onlyClaude.sort(), ["AskUserQuestion", "permission_prompt"]);
  });
});
