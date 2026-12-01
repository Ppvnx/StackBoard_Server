/**
 * The Orchestrator tab must open on work that is actually running.
 *
 * The tab auto-selects the first project, so whichever project `listProjects`
 * returns first IS the tab. Ordering by `updatedAt` alone made that seat
 * winnable by finished work: touching archived projects outranks one that has
 * merely been quietly building.
 *
 * That is not hypothetical. A migration filing 20 delivered epics into Done
 * bumped all 20 above the single building project, which sorted 21st of 24 — and
 * the tab opened on a done project, so the running one appeared to have vanished
 * from the board.
 *
 * Source-level, like the sibling orchestrator tests: calling listProjects needs
 * a live DB and a seeded epic set.
 */
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { dirname, join } from "node:path";

const root = join(dirname(fileURLToPath(import.meta.url)), "..", "..");
const read = (f) => readFileSync(join(root, f), "utf8");
const orchestrator = read("lib/orchestrator.ts");

/** The tail of listProjects, where the ordering is decided. */
const sortTail = (() => {
  const start = orchestrator.indexOf("export function listProjects");
  assert.ok(start > 0, "listProjects should exist");
  return orchestrator.slice(start).split("\n}\n")[0];
})();

describe("orchestrator project ordering", () => {
  it("ranks live projects above archived ones", () => {
    assert.match(
      sortTail,
      /status === "done"/,
      "the sort must demote done projects, or a finished one takes the tab"
    );
    assert.match(sortTail, /\.stopped/, "a stopped project is not live work either");
  });

  it("keeps recency as the tiebreak WITHIN a group", () => {
    // Demoting archived work must not cost the useful "most recent first"
    // behaviour among the projects that are actually running.
    assert.match(
      sortTail,
      /\|\|\s*b\.updatedAt - a\.updatedAt/,
      "recency must remain the secondary sort"
    );
  });

  it("does not order by recency alone", () => {
    // The exact regression: a bare recency sort.
    const bare = /return out\.sort\(\(a, b\) => b\.updatedAt - a\.updatedAt\);/;
    assert.equal(
      bare.test(sortTail),
      false,
      "recency-only ordering lets a bulk touch of archived projects bury the running one"
    );
  });
});
