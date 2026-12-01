/**
 * The v2 extensions group — the plugin system end to end, on the harness host.
 *
 * A FIXTURE extension is written into a temp git repo and installed through
 * the real route (`POST /api/v2/extensions/installs` with a local path, which
 * `git clone` takes exactly like a GitHub URL), so every seam it registers is
 * proven over the wire: its declarative page, its own route, its MCP tool,
 * its cron job, its probe, its settings form. Then the switch: off withdraws
 * all of them, on brings them back, uninstall deletes the clone.
 *
 * The three bundled extensions are proven the other way round — their seams
 * are compiled in, so what is asserted is that switching one OFF withdraws
 * the jobs, probes, tools and routes its manifest says it owns, and that
 * switching it back ON restores them.
 *
 * The host's installed root is `STACKBOARD_EXTENSIONS` (test/helpers/host.mjs
 * points it inside the throwaway dir), so nothing here touches the real
 * ~/.stackboard/extensions.
 */
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { after, before, describe, it } from "node:test";
import { BASE_URL, api, startHost, stopHost } from "../helpers/host.mjs";

let host;
// Solo: switching a bundled extension off withdraws its routes, rows, agents
// and flows for EVERY file on the shared host, so this file runs alone.
before(async () => {
  host = await startHost({ solo: true });
});
after(async () => {
  await stopHost(host);
});

const FIXTURE_ID = "fixture-ext";

const MANIFEST = {
  id: FIXTURE_ID,
  name: "Fixture",
  version: "0.1.0",
  description: "The extension the suite installs.",
  category: "test",
  main: "index.mjs",
  cors_origins: ["https://captions.example.invalid"],
  pages: [{ id: "home", label: "Fixture", icon: "puzzle", placement: "toolbox" }],
  settings: [
    { path: "greeting", label: "Greeting", type: "text", help: "What the page says." },
    { path: "loud", label: "Loud", type: "bool" },
  ],
};

const INDEX = `
export function register(host) {
  host.db.exec("CREATE TABLE IF NOT EXISTS ext_fixture_ext_hits (n INTEGER)");
  host.db.exec("CREATE TABLE IF NOT EXISTS ext_fixture_ext_sends (id INTEGER PRIMARY KEY, task_id INTEGER, body TEXT, status TEXT NOT NULL DEFAULT 'pending', created_at INTEGER NOT NULL)");
  host.page("home", ({ query }) => [
    { type: "markdown", body: "# " + (host.config().greeting ?? "hello") + (query.who ? " " + query.who : "") },
    { type: "actions", actions: [{ label: "Ping", method: "POST", path: "ping", body: { from: "page" } }, { label: "Detail", navigate: "ext:fixture-ext/home?who=you" }] },
    { type: "table", columns: ["k", "v"], rows: [["a", "1"]] },
  ]);
  // ── contribution points ──
  host.slot("task", ({ task_id }) => [{ type: "markdown", body: "slot for task " + task_id }]);
  host.cards((ids) => Object.fromEntries(ids.filter((i) => i % 2 === 1).map((i) => [i, { badge: "odd", tooltip: "task " + i }])));
  host.route("POST", "badge", ({ body }) => { host.badge("home", body.count); return {}; });
  // ── a review buffer of its own ──
  host.outbound({
    list: () => host.db.prepare("SELECT id, task_id, 'send' AS action, 'nowhere' AS target, body, status, NULL AS fire_at, NULL AS error, created_at FROM ext_fixture_ext_sends ORDER BY id DESC").all(),
    approve: (id) => host.db.prepare("UPDATE ext_fixture_ext_sends SET status = 'sent' WHERE id = ?").run(id),
    cancel: (id) => host.db.prepare("UPDATE ext_fixture_ext_sends SET status = 'cancelled' WHERE id = ?").run(id),
  });
  host.route("POST", "queue", ({ body }) => {
    const r = host.db.prepare("INSERT INTO ext_fixture_ext_sends (task_id, body, created_at) VALUES (?, ?, unixepoch())").run(body.task_id ?? null, body.text);
    return { id: Number(r.lastInsertRowid) };
  });
  // ── action items + the accept hook ──
  host.onAcceptReply((item) => { host.db.prepare("INSERT INTO ext_fixture_ext_hits (n) VALUES (?)").run(item.id); return null; });
  host.route("POST", "propose", async ({ body }) => ({ rows: (await host.proposeActionItems({ ref: body.ref, link: "https://example.invalid/t", items: body.items })).map((r) => r.id) }));
  // ── a standing fault: one unread row however often it is reported, filed as an item, cleared when over ──
  host.route("POST", "fault", ({ body }) => {
    if (body?.clear) host.clearNotify("extension_setup", "Fixture fault");
    else host.notify({ type: "extension_setup", once: "Fixture fault", title: "Fixture fault, pass " + body?.n, fix: { title: "Fix the fixture", detail: "d", link: "/api/v2/extensions/fixture-ext/routes/ping" } });
    return {};
  });
  // ── lifecycle hooks: refuse a bad Save, take back what setup installed on the way off ──
  host.onConfig((next) => { if (next.greeting === "refuse me") throw host.httpError("invalid_request", "not that greeting"); });
  host.onDisable(() => host.db.prepare("INSERT INTO ext_fixture_ext_hits (n) VALUES (-1)").run());
  host.route("GET", "undone", () => ({ count: host.db.prepare("SELECT COUNT(*) AS c FROM ext_fixture_ext_hits WHERE n = -1").get().c }));
  // ── a one-shot through the configured launcher roles (no model on the harness host, so it answers an error) ──
  host.route("POST", "ask", async () => host.oneshot({ name: "ask", system: "s", user: "u", timeoutMs: 2000 }));
  // ── a setup preset — registered on demand, so the preset exists only for
  // the moments the preset test asks (other files assert the stock list) ──
  host.route("POST", "preset", ({ body }) => { host.preset(body?.preset ?? { id: "fixture-team", label: "Fixture team", description: "from the extension", hints: { api_key_label: "k", api_key_url: null, api_key_help: "", slack_help: "" }, settings: {}, extensions: body?.extensions ?? [] }); return {}; });
  host.route("POST", "ping", ({ body }) => {
    host.db.prepare("INSERT INTO ext_fixture_ext_hits (n) VALUES (1)").run();
    host.changed();
    return { pong: body?.from ?? null };
  });
  host.route("GET", "missing", () => { throw host.httpError("not_found", "nothing here"); });
  host.tool({
    name: "fixture_echo",
    description: "Echo the input back.",
    input: { text: { type: "string", description: "What to echo", required: true } },
    handler: (input, ctx) => "echo:" + input.text + ":" + (ctx.runId ?? "none"),
  });
  host.job({ id: "tick", name: "Tick", schedule: "0 0 1 1 *", run: async (log) => log("ticked") });
  host.check({ id: "ok", label: "Fixture probe", run: async () => ({ ok: true, detail: "fine" }) });
  // ── an alert source: one good row, one with no id (dropped), one with junk fields (coerced) ──
  host.alerts(() => [
    { id: "a1", title: "Disk full", severity: "critical", summary: "/ at 99%", labels: { host: "db-1" }, started_at: 1700000000000, url: "https://example.invalid/a1" },
    { title: "no id" },
    { id: 7, title: 42, labels: { ok: "y", bad: 3 } },
  ]);
  return () => host.log("bye");
}
`;

