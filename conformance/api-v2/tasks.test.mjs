/**
 * The v2 tasks group (D7): the board resources of M0-F7 — tasks, columns and
 * dependency edges — and the per-task detail surface of M0-F8 below them.
 *
 * End-to-end against the isolated harness host, which is what makes these
 * assertions worth anything: the kit validates every response against its
 * declared schema before shipping it, so a 200 here means the live payload
 * satisfied `taskSchema` — a drift between the schema and what the route
 * actually returns is a 500, not a quietly wrong body.
 *
 * Deterministic by construction: the board fixtures are this checkout (a real
 * git repo, no network), attached WITHOUT a worktree so nothing is provisioned
 * or garbage-collected on disk, and Jira/Slack/GitHub are unconfigured on the
 * test host so every mirror call no-ops.
 *
 * The detail suites need one thing the board suites do not — a REAL provisioned
 * worktree, since "does the base resolve to the repo default rather than the
 * cut-point" has no falsifiable answer without one. That fixture builds its own
 * throwaway `git init` repo, adopts a pid-unique key so its worktree root can
 * never collide with the real board's, and removes every trace of itself
 * (worktree, repo dir, the two ~/.claude/projects entries provisioning lays
 * down) so a second run starts exactly where the first did.
 */
import assert from "node:assert/strict";
import Database from "better-sqlite3";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { after, before, describe, it } from "node:test";
import { BASE_URL, DB_PATH, api, startHost, stopHost } from "../helpers/host.mjs";
import { seedRepo, seedRun } from "../helpers/seed.mjs";

/** The presentation check's pattern, applied to LIVE payload keys. */
const PRESENTATION = /display|formatted|_html|_text/i;

/** The full declared surface of a task — pinned so a field cannot appear on
 *  the wire without this test being updated to say why. */
const TASK_KEYS = [
  "agent",
  "archived",
  "auto_compact_mode",
  "auto_resume_suppressed",
  "claude_session_id",
  "column_id",
  "created_at",
  "depends_on",
  "description",
  "done_at",
  "first_in_progress_at",
  "folder_id",
  "github_label",
  "id",
  "idle_closed",
  "integration_branch",
  "jira_assignee_account_id",
  "jira_assignee_email",
  "jira_assignee_name",
  "jira_in_sprint",
  "jira_issue_type",
  "jira_key",
  "jira_parent_key",
  "judge_last_at",
  "judge_last_column",
  "judge_last_reason",
  "judge_last_source",
  "judge_mode",
  // M1-F4: the tool signature the task last SPAWNED with — what the per-task
  // Tools picker compares against to warn that a resume re-primes the cache.
  "last_launched_tools",
  "last_launched_with",
  // M1-F4: the user's newest prompt to this task's session.
  "last_user_prompt",
  "launcher_name",
  // The launcher this task would ACTUALLY spawn: `launcher_name` with the
  // default-launcher fallback AND its waterfall resolved. Derived per read, so
  // a waterfall alias fails over without a write.
  "launcher_resolved",
  "manager_mode",
  // M1-F3: the task's Orchestrator role, null for an ordinary task.
  "orchestrator",
  // When the user last opened the task; null = never, which the board badges
  // NEW. Only `builtin:jira-sync` can file a task that starts null.
  "seen_at",
  "slack_permalink",
  "title",
  // M1-F4: which MCP servers / Skills / Plugins this task overrides.
  "tool_overrides",
  "updated_at",
  "workspaces",
];

const WORKSPACE_KEYS = [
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
];

/** The ten real columns, in workflow order, and which ones are live lanes. */
const COLUMNS = [
  ["backlog", false],
  ["in_progress", true],
  ["awaiting_feedback", true],
  ["in_review", false],
  ["pending_done", false],
  ["awaiting_user_action", true],
  ["blocked", false],
  ["in_testing", true],
  ["done", false],
  ["obsolete", false],
];

/** Text staged and then flushed into the live fixture PTY, which echoes it. */
const FLUSHED_MESSAGE = "M0-F8-FLUSHED-INTO-THE-SESSION";
/** Text flushed while the agent is mid-turn — it waits out the turn. */
const MIDTURN_MESSAGE = "M0-F8-FLUSHED-AT-A-WORKING-AGENT";
/** A slash command flushed mid-turn — it does NOT wait out the turn. */
const COMMAND_MESSAGE = "/goal M0-F8-COMMAND-AT-A-WORKING-AGENT";
/** Text pasted straight into the composer, bypassing the queue. */
const INJECTED_MESSAGE = "M0-F8-INJECTED-INTO-THE-COMPOSER";
/** Text flushed right after the user SCROLLED the terminal. */
const SCROLLED_MESSAGE = "M0-F8-FLUSHED-AFTER-A-SCROLL";

/** Bounded poll — never a fixed sleep. Resolves on the first truthy result. */
async function until(fn, what, timeoutMs = 20_000) {
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    if (await fn()) return;
    if (Date.now() > deadline) throw new Error(`timed out after ${timeoutMs}ms waiting for ${what}`);
    await new Promise((r) => setTimeout(r, 100));
  }
}

/** A v2 request that does NOT throw on a non-2xx — the error shape is part of
 *  what is under test. */
