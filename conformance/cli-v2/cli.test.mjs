/**
 * M1-F20 — `cli/stackboard.mjs` on `/api/v2` (D9).
 *
 * The CLI is not a convenience path: the Manager pool spawns sessions that
 * triage the notification hub through it, so a broken CLI silently breaks an
 * unattended flow instead of producing an error a human sees. This suite drives
 * the REAL CLI as a child process against the harness host, seeded by M1-F1's
 * fixture module, and asserts two things:
 *
 *   1. **The output is byte-for-byte what it was before the migration.** The
 *      goldens under `golden/` were recorded by running the PRE-migration CLI
 *      (`git show <base>:cli/stackboard.mjs`) against this same harness — re-record
 *      with `STACKBOARD_CLI=<path> UPDATE_CLI_GOLDENS=1 node --test test/cli-v2/`.
 *      That is what makes "unchanged" a machine claim rather than a human one.
 *      Re-recorded once since, deliberately: the Blocked lane added a column to
 *      `task list` and a settable id to `task status`, and renamed Awaiting
 *      Feedback to Awaiting Answers (`lib/columns.ts`).
 *   2. **The Manager semantics survived the move.** M0 left the
 *      `x-stackboard-manager` branches on the legacy task routes on the grounds
 *      that "the Manager drives the CLI, not this API" — which this card makes
 *      false. Those branches are now v2's (see docs/api_v2/tasks.md § M1 gap
 *      fixes) and the tests below are what holds them there.
 *
 * **`stackboard restart` and `stackboard config` are deliberately not driven
 * end to end here**, and no assertion pretends otherwise. Both shell out to the
 * developer's machine before they reach the server, with no timeout and no
 * offline path: `config` runs `gh api user` and `git config` for its identity
 * defaults, and `restart` runs `pgrep -f dev-with-log.mjs` — which matches the
 * harness's OWN supervisor — then `next build`, then bounces it. Running either
 * inside `npm test` is non-deterministic at best and takes the host down at
 * worst. What the migration changed in them is pinned instead: the endpoints
 * they call (asserted against the real host), the `/api/` inventory of the
 * whole file, and the command surface itself via the `--help` golden.
 */
import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { promisify } from "node:util";
import { after, before, describe, it } from "node:test";
import { api, BASE_URL, cliCommand, REPO_ROOT, startHost, stopHost } from "../helpers/host.mjs";
import {
  cleanupFixture,
  seedColumnTasks,
  seedGitRepo,
  seedLiveWorktreeTask,
  seedUnreadNotification,
} from "../helpers/fixtures.mjs";
import { seedNotification } from "../helpers/seed.mjs";
import { keepStructureAnd, normalize } from "./normalize.mjs";

const execFileP = promisify(execFile);

const GOLDEN_DIR = path.join(path.dirname(fileURLToPath(import.meta.url)), "golden");
// `node cli/stackboard.mjs` on the TypeScript target, `$STACKBOARD_BIN` on Go (helpers/host.mjs).
const [CLI_BIN, ...CLI_ARGS] = cliCommand();
const RECORD = process.env.UPDATE_CLI_GOLDENS === "1";

/** A task whose every rendered field is fixed, so its row pins the alignment. */
const GOLDEN_KEY = "CLIV2-1";
const GOLDEN_TITLE = "CLI v2 golden task";

let host;
let fixture;
/** The deterministic task the goldens are rendered from. */
let golden;

before(async () => {
  host = await startHost();
  // The per-area helpers, not `seedFullFixture()`: this suite needs a task in
  // every column (so `task list` renders every group), a repo, a live session
  // and an unread notification — and the two fixtures it does NOT need (the
  // orchestrator project and the queued Slack send) are the two that write
  // SQLite directly. Every file of a run shares one host and one DB, so seeding
  // what this suite does not read makes SIBLING suites flaky, not this one.
  await seedColumnTasks();
  const repo = await seedGitRepo();
  const live = await seedLiveWorktreeTask(repo);
  fixture = { repoDir: repo.dir, live, notification: await seedUnreadNotification() };
  golden = await api("/api/v2/tasks", {
    method: "POST",
    body: JSON.stringify({ title: GOLDEN_TITLE, jira_key: GOLDEN_KEY }),
  });
});

