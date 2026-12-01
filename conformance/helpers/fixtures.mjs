/**
 * The full fixture state the M1 gates need, in ONE module.
 *
 * Half of M1's 21 routes render nothing on an empty database, so "renders its
 * primary content" is unverifiable without seeded state — and the same is true
 * of the CLI suite. M1-F20 (`test/cli-v2/`) and M1-F23 (the parity sweep) both
 * consume this instead of each inventing their own.
 *
 * Two rules shape every helper here:
 *
 *   1. **Writes go through `/api/v2`** wherever a v2 write exists. That is not
 *      ceremony: building the gates' own fixture out of the surface under test
 *      is itself a check that the write surface is usable, and M1-F22 deletes
 *      the legacy routes — a fixture pinned to them would die with them. This
 *      is why the repo / task / column-move writes here do NOT go through
 *      `seed.mjs`'s legacy-route primitives; `seedRun` — which has no v2
 *      equivalent BY DESIGN, because `POST /api/v2/runs` would launch the real
 *      `claude` launcher — is imported and reused as-is.
 *
 *   2. **Deterministic and offline.** No network, no real `claude`, no
 *      wall-clock ordering. The git fixture is a `git init` repo in a temp dir
 *      with no remote; the sessions are `seedRun`'s daemon-spawned shell; every
 *      wait is a bounded poll, never a sleep.
 *
 * Two places still write SQLite directly, for the same reason `seedRun` does —
 * there is no HTTP path that reaches them without a repo, a network or a real
 * agent session: the project's outcome contract (`task.orchestrator`) and the
 * Slack conversation a queued reply hangs off. The contract write is followed
 * by a bounded poll of the v2 read, because `lib/tasks.ts` memoizes
 * `listTasks()` for 50ms and a direct write is invisible inside that window.
 *
 * Everything is uniquely keyed per call, so `seedFullFixture()` twice in one
 * suite run is not a conflict.
 */
import Database from "better-sqlite3";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { api, DB_PATH } from "./host.mjs";
import { seedRun } from "./seed.mjs";

/** Unique per process AND per call, so a second `seedFullFixture()` collides
 *  with nothing the first one created (custom tab ids, jira keys, dedup keys). */
let counter = 0;
const uniq = (prefix) => `${prefix}${process.pid}x${++counter}`;

/** The fixture repo's default branch. Explicit, so `git init`'s host-configured
 *  `init.defaultBranch` can't make the base assertions depend on the machine. */
const DEFAULT_BRANCH = "main";
/** Committed inside the worktree — what makes `…/diff` non-empty. */
const WORKTREE_FILE = "written-by-the-agent.txt";

// ── small utilities ───────────────────────────────────────────────────────

/** Poll `fn` until it returns something truthy. Bounded; never a bare sleep. */
async function until(fn, what, timeoutMs = 10_000) {
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    const value = await fn();
    if (value) return value;
    if (Date.now() > deadline) throw new Error(`fixtures: timed out waiting for ${what}`);
    await new Promise((r) => setTimeout(r, 25));
  }
}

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
 * `~/.claude/projects/<encoded>` — provisioning lays one of these down per
 * checkout (the repo, and a symlink for the worktree), so cleanup has to take
 * them with it. The encoding mirrors `lib/memory.ts`'s `encodeCwd` EXACTLY:
 * `/` and `.` become `-` and nothing else does.
 */
function memoryDirFor(absPath) {
  return path.join(os.homedir(), ".claude", "projects", absPath.replace(/[/.]/g, "-"));
}

/** One statement against the host's SQLite file. See the header for why. */
function write(sql, ...params) {
  const db = new Database(DB_PATH);
  try {
    return db.prepare(sql).run(...params);
  } finally {
    db.close();
  }
}

const json = (method, body) => ({ method, body: JSON.stringify(body) });

// ── repo ──────────────────────────────────────────────────────────────────

/**
 * A throwaway git repo on `main` with one commit. No remote, so nothing that
 * touches it can reach the network.
 */
export function makeFixtureRepo() {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), `sb-fixture-repo-${process.pid}-`));
  git(dir, "init", "-q", "-b", DEFAULT_BRANCH);
  commit(dir, "README.md", "# fixture repo\n", "initial");
  return dir;
}

/** Register that repo — the board needs at least one configured repo before the
 *  Toolbox's Chat and Terminal tabs have anything to pick. */
export async function seedGitRepo() {
  const dir = makeFixtureRepo();
  const repo = await api("/api/v2/repos", json("POST", { path: dir }));
  return { repo, dir };
}

