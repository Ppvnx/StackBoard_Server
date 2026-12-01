/**
 * The worktrees root is isolated like every other ~/.stackboard path.
 *
 * The bug this pins is destructive, not cosmetic. `gcOrphanWorktrees` lists the
 * worktrees root and treats every directory with no matching workspace row as an
 * orphan — killing the processes running there and removing the directory. A
 * test host runs on an EMPTY temp DB, so if it can see the real root, every live
 * worktree on the board reads as an orphan: `npm test` would SIGTERM every
 * running agent session and delete its checkout.
 *
 * Static checks, deliberately: the destructive path is the one thing that must
 * not be exercised to be verified.
 */
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { dirname, join } from "node:path";

const root = join(dirname(fileURLToPath(import.meta.url)), "..");
const read = (f) => readFileSync(join(root, f), "utf8");

describe("worktrees root isolation", () => {
  it("resolves the root through an env override, like STACKBOARD_DB", () => {
    assert.match(
      read("lib/git.ts"),
      /WORKTREES_ROOT\s*=\s*\n?\s*process\.env\.STACKBOARD_WORKTREES/,
      "lib/git.ts must let the worktrees root be redirected"
    );
  });

  it("has exactly one place that computes the local root", () => {
    // The redirect was missed for as long as it was because gcOrphanWorktrees
    // recomputed `join(homedir(), ".stackboard", "worktrees")` for itself. A
    // second copy is a second thing to forget.
    for (const f of ["lib/git.ts", "lib/tasks.ts", "lib/repos.ts", "lib/columns.ts"]) {
      const copies = (read(f).match(/join\(homedir\(\),\s*"\.stackboard",\s*"worktrees"\)/g) ?? []).length;
      const allowed = f === "lib/git.ts" ? 1 : 0;
      assert.equal(
        copies,
        allowed,
        `${f} recomputes the worktrees root — import WORKTREES_ROOT from lib/git instead`
      );
    }
  });

  it("redirects the root in the test harness", () => {
    const harness = read("test/helpers/host.mjs");
    assert.ok(
      /STACKBOARD_WORKTREES:\s*path\.join\(DIR,/.test(harness),
      "the throwaway host must point the worktrees root at its own dir"
    );
  });
});
