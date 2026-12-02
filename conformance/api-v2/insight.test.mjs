/**
 * The insight group (M0-F16, D12): stats, status, states, todos, toolbox — and
 * `version`, M0-F6's worked endpoint, which this group's doc adopted and which
 * is covered here as well as in version.test.mjs.
 *
 * Every assertion runs against the isolated harness host, so a 200 is never
 * just "the route answered": the route wrapper validated the real payload
 * against its declared schema before shipping it, and a mismatch would have
 * been a 500.
 *
 * Determinism, which this group has to work for:
 *   - `/api/v2/status` and `/api/v2/status/usage` NEVER probe on a plain read —
 *     that is the whole reason they answer from the last round / the cron
 *     snapshot. No test here passes `?refresh=1`, so no test spawns `gh`, calls
 *     Jira, or touches the network. The one named refresh below asks for `git`
 *     and nothing else, which is a local `git --version` — and that it stays
 *     local is exactly what it is there to prove.
 *   - The two toolbox kills are exercised with `dry_run: true` ONLY. A test that
 *     actually ran them would SIGKILL the browsers and simulators of whoever is
 *     running the suite.
 *   - Stats and concurrency read the isolated temp DB, so the numbers are the
 *     harness's own; the assertions pin shape, scale and derivation rather than
 *     values a sibling test file could move.
 */
import assert from "node:assert/strict";
import { after, before, describe, it } from "node:test";
import Database from "better-sqlite3";
import { BASE_URL, DB_PATH, api, startHost, stopHost } from "../helpers/host.mjs";
import { seedTask } from "../helpers/seed.mjs";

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

function assertError(res, code) {
  assert.equal(
    res.body?.error?.code,
    code,
    `expected ${code}, got ${res.status}: ${JSON.stringify(res.body)}`
  );
  assert.equal(typeof res.body.error.message, "string");
}

/** Walk a payload and collect every key that looks like presentation, or every
 *  string that looks like a pre-formatted date. Both are banned on the wire. */
function scan(value, path = "$", out = { presentation: [], dateStrings: [] }) {
  if (Array.isArray(value)) {
    value.forEach((v, i) => scan(v, `${path}[${i}]`, out));
  } else if (value && typeof value === "object") {
    for (const [k, v] of Object.entries(value)) {
      if (PRESENTATION.test(k)) out.presentation.push(`${path}.${k}`);
      if (typeof v === "string" && /^\d{4}-\d{2}-\d{2}([T ]|$)/.test(v)) {
        out.dateStrings.push(`${path}.${k} = ${v}`);
      }
      scan(v, `${path}.${k}`, out);
    }
  }
  return out;
}

const assertDomainOnly = (body, what) => {
  const { presentation, dateStrings } = scan(body);
  assert.deepEqual(presentation, [], `${what}: presentation-shaped key(s)`);
  assert.deepEqual(dateStrings, [], `${what}: pre-formatted date string(s)`);
};

const isInt = (n) => Number.isInteger(n);