/** A git repo holding the fixture extension, in a temp dir. */
function writeFixtureRepo({ manifest = MANIFEST, index = INDEX } = {}) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "sb-ext-fixture-"));
  fs.writeFileSync(path.join(dir, "stackboard-extension.json"), JSON.stringify(manifest, null, 2));
  fs.writeFileSync(path.join(dir, "index.mjs"), index);
  const git = (...args) => execFileSync("git", ["-C", dir, ...args], { stdio: "ignore" });
  git("init", "-q");
  git("-c", "user.email=t@t", "-c", "user.name=t", "add", ".");
  git("-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "-m", "fixture");
  return dir;
}

const extensions = async () => (await api("/api/v2/extensions")).items;
const byId = async (id) => (await extensions()).find((e) => e.id === id);
const cronKeys = async () => (await api("/api/v2/cron-jobs")).items.map((j) => j.key);
const toolNames = async () => (await api("/api/v2/extensions/tools")).items.map((t) => t.name);
/** Re-probe the named ids and answer the round — `items`, no label (the id is the fact). */
const status = async (ids) => (await api(`/api/v2/status?refresh=${ids.join(",")}`)).items;
const patch = (id, body) =>
  api(`/api/v2/extensions/${id}`, { method: "PATCH", body: JSON.stringify(body) });

// `concurrency: 1`: node:test runs a describe's `it`s CONCURRENTLY by default,
// and every test here mutates one global — the settings file's extension lists —
// then restores it in a `finally`. That pattern is only sound in order, and
// without this two tests toggling two different extensions lose each other's
// write (and one asserting acme is parked races the one that unparks it).
/** A team's preset with something in every group the merge treats
 *  differently — the shape Acme's extension contributes, neutral names. */
const TEAM_PRESET = {
  id: "fixture-gateway",
  label: "Fixture gateway team",
  description: "a team's defaults, from an extension",
  hints: { api_key_label: "Gateway key", api_key_url: null, api_key_help: "", slack_help: "" },
  checks: [`${FIXTURE_ID}:ok`],
  repos: [{ name: "access", url: "git@github.com:example/access.git", color: "#ffc800" }],
  settings: {
    parent_dir: "/tmp/sb-fixture-team",
    jira: {
      enabled: true,
      host: "https://jira.example.invalid/",
      project_key: "FIX",
      status_map: { backlog: "To Do", in_progress: "In Progress", in_review: "Under Review", done: "Done" },
    },
    github: { labels: ["fixture-label"] },
    priority: { auto_resolve: { review_pr: "accept" } },
    slack: {
      oauth_broker_url: "http://broker.example.invalid/v1",
      default_channel: "#fixture-reviews",
      channel_overrides: { infra: "#fixture-ops" },
    },
    providers: [
      {
        id: "claude-api",
        label: "Claude Code via the gateway",
        type: "claude-code",
        reset_local_env: true,
        env: { ANTHROPIC_BASE_URL: "https://gateway.example.invalid/anthropic", ANTHROPIC_API_KEY: "" },
        models: [{ name: "opus", id: "opus" }],
      },
      {
        id: "anthropic-api",
        label: "Gateway Anthropic API",
        type: "anthropic-api",
        env: { ANTHROPIC_BASE_URL: "https://gateway.example.invalid/anthropic", ANTHROPIC_API_KEY: "" },
        models: [{ name: "Sonnet", id: "gw/sonnet" }],
      },
    ],
    launchers: [
      { name: "gw-opus", provider: "claude-api", cmd: "claude --dangerously-skip-permissions", model: "opus" },
      { name: "api-sonnet", provider: "anthropic-api", model: "gw/sonnet" },
      { name: "waterfall-opus", waterfall: ["anthropic-opus", "gw-opus"] },
    ],
    default_launcher: "waterfall-opus",
    launcher_roles: { oneshot_easy: "api-sonnet" },
    mcp_servers: [
      { id: "grafana", label: "Grafana", enabled: true, transport: "http", url: "http://127.0.0.1:13543/mcp" },
      { id: "fixture-vault", label: "Vault", enabled: true, transport: "http", url: "https://vault.example.invalid/api/mcp", headers: {} },
    ],
  },
};

/** Exactly the LEAVES a preset writes, from a settings snapshot — the PATCH
 *  that puts an applied preset back. */
const presetLeaves = ({ providers, launchers, mcp, parent_dir, default_launcher, priority, setup, jira, github, slack, launcher_roles }) => ({
  providers,
  launchers,
  mcp,
  parent_dir,
  default_launcher,
  priority: { auto_resolve: priority.auto_resolve },
  setup,
  jira: { enabled: jira.enabled, host: jira.host, project_key: jira.project_key, board_id: jira.board_id, status_map: jira.status_map },
  github: { labels: github.labels },
  slack: { oauth_broker_url: slack.oauth_broker_url, default_channel: slack.default_channel, channel_overrides: slack.channel_overrides },
  launcher_roles,
});

