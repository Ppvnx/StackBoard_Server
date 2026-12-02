/**
 * The read-only PR reviewer's worktree (lib/pr_review_task → workspace.detached_ref):
 * a worktree pinned, DETACHED, to `pull/<n>/head`, brought to the PR's current
 * tip on every provision, carrying the repo's auto-memory symlink.
 *
 * Driven through `POST /api/v2/workspaces`, the one route that provisions
 * without spawning a session (`startPrReview` launches the real `claude`
 * launcher, which a test cannot). The ref is set straight on the throwaway
 * host's row, the way test/pr-comment-queue seeds its rows — there is
 * deliberately no wire field for it. Fully offline: `origin` is a bare repo
 * on disk serving `refs/pull/1/head` the way GitHub does.
 */
import assert from "node:assert/strict";
import { after, before, describe, it } from "node:test";
import Database from "better-sqlite3";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { execFileSync } from "node:child_process";
import { BASE_URL, DB_PATH, startHost, stopHost } from "./helpers/host.mjs";

const git = (cwd, ...args) =>
  execFileSync("git", args, {
    cwd,
    encoding: "utf8",
    env: {
      ...process.env,
      GIT_AUTHOR_NAME: "harness",
      GIT_AUTHOR_EMAIL: "harness@example.invalid",
      GIT_COMMITTER_NAME: "harness",
      GIT_COMMITTER_EMAIL: "harness@example.invalid",
    },
  }).trim();

async function api(pathname, method = "GET", body) {
  const res = await fetch(`${BASE_URL}${pathname}`, {
    method,
    headers: { "content-type": "application/json" },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  const json = await res.json();
  assert.ok(res.ok, `${method} ${pathname} → ${res.status} ${JSON.stringify(json)}`);
  return json;
}

/** `~/.claude/projects/<encoded>` — lib/memory.ts's encodeCwd: `/` and `.` → `-`. */
const memoryDirFor = (p) =>
  path.join(os.homedir(), ".claude", "projects", p.replace(/[/.]/g, "-"));

/** Commit `file` on the `pr` branch of `work` and publish it as PR #1's head. */
function pushPrHead(work, file, contents) {
  git(work, "checkout", "-q", "pr");
  fs.writeFileSync(path.join(work, file), contents);
  git(work, "add", file);
  git(work, "commit", "-q", "-m", `pr: ${file}`);
  const sha = git(work, "rev-parse", "HEAD");
  git(work, "push", "-q", "-f", "origin", "pr:refs/pull/1/head");
  git(work, "checkout", "-q", "main");
  return sha;
}

describe("PR reviewer worktree — detached at pull/<n>/head", () => {
  let host, tmp, work, repo, task, worktreePath;
  before(async () => {
    host = await startHost();
    tmp = fs.mkdtempSync(path.join(os.tmpdir(), `sb-pr-review-wt-${process.pid}-`));
    const origin = path.join(tmp, "origin.git");
    work = path.join(tmp, "work");
    git(tmp, "init", "-q", "--bare", origin);
    fs.mkdirSync(work);
    git(work, "init", "-q", "-b", "main");
    fs.writeFileSync(path.join(work, "README.md"), "# fixture\n");
    git(work, "add", "README.md");
    git(work, "commit", "-q", "-m", "initial");
    git(work, "remote", "add", "origin", origin);
    git(work, "push", "-q", "origin", "main");
    git(work, "branch", "pr");
    repo = await api("/api/v2/repos", "POST", { path: work });
    task = await api("/api/v2/tasks", "POST", {
      title: "Review: fixture#1",
      jira_key: `SBPRWT${Date.now().toString(36).toUpperCase()}`,
      repo_ids: [repo.id],
      no_worktree_repo_ids: [repo.id],
    });
    const db = new Database(DB_PATH);
    try {
      db.prepare(
        `UPDATE workspace SET use_worktree = 1, detached_ref = 'pull/1/head' WHERE task_id = ?`
      ).run(task.id);
    } finally {
      db.close();
    }
  });
  after(async () => {
    await stopHost(host);
    for (const p of [worktreePath && memoryDirFor(worktreePath), work && memoryDirFor(work)]) {
      if (p) fs.rmSync(p, { recursive: true, force: true });
    }
    if (tmp) fs.rmSync(tmp, { recursive: true, force: true });
  });

  const provision = () =>
    api("/api/v2/workspaces", "POST", { task_id: task.id, repo_id: repo.id, use_worktree: true });

  it("provisions a detached worktree at the PR's head, with the memory symlink", async () => {
    const head = pushPrHead(work, "feature.txt", "v1\n");
    const ws = await provision();
    worktreePath = ws.worktree_path;
    assert.ok(worktreePath, "a worktree path");
    assert.ok(fs.existsSync(path.join(worktreePath, ".git")), "a real worktree");
    assert.equal(ws.branch_name, null, "no branch of its own");
    assert.equal(git(worktreePath, "rev-parse", "HEAD"), head);
    assert.equal(git(worktreePath, "branch", "--show-current"), "", "detached");
    assert.ok(
      fs.lstatSync(memoryDirFor(worktreePath)).isSymbolicLink(),
      "the repo's auto-memory is shared into the worktree"
    );
  });

  it("re-fetches and resets to the PR's new tip on the next provision", async () => {
    // Local junk in a read-only reviewer's tree is nobody's work — `-f` drops it.
    fs.writeFileSync(path.join(worktreePath, "README.md"), "scribbled\n");
    const head = pushPrHead(work, "feature.txt", "v2\n");
    await provision();
    assert.equal(git(worktreePath, "rev-parse", "HEAD"), head);
    assert.equal(git(worktreePath, "branch", "--show-current"), "", "still detached");
    assert.equal(fs.readFileSync(path.join(worktreePath, "README.md"), "utf8"), "# fixture\n");
    assert.equal(fs.readFileSync(path.join(worktreePath, "feature.txt"), "utf8"), "v2\n");
  });
});