async function v2(pathname, init = {}) {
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

/** Create a task through v2, attached to `repo` without a worktree. */
async function createTask(repo, title) {
  const { status, body } = await v2("/api/v2/tasks", {
    method: "POST",
    body: JSON.stringify({
      title,
      repo_ids: [repo.id],
      no_worktree_repo_ids: [repo.id],
    }),
  });
  assert.equal(status, 200, `create failed: ${JSON.stringify(body)}`);
  return body;
}

/**
 * Subscribe to the React UI's SSE hub, run `trigger`, and resolve with the
 * first `type` frame `match` accepts. Bounded by a timeout, so a write that
 * emits nothing fails this test instead of hanging the suite.
 */
async function eventFrom(type, match, trigger, timeoutMs = 20_000) {
  const abort = new AbortController();
  const timer = setTimeout(() => abort.abort(), timeoutMs);
  try {
    const res = await fetch(`${BASE_URL}/api/events/stream`, {
      signal: abort.signal,
      headers: { accept: "text/event-stream" },
    });
    assert.equal(res.status, 200);
    const reader = res.body.getReader();
    const decoder = new TextDecoder();
    let buf = "";
    let fired = false;
    for (;;) {
      const { value, done } = await reader.read();
      if (done) throw new Error("the event stream closed before the event arrived");
      buf += decoder.decode(value, { stream: true });
      let i;
      while ((i = buf.indexOf("\n\n")) >= 0) {
        const frame = buf.slice(0, i);
        buf = buf.slice(i + 2);
        const kind = /^event: (.+)$/m.exec(frame)?.[1];
        const data = /^data: (.+)$/m.exec(frame)?.[1];
        // The hub's readiness frame — the subscription is attached, so a write
        // made from here on cannot be missed. No sleep needed, and none used.
        if (kind === "ping" && !fired) {
          fired = true;
          await trigger();
          continue;
        }
        if (kind !== type || !data) continue;
        const payload = JSON.parse(data);
        if (match(payload)) return payload;
      }
    }
  } finally {
    clearTimeout(timer);
    abort.abort();
  }
}

describe("api/v2 tasks group", () => {
  let host;
  let repo;
  /** The task every read case inspects. Later cases mutate it in order. */
  let task;
  /** A second task, used as the blocker on the dependency edge. */
  let blocker;

  before(async () => {
    host = await startHost();
    repo = await seedRepo();
    task = await createTask(repo, "M0-F7 fixture");
    blocker = await createTask(repo, "M0-F7 blocker");
  });

  after(async () => {
    await stopHost(host);
  });

  // ── the board (M0-F7) ───────────────────────────────────────────────────

  describe("GET /api/v2/tasks", () => {
    it("returns the board's tasks, each validating against its schema", async () => {
      const { status, body } = await v2("/api/v2/tasks");
      // A payload that missed taskSchema would come back 500 from the wrapper.
      assert.equal(status, 200, `expected 200, got ${status}: ${JSON.stringify(body)}`);
      assert.ok(Array.isArray(body.items), "a bounded collection is { items: [...] }");
      assert.ok(!("next_cursor" in body), "the board is bounded — it is not paged");
      const mine = body.items.find((t) => t.id === task.id);
      assert.ok(mine, `the created task is not in the collection`);
      assert.deepEqual(Object.keys(mine).sort(), TASK_KEYS);
    });

    it("carries each task's column, workspaces and dependency edges", async () => {
      const { body } = await v2("/api/v2/tasks");
      const mine = body.items.find((t) => t.id === task.id);
      assert.equal(mine.column_id, "backlog");
      assert.equal(mine.workspaces.length, 1, "the attached repo rides along, not an N+1 fetch");
      const ws = mine.workspaces[0];
      assert.deepEqual(Object.keys(ws).sort(), WORKSPACE_KEYS);
      assert.equal(ws.repo_id, repo.id);
      assert.equal(ws.repo_name, repo.name);
      assert.equal(ws.is_primary, true, "0/1 is normalised to a real boolean");
      assert.equal(ws.use_worktree, false);
      assert.deepEqual(mine.depends_on, [], "no edges yet");
    });

    it("returns timestamps as epoch milliseconds, not the row's seconds", async () => {
      const { body } = await v2("/api/v2/tasks");
      const mine = body.items.find((t) => t.id === task.id);
      // `task` rows stamp unixepoch() — seconds. A missed conversion would put
      // created_at somewhere in 1970 when read as milliseconds.
      assert.ok(
        mine.created_at > 1_600_000_000_000,
        `created_at ${mine.created_at} is not epoch milliseconds`
      );
      assert.ok(mine.created_at < Date.now() + 60_000, "created_at is in the future");
      assert.equal(mine.done_at, null, "an unset timestamp stays null, not 0");
    });

    it("carries no presentation-shaped field on any task", async () => {
      const { body } = await v2("/api/v2/tasks");
      const bad = [];
      for (const t of body.items) {
        for (const k of Object.keys(t)) if (PRESENTATION.test(k)) bad.push(k);
        for (const w of t.workspaces) {
          for (const k of Object.keys(w)) if (PRESENTATION.test(k)) bad.push(`workspaces.${k}`);
        }
      }
      assert.deepEqual([...new Set(bad)], []);
    });
  });

  describe("GET /api/v2/tasks/{id}", () => {
    it("returns the same resource the collection carries", async () => {
      const one = await v2(`/api/v2/tasks/${task.id}`);
      const all = await v2("/api/v2/tasks");
      assert.equal(one.status, 200);
      assert.deepEqual(one.body, all.body.items.find((t) => t.id === task.id));
    });

    it("404s for a task that does not exist", async () => {
      const { status, body } = await v2("/api/v2/tasks/99999999");
      assert.equal(status, 404);
      assert.equal(body.error.code, "not_found");
      assert.match(body.error.message, /99999999/);
    });

    it("400s for an id that is not an integer", async () => {
      const { status, body } = await v2("/api/v2/tasks/not-a-number");
      assert.equal(status, 400, "an unmatchable id is a bad request, not a missing resource");
      assert.equal(body.error.code, "invalid_request");
    });
  });

  describe("GET /api/v2/columns", () => {
    it("returns the ten real columns in workflow order", async () => {
      const { status, body } = await v2("/api/v2/columns");
      assert.equal(status, 200, JSON.stringify(body));
      assert.deepEqual(
        body.items,
        COLUMNS.map(([id, live]) => ({ id, live }))
      );
    });

    it("omits the label, the colour and the board-only Epics pseudo-lane", async () => {
      const { body } = await v2("/api/v2/columns");
      for (const c of body.items) {
        assert.deepEqual(Object.keys(c).sort(), ["id", "live"]);
      }
      const ids = body.items.map((c) => c.id);
      // Not a status; a client derives it from a task's own fields.
      assert.ok(!ids.includes("epics"));
    });
  });

  // ── writes ──────────────────────────────────────────────────────────────

  describe("POST /api/v2/tasks", () => {
    it("created the fixture with a local key and no worktree", () => {
      assert.match(task.jira_key, /^SB-\d+$/);
      assert.equal(task.column_id, "backlog");
      assert.equal(task.description, "");
      assert.equal(task.judge_mode, "default", "the 0/1/2 tri-state is decoded");
    });

    it("validates the body the same way it validates the response", async () => {
      const { status, body } = await v2("/api/v2/tasks", {
        method: "POST",
        body: JSON.stringify({ description: "no title" }),
      });
      assert.equal(status, 400);
      assert.equal(body.error.code, "invalid_request");
      assert.ok(
        body.error.details.some((d) => d.path === "title"),
        `details should name the failing path: ${JSON.stringify(body.error.details)}`
      );
    });

    it("rejects an unknown repo id as a bad request, not a 500", async () => {
      const { status, body } = await v2("/api/v2/tasks", {
        method: "POST",
        body: JSON.stringify({ title: "bad repo", repo_ids: [99999999] }),
      });
      assert.equal(status, 400, JSON.stringify(body));
      assert.equal(body.error.code, "invalid_request");
    });
  });

  describe("PATCH /api/v2/tasks/{id}", () => {
    it("edits a field, and the legacy route sees the same write", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${task.id}`, {
        method: "PATCH",
        body: JSON.stringify({ title: "M0-F7 renamed" }),
      });
      assert.equal(status, 200, JSON.stringify(body));
      assert.equal(body.title, "M0-F7 renamed");
      // The write's answer is not the only witness — the collection sees it too.
      const listed = (await v2("/api/v2/tasks")).body.items.find((t) => t.id === task.id);
      assert.equal(listed.title, "M0-F7 renamed");
    });

    it("moves the task between columns as a field edit", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${task.id}`, {
        method: "PATCH",
        body: JSON.stringify({ column_id: "in_review" }),
      });
      assert.equal(status, 200, JSON.stringify(body));
      assert.equal(body.column_id, "in_review");
      const listed = (await v2("/api/v2/tasks")).body.items.find((t) => t.id === task.id);
      assert.equal(listed.column_id, "in_review");
    });

    it("changes only what is sent", async () => {
      const before = (await v2(`/api/v2/tasks/${task.id}`)).body;
      const { body } = await v2(`/api/v2/tasks/${task.id}`, {
        method: "PATCH",
        body: JSON.stringify({ judge_mode: "off" }),
      });
      assert.equal(body.judge_mode, "off");
      assert.equal(body.title, before.title);
      assert.equal(body.column_id, before.column_id);
      assert.equal(body.manager_mode, before.manager_mode);
    });

    // The NEW badge is `seen_at == null`, and ONLY the Jira mirror may produce
    // that: a task the user created is a task the user has seen. Were createTask
    // to stop stamping it, every card on the board would light up at once.
    it("stamps seen_at on create, and `seen` is an idempotent one-way clear", async () => {
      const made = await createTask(repo, "M0-F7 seen fixture");
      assert.notEqual(made.seen_at, null, "a task the user created is never NEW");

      const { status, body } = await v2(`/api/v2/tasks/${made.id}`, {
        method: "PATCH",
        body: JSON.stringify({ seen: true }),
      });
      assert.equal(status, 200, JSON.stringify(body));
      // Already seen, so the stamp is left alone rather than refreshed — being
      // read is not an edit.
      assert.equal(body.seen_at, made.seen_at);

      // `seen: false` is not a value: there is no un-seeing a task.
      const refused = await v2(`/api/v2/tasks/${made.id}`, {
        method: "PATCH",
        body: JSON.stringify({ seen: false }),
      });
      assert.equal(refused.status, 400, JSON.stringify(refused.body));
    });

    it("rejects a column that is not one of the nine", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${task.id}`, {
        method: "PATCH",
        body: JSON.stringify({ column_id: "epics" }),
      });
      assert.equal(status, 400);
      assert.equal(body.error.code, "invalid_request");
      assert.ok(body.error.details.some((d) => d.path === "column_id"));
    });

    it("404s for a task that does not exist", async () => {
      const { status, body } = await v2("/api/v2/tasks/99999999", {
        method: "PATCH",
        body: JSON.stringify({ title: "ghost" }),
      });
      assert.equal(status, 404);
      assert.equal(body.error.code, "not_found");
    });
  });

  describe("dependency edges", () => {
    it("adds an edge, and the task collection carries it", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${task.id}/dependencies`, {
        method: "POST",
        body: JSON.stringify({ depends_on_task_id: blocker.id }),
      });
      assert.equal(status, 200, JSON.stringify(body));
      assert.deepEqual(body, { task_id: task.id, depends_on: [blocker.id] });

      const all = await v2("/api/v2/tasks");
      const mine = all.body.items.find((t) => t.id === task.id);
      assert.deepEqual(mine.depends_on, [blocker.id]);
      const other = all.body.items.find((t) => t.id === blocker.id);
      assert.deepEqual(other.depends_on, [], "the edge points one way only");
    });

    it("is idempotent", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${task.id}/dependencies`, {
        method: "POST",
        body: JSON.stringify({ depends_on_task_id: blocker.id }),
      });
      assert.equal(status, 200);
      assert.deepEqual(body.depends_on, [blocker.id], "re-adding is not a conflict");
    });

    it("refuses a self-edge", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${task.id}/dependencies`, {
        method: "POST",
        body: JSON.stringify({ depends_on_task_id: task.id }),
      });
      assert.equal(status, 400);
      assert.equal(body.error.code, "invalid_request");
    });

    it("404s on an endpoint that does not exist, rather than writing nothing", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${task.id}/dependencies`, {
        method: "POST",
        body: JSON.stringify({ depends_on_task_id: 99999999 }),
      });
      assert.equal(status, 404);
      assert.equal(body.error.code, "not_found");
    });

    it("removes an edge by path, and is idempotent about it", async () => {
      const url = `/api/v2/tasks/${task.id}/dependencies/${blocker.id}`;
      const first = await v2(url, { method: "DELETE" });
      assert.equal(first.status, 200, JSON.stringify(first.body));
      assert.deepEqual(first.body, { task_id: task.id, depends_on: [] });
      const again = await v2(url, { method: "DELETE" });
      assert.equal(again.status, 200);
      assert.deepEqual(again.body.depends_on, []);
    });
  });

  describe("POST /api/v2/tasks/{id}/duplicate", () => {
    it("creates a fresh backlog copy, and does not copy the edges", async () => {
      await v2(`/api/v2/tasks/${task.id}/dependencies`, {
        method: "POST",
        body: JSON.stringify({ depends_on_task_id: blocker.id }),
      });
      const { status, body } = await v2(`/api/v2/tasks/${task.id}/duplicate`, { method: "POST" });
      assert.equal(status, 200, JSON.stringify(body));
      assert.notEqual(body.id, task.id);
      assert.equal(body.column_id, "backlog", "a duplicate starts from scratch");
      assert.deepEqual(body.depends_on, []);
      assert.equal(body.workspaces.length, 1);
      assert.equal(body.workspaces[0].repo_id, repo.id);
      assert.deepEqual(Object.keys(body).sort(), TASK_KEYS);

      // Clean up the copy so the DELETE case below owns an unrelated row.
      const gone = await v2(`/api/v2/tasks/${body.id}`, { method: "DELETE" });
      assert.equal(gone.status, 200);
    });

    it("404s for a task that does not exist", async () => {
      const { status, body } = await v2("/api/v2/tasks/99999999/duplicate", { method: "POST" });
      assert.equal(status, 404);
      assert.equal(body.error.code, "not_found");
    });
  });

  describe("realtime", () => {
    it("puts a v2 write on the bus the React UI already listens to", async () => {
      // The acceptance clause this covers: a task created by a non-browser
      // client shows up on the running board without anyone reloading it.
      let created;
      const payload = await eventFrom(
        "task.changed",
        (p) => created !== undefined && p.taskId === created.id,
        async () => {
          created = await createTask(repo, "M0-F7 realtime");
        }
      );
      assert.equal(payload.taskId, created.id);
      await v2(`/api/v2/tasks/${created.id}`, { method: "DELETE" });
    });

    it("emits task.column_changed for a v2 move, like any other move", async () => {
      const payload = await eventFrom(
        "task.column_changed",
        (p) => p.taskId === task.id && p.column === "in_testing",
        () =>
          v2(`/api/v2/tasks/${task.id}`, {
            method: "PATCH",
            body: JSON.stringify({ column_id: "in_testing" }),
          })
      );
      assert.equal(payload.from, "in_review");
    });
  });

  describe("DELETE /api/v2/tasks/{id}", () => {
    it("deletes the task, and it leaves the collection too", async () => {
      const doomed = await createTask(repo, "M0-F7 doomed");
      const { status, body } = await v2(`/api/v2/tasks/${doomed.id}`, { method: "DELETE" });
      assert.equal(status, 200, JSON.stringify(body));
      assert.deepEqual(body, { deleted: true });

      assert.equal((await v2(`/api/v2/tasks/${doomed.id}`)).status, 404);
      const listed = (await v2("/api/v2/tasks")).body.items.find((t) => t.id === doomed.id);
      assert.equal(listed, undefined, "a deleted task must not still be in the collection");
    });

    it("404s for a task that does not exist", async () => {
      const { status, body } = await v2("/api/v2/tasks/99999999", { method: "DELETE" });
      assert.equal(status, 404);
      assert.equal(body.error.code, "not_found");
    });
  });

  // ══ task detail (M0-F8, D7) ═══════════════════════════════════════════════
  //
  // The git reads are checked against a REAL provisioned worktree, because the
  // two things worth proving about them — that the payload is what `git` itself
  // reports, and that the base is the repo's default branch rather than the
  // worktree's cut-point — are invisible without one.
  //
  // Determinism: the fixture repo is built here with `git init` (no network, no
  // remote), the task adopts a pid-unique key so its worktree can never collide
  // with the real board's, and `after()` deletes the task (which removes the
  // worktree), the repo dir, and the two `~/.claude/projects` entries
  // provisioning lays down.

  /** A pid-unique key, so `~/.stackboard/worktrees/<key>/` is ours alone. */
  const GIT_KEY = `SBF8T${process.pid}-1`;
  /** The fixture repo's default branch, and the branch its worktree is cut from.
   *  They differ on purpose: that difference IS the base-resolution assertion. */
  const DEFAULT_BRANCH = "main";
  const CUT_POINT = "cut-point";
  /** Only on `cut-point`, so it appears in a diff against `main` and does NOT
   *  appear in one against the cut-point. */
  const CUT_POINT_FILE = "only-on-cut-point.txt";
  /** Committed inside the worktree, so it is in the diff whichever base wins. */
  const WORKTREE_FILE = "added-in-the-worktree.txt";

  /** Run git in `cwd`, failing loudly — a silent fixture is a useless fixture. */
  function git(cwd, ...args) {
    return execFileSync("git", args, {
      cwd,
      encoding: "utf8",
      env: {
        ...process.env,
        GIT_AUTHOR_NAME: "harness",
        GIT_AUTHOR_EMAIL: "harness@example.invalid",
        GIT_COMMITTER_NAME: "harness",
        GIT_COMMITTER_EMAIL: "harness@example.invalid",
      },
    });
  }

  function commit(cwd, file, contents, message) {
    fs.writeFileSync(path.join(cwd, file), contents);
    git(cwd, "add", file);
    git(cwd, "commit", "-m", message);
  }

  /**
   * A throwaway git repo with `main` (the default) and `cut-point` (one commit
   * ahead of it). No remote, so nothing here can reach the network.
   */
  function makeFixtureRepo() {
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), `sb-f8-repo-${process.pid}-`));
    git(dir, "init", "-q", "-b", DEFAULT_BRANCH);
    commit(dir, "README.md", "# fixture\n", "initial");
    git(dir, "checkout", "-q", "-b", CUT_POINT);
    commit(dir, CUT_POINT_FILE, "only on the cut point\n", "the cut point");
    git(dir, "checkout", "-q", DEFAULT_BRANCH);
    return dir;
  }

  /**
   * `~/.claude/projects/<encoded>` — provisioning lays one of these down per
   * checkout (the canonical repo dir, and a symlink for the worktree), so the
   * fixture has to take them with it. The encoding mirrors `lib/memory.ts`'s
   * `encodeCwd` EXACTLY — `/` and `.` become `-` and nothing else does, or a
   * temp path carrying an underscore would clean up the wrong name, i.e. none.
   */
  function projectDirFor(absPath) {
    return path.join(os.homedir(), ".claude", "projects", absPath.replace(/[/.]/g, "-"));
  }

  describe("task detail: files and diff", () => {
    let repoDir;
    let gitRepo;
    let task;
    let worktree;

    before(async () => {
      repoDir = makeFixtureRepo();
      gitRepo = (await v2("/api/v2/repos", {
        method: "POST",
        body: JSON.stringify({ path: repoDir }),
      })).body;
      assert.equal(gitRepo.default_base, DEFAULT_BRANCH, "the fixture repo's default branch");

      // A key of our own, so the worktree root cannot collide with a real task's.
      task = (await v2("/api/v2/tasks", {
        method: "POST",
        body: JSON.stringify({ title: "M0-F8 git fixture", jira_key: GIT_KEY }),
      })).body;

      // Attaching provisions, and `base_branch` is the CUT-POINT — deliberately
      // not the repo default, so "which base does a read resolve to" has a
      // falsifiable answer.
      const attached = await v2("/api/v2/workspaces", {
        method: "POST",
        body: JSON.stringify({
          task_id: task.id,
          repo_id: gitRepo.id,
          use_worktree: true,
          base_branch: CUT_POINT,
        }),
      });
      assert.equal(attached.status, 200, `attach failed: ${JSON.stringify(attached.body)}`);
      worktree = attached.body.worktree_path;
      assert.ok(worktree, "the workspace must be provisioned for these cases to mean anything");
      assert.ok(fs.existsSync(path.join(worktree, ".git")), `no worktree at ${worktree}`);

      // Work in the worktree, as an agent would.
      commit(worktree, WORKTREE_FILE, "written by the agent\n", "the agent's commit");
    });

    after(async () => {
      // Deleting the task removes its worktree; then take the fixture's own
      // droppings with it, so a second run starts exactly where the first did.
      if (task) await v2(`/api/v2/tasks/${task.id}`, { method: "DELETE" });
      for (const dir of [
        worktree && path.dirname(worktree),
        worktree && projectDirFor(worktree),
        repoDir && projectDirFor(repoDir),
        repoDir,
      ]) {
        if (dir) fs.rmSync(dir, { recursive: true, force: true });
      }
    });

    it("resolves the base to the repo's default branch, not the worktree's cut-point", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${task.id}/files`);
      assert.equal(status, 200, JSON.stringify(body));
      assert.equal(
        body.base,
        DEFAULT_BRANCH,
        `the base must be the repo default; the cut-point ${CUT_POINT} is what a naive read returns`
      );
      assert.notEqual(body.base, CUT_POINT);
      assert.equal(body.repo_id, gitRepo.id);
      assert.equal(body.scope, "branch", "branch scope is the default");
      assert.match(body.branch, /sbf8t/i, "the worktree's own branch, not the base");
    });

    it("reads the worktree, and the diff against the default base spans BOTH commits", async () => {
      const { body } = await v2(`/api/v2/tasks/${task.id}/files`);
      // ls-files in the worktree: everything committed on the branch.
      assert.deepEqual(body.files.sort(), ["README.md", CUT_POINT_FILE, WORKTREE_FILE].sort());

      const changed = Object.fromEntries(body.changed.map((c) => [c.path, c]));
      // The cut-point's commit is only in the range when the base is `main`.
      // Against `cut-point` this file would be absent — which is exactly the bug
      // the base rule exists to prevent.
      assert.ok(CUT_POINT_FILE in changed, `the base is not ${DEFAULT_BRANCH} after all`);
      assert.ok(WORKTREE_FILE in changed);
      assert.equal(changed[WORKTREE_FILE].status, "added");
      assert.equal(changed[WORKTREE_FILE].additions, 1);
      assert.equal(changed[WORKTREE_FILE].deletions, 0);
    });

    it("narrows to the cut-point base when asked, proving ?base= is honoured", async () => {
      const { body } = await v2(`/api/v2/tasks/${task.id}/files?base=${CUT_POINT}`);
      assert.equal(body.base, CUT_POINT);
      const paths = body.changed.map((c) => c.path);
      assert.deepEqual(paths, [WORKTREE_FILE], "against the cut-point only the agent's commit shows");
    });

    it("agrees with git itself about the changed set", async () => {
      // An INDEPENDENT oracle. Until M1-F22 this compared against the legacy
      // `POST …/files`, which is retired; `git` is what that route was reading
      // anyway, and it cannot drift with the code under test.
      const base = DEFAULT_BRANCH;
      const mine = (await v2(`/api/v2/tasks/${task.id}/files?base=${base}`)).body;
      const numstat = git(worktree, "diff", "--numstat", `${base}...HEAD`)
        .trim()
        .split("\n")
        .filter(Boolean)
        .map((line) => line.split("\t"))
        .map(([additions, deletions, ...rest]) => [rest[rest.length - 1], +additions, +deletions]);
      assert.deepEqual(
        mine.changed.map((c) => [c.path, c.additions, c.deletions]).sort(),
        numstat.sort(),
        "the changed set must be what git reports for the same range"
      );
      const tracked = git(worktree, "ls-files").trim().split("\n").filter(Boolean);
      assert.deepEqual(mine.files.sort(), tracked.sort(), "the tracked tree must be identical");
    });

    it("ships the unified diff git itself produces, byte for byte", async () => {
      const base = DEFAULT_BRANCH;
      const mine = (await v2(`/api/v2/tasks/${task.id}/diff?base=${base}`)).body;
      assert.equal(
        mine.diff,
        git(worktree, "diff", `${base}...HEAD`),
        "the unified diff must be byte-identical to git's own"
      );
      assert.ok(mine.diff.includes(WORKTREE_FILE), "and it must not be empty");
      assert.ok(mine.diff.includes(CUT_POINT_FILE));
      assert.equal(mine.base, base);
      assert.equal(mine.path, null);
    });

    it("narrows the diff to one file with ?path=", async () => {
      const { body } = await v2(
        `/api/v2/tasks/${task.id}/diff?base=${DEFAULT_BRANCH}&path=${WORKTREE_FILE}`
      );
      assert.equal(body.path, WORKTREE_FILE);
      assert.ok(body.diff.includes(WORKTREE_FILE));
      assert.ok(!body.diff.includes(CUT_POINT_FILE), "the other file must be excluded");
      assert.equal(
        body.diff,
        git(worktree, "diff", `${DEFAULT_BRANCH}...HEAD`, "--", WORKTREE_FILE),
        "…and it is git's own single-file diff, byte for byte"
      );
    });

    it("sees an untracked file in the working scope", async () => {
      fs.writeFileSync(path.join(worktree, "scratch.txt"), "uncommitted\n");
      try {
        const { body } = await v2(`/api/v2/tasks/${task.id}/files?scope=working`);
        assert.equal(body.scope, "working");
        const scratch = body.changed.find((c) => c.path === "scratch.txt");
        assert.ok(scratch, "an untracked file belongs to the working scope");
        assert.equal(scratch.status, "untracked");
      } finally {
        fs.rmSync(path.join(worktree, "scratch.txt"), { force: true });
      }
    });

    it("rejects a scope that is not one of the two", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${task.id}/files?scope=everything`);
      assert.equal(status, 400);
      assert.equal(body.error.code, "invalid_request");
    });

    it("404s a task with no workspace at all", async () => {
      const orphan = await createTask(gitRepo, "M0-F8 orphan");
      // Detach what createTask attached, leaving a task with nothing to read.
      const ws = (await v2(`/api/v2/workspaces?task_id=${orphan.id}`)).body.items;
      for (const w of ws) await v2(`/api/v2/workspaces/${w.id}`, { method: "DELETE" });
      const { status, body } = await v2(`/api/v2/tasks/${orphan.id}/files`);
      assert.equal(status, 404, JSON.stringify(body));
      assert.equal(body.error.code, "not_found");
      await v2(`/api/v2/tasks/${orphan.id}`, { method: "DELETE" });
    });
  });

  describe("task detail: the message queue", () => {
    let queued;

    before(async () => {
      queued = await createTask(repo, "M0-F8 queue fixture");
    });

    after(async () => {
      if (queued) await v2(`/api/v2/tasks/${queued.id}`, { method: "DELETE" });
    });

    it("starts empty", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${queued.id}/queue`);
      assert.equal(status, 200, JSON.stringify(body));
      // flush_fire_at is null with no live idle session to arm a flush against.
      assert.deepEqual(body, { task_id: queued.id, messages: [], flush_fire_at: null });
    });

    it("stages a message, and a fresh read sees it", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${queued.id}/queue`, {
        method: "POST",
        body: JSON.stringify({ message: "  first  " }),
      });
      assert.equal(status, 200, JSON.stringify(body));
      assert.deepEqual(body.messages, ["first"], "the message is trimmed, and nothing is sent yet");

      // The write's answer is not the only witness — re-read the resource.
      const reread = await v2(`/api/v2/tasks/${queued.id}/queue`);
      assert.deepEqual(reread.body.messages, ["first"]);
    });

    it("appends in order", async () => {
      const { body } = await v2(`/api/v2/tasks/${queued.id}/queue`, {
        method: "POST",
        body: JSON.stringify({ message: "second" }),
      });
      assert.deepEqual(body.messages, ["first", "second"]);
    });

    it("re-queueing a staged message moves it rather than duplicating it", async () => {
      // The queue is a set: the old copy is dropped and the new one appended, so
      // the agent can never be handed the same prompt twice.
      const { body } = await v2(`/api/v2/tasks/${queued.id}/queue`, {
        method: "POST",
        body: JSON.stringify({ message: "first" }),
      });
      assert.deepEqual(body.messages, ["second", "first"]);
      const reread = await v2(`/api/v2/tasks/${queued.id}/queue`);
      assert.deepEqual(reread.body.messages, ["second", "first"]);

      // Put the order back for the index-removal tests below.
      await v2(`/api/v2/tasks/${queued.id}/queue?index=1`, { method: "DELETE" });
      await v2(`/api/v2/tasks/${queued.id}/queue?index=0`, { method: "DELETE" });
      for (const message of ["first", "second"]) {
        await v2(`/api/v2/tasks/${queued.id}/queue`, {
          method: "POST",
          body: JSON.stringify({ message }),
        });
      }
    });

    it("rejects an empty message", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${queued.id}/queue`, {
        method: "POST",
        body: JSON.stringify({ message: "   " }),
      });
      assert.equal(status, 400);
      assert.ok(body.error.details.some((d) => d.path === "message"));
    });

    it("removes one by index", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${queued.id}/queue?index=0`, {
        method: "DELETE",
      });
      assert.equal(status, 200, JSON.stringify(body));
      assert.deepEqual(body.messages, ["second"]);
    });

    it("rejects a bad index rather than silently clearing", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${queued.id}/queue?index=-1`, {
        method: "DELETE",
      });
      assert.equal(status, 400, JSON.stringify(body));
      assert.equal(body.error.code, "invalid_request");
      assert.deepEqual((await v2(`/api/v2/tasks/${queued.id}/queue`)).body.messages, ["second"]);
    });

    it("clears the whole queue when no index is given", async () => {
      const { body } = await v2(`/api/v2/tasks/${queued.id}/queue`, { method: "DELETE" });
      assert.deepEqual(body.messages, []);
      const reread = await v2(`/api/v2/tasks/${queued.id}/queue`);
      assert.deepEqual(reread.body.messages, []);
    });

    it("refuses to flush an empty queue", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${queued.id}/queue/flush`, { method: "POST" });
      assert.equal(status, 400, JSON.stringify(body));
      assert.equal(body.error.code, "invalid_request");
    });

    it("refuses to flush with no live session — a conflict, not a bad request", async () => {
      await v2(`/api/v2/tasks/${queued.id}/queue`, {
        method: "POST",
        body: JSON.stringify({ message: "nobody is listening" }),
      });
      const { status, body } = await v2(`/api/v2/tasks/${queued.id}/queue/flush`, { method: "POST" });
      assert.equal(status, 409, JSON.stringify(body));
      assert.equal(body.error.code, "conflict");
      // The refusal must not eat the queue.
      assert.deepEqual(
        (await v2(`/api/v2/tasks/${queued.id}/queue`)).body.messages,
        ["nobody is listening"]
      );
      await v2(`/api/v2/tasks/${queued.id}/queue`, { method: "DELETE" });
    });

    it("404s every queue verb for a task that does not exist", async () => {
      for (const [method, url] of [
        ["GET", "/api/v2/tasks/99999999/queue"],
        ["DELETE", "/api/v2/tasks/99999999/queue"],
        ["POST", "/api/v2/tasks/99999999/queue/flush"],
      ]) {
        const { status } = await v2(url, { method });
        assert.equal(status, 404, `${method} ${url}`);
      }
    });
  });

  describe("task detail: the scratchpad", () => {
    let padded;

    before(async () => {
      padded = await createTask(repo, "M0-F8 pastebin fixture");
    });

    after(async () => {
      if (padded) await v2(`/api/v2/tasks/${padded.id}`, { method: "DELETE" });
    });

    it("round-trips through v2, and the legacy route sees the same text", async () => {
      assert.deepEqual((await v2(`/api/v2/tasks/${padded.id}/pastebin`)).body, {
        task_id: padded.id,
        content: "",
      });

      const written = await v2(`/api/v2/tasks/${padded.id}/pastebin`, {
        method: "PUT",
        body: JSON.stringify({ content: "## notes\nsomething worth keeping\n" }),
      });
      assert.equal(written.status, 200, JSON.stringify(written.body));
      assert.equal(written.body.content, "## notes\nsomething worth keeping\n");

      const reread = await v2(`/api/v2/tasks/${padded.id}/pastebin`);
      assert.equal(reread.body.content, "## notes\nsomething worth keeping\n");
    });

    it("rejects a non-string body", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${padded.id}/pastebin`, {
        method: "PUT",
        body: JSON.stringify({ content: 42 }),
      });
      assert.equal(status, 400);
      assert.ok(body.error.details.some((d) => d.path === "content"));
    });
  });

  describe("task detail: PRs and CI", () => {
    const PR = "https://github.com/Acme/StackBoard/pull/424242";
    let owner;
    let sibling;

    before(async () => {
      owner = await createTask(repo, "M0-F8 pr fixture");
      sibling = await createTask(repo, "M0-F8 pr sibling");
    });

    after(async () => {
      for (const t of [owner, sibling]) if (t) await v2(`/api/v2/tasks/${t.id}`, { method: "DELETE" });
    });

    it("attaches a PR, normalising the url", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${owner.id}/prs`, {
        method: "POST",
        // A `/files` deep link, as pasted from a browser tab.
        body: JSON.stringify({ url: `${PR}/files#diff-abc` }),
      });
      assert.equal(status, 200, JSON.stringify(body));
      assert.equal(body.task_id, owner.id);
      assert.deepEqual(body.items.map((p) => p.url), [PR], "normalised to the canonical form");
      assert.ok(body.items[0].created_at > 1_600_000_000_000, "epoch milliseconds, not seconds");
    });

    it("is idempotent about re-attaching the same PR", async () => {
      const { body } = await v2(`/api/v2/tasks/${owner.id}/prs`, {
        method: "POST",
        body: JSON.stringify({ url: PR }),
      });
      assert.equal(body.items.length, 1);
    });

    it("rejects a url that is not a GitHub PR", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${owner.id}/prs`, {
        method: "POST",
        body: JSON.stringify({ url: "https://example.com/not/a/pr" }),
      });
      assert.equal(status, 400, JSON.stringify(body));
      assert.equal(body.error.code, "invalid_request");
    });

    it("refuses to detach the only link to a PR", async () => {
      const { status, body } = await v2(
        `/api/v2/tasks/${owner.id}/prs?url=${encodeURIComponent(PR)}`,
        { method: "DELETE" }
      );
      assert.equal(status, 400, JSON.stringify(body));
      assert.match(body.error.message, /only link/);
    });

    it("detaches once a sibling task also tracks it", async () => {
      await v2(`/api/v2/tasks/${sibling.id}/prs`, {
        method: "POST",
        body: JSON.stringify({ url: PR }),
      });
      const { status, body } = await v2(
        `/api/v2/tasks/${owner.id}/prs?url=${encodeURIComponent(PR)}`,
        { method: "DELETE" }
      );
      assert.equal(status, 200, JSON.stringify(body));
      assert.deepEqual(body.items, []);
      // The sibling's link survives — detaching is per-task.
      const theirs = await v2(`/api/v2/tasks/${sibling.id}/prs`, {
        method: "POST",
        body: JSON.stringify({ url: PR }),
      });
      assert.equal(theirs.body.items.length, 1);
    });

    it("requires a ?url= to detach", async () => {
      const { status } = await v2(`/api/v2/tasks/${owner.id}/prs`, { method: "DELETE" });
      assert.equal(status, 400);
    });

    it("reports an un-polled PR as a known-nothing resource, not an error", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${sibling.id}/ci`);
      assert.equal(status, 200, JSON.stringify(body));
      assert.equal(body.prs.length, 1);
      const pr = body.prs[0];
      assert.equal(pr.url, PR);
      // The poller owns the gh subprocesses; nothing has polled this fake PR, so
      // every field is null. Reaching gh from a test would make it flaky.
      assert.equal(pr.number, null);
      assert.equal(pr.state, null);
      assert.deepEqual(pr.checks, { passed: 0, failed: 0, pending: 0 });
      assert.equal(pr.ask_review_posted, false);
      assert.deepEqual(body.runs, []);
    });

    it("carries no presentation-shaped field", async () => {
      const { body } = await v2(`/api/v2/tasks/${sibling.id}/ci`);
      for (const pr of body.prs) {
        for (const k of Object.keys(pr)) assert.ok(!PRESENTATION.test(k), k);
      }
    });

    it("404s the CI read for a task that does not exist", async () => {
      const { status } = await v2("/api/v2/tasks/99999999/ci");
      assert.equal(status, 404);
    });
  });

  describe("task detail: tracked PRs", () => {
    const PR = "https://github.com/Acme/StackBoard/pull/525252";
    let a;
    let b;

    before(async () => {
      a = await createTask(repo, "tracking fixture A");
      b = await createTask(repo, "tracking fixture B");
    });

    after(async () => {
      for (const t of [a, b]) if (t) await v2(`/api/v2/tasks/${t.id}`, { method: "DELETE" });
    });

    it("tracks a PR (is_tracking, normalised url) and is idempotent", async () => {
      const first = await v2(`/api/v2/tasks/${a.id}/tracking-prs`, {
        method: "POST",
        body: JSON.stringify({ url: `${PR}/files#diff-1` }),
      });
      assert.equal(first.status, 200, JSON.stringify(first.body));
      assert.deepEqual(first.body.items.map((p) => p.url), [PR], "normalised");
      assert.equal(first.body.items[0].is_tracking, true, "flagged as tracked, not owned");
      const again = await v2(`/api/v2/tasks/${a.id}/tracking-prs`, {
        method: "POST",
        body: JSON.stringify({ url: PR }),
      });
      assert.equal(again.body.items.length, 1, "idempotent per (task, url)");
    });

    it("lets MANY tasks track the same PR (no sibling guard)", async () => {
      await v2(`/api/v2/tasks/${b.id}/tracking-prs`, {
        method: "POST",
        body: JSON.stringify({ url: PR }),
      });
      // Untracking is per-task and never blocked, even as the only link.
      const del = await v2(
        `/api/v2/tasks/${b.id}/tracking-prs?url=${encodeURIComponent(PR)}`,
        { method: "DELETE" }
      );
      assert.equal(del.status, 200, JSON.stringify(del.body));
      assert.deepEqual(del.body.items, []);
      const stillA = await v2(`/api/v2/tasks/${a.id}/tracking-prs`);
      assert.deepEqual(stillA.body.items.map((p) => p.url), [PR], "A's tracking survives");
    });

    it("rejects a non-PR url and requires ?url= to untrack", async () => {
      const bad = await v2(`/api/v2/tasks/${a.id}/tracking-prs`, {
        method: "POST",
        body: JSON.stringify({ url: "https://example.com/nope" }),
      });
      assert.equal(bad.status, 400, JSON.stringify(bad.body));
      const noUrl = await v2(`/api/v2/tasks/${a.id}/tracking-prs`, { method: "DELETE" });
      assert.equal(noUrl.status, 400);
    });

    it("surfaces a tracked PR on GET /api/v2/prs with is_tracking true", async () => {
      const { body } = await v2("/api/v2/prs");
      const row = body.items.find((p) => p.url === PR && p.task_id === a.id);
      assert.ok(row, "the tracked PR appears in the PRs list");
      assert.equal(row.is_tracking, true);
    });
  });

  describe("task detail: manager decisions", () => {
    let decided;

    before(async () => {
      decided = await createTask(repo, "M0-F8 decision fixture");
      await v2(`/api/v2/tasks/${decided.id}`, {
        method: "PATCH",
        body: JSON.stringify({ column_id: "awaiting_feedback" }),
      });
    });

    after(async () => {
      if (decided) await v2(`/api/v2/tasks/${decided.id}`, { method: "DELETE" });
    });

    it("starts empty", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${decided.id}/decisions`);
      assert.equal(status, 200, JSON.stringify(body));
      assert.deepEqual(body.items, []);
    });

    it("logs one, and stamps it on the task's verdict banner", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${decided.id}/decisions`, {
        method: "POST",
        body: JSON.stringify({ summary: "Answered the reviewer; nothing else to do." }),
      });
      assert.equal(status, 200, JSON.stringify(body));
      assert.equal(body.task_id, decided.id);
      assert.equal(body.notification_id, null);
      assert.ok(body.created_at > 1_600_000_000_000, "epoch milliseconds, not the row's seconds");

      // A decision IS a verdict — without this the banner keeps a stale one.
      const task = (await v2(`/api/v2/tasks/${decided.id}`)).body;
      assert.equal(task.judge_last_source, "manager");
      assert.equal(task.judge_last_reason, "Answered the reviewer; nothing else to do.");
      assert.equal(task.judge_last_column, "awaiting_feedback", "the CURRENT column, not a move");
      assert.equal(task.column_id, "awaiting_feedback", "logging a decision does not move the lane");

      // The log is readable as its own collection, not only off the write.
      const log = await v2(`/api/v2/tasks/${decided.id}/decisions`);
      assert.equal(log.body.items.length, 1);
      assert.equal(log.body.items[0].id, body.id);
    });

    it("lists newest first", async () => {
      await v2(`/api/v2/tasks/${decided.id}/decisions`, {
        method: "POST",
        body: JSON.stringify({ summary: "And then this." }),
      });
      const { body } = await v2(`/api/v2/tasks/${decided.id}/decisions`);
      assert.deepEqual(body.items.map((d) => d.summary), [
        "And then this.",
        "Answered the reviewer; nothing else to do.",
      ]);
    });

    it("rejects an empty summary", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${decided.id}/decisions`, {
        method: "POST",
        body: JSON.stringify({ summary: "  " }),
      });
      assert.equal(status, 400);
      assert.ok(body.error.details.some((d) => d.path === "summary"));
    });
  });

  describe("task detail: the launcher field", () => {
    let launched;

    before(async () => {
      launched = await createTask(repo, "M0-F8 launcher fixture");
    });

    after(async () => {
      if (launched) await v2(`/api/v2/tasks/${launched.id}`, { method: "DELETE" });
    });

    it("pins a configured launcher, and the legacy route sees it", async () => {
      // `default_launcher` is by definition one a task can actually spawn under,
      // so it passes the interactive check without this test having to redo it.
      const { default_launcher: name } = await api("/api/v2/launchers");
      assert.ok(name, "the host must ship at least one interactive launcher");

      const { status, body } = await v2(`/api/v2/tasks/${launched.id}`, {
        method: "PATCH",
        body: JSON.stringify({ launcher_name: name }),
      });
      assert.equal(status, 200, JSON.stringify(body));
      assert.equal(body.launcher_name, name);
      const reread = (await v2(`/api/v2/tasks/${launched.id}`)).body;
      assert.equal(reread.launcher_name, name);
    });

    it("clears it with null", async () => {
      const { body } = await v2(`/api/v2/tasks/${launched.id}`, {
        method: "PATCH",
        body: JSON.stringify({ launcher_name: null }),
      });
      assert.equal(body.launcher_name, null);
    });

    it("refuses a launcher that is not configured", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${launched.id}`, {
        method: "PATCH",
        body: JSON.stringify({ launcher_name: "no-such-launcher" }),
      });
      assert.equal(status, 400, JSON.stringify(body));
      assert.match(body.error.message, /unknown launcher/);
    });
  });

  /**
   * The PR's own patch, so a self-review happens in the client.
   *
   * No 200 here: it shells out to `gh pr diff`, and a fixture PR does not
   * exist on GitHub. What IS worth pinning is the guard — the url must be one
   * the task already owns or tracks, because this route reads a repo through
   * the board's `gh` credentials and must not become a way to read any repo
   * they can see.
   */
  describe("task detail: the pull request's diff", () => {
    let diffable;

    before(async () => {
      diffable = await createTask(repo, "pr-diff fixture");
    });

    after(async () => {
      if (diffable) await v2(`/api/v2/tasks/${diffable.id}`, { method: "DELETE" });
    });

    it("404s a task that does not exist", async () => {
      const { status, body } = await v2("/api/v2/tasks/99999999/pr-diff");
      assert.equal(status, 404, JSON.stringify(body));
      assert.equal(body.error.code, "not_found");
    });

    it("refuses a task with no pull request on it", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${diffable.id}/pr-diff`);
      assert.equal(status, 400, JSON.stringify(body));
      assert.match(body.error.message, /no pull request/);
    });

    it("refuses a url this task neither owns nor tracks", async () => {
      const url = encodeURIComponent("https://github.com/acme/secrets/pull/1");
      const { status, body } = await v2(`/api/v2/tasks/${diffable.id}/pr-diff?url=${url}`);
      assert.equal(status, 400, JSON.stringify(body));
      assert.match(body.error.message, /not attached to this task/);
    });
  });

  /**
   * Who to ask for a review: a per-repo habit, read from the reviews the
   * poller already stored rather than guessed. The Slack half of each row is
   * best-effort (this host has no Slack), so what is pinned here is the
   * ranking and the filtering.
   */
  describe("task detail: who usually reviews this repo", () => {
    const REPO = "https://github.com/acme/suggest";
    let suggesting;

    before(async () => {
      suggesting = await createTask(repo, "review-suggestions fixture");
      const db = new Database(DB_PATH);
      try {
        const snap = db.prepare(
          `INSERT INTO pr_snapshot (url, state, reviews_json) VALUES (?, 'OPEN', ?)`
        );
        snap.run(
          `${REPO}/pull/1`,
          JSON.stringify([
            // Twice on one PR is ONE data point about who reviews here.
            { author: { login: "octo", __typename: "User" }, submittedAt: "2026-10-01T10:00:00Z" },
            { author: { login: "octo", __typename: "User" }, submittedAt: "2026-10-01T11:00:00Z" },
            { author: { login: "sonar", __typename: "Bot" }, submittedAt: "2026-10-02T10:00:00Z" },
          ])
        );
        snap.run(
          `${REPO}/pull/2`,
          JSON.stringify([
            { author: { login: "octo", __typename: "User" }, submittedAt: "2026-10-05T10:00:00Z" },
            { author: { login: "newer", __typename: "User" }, submittedAt: "2026-10-09T10:00:00Z" },
          ])
        );
        // A different repo must not leak into this one's suggestions.
        snap.run(
          "https://github.com/acme/elsewhere/pull/3",
          JSON.stringify([
            { author: { login: "stranger", __typename: "User" }, submittedAt: "2026-10-10T10:00:00Z" },
          ])
        );
      } finally {
        db.close();
      }
      await v2(`/api/v2/tasks/${suggesting.id}/prs`, {
        method: "POST",
        body: JSON.stringify({ url: `${REPO}/pull/9` }),
      });
    });

    after(async () => {
      if (suggesting) await v2(`/api/v2/tasks/${suggesting.id}`, { method: "DELETE" });
    });

    it("suggests this repo's reviewers, and says why, and drops the bots", async () => {
      const { status, body } = await v2(
        `/api/v2/tasks/${suggesting.id}/review-suggestions?url=${encodeURIComponent(`${REPO}/pull/9`)}`
      );
      assert.equal(status, 200, JSON.stringify(body));
      const logins = body.items.map((i) => i.login).sort();
      assert.deepEqual(
        logins,
        ["newer", "octo"],
        "`sonar` is a Bot and `stranger` reviews another repo"
      );
      const octo = body.items.find((i) => i.login === "octo");
      assert.equal(octo.kind, "user");
      // Two PRs, not the three reviews they left on them.
      assert.match(octo.reasons.join(" "), /reviews this repo \(2 PRs\)/);
      assert.ok(octo.score > 0);
      // Nothing is a code owner here (no local clone of acme/suggest), and
      // that must cost the list nothing — the other sources still answer.
      assert.ok(body.items.every((i) => !i.reasons.some((r) => r.includes("code owner"))));
    });

    it("learns from who the user actually asks", async () => {
      const db = new Database(DB_PATH);
      try {
        const add = db.prepare(`INSERT INTO reviewer_tag (repo, login) VALUES (?, ?)`);
        // The habit: two asks for someone who has never reviewed here at all.
        add.run("acme/suggest", "habit");
        add.run("acme/suggest", "habit");
      } finally {
        db.close();
      }
      const { body } = await v2(
        `/api/v2/tasks/${suggesting.id}/review-suggestions?url=${encodeURIComponent(`${REPO}/pull/9`)}`
      );
      const habit = body.items.find((i) => i.login === "habit");
      assert.ok(habit, "someone you keep asking is a suggestion even with no review history");
      assert.match(habit.reasons.join(" "), /asked them before \(2×\)/);
      assert.ok(
        habit.score > body.items.find((i) => i.login === "octo").score,
        "your own habit outweighs the inference"
      );
    });

    it("refuses to put a reviewer on a PR this task does not have", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${suggesting.id}/reviewers`, {
        method: "POST",
        body: JSON.stringify({
          url: "https://github.com/acme/secrets/pull/1",
          logins: ["octo"],
        }),
      });
      assert.equal(status, 400, JSON.stringify(body));
      assert.match(body.error.message, /not attached to this task/);
    });

    it("refuses a url this task neither owns nor tracks", async () => {
      const url = encodeURIComponent("https://github.com/acme/secrets/pull/1");
      const { status, body } = await v2(
        `/api/v2/tasks/${suggesting.id}/review-suggestions?url=${url}`
      );
      assert.equal(status, 400, JSON.stringify(body));
      assert.match(body.error.message, /not attached to this task/);
    });
  });

  describe("task detail: starting the session", () => {
    let startable;

    before(async () => {
      startable = await createTask(repo, "M0-F8 start fixture");
    });

    after(async () => {
      if (startable) await v2(`/api/v2/tasks/${startable.id}`, { method: "DELETE" });
    });

    it("404s a task that does not exist", async () => {
      const { status, body } = await v2("/api/v2/tasks/99999999/start", { method: "POST" });
      assert.equal(status, 404, JSON.stringify(body));
      assert.equal(body.error.code, "not_found");
    });

    it("refuses to start a task with no repo attached", async () => {
      const bare = (await v2("/api/v2/tasks", {
        method: "POST",
        body: JSON.stringify({ title: "M0-F8 repo-less" }),
      })).body;
      const { status, body } = await v2(`/api/v2/tasks/${bare.id}/start`, { method: "POST" });
      assert.equal(status, 400, JSON.stringify(body));
      assert.match(body.error.message, /attach at least one repo/);
      // Refusing must not have moved it out of backlog.
      assert.equal((await v2(`/api/v2/tasks/${bare.id}`)).body.column_id, "backlog");
      await v2(`/api/v2/tasks/${bare.id}`, { method: "DELETE" });
    });

    it("rejects a resume_run_id that is not this task's", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${startable.id}/start`, {
        method: "POST",
        body: JSON.stringify({ resume_run_id: 99999999 }),
      });
      assert.equal(status, 404, JSON.stringify(body));
    });

    it("takes a first-message prompt, and a refused start leaves nothing queued", async () => {
      const { status } = await v2(`/api/v2/tasks/${startable.id}/start`, {
        method: "POST",
        body: JSON.stringify({ resume_run_id: 99999999, prompt: "Please investigate the following alerts:" }),
      });
      assert.equal(status, 404);
      const queue = (await v2(`/api/v2/tasks/${startable.id}/queue`)).body;
      assert.deepEqual(queue.messages, []);
    });
  });

  describe("task detail: flushing into a live session", () => {
    /**
     * A live PTY, from the harness's own fixture: a real daemon session running
     * `cat`, so anything written to it echoes straight back into the replay
     * buffer. Deliberately NOT a launcher registered in settings — settings are
     * process-wide on the shared host, and two test files appending to
     * `settings.launchers` at once is a lost update waiting to happen.
     */
    let live;
    let runId;

    before(async () => {
      live = await createTask(repo, "M0-F8 live fixture");
      // after() deletes this task, which stops the PTY, which sweeps the
      // session's cwd (killWorktreeProcesses). seedRun's cwd default is what
      // keeps that sweep off the checkout — see the note on seedRun.
      ({ runId } = await seedRun(live.id));
    });

    after(async () => {
      // Deleting the task stops the PTY, so nothing is left for the next file.
      if (live) await v2(`/api/v2/tasks/${live.id}`, { method: "DELETE" });
    });

    it("refuses a start while that session is live", async () => {
      const before_ = (await v2(`/api/v2/tasks/${live.id}`)).body;
      const { status, body } = await v2(`/api/v2/tasks/${live.id}/start`, { method: "POST" });
      assert.equal(status, 409, JSON.stringify(body));
      assert.equal(body.error.code, "conflict");
      // A refusal must leave the row exactly as it was.
      assert.deepEqual((await v2(`/api/v2/tasks/${live.id}`)).body, before_);
    });

    it("answers the same refusal through the run collection — one implementation", async () => {
      // POST /api/v2/tasks/{id}/start and POST /api/v2/runs are the same act on
      // the same rows, sharing `startSessionForTask`. The successful spawn is
      // covered end to end by test/api-v2/runs.test.mjs's lifecycle suite, which
      // exercises that very function; here the point is that both doors reach it.
      const viaRuns = await v2("/api/v2/runs", {
        method: "POST",
        body: JSON.stringify({ task_id: live.id }),
      });
      const viaTask = await v2(`/api/v2/tasks/${live.id}/start`, { method: "POST" });
      assert.equal(viaRuns.status, viaTask.status);
      assert.deepEqual(viaRuns.body, viaTask.body);
    });

    it("flushes the queue into the live session, and the queue empties", async () => {
      const staged = await v2(`/api/v2/tasks/${live.id}/queue`, {
        method: "POST",
        body: JSON.stringify({ message: FLUSHED_MESSAGE }),
      });
      assert.deepEqual(staged.body.messages, [FLUSHED_MESSAGE], "queued, not sent");

      const { status, body } = await v2(`/api/v2/tasks/${live.id}/queue/flush`, { method: "POST" });
      assert.equal(status, 200, JSON.stringify(body));
      assert.equal(body.task_id, live.id);
      assert.equal(body.run_id, runId, "the live run the batch is written into");
      assert.deepEqual(body.messages, [FLUSHED_MESSAGE], "the batch the flush drew from");

      // The write is deferred by a settle window and pops the head, so the proof
      // is the queue emptying and the text landing in the PTY — which echoes it.
      await until(
        async () => (await v2(`/api/v2/tasks/${live.id}/queue`)).body.messages.length === 0,
        "the flushed message to leave the queue"
      );
      await until(async () => {
        const { body: buf } = await v2(`/api/v2/runs/${runId}/buffer`);
        return buf.data.includes(FLUSHED_MESSAGE);
      }, "the flushed message to reach the PTY");

      // And a fresh read of the queue agrees — one flush, one empty queue.
      const reread = await v2(`/api/v2/tasks/${live.id}/queue`);
      assert.deepEqual(reread.body.messages, []);
    });

    it("accepts a flush at a MID-TURN agent and sends it when the turn ends", async () => {
      // A hook other than Stop opens the run's working heartbeat — the same
      // signal `canSendNow` reads. This used to be a 409 ("the agent is mid-turn
      // — the queue sends when the turn ends"), which made sending a `/goal` at
      // a working agent read as an error; "send now" now means "as soon as the
      // session can take it", so the request is accepted and waited out.
      await v2(`/api/agent-hooks/PreToolUse?run=${runId}`, {
        method: "POST",
        body: JSON.stringify({ tool_name: "Read", tool_input: {} }),
      });
      await v2(`/api/v2/tasks/${live.id}/queue`, {
        method: "POST",
        body: JSON.stringify({ message: MIDTURN_MESSAGE }),
      });

      const { status, body } = await v2(`/api/v2/tasks/${live.id}/queue/flush`, { method: "POST" });
      assert.equal(status, 200, JSON.stringify(body));

      // ...and it is NOT written into the live turn. The settle window is 400ms,
      // so a second of quiet is the negative: the message is still staged.
      await new Promise((r) => setTimeout(r, 1000));
      assert.deepEqual(
        (await v2(`/api/v2/tasks/${live.id}/queue`)).body.messages,
        [MIDTURN_MESSAGE],
        "a mid-turn flush must not write into the live turn"
      );

      // StopFailure ends the turn for the heartbeat exactly as Stop does, and
      // is the cheap one — none of Stop's column/judge advances run on it.
      await v2(`/api/agent-hooks/StopFailure?run=${runId}`, {
        method: "POST",
        body: JSON.stringify({ error: "test" }),
      });
      await until(
        async () => (await v2(`/api/v2/tasks/${live.id}/queue`)).body.messages.length === 0,
        "the mid-turn flush to land once the turn ended"
      );
      await until(async () => {
        const { body: buf } = await v2(`/api/v2/runs/${runId}/buffer`);
        return buf.data.includes(MIDTURN_MESSAGE);
      }, "the mid-turn flush to reach the PTY");
    });

    it("sends a SLASH COMMAND into a mid-turn agent without waiting for the turn", async () => {
      // The exception to the rule above: a `/goal` is a directive to the TUI,
      // which holds one typed mid-turn as its own queued message — so making it
      // sit out a turn that may run for an hour buys nothing.
      await v2(`/api/agent-hooks/PreToolUse?run=${runId}`, {
        method: "POST",
        body: JSON.stringify({ tool_name: "Read", tool_input: {} }),
      });
      await v2(`/api/v2/tasks/${live.id}/queue`, {
        method: "POST",
        body: JSON.stringify({ message: COMMAND_MESSAGE }),
      });

      const { status, body } = await v2(`/api/v2/tasks/${live.id}/queue/flush`, { method: "POST" });
      assert.equal(status, 200, JSON.stringify(body));

      // No turn-end hook this time — it lands while the run is still working.
      await until(
        async () => (await v2(`/api/v2/tasks/${live.id}/queue`)).body.messages.length === 0,
        "the slash command to leave the queue mid-turn"
      );
      await until(async () => {
        const { body: buf } = await v2(`/api/v2/runs/${runId}/buffer`);
        return buf.data.includes(COMMAND_MESSAGE);
      }, "the slash command to reach the PTY mid-turn");

      await v2(`/api/agent-hooks/StopFailure?run=${runId}`, {
        method: "POST",
        body: JSON.stringify({ error: "test" }),
      });
    });

    it("injects into the composer without queuing when asked", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${live.id}/queue`, {
        method: "POST",
        body: JSON.stringify({ message: INJECTED_MESSAGE, inject_only: true }),
      });
      assert.equal(status, 200, JSON.stringify(body));
      assert.deepEqual(body.messages, [], "an inject bypasses the queue entirely");
      await until(async () => {
        const { body: buf } = await v2(`/api/v2/runs/${runId}/buffer`);
        return buf.data.includes(INJECTED_MESSAGE);
      }, "the injected message to reach the composer");
    });

    it("holds a flush behind typed-but-unsent text, and NOT behind the terminal's wheel reports", async () => {
      // Per-keystroke input, written as the USER — the same `fromUser` write
      // the terminal socket makes for every byte the client sends.
      const type = (data) =>
        v2(`/api/runs/${runId}/feedback`, { method: "POST", body: JSON.stringify({ data }) });
      const flush = () => v2(`/api/v2/tasks/${live.id}/queue/flush`, { method: "POST" });
      await v2(`/api/v2/tasks/${live.id}/queue`, {
        method: "POST",
        body: JSON.stringify({ message: SCROLLED_MESSAGE }),
      });

      // Half a thought sits in the composer: the paste would clobber it.
      await type("half a thou");
      const held = await flush();
      assert.equal(held.status, 409, JSON.stringify(held.body));
      assert.match(held.body.error.message, /unsent input/);

      // Enter submits it (cat echoes it, nothing more); the model is empty again.
      await type("\r");
      // Now SCROLL. The native client reports every wheel notch as an SGR mouse
      // report; it is a CSI like an arrow key and must strip like one. It did
      // not — `<` was missing from the parameter class, `<64;33;12M` was kept
      // as typed text, and every flush after a scroll was refused with "unsent
      // input" against an EMPTY prompt (#4012).
      await type("\x1b[<64;33;12M\x1b[<65;33;12M\x1b[<64;33;12M");
      const { status, body } = await flush();
      assert.equal(status, 200, JSON.stringify(body));
      await until(
        async () => (await v2(`/api/v2/tasks/${live.id}/queue`)).body.messages.length === 0,
        "the flush to drain the queue after a scroll"
      );
    });
  });

  describe("task detail: the epic surfaces", () => {
    let epic;
    let leaf;

    before(async () => {
      epic = (await v2("/api/v2/tasks", {
        method: "POST",
        body: JSON.stringify({ title: "M0-F8 epic fixture", is_epic: true }),
      })).body;
      leaf = await createTask(repo, "M0-F8 leaf fixture");
    });

    after(async () => {
      for (const t of [epic, leaf]) if (t) await v2(`/api/v2/tasks/${t.id}`, { method: "DELETE" });
    });

    it("reports the IRE summary job as idle before anything has run", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${epic.id}/ire-summary`);
      assert.equal(status, 200, JSON.stringify(body));
      assert.deepEqual(body, {
        task_id: epic.id,
        status: "idle",
        error: null,
        started_at: null,
        summary: "",
      });
    });

    it("reads the summary out of the epic's pastebin", async () => {
      await v2(`/api/v2/tasks/${epic.id}/pastebin`, {
        method: "PUT",
        body: JSON.stringify({ content: "# summary\nwhat happened\n" }),
      });
      const { body } = await v2(`/api/v2/tasks/${epic.id}/ire-summary`);
      assert.equal(body.summary, "# summary\nwhat happened\n", "one store, two views of it");
    });

    it("refuses the summary for a task that is not an epic", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${leaf.id}/ire-summary`);
      assert.equal(status, 400, JSON.stringify(body));
      assert.match(body.error.message, /not an epic/);
    });

    it("refuses to post a summary for a local key that has no Jira issue", async () => {
      assert.match(epic.jira_key, /^SB-/, "a locally-created epic gets a local key");
      const { status, body } = await v2(`/api/v2/tasks/${epic.id}/ire-summary/jira-comment`, {
        method: "POST",
      });
      assert.equal(status, 400, JSON.stringify(body));
      assert.match(body.error.message, /local key/);
    });

    it("refuses Jira comments on a local key too", async () => {
      const read = await v2(`/api/v2/tasks/${epic.id}/jira-comments`);
      assert.equal(read.status, 400);
      const write = await v2(`/api/v2/tasks/${epic.id}/jira-comments`, {
        method: "POST",
        body: JSON.stringify({ comment: "hello" }),
      });
      assert.equal(write.status, 400);
    });

    it("reads Jira comments as an empty collection when Jira is not configured", async () => {
      // A real Jira key, so the local-key guard is not what is being tested; the
      // host has no Jira credentials, so lib/jira short-circuits without a fetch.
      const jiraKeyed = (await v2("/api/v2/tasks", {
        method: "POST",
        body: JSON.stringify({ title: "M0-F8 jira-keyed", jira_key: `SBF8J${process.pid}-1` }),
      })).body;
      const { status, body } = await v2(`/api/v2/tasks/${jiraKeyed.id}/jira-comments`);
      assert.equal(status, 200, JSON.stringify(body));
      assert.deepEqual(body.items, []);

      // And a write reports the missing configuration rather than pretending.
      const posted = await v2(`/api/v2/tasks/${jiraKeyed.id}/jira-comments`, {
        method: "POST",
        body: JSON.stringify({ comment: "documented" }),
      });
      assert.equal(posted.status, 400);
      assert.match(posted.body.error.message, /not configured/);
      await v2(`/api/v2/tasks/${jiraKeyed.id}`, { method: "DELETE" });
    });

    it("refuses a label backfill when the epic has no label", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${epic.id}/github-label/backfill`, {
        method: "POST",
      });
      assert.equal(status, 400, JSON.stringify(body));
      assert.match(body.error.message, /no github label/);
    });

    it("backfills nothing, without touching gh, when no child has a PR", async () => {
      // Only a label from the configured preset list is settable, and a sibling
      // test file rewrites that list, so read it fresh and retry once rather than
      // pinning a value this file does not own.
      let label = null;
      for (let attempt = 0; attempt < 3 && label === null; attempt++) {
        const candidate = (await api("/api/v2/settings")).github.labels[0];
        if (!candidate) {
          // The defaults ship NO label (a team's come with its preset), so
          // give the host one to pick rather than wait for a sibling to.
          await api("/api/v2/settings", {
            method: "PATCH",
            body: JSON.stringify({ github: { labels: ["sb-epic-label"] } }),
          });
          continue;
        }
        const res = await v2(`/api/v2/tasks/${epic.id}`, {
          method: "PATCH",
          body: JSON.stringify({ github_label: candidate }),
        });
        if (res.status === 200) label = candidate;
      }
      assert.ok(label, "the host must have at least one configured github label");

      // No child task carries a PR, so `ensurePrLabels` has no repo to group and
      // never shells out — a real success path that cannot reach the network.
      const { status, body } = await v2(`/api/v2/tasks/${epic.id}/github-label/backfill`, {
        method: "POST",
      });
      assert.equal(status, 200, JSON.stringify(body));
      assert.deepEqual(body, { label, total: 0, already: 0, labeled: 0, failed: 0 });
    });

    it("refuses an integration PR when the epic has no integration branch", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${epic.id}/integration-pr`, {
        method: "POST",
      });
      assert.equal(status, 400, JSON.stringify(body));
      assert.equal(body.error.code, "invalid_request");
    });

    it("404s the integration PR for a task that does not exist", async () => {
      const { status } = await v2("/api/v2/tasks/99999999/integration-pr", { method: "POST" });
      assert.equal(status, 404);
    });
  });

  describe("task detail: the Slack writes", () => {
    const UNTRACKED_PR = "https://github.com/Acme/StackBoard/pull/424243";
    let slacked;

    before(async () => {
      slacked = await createTask(repo, "M0-F8 slack fixture");
    });

    after(async () => {
      if (slacked) await v2(`/api/v2/tasks/${slacked.id}`, { method: "DELETE" });
    });

    // The task page's Slack section. Empty on a fresh task — nothing is linked
    // — but it must still be a 200 with an `items` array: the page mounts it
    // unconditionally, so an error here is an error on every task.
    it("lists the task's linked Slack threads, empty when none are", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${slacked.id}/slack-threads`);
      assert.equal(status, 200, JSON.stringify(body));
      assert.deepEqual(body.items, []);
    });

    it("rejects a link that is not a Slack archive link, before reaching Slack", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${slacked.id}/slack-threads`, {
        method: "POST",
        body: JSON.stringify({ link: "https://example.com/nope" }),
      });
      assert.equal(status, 400, JSON.stringify(body));
      assert.match(body.error.message, /not a Slack message link/);
    });

    it("refuses a review request for a PR this task does not track", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${slacked.id}/review-request`, {
        method: "POST",
        body: JSON.stringify({ url: UNTRACKED_PR }),
      });
      // The guard fires before any Slack call — which is also what keeps this
      // route from being a generic "post anything to Slack" surface.
      assert.equal(status, 400, JSON.stringify(body));
      assert.match(body.error.message, /not tracked/);
    });

    it("refuses a cc for a PR this task does not track", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${slacked.id}/review-request/cc`, {
        method: "POST",
        body: JSON.stringify({ url: UNTRACKED_PR, user_id: "U0123ABC" }),
      });
      assert.equal(status, 400, JSON.stringify(body));
      assert.match(body.error.message, /not tracked/);
    });

    it("rejects a user id that is not a Slack id", async () => {
      const { status, body } = await v2(`/api/v2/tasks/${slacked.id}/review-request/cc`, {
        method: "POST",
        body: JSON.stringify({ url: UNTRACKED_PR, user_id: "<@everyone>" }),
      });
      assert.equal(status, 400, JSON.stringify(body));
      assert.match(body.error.message, /not a Slack user id/);
    });

    it("404s both review writes for a task that does not exist", async () => {
      for (const url of [
        "/api/v2/tasks/99999999/review-request",
        "/api/v2/tasks/99999999/review-request/cc",
      ]) {
        const { status } = await v2(url, {
          method: "POST",
          body: JSON.stringify({ url: UNTRACKED_PR, user_id: "U0123ABC" }),
        });
        assert.equal(status, 404, url);
      }
    });
  });

  describe("GET /api/v2/user-prompts", () => {
    it("returns a paged, schema-valid log with a live total", async () => {
      const { status, body } = await v2("/api/v2/user-prompts");
      // A payload that missed userPromptsPageSchema would come back 500.
      assert.equal(status, 200, `expected 200, got ${status}: ${JSON.stringify(body)}`);
      assert.ok(Array.isArray(body.items), "a page is { items: [...] }");
      assert.ok("next_cursor" in body, "the prompt log is paged");
      assert.equal(typeof body.total, "number", "the collection carries the live total");
      for (const p of body.items) {
        // No presentation-shaped field, and the timestamp is epoch ms.
        for (const k of Object.keys(p)) assert.ok(!PRESENTATION.test(k), k);
        assert.ok(p.created_at > 1_600_000_000_000, `created_at ${p.created_at} is not epoch ms`);
      }
    });

    it("rejects a bad limit rather than silently clamping", async () => {
      const { status } = await v2("/api/v2/user-prompts?limit=0");
      assert.equal(status, 400);
    });
  });

  // ── the phase-wide promise ──────────────────────────────────────────────

  it("is the only task collection — the legacy routes are retired", async () => {
    // M1-F22 deleted app/api/tasks/**; every client is on /api/v2 now.
    assert.equal((await fetch(`${BASE_URL}/api/tasks`)).status, 404);
    assert.equal((await fetch(`${BASE_URL}/api/tasks/${task.id}`)).status, 404);

    const mine = (await v2("/api/v2/tasks")).body.items.find((t) => t.id === task.id);
    assert.ok(mine, "…and the v2 collection still has the task");
    assert.equal(mine.agent, null, "a user-driven task names no agent");
  });
});