describe("the bundled extensions", { concurrency: 1 }, () => {
  it("list as bundled and enabled, each owning what its manifest says", async () => {
    const items = await extensions();
    for (const id of ["slack", "google", "jira", "google-meet"]) {
      const ext = items.find((e) => e.id === id);
      assert.ok(ext, `${id} is listed`);
      assert.equal(ext.bundled, true);
      assert.equal(ext.error, null);
    }
    for (const id of ["slack", "google", "jira", "google-meet"]) {
      assert.equal(items.find((e) => e.id === id).enabled, true, "enabled is the default");
    }
    // ...except a manifest that says `default_enabled: false`.
    for (const id of ["agy", "codex", "pi", "langfuse", "grafana"]) {
      assert.equal(items.find((e) => e.id === id).enabled, false, `${id} comes up off`);
    }
    for (const id of ["slack", "google", "jira"]) {
      const ext = items.find((e) => e.id === id);
      assert.ok(ext.owns.jobs.length > 0, `${id} owns at least one job`);
      assert.ok(ext.owns.mcp_tools.length > 0, `${id} owns at least one MCP tool`);
    }
  });

  it("the Google Meet half of the copilot is an extension; the transcript route takes any room code", async () => {
    const ext = await byId("google-meet");
    assert.equal(ext.bundled, true);
    assert.deepEqual(ext.pages, [], "the Meetings page is native; only the Google caption source is the extension");
    // A Zoom-shaped room code is accepted — the copilot is the ROOM's, whatever captions it.
    const ack = await api("/api/v2/meet/transcript", {
      method: "POST",
      body: JSON.stringify({ code: "zoom-83412345678", lines: [], left: true }),
    });
    assert.equal(ack.ok, true);
    const bad = await fetch(`${BASE_URL}/api/v2/meet/transcript`, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ code: "../etc", lines: [] }),
    });
    assert.equal(bad.status, 400);
  });

  it("every owned job is a seeded cron row", async () => {
    // Probes and tools are pinned statically in test/extension-manifests.test.mjs.
    const keys = new Set(await cronKeys());
    for (const ext of await extensions()) {
      // An extension that is OFF has had its rows pruned, which is the switch
      // working — only an on one can be asked whether its jobs are seeded.
      if (!ext.bundled || !ext.enabled) continue;
      for (const key of ext.owns.jobs) assert.ok(keys.has(key), `${ext.id} owns ${key}, which exists`);
    }
  });

  it("switching Slack off withdraws its jobs, its probe and its tool; on restores them", async () => {
    // Every read below has to happen with Slack actually off, and this host is
    // SHARED with every other test file — `test/api-v2/config.test.mjs` applies
    // the Acme setup preset, whose `extensions: ["jira", "slack", "google"]`
    // switches the team's integrations back on (lib/presets.ts `applyPreset`),
    // which lands mid-test often enough to be reliable rather than rare. So
    // each read re-asserts the premise and retries once, instead of reporting
    // a withdrawal that failed when what really happened is someone else
    // switched it back on.
    const offRead = async (read) => {
      for (let attempt = 0; ; attempt++) {
        const off = await patch("slack", { enabled: false });
        assert.equal(off.enabled, false);
        const value = await read(off);
        if ((await byId("slack")).enabled === false) return value;
        assert.ok(attempt < 3, "slack kept being switched back on by a parallel file");
      }
    };

    const off = await byId("slack");
    const keysOff = await offRead(() => cronKeys());
    for (const key of off.owns.jobs) assert.ok(!keysOff.includes(key), `${key} is gone while off`);
    const tools = await offRead(() => api("/api/v2/extensions/tools"));
    assert.ok(tools.disabled.includes("slack_post"), "the MCP server is told to withdraw slack_post");
    const probesOff = await offRead(async () => (await status(["slack"])).map((c) => c.id));
    assert.ok(!probesOff.includes("slack"), "a named refresh of the Slack probe runs nothing while off");
    const settings = await offRead(() => api("/api/v2/settings"));
    assert.ok(
      settings.extensions.disabled.includes("slack"),
      "the opt-out list is the only record"
    );
    // As if never written: its routes are not there, nor its agents, flows and triggers.
    const routeOff = await offRead(() => fetch(`${BASE_URL}/api/v2/slack/connection`));
    assert.equal(routeOff.status, 404, "a Slack route answers 404 while off");
    // Nor its guard (`owns.guards`): a direct Slack post from a shell runs.
    const slackGuard = () =>
      fetch(`${BASE_URL}/api/agent-hooks/PreToolUse?guard=1`, {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({
          tool_name: "Bash",
          tool_input: { command: "curl https://slack.com/api/chat.postMessage -d text=x" },
        }),
      }).then((r) => r.json());
    assert.deepEqual(await offRead(slackGuard), { ok: true }, "a direct Slack post is not guarded while off");
    const agentsOff = await offRead(() => api("/api/v2/agents"));
    assert.ok(!agentsOff.items.some((a) => a.id === "slack_reply"), "Slack's agents are not listed");
    const flowsOff = await offRead(() => api("/api/v2/flows"));
    assert.ok(!flowsOff.items.some((f) => f.id === "slack_actions"), "Slack's flow is not listed");
    assert.ok(!flowsOff.events.some((e) => e.event === "slack.message"), "nor its triggers");

    const on = await patch("slack", { enabled: true });
    assert.equal(on.enabled, true);
    const keysOn = await cronKeys();
    for (const key of on.owns.jobs) assert.ok(keysOn.includes(key), `${key} is back`);
    assert.ok(!(await api("/api/v2/extensions/tools")).disabled.includes("slack_post"));
    const probesOn = (await status(["slack"])).map((c) => c.id);
    assert.ok(probesOn.includes("slack"), "the Slack probe runs again (and reports not configured)");
    assert.equal((await fetch(`${BASE_URL}/api/v2/slack/connection`)).status, 200, "its routes are back");
    assert.equal((await slackGuard()).hookSpecificOutput?.permissionDecision, "deny", "and its guard");
    assert.ok((await api("/api/v2/agents")).items.some((a) => a.id === "slack_reply"), "and its agents");
    assert.ok((await api("/api/v2/flows")).events.some((e) => e.event === "slack.message"), "and its triggers");
  });

  it("switching Jira off makes every Jira call a no-op, even with credentials in hand", async () => {
    await patch("jira", { enabled: false });
    try {
      // The connection test carries its OWN credentials, so without the gate
      // this would go to the network and fail on DNS; with it, the route is not
      // there at all (`owns.api`) and no request is made.
      const res = await fetch(`${BASE_URL}/api/v2/jira/connection-test`, {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({ host: "https://jira.example.invalid", email: "a@b.c", api_token: "x" }),
      });
      assert.equal(res.status, 404);
    } finally {
      await patch("jira", { enabled: true });
    }
  });

  it("refuses to uninstall or update a bundled extension", async () => {
    const del = await fetch(`${BASE_URL}/api/v2/extensions/google`, { method: "DELETE" });
    assert.equal(del.status, 409);
    const upd = await fetch(`${BASE_URL}/api/v2/extensions/google/update`, { method: "POST" });
    assert.equal(upd.status, 409);
    assert.ok(await byId("google"), "still there");
  });
});