after(async () => {
  cleanupFixture(fixture);
  await stopHost(host);
});

// ── running the real CLI ──────────────────────────────────────────────────

/**
 * Run `cli/stackboard.mjs` as a child process against the harness host.
 *
 * `--url` is the CLI's own base-URL override, so nothing here can reach the
 * user's live board on :8442. stdin is closed: no command under test prompts,
 * and an inherited stdin would hang the runner if one ever started to.
 */
async function cli(args, { manager, expectFail = false, url = BASE_URL } = {}) {
  const env = { ...process.env, NO_COLOR: "1" };
  delete env.STACKBOARD_URL;
  delete env.STACKBOARD_INJECT_ONLY;
  if (manager) env.STACKBOARD_MANAGER_ID = String(manager);
  else delete env.STACKBOARD_MANAGER_ID;
  try {
    const { stdout, stderr } = await execFileP(
      CLI_BIN,
      [...CLI_ARGS, ...args, "--url", url],
      { env, timeout: 60_000, maxBuffer: 8 * 1024 * 1024 }
    );
    assert.ok(!expectFail, `expected \`stackboard ${args.join(" ")}\` to fail, it exited 0`);
    return { code: 0, stdout, stderr };
  } catch (err) {
    if (!expectFail) {
      assert.fail(
        `\`stackboard ${args.join(" ")}\` exited ${err.code}\n` +
          `stdout: ${err.stdout}\nstderr: ${err.stderr}`
      );
    }
    return { code: err.code, stdout: err.stdout ?? "", stderr: err.stderr ?? "" };
  }
}

/** Compare against `golden/<name>.txt`, or write it when re-recording. */
function assertGolden(name, text) {
  const file = path.join(GOLDEN_DIR, `${name}.txt`);
  if (RECORD) {
    fs.mkdirSync(GOLDEN_DIR, { recursive: true });
    fs.writeFileSync(file, text);
    return;
  }
  assert.ok(fs.existsSync(file), `missing golden ${file} — re-record with UPDATE_CLI_GOLDENS=1`);
  assert.equal(text, fs.readFileSync(file, "utf8"), `output drifted from golden/${name}.txt`);
}

// ── the goldens ───────────────────────────────────────────────────────────

