/**
 * The repos / folders / workspaces group (M0-F9, D7 + D14).
 *
 * Every assertion runs against the isolated harness host, so a 200 is never
 * just "the route answered": the route wrapper validated the real payload
 * against its declared schema before shipping it, and a mismatch would have
 * been a 500. That is what satisfies D14's "one assertion per v2 endpoint that
 * its live response validates against its declared schema" — the checks below
 * then go further and pin what the payload actually says.
 *
 * Determinism: the repo fixture is a `git init` in a temp dir with one empty
 * commit on a branch called neither `main` nor `master`, so `default_base`
 * resolves to the same fallback whatever the runner's `init.defaultBranch` is,
 * and the branch list is exactly one known name. No network, no `gh`.
 *
 * Worktrees: every workspace this file creates is `use_worktree: false`, which
 * is a workspace running in the repo root — provisioning materialises nothing
 * on disk. The harness now redirects the worktrees root too
 * (STACKBOARD_WORKTREES), so a test that DID provision one would leave it in the
 * throwaway host dir rather than under the real ~/.stackboard/worktrees; keeping
 * these workspaces worktree-less is still the cheaper answer.
 */
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { after, before, describe, it } from "node:test";
import { BASE_URL, api, startHost, stopHost } from "../helpers/host.mjs";
import { seedRepo, seedTask } from "../helpers/seed.mjs";

/** The presentation check's pattern, applied to LIVE payload keys. */
const PRESENTATION = /display|formatted|_html|_text/i;

/** Epoch ms for 2001-09-09. Anything below it is a seconds value in disguise. */
const MS_FLOOR = 1_000_000_000_000;

/** Raw request — `api()` throws on non-2xx, and the error cases are the point. */
async function req(pathname, init = {}) {
  const res = await fetch(`${BASE_URL}${pathname}`, {
    ...init,
    headers: { "content-type": "application/json", ...init.headers },
  });
  const text = await res.text();
  let body;
  try {
    body = JSON.parse(text);
  } catch {
    body = text;
  }
  return { status: res.status, body };
}

/** Assert the v2 error shape, and that it carries the code we expect. */
function assertError(res, code) {
  assert.equal(
    res.body?.error?.code,
    code,
    `expected ${code}, got ${res.status}: ${JSON.stringify(res.body)}`
  );
  assert.equal(typeof res.body.error.message, "string");
}

function assertNoPresentationKeys(obj) {
  const bad = Object.keys(obj).filter((k) => PRESENTATION.test(k));
  assert.deepEqual(bad, [], `presentation-shaped key(s) on a live v2 payload: ${bad.join(", ")}`);
}

/** A throwaway git repo: one empty commit on a branch that is not main/master. */
function makeFixtureRepo() {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "sb-v2-repo-"));
  const git = (...args) =>
    execFileSync("git", ["-C", dir, "-c", "user.email=t@t.t", "-c", "user.name=t", ...args], {
      stdio: "pipe",
    });
  execFileSync("git", ["init", "-b", "fixture-base", dir], { stdio: "pipe" });
  git("commit", "--allow-empty", "-m", "fixture");
  return dir;
}

/**
 * A checkout whose ORIGIN is a bare repo under a different name — the shape
 * "Sync with Remote" exists for, minus GitHub: the local directory is
 * `old-name`, the remote says `<name>`. Offline and deterministic; the `gh`
 * path (which is what follows a GitHub rename redirect) is unreachable for a
 * file:// remote and falls back to the URL, which is the same answer.
 */
function makeRenamedRemoteRepo(name) {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), "sb-v2-rename-"));
  const bare = path.join(root, `${name}.git`);
  const source = makeFixtureRepo();
  const git = (dir, ...args) =>
    execFileSync("git", ["-C", dir, "-c", "user.email=t@t.t", "-c", "user.name=t", ...args], {
      stdio: "pipe",
    });
  execFileSync("git", ["init", "--bare", "-b", "fixture-base", bare], { stdio: "pipe" });
  git(source, "remote", "add", "origin", bare);
  git(source, "push", "origin", "fixture-base");
  fs.rmSync(source, { recursive: true, force: true });
  const clone = path.join(root, "old-name");
  execFileSync("git", ["clone", bare, clone], { stdio: "pipe" });
  return { root, clone, expected: path.join(root, name) };
}