// ── board columns ─────────────────────────────────────────────────────────

/** The canonical column ids, read from the API rather than re-listed here, so
 *  a new column in `lib/columns.ts` widens the fixture automatically. */
export async function columnIds() {
  return (await api("/api/v2/columns")).items.map((c) => c.id);
}

/**
 * One task in every board column. Half the board's screens are per-column
 * renders, so an empty lane is an unverifiable lane.
 */
export async function seedColumnTasks() {
  const byColumn = {};
  for (const column of await columnIds()) {
    const task = await api("/api/v2/tasks", json("POST", { title: `Fixture — ${column}` }));
    await api(`/api/v2/tasks/${task.id}`, json("PATCH", { column_id: column }));
    byColumn[column] = task.id;
  }
  return byColumn;
}

// ── the live session + its worktree ───────────────────────────────────────

/**
 * A task with a live session AND a worktree carrying changes — the fixture the
 * task-detail screen's terminal, Files tree and Diff tab all need.
 *
 * The session is `seedRun`'s daemon-spawned shell, never the real launcher. The
 * change is a real commit in a real provisioned worktree, so
 * `GET /api/v2/tasks/{id}/files` sees a tree and `…/diff` a diff — against the
 * repo's DEFAULT branch, which is what `resolveDefaultBase` picks.
 *
 * The task takes a key of its own rather than the next `SB-<n>`: the worktree
 * root is keyed by it, and a fixture must not be able to land on a real task's
 * directory if it is ever run against a host without `STACKBOARD_WORKTREES`.
 */
export async function seedLiveWorktreeTask(repo) {
  const { repo: gitRepo, dir } = repo ?? (await seedGitRepo());
  const task = await api(
    "/api/v2/tasks",
    json("POST", { title: "Fixture — live session", jira_key: uniq("SBFIX").toUpperCase() })
  );
  const workspace = await api(
    "/api/v2/workspaces",
    json("POST", { task_id: task.id, repo_id: gitRepo.id, use_worktree: true })
  );
  const worktreePath = workspace.worktree_path;
  if (!worktreePath || !fs.existsSync(path.join(worktreePath, ".git"))) {
    throw new Error(`fixtures: no worktree provisioned for task ${task.id}`);
  }
  // Work in the worktree, as an agent would — this commit IS the diff.
  commit(worktreePath, WORKTREE_FILE, "the agent's change\n", "the agent's commit");

  await api(`/api/v2/tasks/${task.id}`, json("PATCH", { column_id: "in_progress" }));
  const { runId, pid } = await seedRun(task.id);
  return { taskId: task.id, repoId: gitRepo.id, repoDir: dir, worktreePath, runId, pid };
}

// ── the orchestrator project ──────────────────────────────────────────────

/** The outcome contract the fixture project delivers against. */
const FIXTURE_CONTRACT = [
  {
    id: "D1",
    statement: "The fixture project renders with a contract.",
    acceptance: "GET /api/v2/projects/{id} returns a non-empty contract.",
    demo: "Open /orchestrator and pick the fixture project.",
  },
  {
    id: "D2",
    statement: "The fixture project renders with cards and a ledger.",
    acceptance: "GET /api/v2/projects/{id}/events returns at least one row.",
    demo: "Open the project's activity feed.",
  },
];

/**
 * One Orchestrator project with a contract, cards and ledger rows.
 *
 * Created with NO repos on purpose: `createProject` spawns the project's keeper
 * session the moment it has a repo to run in, and that is the real `claude`
 * launcher. Repo-less, `syncKeeperTask` returns without starting anything and
 * `ensureProjectFeatureBranch` has nothing to reach for.
 *
 * The project stays in `planning`. `isCascadeActive` is false outside the build
 * phases, so the dispatch loop and the 5-minute monitor leave it alone — a
 * fixture must not start launching workers half way through a test run.
 *
 * Cards are created through `/api/mcp/plan`, the same retained machine
 * interface the Planner agent uses (there is no v2 write for a card, and it is
 * a stage agent's tool by design). The contract has no HTTP path at all that
 * does not want a repo and a committed PRD file, so it is written straight to
 * the blob and then waited for through the v2 read.
 */
