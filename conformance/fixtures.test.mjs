/**
 * M1-F1 — the shared fixture harness (D8, D9).
 *
 * Proves `test/helpers/fixtures.mjs` actually produces the state the PRD's
 * "Fixture state the gates need" paragraph lists, asserted over `/api/v2` ONLY:
 * the gates read the board through v2, so a fixture that is only visible in
 * SQLite is not a fixture at all.
 *
 * Everything here is offline and deterministic — the git repo is a `git init`
 * with no remote, the session is the daemon-spawned shell, and the one fixture
 * that genuinely cannot exist offline (an open PR with CI status) is asserted
 * on its UNAVAILABLE path, which is the path CI always takes.
 */
import assert from "node:assert/strict";
import { after, before, describe, it } from "node:test";
import { api, startHost, stopHost } from "./helpers/host.mjs";
import {
  cleanupFixture,
  columnIds,
  seedCustomTab,
  seedFullFixture,
  seedOpenPr,
} from "./helpers/fixtures.mjs";

let host;
/** Both runs are kept: the second one is the idempotency claim. */
const seeded = [];

before(async () => {
  host = await startHost();
  seeded.push(await seedFullFixture());
});

after(async () => {
  for (const fixture of seeded) cleanupFixture(fixture);
  await stopHost(host);
});

const fixture = () => seeded[0];

describe("seedFullFixture: the board", () => {
  it("puts at least one task in every board column", async () => {
    const { items } = await api("/api/v2/tasks");
    const occupied = new Set(items.map((t) => t.column_id));
    for (const column of await columnIds()) {
      assert.ok(occupied.has(column), `no task in the ${column} column`);
    }
  });

  it("registers at least one repo", async () => {
    const { items } = await api("/api/v2/repos");
    assert.ok(items.length > 0, "no configured repo — the Toolbox tabs have nothing to pick");
    assert.ok(items.some((r) => r.id === fixture().repoId));
  });
});

describe("seedFullFixture: the live session and its worktree", () => {
  it("leaves the task with a running run", async () => {
    const { taskId, runId } = fixture().live;
    const { items } = await api(`/api/v2/runs?task_id=${taskId}&status=running`);
    assert.ok(
      items.some((r) => r.id === runId),
      `run ${runId} is not running: ${JSON.stringify(items)}`
    );
  });

  it("returns a non-empty file tree with the agent's change in it", async () => {
    const { taskId } = fixture().live;
    const files = await api(`/api/v2/tasks/${taskId}/files`);
    assert.ok(files.files.length > 0, "the worktree's tracked file tree is empty");
    assert.ok(files.changed.length > 0, "nothing changed against the base — the diff will be empty");
  });

  it("returns a non-empty diff", async () => {
    const { taskId } = fixture().live;
    const { diff } = await api(`/api/v2/tasks/${taskId}/diff`);
    assert.ok(diff.length > 0, "the diff is empty");
    assert.match(diff, /^diff --git/m, `not a unified diff: ${diff.slice(0, 200)}`);
  });
});

describe("seedFullFixture: the orchestrator project", () => {
  it("is listed, and carries its contract, its cards and its ledger", async () => {
    const { projectId, cardIds } = fixture().project;
    const list = await api("/api/v2/projects");
    assert.ok(list.items.some((p) => p.id === projectId), "the project is not listed");

    const project = await api(`/api/v2/projects/${projectId}`);
    assert.ok(project.contract.length > 0, "the project has no contract deliverables");
    assert.deepEqual(
      project.contract.map((d) => d.id).sort(),
      ["D1", "D2"],
      "the contract's deliverables did not survive the blob write"
    );
    for (const cardId of cardIds) {
      assert.ok(project.cards.some((c) => c.id === cardId), `card ${cardId} is missing`);
    }

    const ledger = await api(`/api/v2/projects/${projectId}/events`);
    assert.ok(ledger.items.length > 0, "the delivery ledger is empty");
    assert.ok(
      ledger.items.some((e) => e.kind === "blocked"),
      `no blocked row on the ledger: ${JSON.stringify(ledger.items.map((e) => e.kind))}`
    );
  });

  it("stays out of the build phase, so no cascade starts mid-run", async () => {
    const { projectId } = fixture().project;
    const project = await api(`/api/v2/projects/${projectId}`);
    assert.equal(project.status, "planning");
    assert.equal(project.cascade_active, false, "a fixture project must not dispatch workers");
  });
});

