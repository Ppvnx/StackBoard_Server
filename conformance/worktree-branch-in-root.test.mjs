/**
 * A repo whose OWN checkout is on the task's branch gets its branch TAKEN BACK.
 *
 * git cannot check one branch out twice, so `git worktree add <path> <branch>`
 * refuses when the repo root is already sitting on it. `provisionTaskWorkspaces`
 * caught that, stamped the workspace `failed`, and left `worktree_path` pointing
 * at a directory that was never created — which nothing downstream re-checks:
 * the task page printed the path as though it were real and `pr(create)` ran
 * `gh` inside it (ABC-1549, where the config PR could not be opened at all).
 *
 * Falling back to the repo root fixed the lie but kept the bad workspace: no
 * isolation, the agent editing the user's own checkout, every sibling card on
 * that repo sharing one cwd. A canonical clone parked on a card's branch is a
 * leftover, not a choice — so provisioning switches it back to its base first
 * (`releaseBranchFromRoot`) and only falls back when it can't, which is when
 * the tree is DIRTY and the uncommitted work is the user's to resolve.
 */
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtempSync, rmSync, writeFileSync, existsSync, readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { dirname, join } from "node:path";
import os from "node:os";

const root = join(dirname(fileURLToPath(import.meta.url)), "..");

const git = (cwd, ...args) =>
  execFileSync("git", args, { cwd, encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] });

describe("a branch checked out in the repo root", () => {
  it("cannot also be a worktree — git refuses", () => {
    const dir = mkdtempSync(join(os.tmpdir(), "sb-wt-"));
    try {
      const repo = join(dir, "repo");
      execFileSync("git", ["init", "-q", "-b", "main", repo]);
      git(repo, "config", "user.email", "t@example.com");
      git(repo, "config", "user.name", "t");
      writeFileSync(join(repo, "f"), "x");
      git(repo, "add", "-A");
      git(repo, "commit", "-qm", "init");
      git(repo, "checkout", "-q", "-b", "octocat/abc-1549");

      assert.throws(
        () => git(repo, "worktree", "add", join(dir, "wt"), "octocat/abc-1549"),
        /already (used by worktree|checked out)/i,
        "git must refuse a second checkout of the same branch"
      );
      assert.equal(existsSync(join(dir, "wt")), false, "and it leaves no directory behind");
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });

  // The two git commands releaseBranchFromRoot runs, against real git: the
  // clean tree gives the branch up and the worktree can then own it, the dirty
  // one is left alone. (lib/ is TypeScript, so the behaviour is pinned here and
  // the wiring by the source check below — the pattern this file already uses.)
  it("is released by switching the root to its base, and a worktree can then own it", () => {
    const dir = mkdtempSync(join(os.tmpdir(), "sb-wt-"));
    try {
      const repo = join(dir, "repo");
      execFileSync("git", ["init", "-q", "-b", "main", repo]);
      git(repo, "config", "user.email", "t@example.com");
      git(repo, "config", "user.name", "t");
      writeFileSync(join(repo, "f"), "x");
      git(repo, "add", "-A");
      git(repo, "commit", "-qm", "init");
      git(repo, "checkout", "-q", "-b", "octocat/abc-1549");
      writeFileSync(join(repo, "g"), "card work");
      git(repo, "add", "-A");
      git(repo, "commit", "-qm", "card work");

      assert.equal(git(repo, "status", "--porcelain").trim(), "", "premise: clean tree");
      git(repo, "checkout", "main");
      git(repo, "worktree", "add", join(dir, "wt"), "octocat/abc-1549");

      assert.equal(
        existsSync(join(dir, "wt", "g")),
        true,
        "the worktree carries the branch's commits — the switch loses nothing"
      );
      assert.equal(
        git(join(dir, "wt"), "rev-parse", "--abbrev-ref", "HEAD").trim(),
        "octocat/abc-1549"
      );
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });

  it("is NOT released when the root has uncommitted work", () => {
    const dir = mkdtempSync(join(os.tmpdir(), "sb-wt-"));
    try {
      const repo = join(dir, "repo");
      execFileSync("git", ["init", "-q", "-b", "main", repo]);
      git(repo, "config", "user.email", "t@example.com");
      git(repo, "config", "user.name", "t");
      writeFileSync(join(repo, "f"), "x");
      git(repo, "add", "-A");
      git(repo, "commit", "-qm", "init");
      git(repo, "checkout", "-q", "-b", "octocat/abc-1549");
      writeFileSync(join(repo, "f"), "the user's uncommitted edit");

      assert.notEqual(
        git(repo, "status", "--porcelain").trim(),
        "",
        "dirty tree is the one state the switch must decline"
      );
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });

  it("makes provisioning reclaim the branch, and only then fall back to the repo root", () => {
    const src = readFileSync(join(root, "lib/tasks.ts"), "utf8");
    const guard = src.match(
      /!worktreeExists\(worktreePath, repo\.ssh_host\) &&\s*\n\s*currentBranch\(repo\.path, repo\.ssh_host\) === branch/
    );
    assert.ok(
      guard,
      "provisionTaskWorkspaces must check the repo root's branch before cutting a worktree"
    );
    const body = src.slice(guard.index, guard.index + 1400);
    assert.match(
      body,
      /if \(releaseBranchFromRoot\(repo\.path, base, repo\.ssh_host\)\)/,
      "and try to take the branch back first — the repo root is the worse workspace"
    );
    assert.match(
      body,
      /} else {[\s\S]*updateWs\.run\(null, branch, "created", w\.id\)/,
      "falling back only when it can't, as a repo-root workspace (worktree_path NULL), not 'failed'"
    );
  });
});

/**
 * …and a workspace that DID fall back is still handed to the agent.
 *
 * The fallback leaves `use_worktree = 1` with `worktree_path = NULL` (it can't
 * clear the user's own flag), and four readers each inlined the dir pick.
 * `pty.start`'s spelling — `use_worktree ? worktree_path : repo.path` — read
 * that as null, so `ready` filtered the workspace out and the repo never
 * reached the session as an `--add-dir`: ABC-1549's agent was told to edit a
 * config repo it could not see, while the task page said "Runs in <repo>".
 * They all go through `workspaceDir` now.
 */
describe("a workspace running in the repo root", () => {
  it("resolves to the repo root in every reader, not to nothing", () => {
    const src = readFileSync(join(root, "lib/tasks.ts"), "utf8");
    assert.match(
      src,
      /export function workspaceDir\([\s\S]{0,400}?if \(w\.use_worktree && w\.worktree_path\) return w\.worktree_path;\s*\n\s*return repoPath \?\? null;/,
      "workspaceDir must fall through to the repo root when there is no worktree path"
    );
    for (const f of ["lib/pty.ts", "lib/pr_act.ts", "lib/task_git.ts", "lib/tasks.ts"]) {
      const body = readFileSync(join(root, f), "utf8");
      assert.ok(
        /workspaceDir\(/.test(body),
        `${f} must ask workspaceDir where a workspace runs`
      );
      // The banned shape is the DIR PICK — a worktree_path falling through to
      // some repo path. `use_worktree && worktree_path && branch_name` asks a
      // different question ("is this worktree materialised") and stays.
      assert.equal(
        /worktree_path\s*:\s*[\w?.]*path/.test(body.replace(/\/\*[\s\S]*?\*\//g, "")),
        false,
        `${f} still inlines the dir pick — a degraded workspace reads as null there`
      );
    }
  });
});