export async function seedProject() {
  const project = await api(
    "/api/v2/projects",
    json("POST", { title: `Fixture project ${uniq("")}`, goal: "Give the M1 gates a project to render." })
  );
  // The Planner's tools resolve their project from the run they are called on.
  const { runId } = await seedRun(project.id);

  const cards = [];
  for (const [i, card] of [
    { feature_id: "F1", title: "Fixture card — foundation", delivers: ["D1"] },
    { feature_id: "F2", title: "Fixture card — dependent", delivers: ["D2"], depends_on: ["F1"] },
  ].entries()) {
    const res = await api(
      `/api/mcp/plan?run=${runId}`,
      json("POST", {
        action: "create_subtask",
        description: `Fixture card ${i + 1}.`,
        verification: "Nothing to verify — this card exists to be rendered.",
        ...card,
      })
    );
    if (!res.ok) throw new Error(`fixtures: create_subtask failed: ${JSON.stringify(res)}`);
    cards.push(res.id);
  }

  await api(`/api/v2/projects/${project.id}`, json("PATCH", { status: "planning" }));

  // The contract, straight into the epic's blob — merged, never clobbered.
  const row = new Database(DB_PATH, { readonly: true });
  let meta;
  try {
    meta = JSON.parse(
      row.prepare("SELECT orchestrator FROM task WHERE id = ?").get(project.id).orchestrator
    );
  } finally {
    row.close();
  }
  write(
    "UPDATE task SET orchestrator = ? WHERE id = ?",
    JSON.stringify({ ...meta, contract: FIXTURE_CONTRACT }),
    project.id
  );
  await until(
    async () => (await api(`/api/v2/projects/${project.id}`)).contract.length > 0,
    "the project's contract to read back through v2"
  );

  // A filed blocker is a real ledger row AND the Decision Inbox entry the
  // Orchestrator tab renders — one write, two fixtures.
  await api(
    `/api/v2/cards/${cards[1]}/blockers`,
    json("POST", {
      type: "decision",
      label: "Which way should the fixture go?",
      question: "Which way should the fixture go? (nothing depends on the answer)",
    })
  );

  return { projectId: project.id, runId, cardIds: cards, contract: FIXTURE_CONTRACT };
}

// ── the rest of the board's screens ───────────────────────────────────────

/** A configured custom tab — `/custom/[id]` has no route without one. */
export async function seedCustomTab() {
  return api(
    "/api/v2/custom-tabs",
    json("POST", {
      id: uniq("fixture-tab-"),
      label: "Fixture Tab",
      url: "https://example.invalid/fixture",
    })
  );
}

/**
 * One unread notification, through the same flow a real event takes.
 *
 * The read state is then set explicitly, and that is not belt-and-braces:
 * `createNotification` DEDUPS within 30 seconds, so on a host a sibling test
 * file is also driving, the create can hand back a row that file has already
 * marked read. The fixture's claim is an UNREAD row in the hub, not a freshly
 * inserted one — so the row is marked unread and read back from the hub.
 */
export async function seedUnreadNotification() {
  const created = await api("/api/v2/notifications/test", { method: "POST" });
  await api("/api/v2/notifications", json("PATCH", { unread_id: created.id }));
  const { items } = await api("/api/v2/notifications?limit=500");
  const row = items.find((n) => n.id === created.id);
  if (!row) throw new Error(`fixtures: notification ${created.id} is not in the hub`);
  return row;
}

/**
 * One queued Slack send.
 *
 * The queue is fed by replying to a tracked conversation, and there is no
 * offline way to acquire one — `…/conversations/refresh` fetches from Slack —
 * so the conversation row is written directly and the SEND goes through the v2
 * write, which is the part the gates care about.
 *
 * The send delay is pushed out to two hours first: at the default 5 minutes the
 * per-minute `slack-queue-sweep` cron would reach `fire_at` inside a long suite
 * run, try to post with Slack disconnected, and flip the row from `pending` to
 * `failed` — a fixture that decays into a different fixture mid-run.
 */
export async function seedQueuedSlackSend() {
  // A config group is merged over the current one, so this changes the delay
  // and leaves the rest of the Slack settings — the tokens included — alone.
  await api("/api/v2/settings", json("PATCH", { slack: { send_delay_minutes: 120 } }));

  const dedupKey = uniq("fixture-slack-");
  const conversationId = Number(
    write(
      `INSERT INTO slack_activity (dedup_key, kind, channel, channel_name, author, author_name, text, ts, thread_ts, messages)
       VALUES (?, 'mention', 'C0FIXTURE', 'fixture-channel', 'U0FIXTURE', 'Fixture User', ?, ?, ?, '[]')`,
      dedupKey,
      "A fixture mention, so the Send queue has something to hang off.",
      `${dedupKey}.000100`,
      `${dedupKey}.000100`
    ).lastInsertRowid
  );

  // No poll needed here: `getActivityItem` is an unmemoized read straight off
  // the DB, so the row is visible to the route the moment the insert returns.
  const reply = await api(
    `/api/v2/slack/conversations/${conversationId}/replies`,
    json("POST", { text: "A queued fixture reply — never actually sent.", queued: true })
  );
  return { conversationId, queuedSendId: reply.queued_send.id };
}