describe("stackboard CLI — output is unchanged by the v2 migration", () => {
  it("--help renders the whole command surface", async () => {
    // The claim this one carries: no command was added, removed or renamed.
    // `buildHelp` wraps to `process.stdout.columns`, which is undefined in a
    // pipe and falls back to 80 — deterministic. No host (a port nothing
    // listens on) reads every extension as on, so the WHOLE surface prints
    // whatever this shared host's switches happen to be mid-suite.
    const { stdout } = await cli(["--help"], { url: "http://127.0.0.1:9" });
    assertGolden("help", normalize(stdout));
  });

  it("task list renders the board grouped by column", async () => {
    const { stdout } = await cli(["task", "list", "--all"]);
    // Filter on the RAW text — the row ids the other rows are dropped by are
    // exactly what `normalize` tokenises away.
    assertGolden("task-list", normalize(keepStructureAnd(stdout, GOLDEN_KEY)));
  });

  it("task show renders a task with no session", async () => {
    const { stdout } = await cli(["task", "show", String(golden.id)]);
    assertGolden("task-show", normalize(stdout));
  });

  it("task show renders a task with a worktree and a live run", async () => {
    const { stdout } = await cli(["task", "show", String(fixture.live.taskId)]);
    assertGolden("task-show-live", normalize(stdout));
  });

  it("task create makes a task", async () => {
    const { stdout } = await cli(["task", "create", "A task the CLI made"]);
    assertGolden("task-create", normalize(stdout));
  });

  it("task status shows the current column, then moves it", async () => {
    const shown = await cli(["task", "status", String(golden.id)]);
    assertGolden("task-status-show", normalize(shown.stdout));

    const moved = await cli(["task", "status", String(golden.id), "in_review", "the", "CLI", "said", "so"]);
    assertGolden("task-status-move", normalize(moved.stdout));
    const after = await api(`/api/v2/tasks/${golden.id}`);
    assert.equal(after.column_id, "in_review");
  });

  it("task inject queues a prompt", async () => {
    const { stdout } = await cli(["task", "inject", String(golden.id), "look at this"]);
    assertGolden("task-inject", normalize(stdout));
    const queue = await api(`/api/v2/tasks/${golden.id}/queue`);
    assert.deepEqual(queue.messages, ["look at this"]);
  });

  it("notifications list renders the hub", async () => {
    const { stdout } = await cli(["notifications", "list", "--limit", "50"]);
    // The hub is capped at 50 rows server-side, so say so plainly if the
    // fixture row has aged out rather than failing on a row-less golden.
    assert.ok(
      stdout.includes(`[${fixture.notification.id}]`),
      `notification #${fixture.notification.id} is no longer in the 50-row hub`
    );
    assertGolden(
      "notifications-list",
      normalize(keepStructureAnd(stdout, `[${fixture.notification.id}]`))
    );
  });

  it("notifications read marks one read", async () => {
    // A row of this test's own, for the reason spelled out at
    // "notification → task → inject → lane → decision → read" below: the
    // fixture's notification comes from `POST …/notifications/test`, whose
    // title is a constant `createNotification` dedups on for 30 seconds, so a
    // sibling file's `seedUnreadNotification` re-opens the very row this
    // asserts is read. The command under test is the same either way.
    const notification = seedNotification();
    const { stdout } = await cli(["notifications", "read", String(notification.id)]);
    assertGolden("notifications-read", normalize(stdout));
    const { items } = await api("/api/v2/notifications?limit=500");
    assert.notEqual(
      items.find((n) => n.id === notification.id).read_at,
      null,
      "the notification is still unread"
    );
  });
});

// ── the --json surface a Manager agent parses ─────────────────────────────

