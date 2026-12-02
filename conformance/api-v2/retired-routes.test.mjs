/**
 * D7 — the legacy route surface after M1-F22 retired it, and after the React UI
 * was deleted post-mission.
 *
 * M1 moved every client onto `/api/v2`: the React UI (once proved by
 * `test/headless/`, now deleted) and the `stackboard` CLI (`test/cli-v2/`).
 * M1-F22 deleted the 110 routes that supersedes, leaving 39. Deleting the React
 * UI then REMOVED 15 more — the 13 browser terminal-transport routes (the native
 * client uses the terminal WebSocket instead), the web-push service-worker route
 * and `push/devices` (web-push has no v2 successor) — leaving 25 retained, every
 * one because a caller that is NOT a StackBoard client reaches it: the Claude
 * Code hooks, the MCP server, the statusline, `instrumentation.ts`, Slack's OAuth
 * redirect, the certificate download, and the CLI's PTY transport.
 *
 * Three claims, and the third is the one that matters:
 *
 *   1. **Every retained interface still answers.** Driven off `docs/api_v2.md`'s
 *      coverage table, so a route retained without a probe here fails the build
 *      rather than going unchecked.
 *   2. **Every retired path is gone.** The converse, derived from the same
 *      table — a "retired" row whose route still answers is a lie in the docs.
 *   3. **The machine flows still work end to end.** A 200 from a hook endpoint
 *      proves the file is mounted; it does not prove the flow. So a real fixture
 *      session drives its task's column through `agent-hooks`, an MCP `mark_*`
 *      call moves it again, and the statusline reports context and model through
 *      the two routes `hooks/statusline-command.sh` posts to — each asserted
 *      against what `/api/v2` reports afterwards, which is the only thing that
 *      says the hook did anything.
 *
 * DETERMINISM: no `claude` launcher is spawned — the fixture session is the
 * harness's own echoing shell PTY (`test/helpers/seed.mjs`). `/api/restart` is
 * probed for ROUTABILITY only; POSTing it would bounce the harness host out from
 * under every other test file sharing it.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { after, before, describe, it } from "node:test";
import { fileURLToPath } from "node:url";
import { BASE_URL, api, startHost, stopHost } from "../helpers/host.mjs";
import { seedFixture } from "../helpers/seed.mjs";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..", "..");
const DOC = path.join(REPO_ROOT, "docs", "api_v2.md");

// ── the coverage table, read as the source of truth ───────────────────────

/** `{ path, fate }` for every coverage row. Same reader as conventions.test. */
function coverageRows() {
  const rows = [];
  for (const line of fs.readFileSync(DOC, "utf8").split("\n")) {
    if (!line.startsWith("|")) continue;
    const cells = line.split("|");
    const match = /^`(.+route\.ts)`$/.exec(cells[1]?.trim() ?? "");
    if (!match) continue;
    const verdict = (cells[3] ?? "").trim();
    if (verdict.startsWith("**retired in M1**")) rows.push({ path: match[1], fate: "retired" });
    else if (verdict.startsWith("**retained**")) rows.push({ path: match[1], fate: "retained" });
    else if (verdict.startsWith("**removed post-M1**")) rows.push({ path: match[1], fate: "removed" });
  }
  return rows;
}

const ROWS = coverageRows();
const RETAINED = ROWS.filter((r) => r.fate === "retained").map((r) => r.path);
const RETIRED = ROWS.filter((r) => r.fate === "retired").map((r) => r.path);
// Deleted with the React UI post-mission (transport routes superseded by the
// terminal WebSocket; web-push, which has no v2 successor). Gone like RETIRED,
// but named separately because they were never part of M1's client migration.
const REMOVED = ROWS.filter((r) => r.fate === "removed").map((r) => r.path);

/**
 * `tasks/[id]/queue/route.ts` → `/api/tasks/1/queue`.
 *
 * Every dynamic segment collapses to a literal: what is being asked is whether
 * ANYTHING is mounted at that shape, and a route file that exists answers (or
 * 405s) for any id while a deleted one 404s for all of them.
 */
function probeUrl(routeFile) {
  const segments = routeFile
    .replace(/\/route\.ts$/, "")
    .split("/")
    .map((s) => (/^\[.*\]$/.test(s) ? "1" : s));
  return `/api/${segments.join("/")}`;
}