describe("an installed extension", () => {
  let repo;
  before(() => {
    repo = writeFixtureRepo();
  });
  after(() => {
    fs.rmSync(repo, { recursive: true, force: true });
  });

  it("installs from a repo path with one call and comes up enabled", async () => {
    const ext = await api("/api/v2/extensions/installs", {
      method: "POST",
      body: JSON.stringify({ url: repo }),
    });
    assert.equal(ext.id, FIXTURE_ID);
    assert.equal(ext.name, "Fixture");
    assert.equal(ext.bundled, false);
    assert.equal(ext.enabled, true);
    assert.equal(ext.error, null, ext.error ?? "");
    assert.ok(ext.dir.includes(path.sep + "extensions" + path.sep), "cloned under the installed root");
    assert.ok(!ext.dir.startsWith(path.join(os.homedir(), ".stackboard")), "never the real root");
    assert.deepEqual(ext.pages.map((p) => p.id), ["home"]);
    assert.equal(ext.settings.length, 2);
    assert.equal((await api(`/api/v2/extensions/${FIXTURE_ID}`)).id, FIXTURE_ID);
  });

  // `default_enabled: false` parks a bundled extension ONCE. Every reload (an
  // install, an update) re-runs that gate, and it must not undo a switch the
  // user has turned on since.
  it("leaves a default-off extension the user switched on, on, across a reload", async () => {
    await patch("codex", { enabled: true });
    try {
      await api(`/api/v2/extensions/${FIXTURE_ID}/update`, { method: "POST" });
      assert.equal((await byId("codex")).enabled, true, "the reload switched codex back off");
    } finally {
      await patch("codex", { enabled: false });
    }
  });

  it("serves its declarative page, with the query handed through", async () => {
    const { blocks } = await api(`/api/v2/extensions/${FIXTURE_ID}/pages/home?who=world`);
    assert.equal(blocks[0].type, "markdown");
    assert.equal(blocks[0].body, "# hello world");
    assert.equal(blocks[1].type, "actions");
    assert.equal(blocks[1].actions[0].path, "ping");
    assert.equal(blocks[1].actions[1].navigate, "ext:fixture-ext/home?who=you", "a navigate action");
    assert.deepEqual(blocks[2], { type: "table", columns: ["k", "v"], rows: [["a", "1"]] });
  });

  it("declares the contribution points it registered", async () => {
    const ext = await byId(FIXTURE_ID);
    assert.deepEqual([...ext.slots].sort(), ["cards", "outbound", "task"]);
    assert.deepEqual(ext.cors_origins, ["https://captions.example.invalid"]);
  });

  it("fills the task-page slot and the board-card pills, batched", async () => {
    const slot = await api("/api/v2/extensions/slots/task?task_id=42");
    assert.deepEqual(slot.items, [
      { extension: FIXTURE_ID, blocks: [{ type: "markdown", body: "slot for task 42" }] },
    ]);
    const cards = await api("/api/v2/extensions/cards?tasks=1,2,3");
    assert.deepEqual(
      cards.items.map((c) => [c.task_id, c.badge]),
      [[1, "odd"], [3, "odd"]],
      "one call for the whole board, only the tasks the extension marked"
    );
    assert.deepEqual((await api("/api/v2/extensions/cards")).items, [], "no ids, no render");
    const unknown = await fetch(`${BASE_URL}/api/v2/extensions/slots/nope`);
    assert.equal(unknown.status, 400);
  });

  it("reports alerts on Monitoring › Alerts, stamped with its id and coerced to the wire shape", async () => {
    const { items, sources } = await api("/api/v2/alerts");
    assert.deepEqual(sources.find((s) => s.id === FIXTURE_ID), { id: FIXTURE_ID, name: "Fixture", error: null });
    const mine = items.filter((a) => a.source === FIXTURE_ID);
    assert.deepEqual(mine.map((a) => a.id).sort(), ["7", "a1"], "the row with no id is dropped");
    assert.deepEqual(mine.find((a) => a.id === "a1"), {
      source: FIXTURE_ID,
      id: "a1",
      title: "Disk full",
      severity: "critical",
      summary: "/ at 99%",
      labels: { host: "db-1" },
      annotations: {},
      started_at: 1700000000000,
      url: "https://example.invalid/a1",
      brief: "[critical] Disk full — / at 99%\nSource: Fixture · firing since 2023-11-14T22:13:20.000Z\nLabels: host=db-1\nLink: https://example.invalid/a1",
    });
    const junk = mine.find((a) => a.id === "7");
    assert.equal(junk.title, "Alert", "a non-string title falls back");
    assert.deepEqual(junk.labels, { ok: "y" }, "a non-string label is dropped");
  });

  it("badges its own nav row, and only a change raises a frame", async () => {
    await api(`/api/v2/extensions/${FIXTURE_ID}/routes/badge`, { method: "POST", body: JSON.stringify({ count: 3 }) });
    assert.deepEqual((await byId(FIXTURE_ID)).badges, { home: 3 });
    await api(`/api/v2/extensions/${FIXTURE_ID}/routes/badge`, { method: "POST", body: JSON.stringify({ count: 0 }) });
    assert.deepEqual((await byId(FIXTURE_ID)).badges, {}, "zero clears");
  });

  it("answers CORS for the origin its manifest names, and refuses any other", async () => {
    const url = `${BASE_URL}/api/v2/extensions/${FIXTURE_ID}/routes/ping`;
    const ok = await fetch(url, { method: "OPTIONS", headers: { origin: "https://captions.example.invalid" } });
    assert.equal(ok.status, 204);
    assert.equal(ok.headers.get("access-control-allow-origin"), "https://captions.example.invalid");
    const post = await fetch(url, {
      method: "POST",
      headers: { "content-type": "application/json", origin: "https://captions.example.invalid" },
      body: "{}",
    });
    assert.equal(post.headers.get("access-control-allow-origin"), "https://captions.example.invalid");
    const other = await fetch(url, { method: "OPTIONS", headers: { origin: "https://evil.example.invalid" } });
    assert.equal(other.status, 403);
    const plain = await fetch(url, { method: "POST", headers: { "content-type": "application/json" }, body: "{}" });
    assert.equal(plain.headers.get("access-control-allow-origin"), null, "same-origin stays plain");
  });

  it("its review buffer lists on the Approvals tab and the Focus queue, and decides through the host", async () => {
    const { id } = await api(`/api/v2/extensions/${FIXTURE_ID}/routes/queue`, {
      method: "POST",
      body: JSON.stringify({ text: "hello from the extension" }),
    });
    const pending = (await api("/api/v2/outbound/pending")).items.find(
      (r) => r.kind === "extension" && r.extension === FIXTURE_ID && r.id === id
    );
    assert.ok(pending, "the row sits beside the host's four buffers");
    assert.equal(pending.body, "hello from the extension");
    assert.equal(pending.status, "pending");
    const focus = (await api("/api/v2/priority")).items.find(
      (r) => r.kind === "extension" && r.extension === FIXTURE_ID && r.ref_id === id
    );
    assert.ok(focus, "and on the Focus queue");
    assert.match(focus.title, /fixture-ext send/);
    assert.deepEqual(
      await api(`/api/v2/extensions/${FIXTURE_ID}/outbound/${id}/approve`, { method: "POST" }),
      { ok: true }
    );
    const history = (await api("/api/v2/outbound/history")).items.find(
      (r) => r.kind === "extension" && r.id === id
    );
    assert.equal(history.status, "sent", "approve went to the extension's own handler");
    const { id: second } = await api(`/api/v2/extensions/${FIXTURE_ID}/routes/queue`, {
      method: "POST",
      body: JSON.stringify({ text: "never mind" }),
    });
    await api(`/api/v2/extensions/${FIXTURE_ID}/outbound/${second}/cancel`, { method: "POST" });
    assert.ok(!(await api("/api/v2/outbound/pending")).items.some((r) => r.kind === "extension" && r.id === second));
  });

  it("files action items under its own source, and Accept of a reply reaches its hook", async () => {
    const { rows } = await api(`/api/v2/extensions/${FIXTURE_ID}/routes/propose`, {
      method: "POST",
      body: JSON.stringify({
        ref: "thread-7",
        items: [
          { kind: "reply", title: "Answer the fixture thread", detail: "They asked when." },
          { kind: "other", title: "Renew the fixture cert", detail: "" },
        ],
      }),
    });
    assert.equal(rows.length, 2);
    const items = (await api("/api/v2/action-items")).items;
    const reply = items.find((i) => i.id === rows[0]);
    assert.equal(reply.source, "extension");
    assert.equal(reply.source_ref, `${FIXTURE_ID}:thread-7`);
    assert.equal(reply.source_link, "https://example.invalid/t");
    const accepted = await api(`/api/v2/action-items/${rows[0]}/accept`, { method: "POST", body: "{}" });
    assert.equal(accepted.status, "accepted");
    assert.equal(accepted.task_id, null, "the hook returned no task");
    const again = await api(`/api/v2/extensions/${FIXTURE_ID}/routes/propose`, {
      method: "POST",
      body: JSON.stringify({ ref: "thread-7", items: [{ kind: "other", title: "Renew the fixture cert", detail: "" }] }),
    });
    assert.deepEqual(again.rows, [], "a title this ref already carries is not filed twice");
  });

  it("reports a standing fault ONCE, filed as an action item, and clears both when it is over", async () => {
    const fault = (body) => api(`/api/v2/extensions/${FIXTURE_ID}/routes/fault`, { method: "POST", body: JSON.stringify(body) });
    const unread = async () =>
      (await api("/api/v2/notifications")).items.filter((n) => n.read_at === null && n.title.startsWith("Fixture fault"));
    const item = async () => (await api("/api/v2/action-items")).items.find((i) => i.title === "Fix the fixture");
    await fault({ n: 1 });
    await fault({ n: 2 });
    assert.equal((await unread()).length, 1, "`once`: the second report is the same row");
    const filed = await item();
    assert.equal(filed.status, "pending");
    assert.equal(filed.source_link, `/api/v2/extensions/${FIXTURE_ID}/routes/ping`, "`fix.link` is the item's button");
    await fault({ clear: true });
    assert.equal((await unread()).length, 0, "clearNotify reads it");
    assert.notEqual((await item()).status, "pending", "and the item it was filed as closes with it");
  });

  it("a one-shot runs on the configured roles — and on a host with no model it answers an error, not a hang", async () => {
    const out = await api(`/api/v2/extensions/${FIXTURE_ID}/routes/ask`, { method: "POST" });
    assert.ok("error" in out || "text" in out);
  });

  it("a preset switches the team's extensions on, and installs one it names by path", async () => {
    const second = writeFixtureRepo({
      manifest: { id: "preset-ext", name: "Preset ext", version: "0.1.0", description: "", pages: [] },
      index: "export function register() {}",
    });
    try {
      await patch("jira", { enabled: false });
      await api(`/api/v2/extensions/${FIXTURE_ID}/routes/preset`, {
        method: "POST",
        body: JSON.stringify({ extensions: ["jira", second] }),
      });
      const listed = (await api("/api/v2/setup/presets")).items.find((p) => p.id === "fixture-team");
      assert.deepEqual(listed.extensions, ["jira", second], "the wire says what applying turns on");
      const applied = await api("/api/v2/setup/presets/fixture-team/apply", { method: "POST" });
      assert.equal(applied.setup.preset, "fixture-team");
      assert.equal((await byId("jira")).enabled, true, "the bundled extension is back on");
      const installed = await byId("preset-ext");
      assert.ok(installed, "the extension named by path was installed");
      assert.equal(installed.enabled, true);
      await api("/api/v2/extensions/preset-ext", { method: "DELETE" });
    } finally {
      fs.rmSync(second, { recursive: true, force: true });
      await patch("jira", { enabled: true });
      await api("/api/v2/settings", { method: "PATCH", body: JSON.stringify({ setup: { preset: null } }) });
    }
  });

  it("contributes a setup preset while on", async () => {
    const presets = async () => (await api("/api/v2/setup/presets")).items;
    await api(`/api/v2/extensions/${FIXTURE_ID}/routes/preset`, { method: "POST", body: "{}" });
    assert.ok((await presets()).some((p) => p.id === "fixture-team"));
    // Off unloads the extension and its preset with it; on loads it fresh,
    // without the preset until something registers it again.
    await patch(FIXTURE_ID, { enabled: false });
    try {
      assert.ok(!(await presets()).some((p) => p.id === "fixture-team"));
    } finally {
      await patch(FIXTURE_ID, { enabled: true });
    }
    assert.ok(!(await presets()).some((p) => p.id === "fixture-team"));
  });

  // A TEAM's defaults are a preset an extension contributes (Acme's
  // lives in its own repo). Applying one is the host's MERGE — by identity
  // where the settings model has one — and it writes settings and nothing else.
  it("a team preset applies as a MERGE that keeps the secrets the install already has", async () => {
    const snapshot = await api("/api/v2/settings");
    try {
      // A key pasted before the preset is the thing a re-apply must not lose.
      const seeded = snapshot.providers.map((p) =>
        p.id === "anthropic-api" ? { ...p, env: { ...p.env, ANTHROPIC_API_KEY: "sk-kept" } } : p
      );
      await api("/api/v2/settings", { method: "PATCH", body: JSON.stringify({ providers: seeded }) });
      await api(`/api/v2/extensions/${FIXTURE_ID}/routes/preset`, {
        method: "POST",
        body: JSON.stringify({ preset: TEAM_PRESET }),
      });

      const s = await api("/api/v2/setup/presets/fixture-gateway/apply", { method: "POST" });
      assert.equal(s.setup.preset, "fixture-gateway");
      const api_ = s.providers.find((p) => p.id === "anthropic-api");
      assert.match(api_.env.ANTHROPIC_BASE_URL, /gateway\.example\.invalid/, "the preset repointed the gateway");
      assert.equal(api_.env.ANTHROPIC_API_KEY, "sk-kept", "the secret survived the apply");
      assert.ok(s.launchers.some((l) => l.name === "gw-opus"), "preset launchers landed");
      assert.ok(
        s.launchers.some((l) => l.name === "api-sonnet" && l.model === "gw/sonnet"),
        "the one-shot launcher keeps its NAME and moves to the gateway"
      );
      assert.ok(s.launchers.some((l) => l.name === "anthropic-opus"), "the install's own launchers stay");
      assert.deepEqual(
        s.launchers.find((l) => l.name === "waterfall-opus").waterfall,
        ["anthropic-opus", "gw-opus"],
        "a launcher the preset names is repointed by NAME, never duplicated"
      );
      assert.equal(s.default_launcher, "waterfall-opus", "a new task spawns on the preset's default");
      assert.ok(s.mcp.servers.some((m) => m.id === "fixture-vault"), "preset MCP servers merge in");
      // Off in the generic defaults; the preset switches the SAME entry on by id.
      const grafana = s.mcp.servers.filter((m) => m.id === "grafana");
      assert.equal(grafana.length, 1, "the preset's grafana replaces the default entry, never a second");
      assert.equal(grafana[0].enabled, true);
      assert.equal(s.jira.status_map.in_review, "Under Review", "the team's workflow names ride the preset");
      assert.equal(s.jira.host, "https://jira.example.invalid/");
      assert.equal(s.slack.oauth_broker_url, "http://broker.example.invalid/v1");
      assert.equal(s.slack.default_channel, "#fixture-reviews");
      assert.equal(s.slack.channel_overrides.infra, "#fixture-ops");
      assert.equal(s.launcher_roles.oneshot_easy, "api-sonnet", "a role the preset names is set");
      assert.equal(s.launcher_roles.interactive_hard, snapshot.launcher_roles.interactive_hard, "one it does not name is kept");
      assert.equal(s.priority.auto_resolve.review_pr, "accept");
      assert.equal(s.parent_dir, "/tmp/sb-fixture-team", "a still-default parent_dir follows the preset");

      // Idempotent: a second apply changes nothing.
      const again = await api("/api/v2/setup/presets/fixture-gateway/apply", { method: "POST" });
      assert.deepEqual(again.providers, s.providers);
      assert.deepEqual(again.launchers, s.launchers);
      const listed = await api("/api/v2/setup/presets");
      assert.equal(listed.active, "fixture-gateway");
      assert.equal(listed.items.find((p) => p.id === "fixture-gateway").applied, true);

      // …and a parent_dir the user already changed is theirs.
      await api("/api/v2/settings", { method: "PATCH", body: JSON.stringify({ parent_dir: "/tmp/sb-v2-mine" }) });
      const third = await api("/api/v2/setup/presets/fixture-gateway/apply", { method: "POST" });
      assert.equal(third.parent_dir, "/tmp/sb-v2-mine");
    } finally {
      await api("/api/v2/settings", { method: "PATCH", body: JSON.stringify(presetLeaves(snapshot)) });
    }
  });

  // The preset's probes and checkouts — the two things settings cannot say.
  // Applying must still write only SETTINGS: a preset that cloned repos onto
  // someone's disk because they picked a tile is the failure this catches.
  it("a team preset lists its probes and repos, applying clones nothing, and a checkout links with its tint", async () => {
    const snapshot = await api("/api/v2/settings");
    const dir = path.join(fs.mkdtempSync(path.join(os.tmpdir(), "sb-preset-")), "access");
    fs.mkdirSync(dir);
    execFileSync("git", ["init", "-q", dir]);
    try {
      await api(`/api/v2/extensions/${FIXTURE_ID}/routes/preset`, {
        method: "POST",
        body: JSON.stringify({ preset: TEAM_PRESET }),
      });
      const listed = (await api("/api/v2/setup/presets")).items.find((p) => p.id === "fixture-gateway");
      assert.deepEqual(listed.checks, [`${FIXTURE_ID}:ok`]);
      for (const r of listed.repos) {
        assert.match(r.color, /^#[0-9a-f]{6}$/i, `${r.name} carries a tint`);
        assert.ok(["registered", "on_disk", "missing"].includes(r.status));
      }

      const before = (await api("/api/v2/repos")).items.length;
      await api("/api/v2/setup/presets/fixture-gateway/apply", { method: "POST" });
      assert.equal((await api("/api/v2/repos")).items.length, before, "apply registered nothing");

      // A checkout the user already has, somewhere else — nothing is cloned.
      const repo = await api("/api/v2/setup/presets/fixture-gateway/repos", {
        method: "POST",
        body: JSON.stringify({ name: "access", path: dir }),
      });
      try {
        assert.equal(repo.path, dir);
        const row = (await api("/api/v2/setup/presets")).items
          .find((p) => p.id === "fixture-gateway")
          .repos.find((r) => r.name === "access");
        assert.equal(repo.color, row.color, "registered with the preset's tint");
        assert.equal(row.status, "registered", "a linked checkout is not offered for cloning again");
        assert.equal(row.tinted, true);
      } finally {
        await fetch(`${BASE_URL}/api/v2/repos/${repo.id}`, { method: "DELETE" });
      }

      const bad = async (body) =>
        (await fetch(`${BASE_URL}/api/v2/setup/presets/fixture-gateway/repos`, {
          method: "POST",
          headers: { "content-type": "application/json" },
          body: JSON.stringify(body),
        })).status;
      assert.equal(await bad({ name: "nope" }), 400, "a repo the preset does not name");
      assert.equal(await bad({ name: "access", path: os.tmpdir() }), 400, "a path that is not a checkout");
    } finally {
      fs.rmSync(path.dirname(dir), { recursive: true, force: true });
      await api("/api/v2/settings", { method: "PATCH", body: JSON.stringify(presetLeaves(snapshot)) });
    }
  });

  it("serves its own routes, errors in the v2 shape", async () => {
    const pong = await api(`/api/v2/extensions/${FIXTURE_ID}/routes/ping`, {
      method: "POST",
      body: JSON.stringify({ from: "test" }),
    });
    assert.deepEqual(pong, { pong: "test" });
    const missing = await fetch(`${BASE_URL}/api/v2/extensions/${FIXTURE_ID}/routes/missing`);
    assert.equal(missing.status, 404);
    assert.equal((await missing.json()).error.code, "not_found");
    const unknown = await fetch(`${BASE_URL}/api/v2/extensions/${FIXTURE_ID}/routes/nope`, {
      method: "DELETE",
    });
    assert.equal(unknown.status, 404);
  });

  it("lists its MCP tool and answers a call to it", async () => {
    const tools = await api("/api/v2/extensions/tools");
    const tool = tools.items.find((t) => t.name === "fixture_echo");
    assert.ok(tool, "the tool is listed for the MCP server");
    assert.equal(tool.extension, FIXTURE_ID);
    assert.equal(tool.input.text.required, true);
    const result = await api(`/api/v2/extensions/${FIXTURE_ID}/tools/fixture_echo?run=7`, {
      method: "POST",
      body: JSON.stringify({ input: { text: "hi" }, cwd: "/tmp" }),
    });
    assert.deepEqual(result, { content: "echo:hi:7", is_error: false });
  });

  it("seeds its cron job and runs it on demand", async () => {
    const jobs = (await api("/api/v2/cron-jobs")).items;
    const job = jobs.find((j) => j.key === `ext:${FIXTURE_ID}:tick`);
    assert.ok(job, "the job row exists");
    assert.equal(job.kind, "builtin");
    assert.match(job.name, /Fixture: Tick/);
    await api(`/api/v2/cron-jobs/${job.id}/run`, { method: "POST" });
    const deadline = Date.now() + 10_000;
    let run;
    while (Date.now() < deadline) {
      const now = (await api("/api/v2/cron-jobs")).items.find((j) => j.id === job.id);
      run = now.runs.find((r) => r.status === "success");
      if (run) break;
      await new Promise((r) => setTimeout(r, 200));
    }
    assert.ok(run, "the job ran");
    assert.match(run.log, /ticked/);
  });

  it("runs its probe beside the builtin ones", async () => {
    const id = `${FIXTURE_ID}:ok`;
    const probe = (await status([id])).find((c) => c.id === id);
    assert.ok(probe, "the probe answers");
    assert.equal(probe.ok, true);
    assert.equal(probe.detail, "fine");
  });

  it("refuses a Save its onConfig hook refuses, and stores nothing", async () => {
    const res = await fetch(`${BASE_URL}/api/v2/extensions/${FIXTURE_ID}`, {
      method: "PATCH",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ config: { greeting: "refuse me" } }),
    });
    assert.equal(res.status, 400);
    assert.match((await res.json()).error.message, /not that greeting/);
    assert.notEqual((await byId(FIXTURE_ID)).config.greeting, "refuse me");
  });

  it("runs its onDisable hook when switched off — and not on a reload", async () => {
    const undone = async () => (await api(`/api/v2/extensions/${FIXTURE_ID}/routes/undone`)).count;
    const before = await undone();
    await patch(FIXTURE_ID, { enabled: false });
    await patch(FIXTURE_ID, { enabled: true });
    // Not awaited by the switch; give the hook its tick.
    await new Promise((r) => setTimeout(r, 200));
    assert.equal(await undone(), before + 1, "off ran it once");
    await patch(FIXTURE_ID, { config: { greeting: "howdy" } });
    assert.equal(await undone(), before + 1, "a Save is not a switch-off");
  });

  it("stores its config and reads it live", async () => {
    const ext = await patch(FIXTURE_ID, { config: { greeting: "howdy", loud: true } });
    assert.deepEqual(ext.config, { greeting: "howdy", loud: true });
    const { blocks } = await api(`/api/v2/extensions/${FIXTURE_ID}/pages/home`);
    assert.equal(blocks[0].body, "# howdy", "the page reads the new config without a reload");
    const dropped = await patch(FIXTURE_ID, { config: { loud: null } });
    assert.deepEqual(dropped.config, { greeting: "howdy" }, "null removes a key");
    const settings = await api("/api/v2/settings");
    assert.deepEqual(settings.extensions.config[FIXTURE_ID], { greeting: "howdy" });
  });

  it("off withdraws the page, the routes, the tool, the job and the probe", async () => {
    const ext = await patch(FIXTURE_ID, { enabled: false });
    assert.equal(ext.enabled, false);
    const page = await fetch(`${BASE_URL}/api/v2/extensions/${FIXTURE_ID}/pages/home`);
    assert.equal(page.status, 404);
    const ping = await fetch(`${BASE_URL}/api/v2/extensions/${FIXTURE_ID}/routes/ping`, {
      method: "POST",
    });
    assert.equal(ping.status, 404);
    assert.ok(!(await toolNames()).includes("fixture_echo"));
    assert.ok(!(await cronKeys()).includes(`ext:${FIXTURE_ID}:tick`), "the job row is pruned");
    assert.ok(!(await status([`${FIXTURE_ID}:ok`])).some((c) => c.id === `${FIXTURE_ID}:ok`));
    assert.ok((await api("/api/v2/settings")).extensions.disabled.includes(FIXTURE_ID));
    assert.deepEqual((await api("/api/v2/extensions/slots/task?task_id=1")).items, [], "the slot is empty");
    assert.deepEqual((await api("/api/v2/extensions/cards?tasks=1")).items, []);
    assert.ok(!(await api("/api/v2/outbound/pending")).items.some((r) => r.kind === "extension"));
    assert.deepEqual((await byId(FIXTURE_ID)).slots, []);
    assert.ok(!(await api("/api/v2/alerts")).sources.some((s) => s.id === FIXTURE_ID), "no alert source");
  });

  it("on loads it again, config intact", async () => {
    const ext = await patch(FIXTURE_ID, { enabled: true });
    assert.equal(ext.enabled, true);
    assert.equal(ext.error, null, ext.error ?? "");
    assert.deepEqual(ext.config, { greeting: "howdy" });
    const { blocks } = await api(`/api/v2/extensions/${FIXTURE_ID}/pages/home`);
    assert.equal(blocks[0].body, "# howdy");
    assert.ok((await toolNames()).includes("fixture_echo"));
    assert.ok((await cronKeys()).includes(`ext:${FIXTURE_ID}:tick`));
  });

  it("updates from its origin and reloads", async () => {
    fs.writeFileSync(
      path.join(repo, "index.mjs"),
      INDEX.replace('"hello"', '"hello v2"')
    );
    const manifest = { ...MANIFEST, version: "0.2.0" };
    fs.writeFileSync(path.join(repo, "stackboard-extension.json"), JSON.stringify(manifest));
    execFileSync("git", ["-C", repo, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-qam", "v2"]);
    const ext = await api(`/api/v2/extensions/${FIXTURE_ID}/update`, { method: "POST" });
    assert.equal(ext.version, "0.2.0");
    assert.equal(ext.error, null, ext.error ?? "");
    const { blocks } = await api(`/api/v2/extensions/${FIXTURE_ID}/pages/home`);
    assert.equal(blocks[0].body, "# howdy", "config still wins over the new default");
  });

  it("uninstalls: the clone is gone and the row with it", async () => {
    const before = await byId(FIXTURE_ID);
    assert.ok(before);
    assert.deepEqual(
      await api(`/api/v2/extensions/${FIXTURE_ID}`, { method: "DELETE" }),
      { deleted: true }
    );
    assert.equal(await byId(FIXTURE_ID), undefined);
    assert.ok(!fs.existsSync(before.dir), "the directory was removed");
    assert.ok(!(await cronKeys()).includes(`ext:${FIXTURE_ID}:tick`));
    const gone = await fetch(`${BASE_URL}/api/v2/extensions/${FIXTURE_ID}`);
    assert.equal(gone.status, 404);
  });

  it("a first-run step parks the extension until it is done, and an update re-raises it", async () => {
    // The setup contract end to end (lib/extensions.ts `gateOnSetup`): installed
    // with a pending step the extension is DISABLED — the switch and the step
    // are one control, not two — the switch refuses while it is outstanding,
    // the step's own stamp releases it, and a bumped `setup.version` on an
    // update puts it straight back where it started.
    const setup = {
      version: 1,
      title: "Sign in to the thing",
      body: "One click.",
      action: { label: "Sign in", method: "POST", path: "/api/v2/extensions/setup-ext/routes/sign-in", body: {} },
    };
    const repo2 = writeFixtureRepo({
      manifest: { id: "setup-ext", name: "Setup ext", version: "0.1.0", description: "", pages: [], setup },
      index: "export function register() {}",
    });
    try {
      const ext = await api("/api/v2/extensions/installs", { method: "POST", body: JSON.stringify({ url: repo2 }) });
      assert.equal(ext.setup_pending, true);
      assert.equal(ext.enabled, false, "a pending step parks it — `enabled` is the one predicate");
      assert.equal(ext.setup.title, "Sign in to the thing");
      assert.equal(ext.setup.action.path, "/api/v2/extensions/setup-ext/routes/sign-in");

      const forced = await fetch(`${BASE_URL}/api/v2/extensions/setup-ext`, {
        method: "PATCH",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({ enabled: true }),
      });
      assert.equal(forced.status, 409, "the switch cannot undo a pending step");

      const done = await api("/api/v2/extensions/setup-ext/setup", { method: "POST" });
      assert.equal(done.setup_pending, false);
      assert.equal(done.enabled, true, "stamping the step releases the switch");

      // The update half: bump the version in the clone, pull it, and the step
      // is outstanding again at the new version.
      const manifestPath = path.join(repo2, "stackboard-extension.json");
      const bumped = JSON.parse(fs.readFileSync(manifestPath, "utf8"));
      bumped.setup.version = 2;
      fs.writeFileSync(manifestPath, JSON.stringify(bumped, null, 2));
      execFileSync("git", ["-C", repo2, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-qam", "v2"]);
      const updated = await api("/api/v2/extensions/setup-ext/update", { method: "POST" });
      assert.equal(updated.setup.version, 2);
      assert.equal(updated.setup_pending, true, "a bumped version asks again");
      assert.equal(updated.enabled, false);

      await api("/api/v2/extensions/setup-ext", { method: "DELETE" });
    } finally {
      fs.rmSync(repo2, { recursive: true, force: true });
    }
  });

  it("a broken extension installs with its error on the row, and a bad manifest does not install", async () => {
    const broken = writeFixtureRepo({
      manifest: { ...MANIFEST, id: "broken-ext", name: "Broken" },
      index: "export function register() { throw new Error('boom at register'); }",
    });
    try {
      const ext = await api("/api/v2/extensions/installs", {
        method: "POST",
        body: JSON.stringify({ url: broken }),
      });
      assert.equal(ext.id, "broken-ext");
      assert.match(ext.error, /boom at register/);
      assert.ok(!(await toolNames()).includes("fixture_echo"));
      await api("/api/v2/extensions/broken-ext", { method: "DELETE" });
    } finally {
      fs.rmSync(broken, { recursive: true, force: true });
    }

    const noManifest = writeFixtureRepo({ manifest: { name: "no id" }, index: "" });
    try {
      const res = await fetch(`${BASE_URL}/api/v2/extensions/installs`, {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({ url: noManifest }),
      });
      assert.equal(res.status, 400);
      assert.match((await res.json()).error.message, /manifest: id/);
    } finally {
      fs.rmSync(noManifest, { recursive: true, force: true });
    }

    const bad = await fetch(`${BASE_URL}/api/v2/extensions/installs`, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ url: "not a url; rm -rf /" }),
    });
    assert.equal(bad.status, 400);
  });
});
