/**
 * The pr_review bot filter and its allowlist (`lib/poller.ts`).
 *
 * Source-level, like pr-poll-fragment.test.mjs, because the thing worth
 * guarding is a THREADING: `isAutomatedActor` is called from every author
 * filter in the pr_review walk (reviews, PR comments, inline review comments —
 * the third was added later and is exactly the kind of site that forgets a new
 * argument). A site that drops `botAllowlist` silently ignores sa-sage's
 * feedback again, and no behavioural test can reach it without GitHub.
 */
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { describe, it } from "node:test";

const src = readFileSync(new URL("../lib/poller.ts", import.meta.url), "utf8");

/** The predicate, lifted out of the TS source and made runnable. */
function predicate() {
  const m = src.match(
    /function isAutomatedActor\([\s\S]*?\n\): boolean \{([\s\S]*?)\n\}/
  );
  assert.ok(m, "isAutomatedActor is gone from lib/poller.ts");
  return new Function("author", "allowlist = []", m[1]);
}

describe("pr_review bot allowlist", () => {
  it("every author filter passes the allowlist", () => {
    const calls = src.match(/isAutomatedActor\([^)]*\)\)/g) ?? [];
    assert.equal(calls.length, 3, "expected 3 author filters in the walk");
    for (const c of calls) {
      assert.match(c, /, botAllowlist\)/, `${c} drops the allowlist`);
    }
  });

  it("filters bots but not humans or allowlisted logins", () => {
    const isAutomated = predicate();
    const bot = { login: "dependabot", __typename: "Bot" };
    const sage = { login: "sa-sage", __typename: "Bot" };
    assert.equal(isAutomated({ login: "octocat", __typename: "User" }, []), false);
    assert.equal(isAutomated(bot, []), true);
    assert.equal(isAutomated(bot, ["sa-sage"]), true);
    assert.equal(isAutomated(sage, []), true);
    assert.equal(isAutomated(sage, ["sa-sage"]), false);
    // Typed by hand: case and the REST `[bot]` suffix must not matter.
    assert.equal(isAutomated({ login: "SA-Sage[bot]", __typename: "Bot" }, [" Sa-Sage "]), false);
    // A deleted actor (no login) is never matched by a blank entry.
    assert.equal(isAutomated({ __typename: "Bot" }, [""]), true);
  });

  it("the pr_review builtin ships sa-sage", () => {
    const agents = readFileSync(new URL("../lib/agents.ts", import.meta.url), "utf8");
    assert.match(agents, /bot_allowlist: \["sa-sage"\]/);
    assert.match(agents, /botAllowlist: PR_REVIEW_DEFAULTS\.bot_allowlist/);
    // A pr_review flow persisted before this key existed holds no allowlist —
    // the poller must fall back to the code default, not an empty list.
    assert.match(src, /conditions\?\.botAllowlist\?\.length/);
    assert.match(src, /: PR_REVIEW_DEFAULTS\.bot_allowlist;/);
  });
});
