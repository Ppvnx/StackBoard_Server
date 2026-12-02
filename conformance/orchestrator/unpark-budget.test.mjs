/**
 * Un-parking a card must reset its retry budgets WHEREVER the human drops it.
 *
 * The regression this pins produced a notification flood on a real build. A card
 * parked by a cap trip carries `escalated` + `parkReason` + a spent `respawns`.
 * Only the `in_progress` branch cleared them — but `in_progress` is the WRONG
 * place to drop anything past the worker: it respawns a worker onto a PR that is
 * already open, or onto work that is already merged. The correct un-park is the
 * card's real stage column (`in_review` for an open PR, `pending_done` for a
 * merged one), and those two branches launched the stage agent while leaving the
 * budget spent — so the first subsequent stage death tripped the cap again and
 * re-parked instantly. One "died N× without reporting" per relaunch, with no
 * escape but a detour through `in_progress` that spawns a throwaway worker.
 *
 * Source-level assertions, like the sibling orchestrator tests: exercising this
 * for real means a live event bus, a project, and a stage agent in a PTY.
 */
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { dirname, join } from "node:path";

const root = join(dirname(fileURLToPath(import.meta.url)), "..", "..");
const dispatch = readFileSync(join(root, "lib/orchestrator_dispatch.ts"), "utf8");

/** The body of the `task.column_changed` subscriber. */
const columnChangedBody = (() => {
  const start = dispatch.indexOf('eventBus.on("task.column_changed"');
  assert.ok(start > 0, "installOrchestratorDispatch should subscribe to task.column_changed");
  return dispatch.slice(start, dispatch.indexOf('\n  );', start));
})();

/** The body of `handBackToCascade`. */
const handBackBody = (() => {
  const start = dispatch.indexOf("function handBackToCascade");
  assert.ok(start > 0, "handBackToCascade should exist");
  const rest = dispatch.slice(start);
  return rest.slice(0, rest.indexOf("\n}\n"));
})();

/** The slice of the handler that runs for one target column, up to the next branch. */
const branchFor = (column) => {
  const start = columnChangedBody.indexOf(`p.column === ${column}`);
  assert.ok(start > 0, `the handler should branch on ${column}`);
  const rest = columnChangedBody.slice(start);
  const next = rest.indexOf("else if (p.column");
  return next > 0 ? rest.slice(0, next) : rest;
};

describe("orchestrator un-park budgets", () => {
  it("resets the RESPAWN budget, not just the escalation flag", () => {
    // Clearing escalated/parkReason alone makes the card *look* un-parked while
    // the counter that parked it is still at the cap — it re-parks on the very
    // next death. respawns is the one that actually trips.
    for (const field of ["respawns", "reviewAttempts", "verifyAttempts", "escalated", "parkReason"]) {
      assert.ok(
        new RegExp(`${field}:\\s*undefined`).test(handBackBody),
        `handBackToCascade must clear ${field} — otherwise the card re-parks on the next stage death`
      );
    }
  });

  it("hands the card back when it is dropped on in_review, not only in_progress", () => {
    assert.match(
      branchFor("REVIEW_COLUMN"),
      /isUnparkOf\(/,
      "dragging a parked card to in_review must reset its budgets before launching the reviewer"
    );
  });

  it("hands the card back when it is dropped on pending_done", () => {
    assert.match(
      branchFor("PENDING_COLUMN"),
      /isUnparkOf\(/,
      "dragging a parked card to pending_done must reset its budgets before launching the verifier"
    );
  });

  it("only resets on a move OUT of a parked column, on an escalated card", () => {
    // Without both gates the caps loosen mid-loop: a worker promoting its own
    // card to in_review, or a verify-fail bounce, would silently refill the
    // budget and the retry ceilings would never bite.
    const body = (() => {
      const start = dispatch.indexOf("function isUnparkOf");
      const rest = dispatch.slice(start);
      return rest.slice(0, rest.indexOf("\n}\n"));
    })();
    assert.match(body, /PARKED_COLUMNS\.has\(from\)/, "must require the move to come FROM a parked column");
    assert.match(body, /escalated/, "must require the card to have been parked by the cascade");
  });
});