describe("seedFullFixture: the remaining screens", () => {
  it("configures a custom tab, so /custom/[id] has a route", async () => {
    // Test FILES share one host, and `test/api-v2/config.test.mjs` snapshots
    // and restores `settings.custom_tabs` WHOLESALE — a restore that lands
    // between this file's seed and this assertion drops our tab. Re-seed once
    // and assert on that: what is being proven is that `seedCustomTab()`
    // produces a tab the v2 read returns, not that no sibling file ever
    // rewrites the array.
    const listed = async () => (await api("/api/v2/custom-tabs")).items;
    if (!(await listed()).some((t) => t.id === fixture().customTabId)) {
      seeded[0].customTabId = (await seedCustomTab()).id;
    }
    assert.ok(
      (await listed()).some((t) => t.id === fixture().customTabId),
      "the custom tab is missing"
    );
  });

  it("leaves an unread notification in the hub", async () => {
    // The row is the one the seed READ BACK out of the hub, not the one the
    // create returned: `test/api-v2/integrations.test.mjs` shares this host and
    // marks the whole hub read, so the hub's live unread count at this moment
    // says nothing about whether the fixture seeded an unread row. Presence is
    // still checked against a live read — nothing in the suite deletes one.
    const seededRow = fixture().notification;
    assert.equal(seededRow.read_at, null, "the fixture did not leave the row unread");
    assert.equal(seededRow.type, "test");
    const { items } = await api("/api/v2/notifications?limit=500");
    assert.ok(items.some((n) => n.id === seededRow.id), "the seeded notification is not in the hub");
  });

  it("leaves a pending row in the Slack send queue", async () => {
    const { items } = await api("/api/v2/slack/queue");
    const row = items.find((s) => s.id === fixture().slack.queuedSendId);
    assert.ok(row, `the queued send is not pending: ${JSON.stringify(items)}`);
    assert.equal(row.status, "pending");
  });

  it("moves a page into the Toolbox", async () => {
    const settings = await api("/api/v2/settings");
    const placed = Object.values(settings.nav_placement).filter((p) => p === "toolbox");
    assert.ok(placed.length > 0, "nav_placement places nothing in the Toolbox — the hosted-page path is untested");
  });

  it("leaves Slack disconnected, which is a fixture and not a skip", async () => {
    const connection = await api("/api/v2/slack/connection");
    assert.equal(connection.user_token_configured, false);
    assert.equal(connection.team_id, null);
  });
});

describe("seedOpenPr", () => {
  it("reports the fixture unavailable offline, with a reason", async () => {
    const pr = fixture().pr;
    assert.equal(pr.available, false, "an open PR fixture cannot exist offline");
    assert.equal(typeof pr.reason, "string");
    assert.ok(pr.reason.length > 0, "an unavailable fixture must say why");
    assert.ok(!("pr" in pr), "an unavailable fixture must not carry a faked snapshot");
  });

  it("reports unavailable — never throws — when a supplied PR cannot be tracked", async () => {
    // A url the tracking route rejects outright: the failure has to come back
    // as the module's own `{ available: false, reason }`, or a consuming gate
    // would crash instead of recording "fixture impossible". The host task is
    // ours, so what the unavailable path left behind is checkable in isolation.
    const host = await api("/api/v2/tasks", {
      method: "POST",
      body: JSON.stringify({ title: "Fixture — PR host under test" }),
    });
    const pr = await seedOpenPr({ url: "https://example.invalid/not/a/pull/request", taskId: host.id });
    assert.equal(pr.available, false);
    assert.match(pr.reason, /could not be tracked/);
    assert.ok(!("pr" in pr));

    // Nothing was tracked and nothing was fabricated — a made-up `pr_snapshot`
    // row would make a gate pass on data nobody ever saw.
    const { items } = await api("/api/v2/prs");
    assert.deepEqual(items.filter((p) => p.task_id === host.id), []);
  });
});

describe("seedFullFixture: run twice", () => {
  it("seeds a second, independent copy without throwing", async () => {
    const second = await seedFullFixture();
    seeded.push(second);

    assert.notEqual(second.repoId, fixture().repoId);
    assert.notEqual(second.customTabId, fixture().customTabId);
    assert.notEqual(second.project.projectId, fixture().project.projectId);
    assert.notEqual(second.live.taskId, fixture().live.taskId);
    assert.notEqual(second.slack.queuedSendId, fixture().slack.queuedSendId);

    // And the second copy is as usable as the first.
    const { diff } = await api(`/api/v2/tasks/${second.live.taskId}/diff`);
    assert.ok(diff.length > 0, "the second copy's worktree carries no changes");
    const queue = await api("/api/v2/slack/queue");
    assert.equal(
      queue.items.filter((s) => s.status === "pending").length >= 2,
      true,
      "both queued sends should still be pending"
    );
  });
});