describe("api/v2 repos, folders and workspaces", () => {
  let host;
  let fixtureDir;
  /** The repo registered from `fixtureDir` — created in the first repo test. */
  let repoId;

  before(async () => {
    host = await startHost();
    fixtureDir = makeFixtureRepo();
  });

  after(async () => {
    // Drop the registration BEFORE the directory, so no row is ever left
    // pointing at a path that no longer exists for a sibling file to trip on.
    if (repoId) await req(`/api/v2/repos/${repoId}`, { method: "DELETE" });
    if (fixtureDir) fs.rmSync(fixtureDir, { recursive: true, force: true });
    await stopHost(host);
  });

  // ── repos ───────────────────────────────────────────────────────────────

  describe("GET /api/v2/repos", () => {
    it("lists every configured repo as domain fields", async () => {
      const seeded = await seedRepo();
      const res = await req("/api/v2/repos");
      assert.equal(res.status, 200, `expected 200, got ${res.status}: ${JSON.stringify(res.body)}`);
      assert.ok(Array.isArray(res.body.items), "a bounded collection is { items: [...] }");

      const repo = res.body.items.find((r) => r.id === seeded.id);
      assert.ok(repo, `the seeded repo ${seeded.id} should be listed`);
      assert.deepEqual(
        Object.keys(repo).sort(),
        [
          "ci_ignore_checks",
          "color",
          "created_at",
          "current_branch",
          "default_base",
          "id",
          "name",
          "path",
          "remote_url",
          "ssh_host",
        ],
        "zod strips what a schema does not declare, so this is the whole surface"
      );
      assert.ok(repo.default_base.length > 0, "default_base is the D7 acceptance field");
      assert.ok(Array.isArray(repo.ci_ignore_checks));
      assertNoPresentationKeys(repo);
    });

    it("returns created_at in epoch MILLISECONDS, not the row's seconds", async () => {
      // repo.created_at defaults to SQLite's unixepoch() — seconds. Shipping it
      // raw would validate against `epochMs` happily and read as 1970 in Dart.
      const { items } = await api("/api/v2/repos");
      for (const repo of items) {
        assert.ok(
          repo.created_at > MS_FLOOR,
          `${repo.name}.created_at is ${repo.created_at} — that is seconds, not milliseconds`
        );
      }
    });

    it("is the only repo collection — the legacy route is retired", async () => {
      const legacy = await req("/api/repos");
      assert.equal(legacy.status, 404, "M1-F22 deleted app/api/repos/route.ts");
    });
  });

  describe("POST /api/v2/repos", () => {
    it("registers a checkout and returns it", async () => {
      const res = await req("/api/v2/repos", {
        method: "POST",
        body: JSON.stringify({ path: fixtureDir }),
      });
      assert.equal(res.status, 200, `expected 200, got ${res.status}: ${JSON.stringify(res.body)}`);
      repoId = res.body.id;

      // `addRepo` resolve()s the path — it does not realpath() it, so a macOS
      // /var/folders symlink stays exactly as it was handed in.
      assert.equal(res.body.path, path.resolve(fixtureDir));
      assert.equal(res.body.name, path.basename(fixtureDir));
      // Neither `main` nor `master` exists in the fixture, so detection falls
      // through to its fixed default — the same answer on every runner.
      assert.equal(res.body.default_base, "main");
      assert.equal(res.body.remote_url, null, "the fixture has no origin");
      assert.equal(res.body.ssh_host, null);
      assert.deepEqual(res.body.ci_ignore_checks, []);
      assert.ok(res.body.created_at > MS_FLOOR);
    });

    it("is idempotent on the same path", async () => {
      const res = await req("/api/v2/repos", {
        method: "POST",
        body: JSON.stringify({ path: fixtureDir }),
      });
      assert.equal(res.status, 200);
      assert.equal(res.body.id, repoId, "re-registering returns the existing repo, not a second one");
    });

    it("rejects a path that is not a git repo", async () => {
      const notARepo = fs.mkdtempSync(path.join(os.tmpdir(), "sb-v2-notrepo-"));
      try {
        const res = await req("/api/v2/repos", {
          method: "POST",
          body: JSON.stringify({ path: notARepo }),
        });
        assert.equal(res.status, 400);
        assertError(res, "invalid_request");
      } finally {
        fs.rmSync(notARepo, { recursive: true, force: true });
      }
    });

    it("validates the request body the way it validates responses", async () => {
      const res = await req("/api/v2/repos", { method: "POST", body: JSON.stringify({}) });
      assert.equal(res.status, 400);
      assertError(res, "invalid_request");
      assert.ok(
        res.body.error.details.some((d) => d.path === "path"),
        `zod issues should name the failing path: ${JSON.stringify(res.body.error.details)}`
      );
    });
  });

  describe("GET /api/v2/repos/{id}", () => {
    it("returns one repo", async () => {
      const res = await req(`/api/v2/repos/${repoId}`);
      assert.equal(res.status, 200);
      assert.equal(res.body.id, repoId);
    });

    it("404s an id that is not registered", async () => {
      const res = await req("/api/v2/repos/99999999");
      assert.equal(res.status, 404);
      assertError(res, "not_found");
    });

    it("400s a non-numeric id instead of blowing up on the bind", async () => {
      const res = await req("/api/v2/repos/not-a-number");
      assert.equal(res.status, 400);
      assertError(res, "invalid_request");
    });
  });

  describe("POST /api/v2/repos/scan", () => {
    // The walk swallows a missing directory, so without this a fresh Mac with
    // no ~/dev answered "Added 0, skipped 0." and looked like it had no repos.
    it("names a parent directory that does not exist instead of answering empty", async () => {
      const missing = path.join(os.tmpdir(), `sb-v2-no-such-dir-${process.pid}-${Date.now()}`);
      const res = await req("/api/v2/repos/scan", {
        method: "POST",
        body: JSON.stringify({ parent_dir: missing }),
      });
      assert.equal(res.status, 400);
      assertError(res, "invalid_request");
      assert.match(res.body.error.message, /does not exist/);
    });

    it("still answers an empty 200 for a directory with no repos", async () => {
      const empty = fs.mkdtempSync(path.join(os.tmpdir(), "sb-v2-scan-empty-"));
      try {
        const res = await req("/api/v2/repos/scan", {
          method: "POST",
          body: JSON.stringify({ parent_dir: empty }),
        });
        assert.equal(res.status, 200);
        assert.deepEqual(res.body, { added: [], skipped: [] });
      } finally {
        fs.rmSync(empty, { recursive: true, force: true });
      }
    });
  });

  describe("PATCH /api/v2/repos/{id}", () => {
    it("sets the colour and the CI blacklist", async () => {
      const res = await req(`/api/v2/repos/${repoId}`, {
        method: "PATCH",
        body: JSON.stringify({ color: "#6aa9ff", ci_ignore_checks: ["Jira Ticket Validate"] }),
      });
      assert.equal(res.status, 200);
      assert.equal(res.body.color, "#6aa9ff");
      assert.deepEqual(res.body.ci_ignore_checks, ["Jira Ticket Validate"]);
    });

    it("is partial — an absent key is left alone", async () => {
      // The behaviour v2 deliberately does NOT inherit: the legacy route clears
      // `color` whenever the body has no valid hex string, so this exact request
      // wipes the tint there. Here it must not.
      const res = await req(`/api/v2/repos/${repoId}`, {
        method: "PATCH",
        body: JSON.stringify({ ci_ignore_checks: [] }),
      });
      assert.equal(res.status, 200);
      assert.deepEqual(res.body.ci_ignore_checks, []);
      assert.equal(res.body.color, "#6aa9ff", "editing the blacklist must not clear the colour");
    });

    it("clears the colour on an explicit null", async () => {
      const res = await req(`/api/v2/repos/${repoId}`, {
        method: "PATCH",
        body: JSON.stringify({ color: null }),
      });
      assert.equal(res.status, 200);
      assert.equal(res.body.color, null);
    });

    it("rejects a malformed colour rather than silently clearing it", async () => {
      const res = await req(`/api/v2/repos/${repoId}`, {
        method: "PATCH",
        body: JSON.stringify({ color: "blurple" }),
      });
      assert.equal(res.status, 400);
      assertError(res, "invalid_request");
    });
  });

  describe("GET /api/v2/repos/{id}/branches", () => {
    it("returns that repo's branches and its current one", async () => {
      const res = await req(`/api/v2/repos/${repoId}/branches`);
      assert.equal(res.status, 200, `expected 200, got ${res.status}: ${JSON.stringify(res.body)}`);
      assert.deepEqual(res.body.items, ["fixture-base"]);
      assert.equal(res.body.current_branch, "fixture-base");
    });

    it("404s a repo that is not registered", async () => {
      const res = await req("/api/v2/repos/99999999/branches");
      assert.equal(res.status, 404);
      assertError(res, "not_found");
    });
  });

  describe("POST /api/v2/repos/{id}/sync", () => {
    it("renames the checkout to what the remote calls it, and fast-forwards", async () => {
      const fixture = makeRenamedRemoteRepo("integrations-fixture");
      let id;
      try {
        const registered = await req("/api/v2/repos", {
          method: "POST",
          body: JSON.stringify({ path: fixture.clone }),
        });
        assert.equal(registered.status, 200, JSON.stringify(registered.body));
        id = registered.body.id;
        assert.equal(registered.body.name, "old-name");

        const res = await req(`/api/v2/repos/${id}/sync`, { method: "POST" });
        assert.equal(res.status, 200, JSON.stringify(res.body));
        assert.equal(res.body.renamed, true, "the remote names it something else");
        assert.equal(res.body.previous_path, fixture.clone);
        assert.equal(res.body.repo.path, fixture.expected);
        assert.equal(res.body.repo.name, "integrations-fixture");
        assert.equal(res.body.branch, "fixture-base", "the remote's HEAD, not a guess");
        assert.deepEqual(res.body.warnings, [], "nothing should have been skipped");
        assert.ok(fs.existsSync(path.join(fixture.expected, ".git")), "the directory moved");
        assert.ok(!fs.existsSync(fixture.clone), "and nothing is left at the old name");

        // Idempotent: the second sync has nothing to rename and says so.
        const again = await req(`/api/v2/repos/${id}/sync`, { method: "POST" });
        assert.equal(again.status, 200, JSON.stringify(again.body));
        assert.equal(again.body.renamed, false);
        assert.equal(again.body.previous_path, fixture.expected);

        // An origin re-pointed by hand — the repo moved owners, same name — is
        // adopted too: the cached remote_url picks a session's gh account.
        const moved = path.join(fixture.root, "moved", "integrations-fixture.git");
        fs.mkdirSync(path.dirname(moved));
        execFileSync("git", ["clone", "-q", "--bare", path.join(fixture.root, "integrations-fixture.git"), moved], { stdio: "pipe" });
        execFileSync("git", ["-C", fixture.expected, "remote", "set-url", "origin", moved], { stdio: "pipe" });
        const third = await req(`/api/v2/repos/${id}/sync`, { method: "POST" });
        assert.equal(third.status, 200, JSON.stringify(third.body));
        assert.equal(third.body.renamed, false, "same name, nothing to move");
        assert.equal(third.body.repo.remote_url, moved, "the new origin is the cached one now");
      } finally {
        if (id) await req(`/api/v2/repos/${id}`, { method: "DELETE" });
        fs.rmSync(fixture.root, { recursive: true, force: true });
      }
    });

    it("is a 404 for a repo that is not registered", async () => {
      assertError(await req("/api/v2/repos/999999/sync", { method: "POST" }), "not_found");
    });
  });

  // ── folders ─────────────────────────────────────────────────────────────

  describe("folders round-trip", () => {
    let folderId;

    it("creates one", async () => {
      const res = await req("/api/v2/folders", {
        method: "POST",
        body: JSON.stringify({ name: "  M0-F9 fixture  ", color: "var(--color-accent)" }),
      });
      assert.equal(res.status, 200, `expected 200, got ${res.status}: ${JSON.stringify(res.body)}`);
      folderId = res.body.id;
      assert.equal(res.body.name, "M0-F9 fixture", "the body schema trims");
      assert.equal(res.body.color, "var(--color-accent)");
      assert.equal(typeof res.body.position, "number");
      assert.ok(res.body.created_at > MS_FLOOR, "folder.created_at is seconds in the row too");
      assertNoPresentationKeys(res.body);
    });

    it("reads it back, in the collection and on its own", async () => {
      const list = await req("/api/v2/folders");
      assert.equal(list.status, 200);
      assert.ok(
        list.body.items.some((f) => f.id === folderId),
        "the new folder should be in the collection"
      );

      const one = await req(`/api/v2/folders/${folderId}`);
      assert.equal(one.status, 200);
      assert.deepEqual(Object.keys(one.body).sort(), [
        "color",
        "created_at",
        "id",
        "name",
        "position",
      ]);
    });

    it("updates it", async () => {
      const res = await req(`/api/v2/folders/${folderId}`, {
        method: "PATCH",
        body: JSON.stringify({ name: "M0-F9 renamed", position: 42 }),
      });
      assert.equal(res.status, 200);
      assert.equal(res.body.name, "M0-F9 renamed");
      assert.equal(res.body.position, 42);
      assert.equal(res.body.color, "var(--color-accent)", "PATCH is partial");
    });

    it("deletes it", async () => {
      const res = await req(`/api/v2/folders/${folderId}`, { method: "DELETE" });
      assert.equal(res.status, 200);
      assert.deepEqual(res.body, { deleted: true });

      const gone = await req(`/api/v2/folders/${folderId}`);
      assert.equal(gone.status, 404);
      assertError(gone, "not_found");
    });

    it("404s a second delete", async () => {
      const res = await req(`/api/v2/folders/${folderId}`, { method: "DELETE" });
      assert.equal(res.status, 404);
      assertError(res, "not_found");
    });

    it("rejects a blank name", async () => {
      const res = await req("/api/v2/folders", {
        method: "POST",
        body: JSON.stringify({ name: "   ", color: "#fff" }),
      });
      assert.equal(res.status, 400);
      assertError(res, "invalid_request");
    });

    it("is the only folder collection — the legacy route is retired", async () => {
      const legacy = await req("/api/folders");
      assert.equal(legacy.status, 404, "M1-F22 deleted app/api/folders/route.ts");
    });
  });

  // ── workspaces ──────────────────────────────────────────────────────────

  describe("workspaces", () => {
    let taskId;
    let workspaceId;
    let seededRepoId;

    before(async () => {
      const seeded = await seedRepo();
      seededRepoId = seeded.id;
      // No repos at creation — attaching one through v2 is what is under test.
      taskId = (await seedTask({ title: "M0-F9 workspace fixture" })).id;
    });

    it("attaches a repo to a task", async () => {
      const res = await req("/api/v2/workspaces", {
        method: "POST",
        body: JSON.stringify({ task_id: taskId, repo_id: seededRepoId, use_worktree: false }),
      });
      assert.equal(res.status, 200, `expected 200, got ${res.status}: ${JSON.stringify(res.body)}`);
      workspaceId = res.body.id;

      assert.deepEqual(Object.keys(res.body).sort(), [
        "base_branch",
        "branch_name",
        "id",
        "is_primary",
        "repo_id",
        "repo_name",
        "repo_ssh_host",
        "status",
        "task_id",
        "use_worktree",
        "worktree_path",
      ]);
      assert.equal(res.body.task_id, taskId);
      assert.equal(res.body.repo_id, seededRepoId);
      assert.equal(res.body.is_primary, true, "the first workspace on a task is elected primary");
      assert.equal(res.body.use_worktree, false, "SQLite 0/1 is normalised to a real boolean");
      assert.equal(
        res.body.status,
        "created",
        "provisioning runs on attach; a repo-root workspace needs no worktree"
      );
      assert.equal(res.body.worktree_path, null);
      assertNoPresentationKeys(res.body);
    });

    it("shows up on the task the whole UI renders from", async () => {
      // The acceptance criterion: a v2 write lands in the same model every
      // screen renders from, not in a parallel one.
      const task = await api(`/api/v2/tasks/${taskId}`);
      const ws = task.workspaces.find((w) => w.id === workspaceId);
      assert.ok(ws, `workspace ${workspaceId} should be visible on the task read`);
      assert.equal(ws.repo_id, seededRepoId);
      assert.equal(ws.is_primary, true, "the wire normalises SQLite's 0/1 to a boolean");
    });

    it("is idempotent — re-attaching the same repo returns the same workspace", async () => {
      const res = await req("/api/v2/workspaces", {
        method: "POST",
        body: JSON.stringify({ task_id: taskId, repo_id: seededRepoId, use_worktree: false }),
      });
      assert.equal(res.status, 200);
      assert.equal(res.body.id, workspaceId);
    });

    it("lists workspaces, and filters by task", async () => {
      const all = await req("/api/v2/workspaces");
      assert.equal(all.status, 200);
      assert.ok(all.body.items.some((w) => w.id === workspaceId));

      const scoped = await req(`/api/v2/workspaces?task_id=${taskId}`);
      assert.equal(scoped.status, 200);
      assert.ok(scoped.body.items.length > 0);
      assert.ok(
        scoped.body.items.every((w) => w.task_id === taskId),
        "?task_id= must not leak another task's workspaces"
      );
    });

    it("reads one on its own", async () => {
      const res = await req(`/api/v2/workspaces/${workspaceId}`);
      assert.equal(res.status, 200);
      assert.equal(res.body.id, workspaceId);
      assert.equal(res.body.repo_name.length > 0, true);
    });

    it("404s an unknown task, repo or workspace", async () => {
      const badTask = await req("/api/v2/workspaces", {
        method: "POST",
        body: JSON.stringify({ task_id: 99999999, repo_id: seededRepoId }),
      });
      assert.equal(badTask.status, 404);
      assertError(badTask, "not_found");

      const badRepo = await req("/api/v2/workspaces", {
        method: "POST",
        body: JSON.stringify({ task_id: taskId, repo_id: 99999999 }),
      });
      assert.equal(badRepo.status, 404);
      assertError(badRepo, "not_found");

      const badWs = await req("/api/v2/workspaces/99999999");
      assert.equal(badWs.status, 404);
      assertError(badWs, "not_found");

      const badFilter = await req("/api/v2/workspaces?task_id=99999999");
      assert.equal(badFilter.status, 404, "a filter naming a task that does not exist is a 404");
    });

    it("refuses to deregister a repo that still has a workspace attached", async () => {
      // workspace.repo_id is ON DELETE RESTRICT — a 409, not a 500.
      const res = await req(`/api/v2/repos/${seededRepoId}`, { method: "DELETE" });
      assert.equal(res.status, 409, `expected 409, got ${res.status}: ${JSON.stringify(res.body)}`);
      assertError(res, "conflict");

      const still = await req(`/api/v2/repos/${seededRepoId}`);
      assert.equal(still.status, 200, "the failed delete must not have removed the repo");
    });

    it("detaches, and the detach is visible on the task too", async () => {
      const res = await req(`/api/v2/workspaces/${workspaceId}`, { method: "DELETE" });
      assert.equal(res.status, 200);
      assert.deepEqual(res.body, { deleted: true });

      const gone = await req(`/api/v2/workspaces/${workspaceId}`);
      assert.equal(gone.status, 404);

      const task = await api(`/api/v2/tasks/${taskId}`);
      assert.ok(
        !task.workspaces.some((w) => w.id === workspaceId),
        "the task read should no longer carry the detached workspace"
      );
    });
  });

  // ── the phase-wide promise ──────────────────────────────────────────────

  it("deregisters a repo once nothing references it", async () => {
    // Done last: it is also the DELETE /api/v2/repos/{id} happy path, and it
    // leaves the fixture repo unregistered for the file's own teardown.
    const res = await req(`/api/v2/repos/${repoId}`, { method: "DELETE" });
    assert.equal(res.status, 200, `expected 200, got ${res.status}: ${JSON.stringify(res.body)}`);
    assert.deepEqual(res.body, { deleted: true });

    const gone = await req(`/api/v2/repos/${repoId}`);
    assert.equal(gone.status, 404);
    repoId = null;
  });
});