describe("api/v2 insight — stats, status, states, todos, toolbox, version", () => {
  let host;

  before(async () => {
    host = await startHost();
  });

  after(async () => {
    await stopHost(host);
  });

  // ── stats ───────────────────────────────────────────────────────────────

  describe("GET /api/v2/stats", () => {
    let body;

    before(async () => {
      const res = await req("/api/v2/stats");
      assert.equal(res.status, 200, `expected 200, got ${res.status}: ${JSON.stringify(res.body)}`);
      body = res.body;
    });

    it("returns exactly the declared top-level surface", () => {
      assert.deepEqual(Object.keys(body).sort(), [
        "active_sessions",
        "by_column",
        "by_repo",
        "daily",
        "done_by_day_14",
        "previous",
        "tasks_done_all_time",
        "tasks_total",
        "windows",
      ]);
    });

    it("counts the board — a seeded task shows up in the totals", async () => {
      const before_ = (await api("/api/v2/stats")).tasks_total;
      await seedTask({ title: "insight stats fixture" });
      const after_ = (await api("/api/v2/stats")).tasks_total;
      // ponytail: monotonic, not exact — parallel test files share one host and seed concurrently.
      assert.ok(after_ > before_, `a new task should raise tasks_total (${before_} -> ${after_})`);
    });

    it("buckets by column id, without the lane's label or colour", () => {
      assert.ok(Array.isArray(body.by_column) && body.by_column.length > 0);
      for (const c of body.by_column) {
        assert.deepEqual(Object.keys(c).sort(), ["column_id", "count"]);
        assert.ok(isInt(c.count) && c.count >= 0);
      }
      const backlog = body.by_column.find((c) => c.column_id === "backlog");
      assert.ok(backlog, "every real column is represented, backlog included");
    });

    it("carries every window, with spans in milliseconds", () => {
      assert.deepEqual(Object.keys(body.windows).sort(), ["30d", "7d", "today"]);
      for (const [name, w] of Object.entries(body.windows)) {
        assert.ok(isInt(w.agent_runtime_ms), `${name}.agent_runtime_ms`);
        assert.ok(
          w.median_time_to_done_ms === null || typeof w.median_time_to_done_ms === "number",
          `${name}.median_time_to_done_ms is a number or null, never a "2h 5m" string`
        );
        assert.ok(!("medianTimeToDoneSec" in w), `${name} keeps no camelCase lib field`);
      }
    });

    it("carries the period before each window, in the same shape", () => {
      assert.deepEqual(Object.keys(body.previous).sort(), ["30d", "7d", "today"]);
      for (const name of Object.keys(body.windows)) {
        assert.deepEqual(
          Object.keys(body.previous[name]).sort(),
          Object.keys(body.windows[name]).sort(),
          `previous.${name} mirrors windows.${name}`
        );
      }
    });

    it("tiles each window with its daily buckets — the figure IS the sum of the points", () => {
      // Windows are local calendar days (7d = today + the six before), so what
      // a reader gets by hovering the sparkline and adding up is the headline.
      // Agent runtime included: the integration clips each sample's held span
      // to the bucket, so midnight splits a span instead of dropping it.
      const sum = (series, n) => series.slice(-n).reduce((acc, p) => acc + p.count, 0);
      const spans = { today: 1, "7d": 7, "30d": 30 };
      for (const [name, n] of Object.entries(spans)) {
        const w = body.windows[name];
        assert.equal(w.done, sum(body.daily.done, n), `${name}.done`);
        assert.equal(w.prs, sum(body.daily.prs, n), `${name}.prs`);
        assert.equal(w.prs_merged, sum(body.daily.prs_merged, n), `${name}.prs_merged`);
        assert.equal(w.workflows, sum(body.daily.workflows, n), `${name}.workflows`);
        assert.equal(w.user_prompts, sum(body.daily.user_prompts, n), `${name}.user_prompts`);
        assert.equal(w.injected_prompts, sum(body.daily.injected_prompts, n), `${name}.injected_prompts`);
        assert.equal(w.agent_runs, sum(body.daily.agent_runs, n), `${name}.agent_runs`);
        assert.equal(w.agent_runtime_ms, sum(body.daily.agent_runtime_ms, n), `${name}.agent_runtime_ms`);
      }
    });

    it("keys every daily series by the epoch-ms start of the day, not YYYY-MM-DD", () => {
      const series = Object.entries(body.daily);
      assert.equal(series.length, 9, "nine per-day series");
      for (const [name, points] of series) {
        assert.ok(Array.isArray(points), `daily.${name} is an array`);
        for (const p of points) {
          assert.ok(isInt(p.day) && p.day > MS_FLOOR, `daily.${name}: day should be epoch ms`);
        }
        // Chronological, and one bucket per day — a client can index straight in.
        const days = points.map((p) => p.day);
        assert.deepEqual(days, [...days].sort((a, b) => a - b), `daily.${name} is chronological`);
      }
      assert.equal(body.daily.done.length, 30, "the daily series covers 30 days");
      assert.equal(body.done_by_day_14.length, 14, "done_by_day_14 covers 14");
    });

    it("carries no presentation-shaped key and no date string", () => {
      assertDomainOnly(body, "GET /api/v2/stats");
    });

    it("is the only /api/stats — the legacy route is retired", async () => {
      const res = await req("/api/stats");
      assert.equal(res.status, 404, "M1-F22 deleted app/api/stats/route.ts");
    });
  });

  describe("GET /api/v2/stats/concurrency", () => {
    it("returns the resolved window and its buckets", async () => {
      const res = await req("/api/v2/stats/concurrency?range=1h");
      assert.equal(res.status, 200, `expected 200, got ${res.status}: ${JSON.stringify(res.body)}`);
      assert.equal(res.body.range_ms, 3_600_000, "1h resolves to one hour");
      assert.equal(res.body.bucket_ms, 60_000, "…bucketed by the minute");
      for (const b of res.body.buckets) {
        assert.ok(isInt(b.start) && b.start > MS_FLOOR, "bucket start is epoch ms, not seconds");
      }
      assert.ok(Array.isArray(res.body.current_working_run_ids));
      assertDomainOnly(res.body, "GET /api/v2/stats/concurrency");
    });

    it("defaults to 24h", async () => {
      const res = await req("/api/v2/stats/concurrency");
      assert.equal(res.status, 200);
      assert.equal(res.body.range_ms, 24 * 3_600_000);
    });

    it("400s an unknown range instead of silently serving another window", async () => {
      const res = await req("/api/v2/stats/concurrency?range=90d");
      assertError(res, "invalid_request");
      assert.ok(res.body.error.details.allowed.includes("30d"), "the error names the valid set");
    });

    it("drops the legacy route's joined-in task titles", async () => {
      const res = await req("/api/v2/stats/concurrency?range=1h");
      assert.ok(!("currentWorkingTitles" in res.body));
      assert.ok(!("current_working_titles" in res.body));
      // A title is a fact about a task, so a client that wants one reads the
      // task. The legacy route that joined them in is retired.
      const legacy = await req("/api/stats/concurrency?range=1h");
      assert.equal(legacy.status, 404);
    });
  });

  // ── status ──────────────────────────────────────────────────────────────

  describe("GET /api/v2/status", () => {
    it("answers from the last round and never probes on a plain read", async () => {
      const res = await req("/api/v2/status");
      assert.equal(res.status, 200, `expected 200, got ${res.status}: ${JSON.stringify(res.body)}`);
      assert.deepEqual(Object.keys(res.body).sort(), ["checked_at", "items"]);
      assert.ok(Array.isArray(res.body.items));
      if (res.body.checked_at === null) {
        assert.deepEqual(res.body.items, [], "no round yet ⇒ nothing to report");
      } else {
        assert.ok(res.body.checked_at > MS_FLOOR, "checked_at is epoch ms");
      }
      for (const c of res.body.items) {
        assert.deepEqual(Object.keys(c).sort(), ["detail", "hint", "id", "ok"]);
        assert.equal(typeof c.ok, "boolean");
        assert.ok(!("label" in c), "the wording is the client's; `id` is the fact");
      }
      assertDomainOnly(res.body, "GET /api/v2/status");
    });

    it("probes only the checks `refresh` names", async () => {
      // `?refresh=<ids>` is what lets the setup wizard pay for the step on
      // screen instead of a Jira call, `aws sts`, `gh api` and Slack to render
      // "git: ok". Asserted against what was already cached rather than
      // against an empty round, so a sibling file that refreshed first cannot
      // make this one fail — nothing NEW may appear but the id asked for.
      //
      // A sibling that refreshes BETWEEN the two reads still can, though: the
      // host log caught setup's `?refresh=stack` landing inside that window on
      // two full runs in a row, and `stack` then read as "nobody asked for it".
      // So the pair is retaken when a stranger shows up — a real leak (the
      // named refresh probing more than it was asked) fails all three takes.
      let known;
      let res;
      for (let take = 0; take < 3; take++) {
        const before = await req("/api/v2/status");
        known = new Set(before.body.items.map((c) => c.id));
        res = await req("/api/v2/status?refresh=git");
        if (res.body.items?.every((c) => c.id === "git" || known.has(c.id))) break;
      }
      assert.equal(res.status, 200, `expected 200, got ${res.status}`);
      assert.ok(res.body.checked_at > MS_FLOOR, "a named refresh IS a round");

      const git = res.body.items.find((c) => c.id === "git");
      assert.ok(git, "the named check ran");
      assert.equal(git.ok, true, "`git --version` is the one probe with no network");
      for (const c of res.body.items) {
        assert.ok(
          c.id === "git" || known.has(c.id),
          `${c.id} was probed and nobody asked for it`
        );
      }

      // The merge: a named refresh keeps what it did not ask about.
      for (const id of known) {
        assert.ok(
          res.body.items.some((c) => c.id === id),
          `${id} was dropped by a refresh that did not name it`
        );
      }
    });
  });

  describe("GET /api/v2/status/usage", () => {
    it("serves the cron snapshot, with every collection present", async () => {
      const res = await req("/api/v2/status/usage");
      assert.equal(res.status, 200, `expected 200, got ${res.status}: ${JSON.stringify(res.body)}`);
      assert.deepEqual(Object.keys(res.body).sort(), [
        "antigravity",
        "bifrost",
        "claude_platform",
        "codex",
        "colab",
        "gemini",
        "google_flow",
        "minimax",
        "seats",
        "snapshot_at",
      ]);
      // The test host never connects Colab or has gflow, so there is no balance to read.
      assert.equal(res.body.colab, null);
      assert.equal(res.body.google_flow, null);
      // claude-platform is off by default and has no Admin key here.
      assert.equal(res.body.claude_platform, null);
      for (const key of ["seats", "bifrost", "minimax", "antigravity", "gemini"]) {
        assert.ok(Array.isArray(res.body[key]), `${key} is always an array`);
      }
      if (res.body.snapshot_at === null) {
        assert.deepEqual(res.body.seats, [], "no snapshot ⇒ nothing to price");
        assert.equal(res.body.codex, null);
      }
    });

    it("drops showPacing — a settings mirror is not usage data", async () => {
      const res = await req("/api/v2/status/usage");
      assert.ok(!("showPacing" in res.body) && !("show_pacing" in res.body));
    });

    it("carries no vendor date string, however deep", async () => {
      const res = await req("/api/v2/status/usage");
      assertDomainOnly(res.body, "GET /api/v2/status/usage");
    });
  });

  // ── states ──────────────────────────────────────────────────────────────

  describe("GET /api/v2/states", () => {
    let items;

    before(async () => {
      const res = await req("/api/v2/states");
      assert.equal(res.status, 200, `expected 200, got ${res.status}: ${JSON.stringify(res.body)}`);
      items = res.body.items;
    });

    it("lists every automatic transition, each resolved against the column model", async () => {
      assert.ok(items.length >= 10, `expected the full catalogue, got ${items.length}`);
      const { items: columns } = await api("/api/v2/columns");
      const ids = new Set(columns.map((c) => c.id));
      for (const r of items) {
        assert.ok(r.to === null || ids.has(r.to), `${r.id}.to is a real column: ${r.to}`);
        for (const f of r.from) assert.ok(ids.has(f), `${r.id}.from names a real column: ${f}`);
        assert.equal(typeof r.description, "string");
        assert.ok(r.description.length > 0);
      }
    });

    it("carries the live patterns for the two configurable rules, and null elsewhere", async () => {
      const configurable = items.filter((r) => r.configurable);
      assert.deepEqual(
        configurable.map((r) => r.id).sort(),
        ["review_command", "testing_command"],
        "exactly two rules have a knob"
      );
      const settings = await api("/api/v2/settings");
      assert.deepEqual(
        configurable.find((r) => r.id === "review_command").patterns,
        settings.detect.review_command_patterns,
        "the patterns are the ones actually in effect, not a copy"
      );
      for (const r of items.filter((r) => !r.configurable)) {
        assert.equal(r.patterns, null, `${r.id} has no knob, so no patterns`);
      }
    });

    it("names the PR rule's real outcome, so a client need not know the poller", () => {
      const merged = items.find((r) => r.id === "prs_resolved");
      assert.equal(merged.to, "pending_done");
      assert.equal(merged.source, "external");
      assert.equal(merged.trigger, "pr.merged");
    });

    it("leaves the judge's landing column open — it varies by verdict", () => {
      const judge = items.find((r) => r.id === "judge_verdict");
      assert.equal(judge.to, null);
      assert.deepEqual(judge.from, ["in_progress"]);
    });
  });

  // ── todos (round-trip) ──────────────────────────────────────────────────

  describe("todos round-trip", () => {
    let taskId;
    let created;
    /** Far enough out that the scheduled-sweep cron can never fire it mid-test. */
    const fireAt = Date.now() + 30 * 24 * 3_600_000;

    before(async () => {
      taskId = (await seedTask({ title: "insight todo fixture" })).id;
    });

    it("writes one", async () => {
      const res = await req("/api/v2/todos", {
        method: "POST",
        body: JSON.stringify({ task_id: taskId, message: "  ship it  ", fire_at: fireAt }),
      });
      assert.equal(res.status, 200, `expected 200, got ${res.status}: ${JSON.stringify(res.body)}`);
      created = res.body;
      assert.equal(created.task_id, taskId);
      assert.equal(created.message, "ship it", "the message is trimmed on the way in");
      assert.equal(created.status, "pending");
      assert.equal(created.task_title, "insight todo fixture");
    });

    it("reads back exactly what was written", async () => {
      const { items } = await api("/api/v2/todos");
      const found = items.find((t) => t.id === created.id);
      assert.ok(found, "the written todo is in the collection");
      assert.deepEqual(found, created, "write then read returns the written value");
    });

    it("round-trips fire_at in epoch ms, through a table that stores seconds", async () => {
      const { items } = await api("/api/v2/todos");
      const found = items.find((t) => t.id === created.id);
      assert.ok(found.fire_at > MS_FLOOR, "epoch ms, not the row's unix seconds");
      assert.ok(found.created_at > MS_FLOOR);
      assert.equal(found.sent_at, null);
      // Seconds is the storage resolution, so the ms we sent come back floored.
      assert.equal(found.fire_at, Math.floor(fireAt / 1000) * 1000);
    });

    it("lands in scheduled_message, still storing unix SECONDS", async () => {
      // Read the table, not a second route: M1-F22 retired /api/scheduled, and
      // the claim worth keeping is that the epoch-ms wire format is a boundary
      // conversion and not a schema change underneath it.
      const db = new Database(DB_PATH, { readonly: true });
      try {
        const row = db
          .prepare("SELECT message, fire_at FROM scheduled_message WHERE id = ?")
          .get(created.id);
        assert.ok(row, "the v2 write lands in the table lib/scheduled.ts owns");
        assert.equal(row.message, "ship it");
        assert.equal(row.fire_at, Math.floor(fireAt / 1000), "…still unix seconds there");
      } finally {
        db.close();
      }
    });

    it("rejects a blank message and an unknown task", async () => {
      const blank = await req("/api/v2/todos", {
        method: "POST",
        body: JSON.stringify({ task_id: taskId, message: "   ", fire_at: fireAt }),
      });
      assertError(blank, "invalid_request");

      const ghost = await req("/api/v2/todos", {
        method: "POST",
        body: JSON.stringify({ task_id: 999_999, message: "hi", fire_at: fireAt }),
      });
      assertError(ghost, "not_found");
    });

    it("cancels it, and cancelling twice is a 404", async () => {
      const res = await req(`/api/v2/todos/${created.id}`, { method: "DELETE" });
      assert.equal(res.status, 200, JSON.stringify(res.body));
      assert.deepEqual(res.body, { cancelled: true });

      const { items } = await api("/api/v2/todos");
      assert.equal(items.find((t) => t.id === created.id).status, "cancelled");

      assertError(await req(`/api/v2/todos/${created.id}`, { method: "DELETE" }), "not_found");
    });

    it("400s a non-numeric id rather than blowing up on the bind", async () => {
      assertError(await req("/api/v2/todos/nope", { method: "DELETE" }), "invalid_request");
    });
  });

  // ── toolbox (round-trip) ────────────────────────────────────────────────

  describe("toolbox round-trip", () => {
    let items;

    before(async () => {
      const res = await req("/api/v2/toolbox");
      assert.equal(res.status, 200, `expected 200, got ${res.status}: ${JSON.stringify(res.body)}`);
      items = res.body.items;
    });

    it("reads both utilities and what each currently matches", () => {
      assert.deepEqual(items.map((t) => t.id).sort(), ["kill-playwright", "kill-simulators"]);
      for (const t of items) {
        assert.ok(isInt(t.matched) && t.matched >= 0, `${t.id}.matched is a count`);
        assert.equal(typeof t.supported, "boolean");
      }
    });

    it("agrees with the write path — a dry run matches the read and kills nothing", async () => {
      // dry_run ONLY: a real kill here would SIGKILL the browsers and shut down
      // the simulators of whoever is running the suite.
      for (const t of items) {
        const res = await req(`/api/v2/toolbox/${t.id}`, {
          method: "POST",
          body: JSON.stringify({ dry_run: true }),
        });
        assert.equal(res.status, 200, `${t.id}: ${JSON.stringify(res.body)}`);
        assert.equal(res.body.killed, 0, `${t.id}: a dry run kills nothing`);
        assert.ok(isInt(res.body.matched) && res.body.matched >= 0);
      }
      const after_ = (await api("/api/v2/toolbox")).items;
      assert.deepEqual(
        after_.map((t) => t.matched),
        items.map((t) => t.matched),
        "a dry run leaves the world exactly as it found it"
      );
    });

    it("rejects a malformed body the way it rejects a malformed response", async () => {
      const res = await req("/api/v2/toolbox/kill-playwright", {
        method: "POST",
        body: JSON.stringify({ dry_run: "yes" }),
      });
      assertError(res, "invalid_request");
    });

    it("is the only toolbox surface left — the legacy route is retired", async () => {
      // M1-F22 deleted it. A GET was a 405 from Next while the file existed and
      // is a 404 now, which is the cheap non-destructive way to tell the two
      // apart without firing a POST that would SIGKILL real browsers.
      const res = await fetch(`${BASE_URL}/api/toolbox/kill-playwright`);
      assert.equal(res.status, 404, "the legacy route should be gone");
    });
  });

  // ── version ─────────────────────────────────────────────────────────────

  describe("GET /api/v2/version", () => {
    it("is reachable from this group's doc too — build state as domain facts", async () => {
      const res = await req("/api/v2/version");
      assert.equal(res.status, 200, `expected 200, got ${res.status}: ${JSON.stringify(res.body)}`);
      assert.deepEqual(Object.keys(res.body).sort(), ["behind", "comparable", "upstream"]);
      assert.ok(isInt(res.body.behind) && res.body.behind >= 0);
      assert.equal(typeof res.body.comparable, "boolean");
      assert.ok(!("available" in res.body), "`available` is exactly `behind > 0`");
    });
  });
});
