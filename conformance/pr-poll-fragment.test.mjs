/**
 * The two GraphQL fragments `lib/poller.ts` fetches PRs with, and which pass
 * takes which.
 *
 * Source-level on purpose: the thing worth guarding is a COST, and a cost does
 * not show up in any behavioural test — a slim fragment that quietly regrows a
 * connection still returns correct data, just a hundred times dearer, and past
 * ~100 PRs in a batch GitHub answers HTTP 504 instead, which
 * `bulkFetchPrsWithToken` swallows (`catch { return out; }`). The failure is
 * then "tracked PRs silently never update", every tick, forever. Measured
 * against the real API: 100 full fragments = 504; 100 slim = 2 rate-limit
 * points of the hour's 5000, in 3.6s.
 */
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { describe, it } from "node:test";

const src = readFileSync(new URL("../lib/poller.ts", import.meta.url), "utf8");

/** The body of a `const NAME = \`…\`;` template literal. */
function fragment(name) {
  const m = src.match(new RegExp(`const ${name} = \`([\\s\\S]*?)\`;`));
  assert.ok(m, `${name} is gone from lib/poller.ts`);
  return m[1];
}

/** The body of `[async ]function NAME(…) { … }`, to its closing brace at col 0. */
function fn(name) {
  const m = src.match(new RegExp(`(?:async )?function ${name}\\([\\s\\S]*?\\n\\}`));
  assert.ok(m, `${name} is gone from lib/poller.ts`);
  return m[0];
}

// The four nested connections that make the full fragment expensive.
const COSTLY = ["reviews(", "comments(", "reviewThreads(", "statusCheckRollup"];

describe("PR poll fragments", () => {
  it("the slim fragment carries every field a tracked PR renders", () => {
    const slim = fragment("PR_FIELDS_SLIM");
    // `_TrackedRow` / `_TrackedPrRow` (flutter_client) + `needsPoll` here.
    for (const field of [
      "number",
      "state",
      "title",
      "mergedAt",
      "closedAt", // needsPoll's close-window
      "isDraft",
      "author",
      "labels(",
      "committedDate", // "updated X ago"
    ]) {
      assert.ok(slim.includes(field), `PR_FIELDS_SLIM lost ${field}`);
    }
  });

  it("the slim fragment carries NONE of the costly connections", () => {
    const slim = fragment("PR_FIELDS_SLIM");
    for (const c of COSTLY) {
      assert.ok(
        !slim.includes(c),
        `PR_FIELDS_SLIM grew ${c} — 100 tracked PRs in one batch then 504s and ` +
          `tickTrackedPrs silently fetches nothing. A tracked PR drives nothing, ` +
          `so nothing reads it; put it in PR_FIELDS_FULL if an OWNED rule needs it.`
      );
    }
  });

  it("the full fragment keeps them — the owned rules diff all four", () => {
    const full = fragment("PR_FIELDS_FULL");
    for (const c of COSTLY) assert.ok(full.includes(c), `PR_FIELDS_FULL lost ${c}`);
  });

  it("the tracked pass fetches slim, and drives nothing", () => {
    // The tracked urls ride the owned batch's one `gh` call (`tickPrs`), each
    // with the SLIM fragment — the per-url `fieldsFor` is what keeps that so.
    const tick = fn("tickPrs");
    assert.match(tick, /slim\.has\(url\) \? PR_FIELDS_SLIM : PR_FIELDS_FULL/);
    // `task_tracking_pr` watches, it never owns: no column write, no diff, no
    // Auto Start rule may appear in the tracked pass (lib/db.ts, CLAUDE.md).
    for (const name of ["planTrackedPrs", "applyTrackedPrs"]) {
      const body = fn(name);
      for (const driver of ["diffPr", "setTaskColumn", "isAutoStartBusy", "fireCiFailures"]) {
        assert.ok(!body.includes(driver), `${name} must not call ${driver}`);
      }
    }
  });

  it("an owned PR a bot opened is demoted to tracked before it drives anything", () => {
    // ABC-1588: a session `edit`ed two scanner-bot PRs' titles, `edit` owns,
    // and the bot's drafts then drove the task. The typename is the only bot
    // signal GraphQL gives (login has no `[bot]`), so the fragment must ask it.
    assert.match(fragment("PR_FIELDS_FULL"), /author \{ __typename login \}/);
    const tick = fn("tickPrs");
    const demote = tick.indexOf('pr.author?.__typename === "Bot"');
    assert.ok(demote > 0, "tickPrs no longer demotes a bot-authored owned PR");
    assert.match(tick.slice(demote), /^[^]*?removeTaskPr\([^]*?attachPr\([^)]*"tracked"\)[^]*?continue;/);
    for (const driver of ["writePrSnapshot(", "diffPr(", "redByTask.set"]) {
      assert.ok(tick.indexOf(driver) > demote, `${driver} runs before the bot demotion`);
    }
  });
});