describe("stackboard CLI — --json payloads keep their shape", () => {
  const parse = (stdout) => JSON.parse(stdout);

  it("task show --json is { task, latestRun, cacheExpired }", async () => {
    const { stdout } = await cli(["task", "show", String(golden.id), "--json"]);
    const payload = parse(stdout);
    assert.deepEqual(Object.keys(payload).sort(), ["cacheExpired", "latestRun", "task"]);
    assert.equal(payload.task.id, golden.id);
    assert.equal(payload.task.jira_key, GOLDEN_KEY);
    assert.equal(payload.latestRun, null);
    assert.equal(payload.cacheExpired, false);
    // Timestamps are unix SECONDS here, as they have always been — v2 ships
    // milliseconds and the CLI converts at the boundary.
    assert.ok(payload.task.created_at < 1e11, "created_at is not unix seconds");
    // Tri-state judge, re-encoded from v2's decoded mode.
    assert.equal(payload.task.judge_enabled, 1);
  });

  it("task show --json carries the latest run for a live session", async () => {
    const { stdout } = await cli(["task", "show", String(fixture.live.taskId), "--json"]);
    const { latestRun } = parse(stdout);
    assert.equal(latestRun.id, fixture.live.runId);
    assert.equal(latestRun.status, "running");
    assert.ok(latestRun.started_at < 1e11, "started_at is not unix seconds");
  });

  it("task list --json is the lean projection", async () => {
    const { stdout } = await cli(["task", "list", "--all", "--json"]);
    const payload = parse(stdout);
    assert.deepEqual(Object.keys(payload).sort(), ["count", "filter", "scope", "tasks"]);
    assert.equal(payload.scope, "all");
    const row = payload.tasks.find((t) => t.jiraKey === GOLDEN_KEY);
    assert.deepEqual(Object.keys(row).sort(), [
      "assigneeEmail", "column", "createdAt", "doneAt", "firstInProgressAt",
      "id", "issueType", "jiraKey", "lastPrompt", "repos", "session", "title", "updatedAt",
    ]);
  });

  it("notifications list --json is { notifications, unread }", async () => {
    const { stdout } = await cli(["notifications", "list", "--limit", "500", "--json"]);
    const payload = parse(stdout);
    assert.deepEqual(Object.keys(payload).sort(), ["notifications", "unread"]);
    const row = payload.notifications.find((n) => n.id === fixture.notification.id);
    assert.deepEqual(Object.keys(row).sort(), [
      "created_at", "id", "orchestratorProjectId", "read_at", "run_id", "task_id", "title", "type",
    ]);
    assert.ok(row.created_at < 1e11, "created_at is not unix seconds");
  });

  it("task status --json and task inject --json keep their acks", async () => {
    const status = parse((await cli(["task", "status", String(golden.id), "pending_done", "--json"])).stdout);
    assert.deepEqual(status, { ok: true });
    await api(`/api/v2/tasks/${golden.id}/queue`, { method: "DELETE" });
    const inject = parse((await cli(["task", "inject", String(golden.id), "and", "this", "--json"])).stdout);
    // `injected` is present only when the paste landed — the queued ack has
    // always been `{ ok, messages }`.
    assert.deepEqual(Object.keys(inject).sort(), ["messages", "ok"]);
    assert.deepEqual(inject.messages, ["and this"]);
    await api(`/api/v2/tasks/${golden.id}/queue`, { method: "DELETE" });
  });
});

// ── the Manager semantics the migration had to carry across ───────────────