/**
 * A request that resolves on headers — never reads a streaming body.
 *
 * The timeout is generous because the harness host runs `next dev`, which
 * compiles on demand: the first request to reach the not-found path pays for
 * building it.
 */
async function head(pathname, init = {}) {
  const abort = new AbortController();
  const timer = setTimeout(() => abort.abort(), 60_000);
  try {
    const res = await fetch(`${BASE_URL}${pathname}`, { ...init, signal: abort.signal });
    const { status } = res;
    // Cancel rather than await: `/api/events/stream` never ends on its own.
    await res.body?.cancel().catch(() => {});
    return status;
  } finally {
    clearTimeout(timer);
  }
}

const json = (body) => ({
  method: "POST",
  headers: { "content-type": "application/json" },
  body: JSON.stringify(body),
});

/** A verb no `mcp/*` route exports — so Next answers 405, and only if mounted. */
const wrongMethod = { method: "DELETE" };

/**
 * One probe per retained route file, keyed by the file the coverage table names.
 *
 * A probe is `[pathname, init, expected]`. Where a live session is needed the
 * probe uses the FIXTURE run (`{run}` is substituted), and where the handler's
 * own miss would be a 404 — indistinguishable from "no route here" — the probe
 * uses a method the route does not export and expects Next's **405**, which only
 * a mounted route file can produce.
 */
const PROBES = {
  // ── Claude Code hooks (hooks/*.json, curl'd by the agent) ──────────────
  "agent-hooks/[event]/route.ts": ["/api/agent-hooks/SessionStart", json({}), 200],
  "aux-hooks/[event]/route.ts": ["/api/aux-hooks/Stop", json({}), 200],
  "manager-hooks/[event]/route.ts": ["/api/manager-hooks/Stop", json({}), 200],

  // ── the statusline (hooks/statusline-command.sh) ───────────────────────
  "runs/context/route.ts": ["/api/runs/context", json({ tokens: 1 }), 200],
  "runs/model/route.ts": ["/api/runs/model", json({ modelId: "probe" }), 200],

  // ── the StackBoard MCP server (mcp-servers/agent-state/) ───────────────
  // Every one of these is a write that resolves its project from ?run= / cwd,
  // and a POST with no project answers 400 on some and 404 on others — and a
  // 404 is exactly what a DELETED route answers too, so it proves nothing. A
  // method NONE of them exports does: only a mounted file can 405.
  "mcp/action-result/route.ts": ["/api/mcp/action-result", wrongMethod, 405],
  "mcp/audit/route.ts": ["/api/mcp/audit", wrongMethod, 405],
  "mcp/blocked/route.ts": ["/api/mcp/blocked", wrongMethod, 405],
  "mcp/design/route.ts": ["/api/mcp/design", wrongMethod, 405],
  "mcp/pastebin/route.ts": ["/api/mcp/pastebin", wrongMethod, 405],
  "mcp/plan/route.ts": ["/api/mcp/plan", wrongMethod, 405],
  "mcp/pr-review/route.ts": ["/api/mcp/pr-review", wrongMethod, 405],
  "mcp/prd/route.ts": ["/api/mcp/prd", wrongMethod, 405],
  "mcp/review-round/route.ts": ["/api/mcp/review-round", wrongMethod, 405],
  "mcp/slack/route.ts": ["/api/mcp/slack", wrongMethod, 405],
  "mcp/verify/route.ts": ["/api/mcp/verify", wrongMethod, 405],

  // ── the boot hook (instrumentation.ts) ─────────────────────────────────
  // Idempotent: it re-wires background subscribers and re-attaches live PTYs,
  // which the harness already did on boot. `seedRun` calls it for that reason.
  "internal/restore/route.ts": ["/api/internal/restore", { method: "POST" }, 200],

  // ── documented, and reached from scripts/ ──────────────────────────────
  // GET, never POST: a POST would SIGKILL the Next worker this suite is talking
  // to. 405 is Next's answer for a method a MOUNTED route does not export.
  "restart/route.ts": ["/api/restart", {}, 405],

  // ── Slack's OAuth redirect target ──────────────────────────────────────
  // It bounces whatever Slack sent on to the OAuth broker — a 302 the route
  // issues itself, with or without a `?code=`. `redirect: "manual"` so fetch
  // reports it instead of chasing it onto the network.
  //
  // 503 is the SAME route answering: DEFAULT_SETTINGS is generic and names no
  // broker (a team's is a preset), so a throwaway host has nowhere to bounce to
  // and says so. Both prove what this table is for — the file is still mounted.
  // Only Next's 404 would mean it is gone.
  "slack/oauth/callback/route.ts": ["/api/slack/oauth/callback", { redirect: "manual" }, [302, 503]],

  // ── Google's OAuth redirect target (the Gmail connection, lib/gmail) ───
  // The BROWSER lands here on Google's redirect; the host exchanges the code
  // itself. With no `?code=` it answers 400 + a page saying so — a mounted
  // route's own answer, where an unmounted path would be Next's 404.
  "google/oauth/callback/route.ts": ["/api/google/oauth/callback", {}, 400],

  // ── the terminal transport (the CLI's three) ───────────────────────────
  // The per-session browser transport (aux-sessions/chats/manager/terminals
  // stream/feedback/resize + runs resize) was REMOVED with the React UI; the
  // native client uses the terminal WebSocket. These three are the CLI's and
  // stay.
  "events/stream/route.ts": ["/api/events/stream", {}, 200],
  "runs/[id]/buffer/route.ts": ["/api/runs/{run}/buffer", {}, 200],
  "runs/[id]/feedback/route.ts": ["/api/runs/{run}/feedback", json({ data: "" }), 200],
};