/** A page moved off the sidebar into the Toolbox, so the Toolbox's hosted-page
 *  path is actually exercised rather than rendering the stock strip alone. */
export async function seedNavPlacement(placement = { "/monitoring": "toolbox" }) {
  const settings = await api("/api/v2/settings", json("PATCH", { nav_placement: placement }));
  return settings.nav_placement;
}

/**
 * An open PR with CI status — the one fixture that cannot be built offline.
 *
 * A tracked PR is only half of it: `GET /api/v2/prs` is snapshot-only, and the
 * snapshot comes from the poller shelling out to `gh` against real GitHub. So
 * there are exactly two honest outcomes, and faking a GitHub response is not
 * one of them — a fabricated `pr_snapshot` row would make the gates report a
 * screen as verified that nobody ever saw with real data.
 *
 * Pass a `url` (or set `STACKBOARD_FIXTURE_PR_URL`) on a machine with an
 * authenticated `gh` and the PR is tracked and polled for real. With neither —
 * the offline default, and what CI always sees — this answers
 * `{ available: false, reason }`, and the consuming card records the route as
 * "fixture impossible" in `docs/parity/m1/` instead of quietly passing.
 */
export async function seedOpenPr({ url = process.env.STACKBOARD_FIXTURE_PR_URL, taskId } = {}) {
  if (!url) {
    return {
      available: false,
      reason:
        "no open PR fixture: an open PR with CI status needs a real GitHub PR and an " +
        "authenticated `gh` (the /api/v2/prs read is snapshot-only, and the snapshot " +
        "comes from the poller). Set STACKBOARD_FIXTURE_PR_URL to supply one.",
    };
  }
  const host = taskId ?? (await api("/api/v2/tasks", json("POST", { title: "Fixture — PR host" }))).id;
  try {
    await api(`/api/v2/tasks/${host}/prs`, json("POST", { url }));
    // The poller's own two cron jobs — one code path, no parallel fetch.
    const prs = await api("/api/v2/prs", { method: "POST" });
    const pr = prs.items.find((p) => p.url === url);
    if (!pr?.snapshotted) {
      return { available: false, reason: `${url} was tracked but never snapshotted — is \`gh\` authenticated?` };
    }
    return { available: true, url, taskId: host, pr };
  } catch (err) {
    return { available: false, reason: `${url} could not be tracked: ${err.message}` };
  }
}

// ── everything, in one call ───────────────────────────────────────────────

/**
 * Every fixture the M1 gates need, in one call. Returns the created ids so a
 * consumer can address them; the per-area helpers above seed a slice.
 *
 * Slack stays DISCONNECTED on purpose — `/slack` rendering its disconnected
 * state is a legitimate fixture, not a skip.
 */
export async function seedFullFixture() {
  const repo = await seedGitRepo();
  const columnTaskIds = await seedColumnTasks();
  const live = await seedLiveWorktreeTask(repo);
  const project = await seedProject();
  const customTab = await seedCustomTab();
  const notification = await seedUnreadNotification();
  const slack = await seedQueuedSlackSend();
  const navPlacement = await seedNavPlacement();
  const pr = await seedOpenPr();

  return {
    repoId: repo.repo.id,
    repoDir: repo.dir,
    columnTaskIds,
    live,
    project,
    customTabId: customTab.id,
    notification,
    slack,
    navPlacement,
    pr,
  };
}

/**
 * Undo what `seedFullFixture` left OUTSIDE the harness's temp dir.
 *
 * The DB, the settings file and the worktrees root are all redirected into the
 * per-run temp dir and go away with it. These do not: the fixture repos live in
 * `os.tmpdir()`, and provisioning writes a `~/.claude/projects/<encoded>` entry
 * per checkout — in the user's real home. Board rows are left alone; the DB is
 * thrown away whole.
 */
export function cleanupFixture(fixture) {
  const { repoDir, live } = fixture ?? {};
  const worktree = live?.worktreePath;
  for (const dir of [
    worktree && path.dirname(worktree),
    worktree && memoryDirFor(worktree),
    live?.repoDir && memoryDirFor(live.repoDir),
    live?.repoDir,
    repoDir && memoryDirFor(repoDir),
    repoDir,
  ]) {
    if (dir) fs.rmSync(dir, { recursive: true, force: true });
  }
}
