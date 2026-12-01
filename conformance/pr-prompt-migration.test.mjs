/**
 * lib/pr_prompt_migration.mjs — `gh pr …` → the `pr` tool, inside a persisted
 * agent prompt.
 *
 * The migration exists because `settings.agents[]` REPLACES the builtin rather
 * than overlaying it, so a renamed agent keeps its old prompt forever. These
 * tests pin the two properties that make rewriting a user's prose defensible:
 * it is idempotent, and it touches nothing but the command references.
 */
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import {
  migratePrPromptText,
  prPromptNeedsMigration,
} from "../lib/pr_prompt_migration.mjs";

describe("migratePrPromptText", () => {
  it("rewrites the orchestrator reviewer's merge instruction", () => {
    const before = "- GOOD → merge it: `gh pr merge --squash` (fall back to the repo's allowed merge method if squash is disallowed).";
    const after = migratePrPromptText(before);
    assert.match(after, /pr\(action: "merge", method: "squash"\)/);
    // the surrounding sentence is untouched
    assert.match(after, /fall back to the repo's allowed merge method if squash is disallowed/);
    assert.doesNotMatch(after, /gh pr merge/);
  });

  it("drops the --body-file workaround with the shell that needed it", () => {
    const before =
      "- When you open a PR, write its body to a file and pass `gh pr create --body-file <file>`; " +
      "do NOT use `--body \"$(cat <<'EOF' … )\"` (a `$(…)` command substitution trips Claude Code's " +
      "injection guard and silently stalls this unattended session). Same for `gh pr comment` / `gh pr review` — use `--body-file`.";
    const after = migratePrPromptText(before);
    assert.match(after, /pr\(action: "create"/);
    assert.doesNotMatch(after, /body-file/);
    assert.doesNotMatch(after, /injection guard/);
  });

  it("leaves READS alone — they are still how an agent reads a PR", () => {
    const before =
      "Read the diff (`gh pr diff {pr_url}`), the details (`gh pr view {pr_url}`), " +
      "let CI settle (`gh pr checks --watch`), and find it with `gh pr list --head x`.";
    assert.equal(migratePrPromptText(before), before);
    assert.equal(prPromptNeedsMigration(before), false);
  });

  it("is idempotent", () => {
    const before = "merge it: `gh pr merge --squash`, comment with `gh pr comment`, reopen with `gh pr reopen`.";
    const once = migratePrPromptText(before);
    assert.equal(migratePrPromptText(once), once);
    assert.equal(prPromptNeedsMigration(once), false);
  });

  it("touches nothing else in a prompt the user reworded", () => {
    const before =
      "You are MY reviewer, Bob. Be blunt.\n" +
      "- GOOD → merge it: `gh pr merge --squash`.\n" +
      "- Never say LGTM. I hate that.";
    const after = migratePrPromptText(before).split("\n");
    assert.equal(after[0], "You are MY reviewer, Bob. Be blunt.");
    assert.equal(after[2], "- Never say LGTM. I hate that.");
  });

  it("handles a non-string / empty prompt without throwing", () => {
    assert.equal(migratePrPromptText(""), "");
    assert.equal(migratePrPromptText(undefined), undefined);
    assert.equal(prPromptNeedsMigration(undefined), false);
  });

  it("no shipped builtin INSTRUCTS a denied shell command", async () => {
    // A builtin still telling an agent to run `gh pr merge` means a fresh
    // install ships a prompt the outbound guard denies — a wasted turn on every
    // run. Naming one to say it is BLOCKED is the one legitimate mention (the
    // read-only reviewer's hard rule), so that is the carve-out.
    const { readFileSync } = await import("node:fs");
    const WRITE = /\\`gh pr (create|edit|ready|reopen|merge|close|comment|review)\b/;
    for (const f of ["lib/orchestratorPrompts.ts", "lib/agents.ts"]) {
      const src = readFileSync(new URL(`../${f}`, import.meta.url), "utf8");
      for (const [i, line] of src.split("\n").entries()) {
        if (!WRITE.test(line)) continue;
        assert.match(
          line,
          /NEVER|blocked/,
          `${f}:${i + 1} instructs a denied shell command: ${line.slice(0, 120)}`
        );
      }
    }
  });
});