// `lan-https/cert` is the one route whose own miss IS a 404 with no other method
// to lean on: with no LAN certificate on the machine it answers 404 + a plain
// sentence, and Next's route-not-found answers 404 + an HTML page. The body is
// what tells them apart, so it gets its own case below rather than a status.
const CERT_MISS = "No LAN certificate found";

// ONE host and ONE fixture session for the whole file: stopHost() tears the
// shared host down for the process that booted it, so a second describe with its
// own before/after would kill the host the next one is about to use.
let host;
let fixture;

const broker = (url) =>
  fetch(`${BASE_URL}/api/v2/settings`, {
    method: "PATCH",
    headers: { "content-type": "application/json" },
    body: JSON.stringify({ slack: { oauth_broker_url: url } }),
  });

before(async () => {
  host = await startHost();
  fixture = await seedFixture({ title: "D7 retirement fixture", column: "in_progress" });
  // The Slack callback's whole job is a 302 to the broker, and the generic
  // defaults name none (a team's preset does) — give it one to bounce to.
  // Never fetched: the probe reads the redirect with `redirect: "manual"`.
  assert.equal((await broker("http://broker.invalid/v1")).status, 200);
});

after(async () => {
  await broker("");
  await stopHost(host);
});

describe("D7: the retained machine interfaces", () => {
  it("reads the coverage table", () => {
    // 149 M0 routes, plus the ONE legacy route added since: Google's OAuth
    // callback for the Gmail connection (a browser redirect target, like
    // Slack's), retained from birth.
    assert.equal(
      RETAINED.length + RETIRED.length + REMOVED.length,
      150,
      "every M0 route must have a fate"
    );
    // M1 retired 110 and kept 39. Post-mission, deleting the React UI removed 15
    // of those 39 (13 terminal-transport routes + the web-push service-worker
    // route + push/devices, whose v2 target went with it), leaving 25 retained.
    // Post-M3 `tasks/[id]/board-visibility` moved retired → removed: M1 retired
    // it into a `board_hidden` field, then the flag itself went (a service-agent
    // task is FILTERED off the board by role, not hidden by a flag), so its v2
    // successor is gone too — 108 retired, 16 removed.
    // …and the Google OAuth callback makes 26 retained.
    // Folding Auto Research into Agents → Flows then moved four more: the three
    // `research/*` routes retired → removed (their v2 targets are gone; a
    // standing target is a flow now) and `mcp/research-round` retained →
    // removed with the `finish_research_round` tool — 105 retired, 25 retained,
    // 20 removed.
    // Locking Jira behind the approval buffer then moved one more: `mcp/jira-comment`
    // retained → removed with the `jira_comment` tool. Every agent-authored Jira
    // write now goes through the ONE `jira_propose` tool → `/api/v2/jira/propose`,
    // which QUEUES for the user instead of posting — 105 retired, 24 retained,
    // 21 removed.
    assert.equal(RETAINED.length, 24);
    assert.equal(RETIRED.length, 105);
    assert.equal(REMOVED.length, 21);
  });

  it("probes every retained route, and only retained routes", () => {
    const probed = new Set([...Object.keys(PROBES), "lan-https/cert/route.ts"]);
    const unprobed = RETAINED.filter((r) => !probed.has(r));
    assert.deepEqual(
      unprobed,
      [],
      `retained route(s) with no probe in this file — a route kept without a check ` +
        `is a route nobody notices breaking:\n` +
        unprobed.map((r) => `  ${r}`).join("\n")
    );
    const stray = [...probed].filter((p) => !RETAINED.includes(p));
    assert.deepEqual(stray, [], `probe(s) for a route the table does not call retained: ${stray}`);
  });

  for (const [routeFile, [pathname, init, expected]] of Object.entries(PROBES)) {
    it(`${routeFile} still answers`, async () => {
      const url = pathname.replace("{run}", String(fixture.runId));
      const status = await head(url, init);
      // A probe may name more than one status when the route's own answer turns
      // on configuration this host deliberately does not have.
      const allowed = Array.isArray(expected) ? expected : [expected];
      assert.ok(
        allowed.includes(status),
        `${init.method ?? "GET"} ${url} answered ${status}, not ${allowed.join(" or ")}; ` +
          `404 would mean the route file is gone, which the coverage table denies`
      );
    });
  }

  it("lan-https/cert/route.ts still answers", async () => {
    // 200 with the certificate when the machine has one, and the route's OWN
    // 404 sentence when it does not — never Next's HTML route-not-found.
    const res = await fetch(`${BASE_URL}/api/lan-https/cert`);
    if (res.status === 200) {
      assert.match(res.headers.get("content-type") ?? "", /x-x509-ca-cert/);
      return;
    }
    assert.equal(res.status, 404);
    assert.match(await res.text(), new RegExp(CERT_MISS), "that 404 came from Next, not the route");
  });

  it("has deleted every retired OR removed route", async () => {
    // Both fates mean the file is gone — retired in M1, or removed with the
    // React UI post-mission. Batched rather than sequential: 100+ round trips
    // one at a time is most of this file's wall clock, and they are independent.
    const gone = [...RETIRED, ...REMOVED];
    const alive = [];
    for (let i = 0; i < gone.length; i += 8) {
      const batch = gone.slice(i, i + 8);
      const statuses = await Promise.all(batch.map((r) => head(probeUrl(r))));
      batch.forEach((routeFile, n) => {
        if (statuses[n] !== 404) alive.push(`${probeUrl(routeFile)} → ${statuses[n]}  (${routeFile})`);
      });
    }
    assert.deepEqual(
      alive,
      [],
      `${alive.length} route(s) the coverage table calls retired/removed still answer:\n  ` +
        alive.join("\n  ")
    );
  });
});