describe("stackboard CLI — the Manager branches survived the move to v2", () => {
  /** A Manager id no pool session holds: `runMeta` answers null, which is the
   *  same shape a finished Manager's would be. Nothing is preempted by it. */
  const MANAGER = 987654;

  it("a Manager's `task status` stamps the verdict banner", async () => {
    const task = await api("/api/v2/tasks", {
      method: "POST",
      body: JSON.stringify({ title: "Manager lane change" }),
    });
    await cli(["task", "status", String(task.id), "in_review", "handed", "to", "review"], {
      manager: MANAGER,
    });
    const after = await api(`/api/v2/tasks/${task.id}`);
    assert.equal(after.column_id, "in_review");
    assert.equal(after.judge_last_source, "manager");
    assert.equal(after.judge_last_reason, "handed to review");
    assert.equal(after.judge_last_column, "in_review");
  });

  it("a reason-less Manager move still stamps, so no stale verdict is stranded", async () => {
    const task = await api("/api/v2/tasks", {
      method: "POST",
      body: JSON.stringify({ title: "Manager lane change, no reason" }),
    });
    await cli(["task", "status", String(task.id), "awaiting_user_action"], { manager: MANAGER });
    const after = await api(`/api/v2/tasks/${task.id}`);
    assert.equal(after.judge_last_source, "manager");
    assert.equal(after.judge_last_reason, "lane set by manager");
  });

  it("a human move records no Manager verdict", async () => {
    const task = await api("/api/v2/tasks", {
      method: "POST",
      body: JSON.stringify({ title: "Human lane change" }),
    });
    await cli(["task", "status", String(task.id), "in_review", "because", "I", "said"]);
    const after = await api(`/api/v2/tasks/${task.id}`);
    assert.equal(after.column_id, "in_review");
    assert.equal(after.judge_last_source, null);
  });

  it("a Manager may not park a card in in_testing without a live background task", async () => {
    const task = await api("/api/v2/tasks", {
      method: "POST",
      body: JSON.stringify({ title: "No background task here" }),
    });
    const { code, stderr } = await cli(["task", "status", String(task.id), "in_testing"], {
      manager: MANAGER,
      expectFail: true,
    });
    assert.equal(code, 1);
    assert.match(stderr, /in_testing requires a live background task/);
    const after = await api(`/api/v2/tasks/${task.id}`);
    assert.notEqual(after.column_id, "in_testing");
    // A human drag is exempt — same task, same absent background task.
    await cli(["task", "status", String(task.id), "in_testing"]);
    assert.equal((await api(`/api/v2/tasks/${task.id}`)).column_id, "in_testing");
  });

  it("a Manager's decision links to its run and lands in the verdict banner", async () => {
    const task = await api("/api/v2/tasks", {
      method: "POST",
      body: JSON.stringify({ title: "Manager decision" }),
    });
    await cli(["task", "decision", String(task.id), "left", "it", "for", "the", "user"], {
      manager: MANAGER,
    });
    const { items } = await api(`/api/v2/tasks/${task.id}/decisions`);
    assert.equal(items.length, 1);
    assert.equal(items[0].summary, "left it for the user");
    // No live Manager run behind this id, so the link is null rather than wrong.
    assert.equal(items[0].manager_session_id, null);
    const after = await api(`/api/v2/tasks/${task.id}`);
    assert.equal(after.judge_last_source, "manager");
    assert.equal(after.judge_last_reason, "left it for the user");
  });

  it("--inject-only reports whether it reached the live composer", async () => {
    // The fixture's live session HAS a PTY, so the paste lands.
    const live = await cli(
      ["task", "inject", String(fixture.live.taskId), "--inject-only", "typed, not sent"],
      { manager: MANAGER }
    );
    assert.match(live.stdout, /^injected into task #\d+ —/m);

    // A task with no session falls back to the queue, and says so.
    const parked = await api("/api/v2/tasks", {
      method: "POST",
      body: JSON.stringify({ title: "No session to paste into" }),
    });
    const queued = await cli(
      ["task", "inject", String(parked.id), "--inject-only", "queued instead"],
      { manager: MANAGER }
    );
    assert.match(queued.stdout, /^queued for task #\d+ —/m);
    const [fellBack] = (await api(`/api/v2/tasks/${parked.id}/queue`)).messages;
    assert.ok(fellBack.startsWith("[Injected by a StackBoard Manager"));
    assert.ok(fellBack.endsWith("queued instead"));
  });
});

// ── the whole Manager triage, end to end ──────────────────────────────────

describe("stackboard CLI — a Manager-style triage, end to end", () => {
  const MANAGER = 987655;

  /**
   * The flow the Manager pool actually runs, driven entirely through the CLI:
   * a notification arrives, the Manager reads the hub, opens the task behind
   * it, replies to its agent, sets the lane with a rationale, logs the decision
   * and marks the notification read. Every step is the real command; every
   * assertion is the board's own state afterwards.
   */
  it("notification → task → inject → lane → decision → read", async () => {
    const task = await api("/api/v2/tasks", {
      method: "POST",
      body: JSON.stringify({ title: "Triage me" }),
    });
    // A row of this test's own, not `POST …/notifications/test`: that route's
    // title is a constant and `createNotification` dedups on it for 30 seconds,
    // so on the shared host it hands back the SAME row `seedUnreadNotification`
    // uses — whose next call re-opens it, undoing the `notifications read`
    // this test's last assertion is about. See `seedNotification`.
    const notification = seedNotification();

    const hub = await cli(["notifications", "list", "--limit", "500", "--json"], { manager: MANAGER });
    const row = JSON.parse(hub.stdout).notifications.find((n) => n.id === notification.id);
    assert.ok(row, "the seeded notification is not in the hub the CLI printed");

    const shown = await cli(["task", "show", String(task.id)], { manager: MANAGER });
    assert.match(shown.stdout, /column:\s+backlog/);

    await cli(["task", "inject", String(task.id), "here", "is", "the", "answer"], { manager: MANAGER });
    // A Manager's message is labelled as automated triage before it reaches the
    // agent — the user is not the one speaking, and it is advice, not an order.
    const [injected] = (await api(`/api/v2/tasks/${task.id}/queue`)).messages;
    assert.match(injected, /^\[Injected by a StackBoard Manager — .*followed exactly\.\]\n\n/s);
    assert.ok(injected.endsWith("here is the answer"));

    await cli(["task", "status", String(task.id), "awaiting_feedback", "waiting", "on", "the", "agent"], {
      manager: MANAGER,
    });
    await cli(["task", "decision", String(task.id), "replied", "and", "parked", "it"], {
      manager: MANAGER,
    });
    await cli(["notifications", "read", String(notification.id)], { manager: MANAGER });

    const after = await api(`/api/v2/tasks/${task.id}`);
    assert.equal(after.column_id, "awaiting_feedback");
    assert.equal(after.judge_last_source, "manager");
    // The decision is the LAST verdict recorded, so it wins the banner.
    assert.equal(after.judge_last_reason, "replied and parked it");
    assert.equal((await api(`/api/v2/tasks/${task.id}/decisions`)).items.length, 1);
    const { items } = await api("/api/v2/notifications?limit=500");
    assert.notEqual(items.find((n) => n.id === notification.id).read_at, null);
  });
});

// ── what `restart` and `config` reach, without running them ───────────────

describe("stackboard CLI — every StackBoard call is on /api/v2", () => {
  /**
   * The acceptance grep, as a test. The only non-v2 `/api/` paths allowed are
   * the three retained terminal-transport routes the React UI also keeps, and
   * Bifrost's quota endpoint — which is another service's URL on another host
   * that happens to start with `/api/`.
   */
  it("the source names no legacy StackBoard route", () => {
    const source = fs.readFileSync(path.join(REPO_ROOT, "cli", "stackboard.mjs"), "utf8");
    const paths = new Set(
      // Newlines excluded: a backtick in one comment and a path in the next
      // would otherwise pair up into a match that is not a call at all.
      [...source.matchAll(/["`](\/api\/[^"`\n]*)["`]/g)].map((m) =>
        m[1].replace(/\$\{[^}]*\}/g, "{}")
      )
    );
    const allowed = new Set([
      "/api/events/stream",
      "/api/runs/{}/buffer",
      "/api/runs/{}/buffer?format=text",
      "/api/runs/{}/feedback",
      "/api/governance/virtual-keys/quota",
    ]);
    const strays = [...paths].filter((p) => !p.startsWith("/api/v2/") && !allowed.has(p));
    assert.deepEqual(strays, [], `legacy StackBoard routes still called: ${strays.join(", ")}`);
    // And the v2 surface is actually used, so an empty match can't pass this.
    assert.ok([...paths].some((p) => p.startsWith("/api/v2/")), "no /api/v2 paths found");
  });

  it("the endpoint `restart` bounces the host through answers what it prints from", async () => {
    // `dry_run` is the only way to exercise this without taking the host down;
    // the CLI branches on `supervised` and prints on `restarting`.
    const res = await api("/api/v2/host/restart", {
      method: "POST",
      body: JSON.stringify({ dry_run: true }),
    });
    assert.deepEqual(Object.keys(res).sort(), ["restarting", "supervised", "trigger"]);
    assert.equal(res.restarting, false);
    assert.equal(typeof res.supervised, "boolean");
  });

  it("the settings read `config` opens with is the v2 one", async () => {
    const settings = await api("/api/v2/settings");
    // The wizard reads these four off the top level of the response — the
    // legacy route wrapped the same object in `{ settings }`.
    for (const key of ["parent_dir", "branch_prefix", "jira", "providers"]) {
      assert.ok(key in settings, `settings.${key} is missing`);
    }
    assert.ok(Array.isArray(settings.providers));
  });
});