// ── the flows, not just the files (PRD D7) ────────────────────────────────

describe("D7: the machine flows still drive the board", () => {
  const column = async () => (await api(`/api/v2/tasks/${fixture.task.id}`)).column_id;

  it("moves the task's column through the Claude Code hook endpoint", async () => {
    // The `Stop` hook's own classifier is a judge call; `AgentState` is the one
    // branch of this route that transitions deterministically, and it is the
    // branch every mark_* rides. Park it somewhere it is NOT already.
    assert.equal(await column(), "in_progress", "the fixture starts in progress");

    const res = await fetch(
      `${BASE_URL}/api/agent-hooks/AgentState?run=${fixture.runId}`,
      json({ state: "in_testing", reason: "running the suite" })
    );
    assert.equal(res.status, 200);
    assert.equal(await column(), "in_testing", "the hook did not move the lane");

    const task = await api(`/api/v2/tasks/${fixture.task.id}`);
    assert.equal(task.judge_last_source, "agent", "the move must be attributed to the agent");
    assert.match(task.judge_last_reason, /running the suite/);
  });

  it("moves it again through an MCP mark_* call", async () => {
    // `mark_in_review` in mcp-servers/agent-state/server.mjs is exactly this
    // POST — the MCP tool has no other transport.
    const res = await fetch(
      `${BASE_URL}/api/agent-hooks/AgentState?run=${fixture.runId}`,
      json({ state: "in_review", reason: "opened the PR" })
    );
    assert.equal(res.status, 200);
    assert.equal(await column(), "in_review");
  });

  it("refuses a state that is not a board lane, leaving the task where it was", async () => {
    const res = await fetch(
      `${BASE_URL}/api/agent-hooks/AgentState?run=${fixture.runId}`,
      json({ state: "not_a_column", reason: "nonsense" })
    );
    assert.equal(res.status, 200, "a hook never fails the agent's turn");
    assert.equal(await column(), "in_review", "an unknown state must be a no-op");
  });

  it("lands an old session's mark_blocked in Awaiting User Action — Blocked is the user's lane", async () => {
    // `mark_blocked` is withdrawn: its reason was posted on the Jira ticket, an
    // LLM-written comment nobody approved (#4820). A session started before
    // still has the tool, so its call must land where the user can act.
    const res = await fetch(
      `${BASE_URL}/api/agent-hooks/AgentState?run=${fixture.runId}`,
      json({ state: "blocked", reason: "waiting on the platform team" })
    );
    assert.equal(res.status, 200);
    assert.equal(await column(), "awaiting_user_action");
    const task = await api(`/api/v2/tasks/${fixture.task.id}`);
    assert.match(task.judge_last_reason, /waiting on the platform team/);
  });

  it("records the statusline's context report on the run", async () => {
    const before = (await api(`/api/v2/runs/${fixture.runId}`)).context_tokens;
    const tokens = (before ?? 0) + 12_345;

    const res = await fetch(
      `${BASE_URL}/api/runs/context?run=${fixture.runId}`,
      json({ cwd: "/nowhere", tokens })
    );
    assert.equal(res.status, 200);
    assert.equal(
      (await api(`/api/v2/runs/${fixture.runId}`)).context_tokens,
      tokens,
      "the statusline's report never reached the run row"
    );
  });

  it("accepts the statusline's model report and leaves an unknown model alone", async () => {
    const launcher = (await api(`/api/v2/tasks/${fixture.task.id}`)).launcher_name;

    const res = await fetch(
      `${BASE_URL}/api/runs/model?run=${fixture.runId}`,
      json({ cwd: "/nowhere", modelId: "no-launcher-claims-this", modelName: "Nothing" })
    );
    assert.equal(res.status, 200);
    assert.equal(
      (await api(`/api/v2/tasks/${fixture.task.id}`)).launcher_name,
      launcher,
      "a model no configured launcher claims must not swap the task's launcher"
    );
  });
});

// ── the docs, traced ──────────────────────────────────────────────────────

describe("D7: docs/api_v2.md's M1 gap-fix list", () => {
  const markdown = fs.readFileSync(DOC, "utf8");
  const section = markdown.slice(markdown.indexOf("\n## M1 gap fixes"), markdown.indexOf("\n## Coverage table"));

  it("is present, and is not a stub", () => {
    assert.ok(section.length > 2_000, `the aggregated list is ${section.length} chars — too thin`);
  });

  it("links every group doc that recorded a gap fix, and no group that did not", () => {
    const docDir = path.join(REPO_ROOT, "docs", "api_v2");
    const recorded = fs
      .readdirSync(docDir)
      .filter((f) => f.endsWith(".md"))
      .filter((f) => /^## M1 gap fixes$/m.test(fs.readFileSync(path.join(docDir, f), "utf8")))
      .sort();
    const linked = [
      ...new Set([...section.matchAll(/\.\/api_v2\/([a-z0-9_-]+\.md)/g)].map((m) => m[1])),
    ].sort();

    assert.deepEqual(
      linked.filter((f) => !recorded.includes(f)),
      [],
      "the aggregate cites a group doc that has no `## M1 gap fixes` heading"
    );
    assert.deepEqual(
      recorded.filter((f) => !linked.includes(f)),
      [],
      "a group doc recorded a gap fix the aggregate never collected — which is " +
        "exactly the fix that reaches Dart as a decode error instead"
    );
  });
});
