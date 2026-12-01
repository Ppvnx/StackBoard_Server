/**
 * The config group (M0-F13, D10 + D14): settings, launchers, agent definitions,
 * flows, cron jobs, scheduled messages, installed tools, custom tabs, the
 * extras catalog, Morning Warm and LAN-HTTPS state.
 *
 * Every assertion runs against the isolated harness host — a temp SQLite file
 * AND a temp settings.json (`STACKBOARD_SETTINGS`), so nothing here can reach
 * the user's real board or their real settings. A 200 is therefore never just
 * "the route answered": the wrapper validated the live payload against its
 * declared schema before shipping it, and a mismatch would have been a 500.
 *
 * Determinism, which is worth spelling out because this group is the one that
 * touches the outside world:
 *  - **Morning Warm** is read with `trigger_ids` empty — its default — so
 *    `getWarmRoutines()` maps over nothing and makes NO call to claude.ai. The
 *    write verbs, which unavoidably would, are exercised only through their
 *    request validation.
 *  - **Extras install** is exercised only through its validation; a real
 *    install is a `git clone`.
 *  - **setup-token** is exercised only through validation and a missing
 *    session; `{ action: "start" }` spawns the `claude` CLI.
 *  - **Host restart** is exercised through `dry_run`, which resolves the
 *    trigger and finds the supervisor without firing it. Firing it would
 *    restart the host this suite is running on.
 *  - The cron job this file runs is `true` — a shell builtin that exits 0
 *    immediately — and its completion is awaited by a BOUNDED POLL of the job's
 *    own status, never a sleep.
 *
 * Every settings mutation is undone in `after`, because sibling test files run
 * against the same host.
 */
import assert from "node:assert/strict";
import { after, afterEach, before, describe, it } from "node:test";
import { BASE_URL, api, startHost, stopHost } from "../helpers/host.mjs";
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

const json = (method, payload) => ({
  method,
  ...(payload === undefined ? {} : { body: JSON.stringify(payload) }),
});

function assertError(res, code) {
  assert.equal(
    res.body?.error?.code,
    code,
    `expected ${code}, got ${res.status}: ${JSON.stringify(res.body)}`
  );
  assert.equal(typeof res.body.error.message, "string");
}

function assertNoPresentationKeys(obj, where) {
  const bad = Object.keys(obj).filter((k) => PRESENTATION.test(k));
  assert.deepEqual(bad, [], `presentation-shaped key(s) on ${where}: ${bad.join(", ")}`);
}

/** Poll a condition on the live host. Bounded; never a fixed sleep. */
async function until(fn, what, timeoutMs = 20_000) {
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    const value = await fn();
    if (value) return value;
    if (Date.now() > deadline) throw new Error(`timed out after ${timeoutMs}ms waiting for ${what}`);
    await new Promise((r) => setTimeout(r, 100));
  }
}

let host;
/** Everything this file writes, snapshotted so `after` can put it all back. */
let original;
/**
 * The `auditor` kickoff as it RESOLVED before this file patched an override in.
 *
 * `auditor` rather than `worker`, and that is not arbitrary — see the
 * round-trip test below. `test/pages/agents.test.mjs` reads a LIVE builtin's
 * `kickoff_template` and then asserts the `/agents` document carries it, so an
 * override this file leaves on that builtin for the length of its run lands
 * between that file's two reads and takes it red. `auditor` is asserted nowhere
 * but by id, so nothing observes the override.
 *
 * The RESOLVED value, not the stored override: `after()` puts the kickoff back
 * with a per-agent write rather than by rewriting the array (see there), so
 * what it needs is the string to restore, whether it came from a stored
 * override or straight from code.
 */
let originalAuditorKickoff;

before(async () => {
  host = await startHost();
  const settings = await api("/api/v2/settings");
  // NOT `launchers`. Every launcher test below deletes what it creates, so a
  // wholesale restore of that array puts nothing back — it only REPLACES the
  // list a parallel test file wrote in the meantime. `test/api-v2/runs.test.mjs`
  // registers a deterministic launcher in its own `before()` and pins it on its
  // task; restoring this snapshot on top of it dropped that launcher, so the
  // task's next respawn silently fell back to the default one and its
  // launcher-swap assertion failed. (`test/fixtures.test.mjs` re-seeds its
  // custom tab to survive the same hazard on `custom_tabs`.)
  //
  // NOT `agents` or `flows` either, and for exactly that reason — the hazard is
  // not hypothetical on those two, it fired. `test/pages/agents.test.mjs`
  // creates a user agent on this same host, and restoring an `agents` array
  // snapshotted before that create DELETED it mid-run, taking the whole suite
  // red on timing alone. So: `flows` needs no restore at all (every flow test
  // below deletes what it creates), and `agents` needs only the one lingering
  // write this file makes — the `auditor` kickoff_template override — undone in
  // `after` by a PER-AGENT write, which leaves every other entry in whatever
  // state the host is actually in by then and, unlike a snapshot-and-restore of
  // the array, cannot drop an entry a parallel file created in the meantime.
  original = {
    github: settings.github,
    custom_tabs: settings.custom_tabs,
  };
  originalAuditorKickoff = (await api("/api/v2/agents/auditor")).kickoff_template;
});

after(async () => {
  if (original) {
    // `agents` is restored with a PER-AGENT write and is deliberately NOT part
    // of the settings PATCH below. Snapshotting the array and patching the
    // snapshot back is two HTTP calls with a gap in the middle, and
    // `test/pages/agents.test.mjs` creates a user agent of its own on this same
    // shared host: an entry created inside that gap is silently dropped, and
    // that file then fails with "sb-m1f10-agent vanished from the host —
    // another file overwrote settings.agents". Its header warns about this
    // hazard in the other direction; this is the same hazard, from this end.
    // `PATCH /api/v2/agents/auditor` is ONE call and `updateSettings` is
    // synchronous, so no concurrent write can interleave inside it.
    //
    // Putting the value back rather than removing the entry: a builtin's
    // override cannot be dropped with DELETE (409, by design), and an override
    // holding exactly the code default resolves identically — `resolveAgents`
    // reseeds a builtin's kickoff from code only when the stored one is blank,
    // so an identical one is a no-op either way.
    await api(
      "/api/v2/agents/auditor",
      json("PATCH", { kickoff_template: originalAuditorKickoff })
    );
    await api("/api/v2/settings", json("PATCH", original));
  }
  await stopHost(host);
});

// ── settings ──────────────────────────────────────────────────────────────

describe("GET /api/v2/settings", () => {
  it("returns the full settings model, validated", async () => {
    const res = await req("/api/v2/settings");
    assert.equal(res.status, 200, `expected 200, got ${res.status}: ${JSON.stringify(res.body)}`);
    assertNoPresentationKeys(res.body, "the settings model");
  });

  it("carries every top-level key the model declares", async () => {
    const s = await api("/api/v2/settings");
    // A spot-check across the whole surface — a schema that quietly stopped
    // declaring a group would strip it, and this is what notices.
    for (const key of [
      "theme",
      "away",
      "parent_dir",
      "branch_prefix",
      "jira",
      "github",
      "terminal",
      "token_saving",
      "worktree_gc",
      "cron",
      "morning_warm",
      "providers",
      "launchers",
      "default_launcher",
      "slack",
      "notifications",
      "mcp",
      "skills",
      "plugins",
      "custom_tabs",
      "agents",
      "flows",
    ]) {
      assert.ok(key in s, `settings is missing ${key}`);
    }
  });

  it("passes an unknown key through instead of stripping it", async () => {
    // The schema pins the shape, not every leaf (see the schema file's header).
    // A key `lib/settings.ts` grows later must survive the round trip, or every
    // client silently loses it the day it is added.
    await api("/api/v2/settings", json("PATCH", { sb_test_unknown_key: "kept" }));
    const s = await api("/api/v2/settings");
    assert.equal(s.sb_test_unknown_key, "kept");
  });
});

describe("PATCH /api/v2/settings", () => {
  it("merges `ui` one key at a time — the client's arrangement, not the host's", async () => {
    // `ui` is opaque: the host stores and merges it and never reads a key. What
    // it owes the client is the merge — the board PATCHes one key per drag, and
    // two drags in flight must not clobber each other. Like every other group it
    // is a hand-written arm in `mergeSettings`, so a missing arm would silently
    // refuse every write.
    const base = await api("/api/v2/settings");
    assert.deepEqual(typeof base.ui, "object", "the group ships even when nothing is arranged");

    const first = await api(
      "/api/v2/settings",
      json("PATCH", { ui: { "stackboard.board.laneOrder": ["in_review", "backlog"] } })
    );
    assert.deepEqual(first.ui["stackboard.board.laneOrder"], ["in_review", "backlog"]);

    const second = await api(
      "/api/v2/settings",
      json("PATCH", { ui: { "stackboard.sessions.favourites": ["7"] } })
    );
    assert.deepEqual(
      second.ui["stackboard.board.laneOrder"],
      ["in_review", "backlog"],
      "a second key clobbered the first — the group is being replaced, not merged"
    );
    assert.deepEqual(second.ui["stackboard.sessions.favourites"], ["7"]);

    // And it survives the read back, which is what makes the next client that
    // connects draw this board rather than its own last machine's.
    const reread = await api("/api/v2/settings");
    assert.deepEqual(reread.ui["stackboard.board.laneOrder"], ["in_review", "backlog"]);
  });

  it("defaults auto-continue at a usage limit to OFF, and round-trips the toggle", async () => {
    // Claude Code ARMS `autoContinueAtUsageLimit` itself, so a session parked
    // on a weekly cap resumes unattended the moment the window reopens — one
    // here woke at 09:00 on a Saturday and spent 41.7M cache-read tokens
    // across 11 subagents against a laptop that stayed shut. The default must
    // stay false, and `token_saving` is a hand-written merge arm in
    // `mergeSettings`, so a key added without one silently refuses every write.
    const base = await api("/api/v2/settings");
    assert.equal(
      base.token_saving.auto_continue_at_usage_limit,
      false,
      "a StackBoard session must not resume itself by default"
    );
    const on = await api(
      "/api/v2/settings",
      json("PATCH", { token_saving: { auto_continue_at_usage_limit: true } })
    );
    assert.equal(on.token_saving.auto_continue_at_usage_limit, true, "the write did not take");
    assert.equal(
      on.token_saving.clear_context_on_plan_accept,
      base.token_saving.clear_context_on_plan_accept,
      "patching one token_saving key clobbered its siblings"
    );
    const off = await api(
      "/api/v2/settings",
      json("PATCH", { token_saving: { auto_continue_at_usage_limit: false } })
    );
    assert.equal(off.token_saving.auto_continue_at_usage_limit, false, "could not turn it back off");
  });

  it("defaults Claude's file-changes panel to OFF, and round-trips the toggle", async () => {
    const base = await api("/api/v2/settings");
    assert.equal(base.token_saving.claude_diff_panel, false);
    const on = await api("/api/v2/settings", json("PATCH", { token_saving: { claude_diff_panel: true } }));
    assert.equal(on.token_saving.claude_diff_panel, true, "the write did not take");
    const off = await api("/api/v2/settings", json("PATCH", { token_saving: { claude_diff_panel: false } }));
    assert.equal(off.token_saving.claude_diff_panel, false, "could not turn it back off");
  });

  it("round-trips the Codex and agy harness knobs, merging rather than replacing", async () => {
    // `codex` is a hand-written merge arm: a key without one refuses every write.
    const base = await api("/api/v2/settings");
    assert.equal(base.codex.web_search, "default");
    assert.equal(base.agy.terminal_sandbox, false);
    assert.equal(base.agy.remote_control, true, "Remote Control defaults on");
    assert.equal(base.terminal.remote_control, true, "Remote Control defaults on");
    const on = await api(
      "/api/v2/settings",
      json("PATCH", { codex: { web_search: "live", reasoning_summary: "bogus" }, agy: { terminal_sandbox: true } })
    );
    assert.equal(on.codex.web_search, "live");
    assert.equal(on.codex.reasoning_summary, base.codex.reasoning_summary, "an unknown value must not land");
    assert.deepEqual(on.codex.cost, base.codex.cost, "patching web_search clobbered cost");
    assert.equal(on.agy.terminal_sandbox, true);
    assert.equal(on.agy.fullscreen, base.agy.fullscreen);
    await api(
      "/api/v2/settings",
      json("PATCH", { codex: { web_search: base.codex.web_search }, agy: base.agy })
    );
  });

  it("round-trips a written value", async () => {
    const labels = ["sb-v2-config-test"];
    const written = await api("/api/v2/settings", json("PATCH", { github: { labels } }));
    assert.deepEqual(written.github.labels, labels, "the write did not echo the value");
    const read = await api("/api/v2/settings");
    assert.deepEqual(read.github.labels, labels, "the value did not survive the read");
  });

  it("keeps an http MCP server's oauth block through the normalizer", async () => {
    // `normalizeMcpServer` rebuilds each server field by field, so a key it
    // does not name is DROPPED — the top-level looseObject only protects the
    // groups, not their leaves. Without `oauth` the pre-registered client id is
    // lost and `--mcp-config` emits a bare url, which sends Claude Code down
    // Dynamic Client Registration; an Okta-style issuer refuses that and the
    // server never starts. Self-restoring: `mcp` is not in the `after` snapshot.
    const before = await api("/api/v2/settings");
    const oauth = { clientId: "sb-test-client", callbackPort: 3100 };
    try {
      const written = await api(
        "/api/v2/settings",
        json("PATCH", {
          mcp: {
            ...before.mcp,
            servers: [
              ...before.mcp.servers,
              {
                id: "sb-test-oauth",
                label: "sb-test-oauth",
                enabled: false,
                transport: "http",
                url: "https://example.invalid/mcp",
                oauth,
              },
            ],
          },
        })
      );
      const found = written.mcp.servers.find((s) => s.id === "sb-test-oauth");
      assert.deepEqual(found?.oauth, oauth, "oauth was stripped by the normalizer");
    } finally {
      await api("/api/v2/settings", json("PATCH", { mcp: before.mcp }));
    }
  });

  it("merges a config group instead of replacing it", async () => {
    // `updateSettings` is partial one level deep: naming one field in a group
    // must not blank its siblings.
    const before = await api("/api/v2/settings");
    await api("/api/v2/settings", json("PATCH", { worktree_gc: { keep_days: before.worktree_gc.keep_days } }));
    const after_ = await api("/api/v2/settings");
    assert.deepEqual(after_.worktree_gc, before.worktree_gc);
    assert.deepEqual(after_.jira, before.jira, "an untouched group must not change");
  });

  it("rejects a body that misses its schema", async () => {
    const res = await req("/api/v2/settings", json("PATCH", { away: "yes please" }));
    assertError(res, "invalid_request");
    assert.ok(Array.isArray(res.body.error.details), "zod issues should ride in details");
  });
});

// ── launchers ─────────────────────────────────────────────────────────────

describe("/api/v2/launchers", () => {
  const name = "sb-v2-test-launcher";

  it("lists the stored launchers and the default", async () => {
    const res = await req("/api/v2/launchers");
    assert.equal(res.status, 200, JSON.stringify(res.body));
    assert.ok(res.body.items.length > 0, "the default settings ship launchers");
    assert.ok(
      res.body.items.some((l) => l.name === res.body.default_launcher),
      "default_launcher must name one of the launchers"
    );
  });

  it("creates, edits and deletes one", async () => {
    const { items } = await api("/api/v2/launchers");
    const provider = items[0].provider;

    const created = await api("/api/v2/launchers", json("POST", { name, provider, cmd: "claude" }));
    assert.deepEqual(created, { name, provider, cmd: "claude" });

    const read = await api(`/api/v2/launchers/${name}`);
    assert.equal(read.cmd, "claude", "the create did not survive the read");

    const patched = await api(`/api/v2/launchers/${name}`, json("PATCH", { cmd: "claude --verbose" }));
    assert.equal(patched.cmd, "claude --verbose");
    assert.equal(patched.provider, provider, "a partial patch must not drop untouched fields");
    assert.equal(
      (await api(`/api/v2/launchers/${name}`)).cmd,
      "claude --verbose",
      "the edit did not survive the read"
    );

    assert.deepEqual(await api(`/api/v2/launchers/${name}`, json("DELETE")), { deleted: true });
    assertError(await req(`/api/v2/launchers/${name}`), "not_found");
  });

  it("lifts a --model token out of cmd, as getSettings() always has", async () => {
    // Not a v2 behaviour: `getSettings()` normalises CLI launchers onto the
    // model-field shape, so a `cmd` carrying `--model` comes back split. Pinned
    // here because a client that PATCHed the flag and read back a shorter `cmd`
    // would otherwise reasonably think the write was lost.
    const { items } = await api("/api/v2/launchers");
    // Only a provider with a model dropdown triggers the lift.
    const { providers } = await api("/api/v2/settings");
    const withModels = providers.find(
      (p) => (p.models?.length ?? 0) > 0 && (p.type === "claude-code" || p.type === "codex")
    );
    if (!withModels) return; // no such provider configured — nothing to pin
    const model = withModels.models[0].id;
    const lifted = "sb-v2-lift-launcher";
    await api(
      "/api/v2/launchers",
      json("POST", { name: lifted, provider: withModels.id, cmd: `claude --model ${model}` })
    );
    const read = await api(`/api/v2/launchers/${lifted}`);
    assert.equal(read.cmd, "claude", "the --model token is stripped from cmd");
    assert.equal(read.model, model, "…and lifted into model");
    await api(`/api/v2/launchers/${lifted}`, json("DELETE"));
    assert.ok(!items.some((l) => l.name === lifted));
  });

  it("refuses a duplicate name and an unknown provider", async () => {
    const { items, default_launcher } = await api("/api/v2/launchers");
    assertError(
      await req("/api/v2/launchers", json("POST", { name: items[0].name, provider: items[0].provider })),
      "conflict"
    );
    assertError(
      await req("/api/v2/launchers", json("POST", { name: "sb-v2-bogus", provider: "no-such-provider" })),
      "invalid_request"
    );
    // Deleting the default would leave every task unable to spawn.
    assertError(await req(`/api/v2/launchers/${default_launcher}`, json("DELETE")), "conflict");
  });
});

describe("/api/v2/setup/presets", () => {
  let snapshot;
  before(async () => {
    snapshot = await api("/api/v2/settings");
  });
  // After EVERY test, not the describe: an applied preset turns on
  // `priority.auto_resolve`, and a sibling file proposing a `review_pr` on
  // this shared host in that window would see it accepted unasked.
  afterEach(async () => {
    // Put back exactly the LEAVES a preset writes — not the whole groups. A
    // whole-group PATCH of `slack`/`jira` would land on top of a sibling
    // file's in-flight `*_on_timeout` flip (queue-timeout.test.mjs shares
    // this host) and turn its reject sweep back into a post.
    const { jira, github, slack } = snapshot;
    await api(
      "/api/v2/settings",
      json("PATCH", {
        providers: snapshot.providers,
        launchers: snapshot.launchers,
        mcp: snapshot.mcp,
        parent_dir: snapshot.parent_dir,
        default_launcher: snapshot.default_launcher,
        priority: { auto_resolve: snapshot.priority.auto_resolve },
        setup: snapshot.setup,
        jira: {
          enabled: jira.enabled,
          host: jira.host,
          project_key: jira.project_key,
          board_id: jira.board_id,
          status_map: jira.status_map,
        },
        github: { labels: github.labels },
        slack: {
          oauth_broker_url: slack.oauth_broker_url,
          default_channel: slack.default_channel,
          channel_overrides: slack.channel_overrides,
        },
        launcher_roles: snapshot.launcher_roles,
      })
    );
  });

  it("lists every preset with its hints, and which one is active", async () => {
    const res = await req("/api/v2/setup/presets");
    assert.equal(res.status, 200, JSON.stringify(res.body));
    const ids = res.body.items.map((p) => p.id);
    // Only the generic one is code; a team's comes from its extension
    // (extensions.test.mjs proves the merge on one).
    assert.deepEqual(ids, ["standard"]);
    for (const p of res.body.items) {
      assertNoPresentationKeys(p, `preset ${p.id}`);
      assert.equal(typeof p.hints.api_key_label, "string");
      assert.equal(typeof p.hints.slack_help, "string");
      assert.equal(p.applied, p.id === res.body.active);
    }
  });

  it("404s an unknown preset", async () => {
    assertError(await req("/api/v2/setup/presets/nope/apply", json("POST")), "not_found");
  });

  it("404s an unknown preset's repos", async () => {
    assertError(
      await req("/api/v2/setup/presets/nope/repos", json("POST", { name: "access" })),
      "not_found"
    );
  });
});

describe("POST /api/v2/launchers/setup-token", () => {
  it("rejects a body that names no action", async () => {
    assertError(await req("/api/v2/launchers/setup-token", json("POST", {})), "invalid_request");
    assertError(
      await req("/api/v2/launchers/setup-token", json("POST", { action: "submit" })),
      "invalid_request"
    );
  });

  it("404s on a session that does not exist", async () => {
    const res = await req(
      "/api/v2/launchers/setup-token",
      json("POST", { action: "status", session_id: "sut_nope" })
    );
    assertError(res, "not_found");
  });

  it("cancels unknown sessions idempotently", async () => {
    const res = await api(
      "/api/v2/launchers/setup-token",
      json("POST", { action: "cancel", session_id: "sut_nope" })
    );
    assert.equal(res.done, true);
    assert.equal(res.token, null);
  });
});

// ── agents ────────────────────────────────────────────────────────────────

describe("/api/v2/agents", () => {
  it("returns the resolved set, builtins and kickoff templates included", async () => {
    const res = await req("/api/v2/agents");
    assert.equal(res.status, 200, JSON.stringify(res.body));
    const byBuiltin = new Map(res.body.items.filter((a) => a.builtin).map((a) => [a.builtin, a]));
    for (const builtin of ["judge", "manager", "planner", "worker", "verifier", "auditor"]) {
      assert.ok(byBuiltin.has(builtin), `the resolved set is missing the ${builtin} builtin`);
    }
    // The card names this explicitly: the orchestrator builtins carry the
    // per-run kickoff, and it must be readable through v2.
    assert.ok(
      byBuiltin.get("worker").kickoff_template?.length > 0,
      "the worker builtin should carry its kickoff_template"
    );
  });

  /**
   * THE SUBJECT IS `auditor`, AND SWAPPING IT BACK TO `worker` TAKES THE SUITE
   * RED. The claim is about *a* builtin, so any of the ten will do — but this
   * file leaves the override in place until its `after`, and for those seconds
   * every reader on the shared host sees it. `test/pages/agents.test.mjs` is
   * such a reader: it fetches a live builtin's `kickoff_template`, then fetches
   * the `/agents` document (a ~30s page compile), then asserts the second
   * carries a fragment of the first. An override landing between those two
   * reads makes them disagree, which is exactly what happened — the two files
   * alone reproduce it, deterministically, without the rest of the suite.
   *
   * So the two files are kept on DISJOINT builtins rather than made tolerant of
   * each other: `judge` and `verifier` are that file's probes, `auditor` is
   * asserted here and nowhere else except by id. A future card that wants to
   * read a builtin's prompt on a page should pick one of the remaining seven.
   */
  it("round-trips an edit to a builtin's kickoff_template", async () => {
    const kickoff = "sb-v2-config-test kickoff {task_key}";
    const patched = await api("/api/v2/agents/auditor", json("PATCH", { kickoff_template: kickoff }));
    assert.equal(patched.kickoff_template, kickoff, "the write did not echo the value");
    const read = await api("/api/v2/agents/auditor");
    assert.equal(read.kickoff_template, kickoff, "the value did not survive the read");
    assert.equal(read.builtin, "auditor", "the builtin tag is re-asserted from code");

    // The override is stored, not the whole resolved list — every other builtin
    // must still be tracking its code definition.
    //
    // Narrowed to the BUILTINS rather than the whole array: `settings.agents`
    // is shared host state, and `test/pages/agents.test.mjs` creates a
    // user-defined agent of its own on the same host in parallel. That entry is
    // irrelevant to this claim, which is entirely about which builtins got
    // frozen — so it is filtered out rather than allowed to make this flaky.
    // So is `people_summary`: `test/api-v2/people.test.mjs` pins that one to
    // its stand-in model's launcher, on this same host.
    const builtinIds = new Set(
      (await api("/api/v2/agents")).items.filter((a) => a.builtin).map((a) => a.id)
    );
    const stored = (await api("/api/v2/settings")).agents;
    assert.deepEqual(
      stored.map((a) => a.id).filter((id) => builtinIds.has(id) && id !== "people_summary"),
      ["auditor"],
      "patching one agent must not persist an override for every other one"
    );
  });

  it("creates and deletes a user agent, and refuses to delete a builtin", async () => {
    const id = "sb-v2-test-agent";
    const created = await api("/api/v2/agents", json("POST", { id, name: "Test agent" }));
    assert.equal(created.id, id);
    assert.equal(created.mode, "oneshot", "unset fields take the normaliser's defaults");
    assert.equal(created.enabled, false);

    assertError(await req("/api/v2/agents", json("POST", { id, name: "Again" })), "conflict");
    assertError(await req("/api/v2/agents", json("POST", { id: "judge", name: "Hijack" })), "conflict");
    assertError(await req("/api/v2/agents/judge", json("DELETE")), "conflict");

    assert.deepEqual(await api(`/api/v2/agents/${id}`, json("DELETE")), { deleted: true });
    assertError(await req(`/api/v2/agents/${id}`), "not_found");
  });
});

// ── flows ─────────────────────────────────────────────────────────────────

describe("/api/v2/flows", () => {
  const id = "sb-v2-test-flow";

  it("returns the resolved flows and the trigger catalog", async () => {
    const res = await req("/api/v2/flows");
    assert.equal(res.status, 200, JSON.stringify(res.body));
    assert.ok(res.body.items.some((f) => f.builtin), "the builtin flows should be there");
    assert.ok(res.body.events.length > 0, "the trigger catalog should be there");
    const merged = res.body.events.find((e) => e.event === "pr.merged");
    assert.ok(merged?.fields.some((f) => f.key === "task_id"), "an event declares the fields it carries");
  });

  // Every builtin flow is wired in STRINGS — an agent id, an action id, an
  // `event.<field>` source — none of which the compiler checks. A typo makes a
  // step resolve to nothing and the flow silently stops doing its work, which
  // is exactly how a cron-driven agent run would go dark without a single
  // error. This walks the whole builtin set against the two catalogs the same
  // route serves, so a new flow is covered the day it is added.
  it("every builtin flow's steps and mappings resolve", async () => {
    const { items, events, actions } = await api("/api/v2/flows");
    const agents = (await api("/api/v2/agents")).items;
    for (const flow of items.filter((f) => f.builtin)) {
      const trigger = events.find((e) => e.event === flow.event);
      assert.ok(trigger, `${flow.id}: unknown trigger ${flow.event}`);
      const fields = new Set(trigger.fields.map((f) => f.key));
      const seen = new Set();
      flow.steps.forEach((step, i) => {
        const where = `${flow.id} step ${step.id ?? i}`;
        if (step.ref.kind === "agent") {
          assert.ok(
            agents.some((a) => a.id === step.ref.agentId),
            `${where}: no agent "${step.ref.agentId}"`
          );
        } else if (step.ref.kind === "action") {
          assert.ok(
            actions.some((a) => a.id === step.ref.actionId),
            `${where}: no action "${step.ref.actionId}"`
          );
        }
        for (const [key, src] of Object.entries(step.mapping ?? {})) {
          if (src.startsWith("literal:") || src.startsWith("template:")) continue;
          const [scope, field] = [src.slice(0, src.indexOf(".")), src.slice(src.indexOf(".") + 1)];
          if (scope === "event") {
            assert.ok(fields.has(field), `${where}: ${key} reads event.${field}, which ${flow.event} does not carry`);
          } else {
            // A step may only read an EARLIER step's output — a forward
            // reference resolves to "" at runtime and says nothing.
            assert.ok(seen.has(scope), `${where}: ${key} reads ${src}, but no earlier step is "${scope}"`);
          }
        }
        seen.add(step.id ?? `step${i}`);
      });
    }
  });

  it("creates, edits and deletes a user flow", async () => {
    const steps = [{ ref: { kind: "action", actionId: "wake_task" }, mapping: { task_id: "event.task_id" } }];
    const created = await api(
      "/api/v2/flows",
      json("POST", { id, name: "Test flow", event: "pr.merged", steps })
    );
    assert.equal(created.id, id);
    assert.equal(created.steps.length, 1);

    const patched = await api(`/api/v2/flows/${id}`, json("PATCH", { enabled: true }));
    assert.equal(patched.enabled, true);
    assert.deepEqual(patched.steps, created.steps, "a partial patch must not drop the chain");
    assert.equal((await api(`/api/v2/flows/${id}`)).enabled, true);

    assert.deepEqual(await api(`/api/v2/flows/${id}`, json("DELETE")), { deleted: true });
    assertError(await req(`/api/v2/flows/${id}`), "not_found");
  });

  it("refuses a flow with no steps", async () => {
    // `normalizeFlows` drops one, so accepting it would 200 a create that never
    // happened.
    assertError(
      await req("/api/v2/flows", json("POST", { id: "sb-v2-empty", name: "Empty", event: "pr.merged", steps: [] })),
      "invalid_request"
    );
  });

  it("runs a flow on demand, and answers `ran: false` for a disabled one", async () => {
    // The manual door a POLLED trigger needs: a schedule.fired / slack.message
    // flow has nothing to wait for in a test. The step is an `event` emit — it
    // runs, produces no output, and spawns nothing; a `start_task` step here
    // would mint a card and a real `claude`.
    const runId = "sb-v2-run-flow";
    const steps = [
      { ref: { kind: "event", event: "pr.merged" }, id: "emit", mapping: { task_id: "literal:0" } },
    ];
    await api(
      "/api/v2/flows",
      json("POST", { id: runId, name: "Run me", enabled: false, event: "schedule.fired", steps })
    );
    try {
      assert.deepEqual(
        await api(`/api/v2/flows/${runId}/run`, json("POST")),
        { ran: false, steps: {} },
        "a disabled flow is never run by hand either"
      );
      await api(`/api/v2/flows/${runId}`, json("PATCH", { enabled: true }));
      const ran = await api(`/api/v2/flows/${runId}/run`, json("POST"));
      assert.equal(ran.ran, true);
      assert.deepEqual(ran.steps.emit, {}, "the chain reports each step that completed");
      assertError(await req("/api/v2/flows/sb-v2-no-such-flow/run", json("POST")), "not_found");
    } finally {
      await api(`/api/v2/flows/${runId}`, json("DELETE"));
    }
  });

  it("refuses to delete a builtin flow that has no override", async () => {
    const { items } = await api("/api/v2/flows");
    const builtin = items.find((f) => f.builtin);
    assertError(await req(`/api/v2/flows/${builtin.id}`, json("DELETE")), "conflict");
  });
});

// ── cron jobs ─────────────────────────────────────────────────────────────

describe("/api/v2/cron-jobs", () => {
  let jobId;

  it("lists the builtins with their run history", async () => {
    const res = await req("/api/v2/cron-jobs");
    assert.equal(res.status, 200, JSON.stringify(res.body));
    const builtin = res.body.items.find((j) => j.kind === "builtin");
    assert.ok(builtin, "the builtin jobs are seeded on first read");
    assert.ok(Array.isArray(builtin.runs));
    assert.ok(builtin.created_at > MS_FLOOR, "created_at must be epoch ms, not the row's seconds");
    assert.equal(typeof builtin.enabled, "boolean", "SQLite's 0/1 is normalised to a boolean");
    assertNoPresentationKeys(builtin, "a cron job");
  });

  it("creates a custom job and round-trips an edit", async () => {
    // 1 Jan, midnight: this never fires during a test run. The manual run below
    // is what actually exercises execution.
    const created = await api(
      "/api/v2/cron-jobs",
      json("POST", { name: "sb-v2 test job", schedule: "0 0 1 1 *", command: "true" })
    );
    jobId = created.id;
    assert.equal(created.kind, "command");
    assert.equal(created.command, "true");

    const patched = await api(`/api/v2/cron-jobs/${jobId}`, json("PATCH", { enabled: false }));
    assert.equal(patched.enabled, false);
    assert.equal(patched.command, "true", "a partial patch must not drop untouched fields");
    assert.equal((await api(`/api/v2/cron-jobs/${jobId}`)).enabled, false);
  });

  it("rejects an unparseable schedule", async () => {
    assertError(
      await req("/api/v2/cron-jobs", json("POST", { name: "bad", schedule: "not a cron", command: "true" })),
      "invalid_request"
    );
    assertError(
      await req(`/api/v2/cron-jobs/${jobId}`, json("PATCH", { schedule: "nope" })),
      "invalid_request"
    );
  });

  it("runs a job now and records the run", async () => {
    assert.deepEqual(await api(`/api/v2/cron-jobs/${jobId}/run`, json("POST")), { started: true });
    const done = await until(async () => {
      const job = await api(`/api/v2/cron-jobs/${jobId}`);
      return job.last_status && job.last_status !== "running" ? job : null;
    }, "the manual cron run to finish");
    assert.equal(done.last_status, "success", "`true` exits 0");
    assert.equal(done.last_exit_code, 0);
    assert.ok(done.last_started_at > MS_FLOOR, "last_started_at must be epoch ms");
    assert.ok(done.runs.length > 0, "the run should be in the history");
    assert.ok(done.runs[0].started_at > MS_FLOOR, "a run's started_at must be epoch ms");
  });

  it("refuses to delete a builtin, and deletes a custom job", async () => {
    const { items } = await api("/api/v2/cron-jobs");
    const builtin = items.find((j) => j.kind === "builtin");
    assertError(await req(`/api/v2/cron-jobs/${builtin.id}`, json("DELETE")), "conflict");

    assert.deepEqual(await api(`/api/v2/cron-jobs/${jobId}`, json("DELETE")), { deleted: true });
    assertError(await req(`/api/v2/cron-jobs/${jobId}`), "not_found");
    assertError(await req("/api/v2/cron-jobs/not-a-number"), "invalid_request");
  });
});

// ── scheduled messages ────────────────────────────────────────────────────

describe("/api/v2/scheduled", () => {
  it("stages a message, reads it back and cancels it", async () => {
    const task = await seedTask({ title: "sb-v2 config scheduled fixture" });
    // Far enough out that the scheduled-sweep cron cannot deliver it mid-run.
    const fireAt = Date.now() + 365 * 24 * 60 * 60 * 1000;

    const created = await api(
      "/api/v2/scheduled",
      json("POST", { task_id: task.id, message: "sb-v2 test message", fire_at: fireAt })
    );
    assert.equal(created.task_id, task.id);
    assert.equal(created.status, "pending");
    assert.equal(created.task_title, task.title);
    // Seconds on disk, milliseconds on the wire — within a second of what was
    // asked for, since `fire_at` is floored to whole seconds on the way in.
    assert.ok(Math.abs(created.fire_at - fireAt) < 1000, `fire_at came back as ${created.fire_at}`);
    assert.ok(created.created_at > MS_FLOOR, "created_at must be epoch ms");

    const listed = (await api("/api/v2/scheduled")).items.find((m) => m.id === created.id);
    assert.ok(listed, "the staged message should be in the list");
    assert.equal(listed.message, "sb-v2 test message");

    assert.deepEqual(await api(`/api/v2/scheduled/${created.id}`, json("DELETE")), { deleted: true });
    // Cancelling twice is a 404: there is no pending message left to cancel.
    assertError(await req(`/api/v2/scheduled/${created.id}`, json("DELETE")), "not_found");
  });

  it("404s on an unknown task", async () => {
    const res = await req(
      "/api/v2/scheduled",
      json("POST", { task_id: 999_999, message: "nope", fire_at: Date.now() + 60_000 })
    );
    assertError(res, "not_found");
  });
});

// ── custom tabs ───────────────────────────────────────────────────────────

describe("/api/v2/custom-tabs", () => {
  it("creates, edits and deletes one, minting the id", async () => {
    const created = await api(
      "/api/v2/custom-tabs",
      json("POST", { label: "Test tab", url: "https://example.invalid" })
    );
    assert.ok(created.id, "an id should be minted when the caller sends none");
    assert.equal(created.label, "Test tab");

    const patched = await api(`/api/v2/custom-tabs/${created.id}`, json("PATCH", { label: "Renamed" }));
    assert.equal(patched.label, "Renamed");
    assert.equal(patched.url, "https://example.invalid", "a partial patch must not drop the url");

    const listed = (await api("/api/v2/custom-tabs")).items.find((t) => t.id === created.id);
    assert.equal(listed.label, "Renamed", "the edit did not survive the read");
    // The same rows the settings model carries — one resource, not two copies.
    const inSettings = (await api("/api/v2/settings")).custom_tabs.find((t) => t.id === created.id);
    assert.deepEqual(inSettings, patched);

    assert.deepEqual(await api(`/api/v2/custom-tabs/${created.id}`, json("DELETE")), { deleted: true });
    assertError(await req(`/api/v2/custom-tabs/${created.id}`), "not_found");
  });

  it("refuses a duplicate id", async () => {
    const id = "sb-v2-dupe-tab";
    await api("/api/v2/custom-tabs", json("POST", { id, label: "One", url: "https://example.invalid" }));
    assertError(
      await req("/api/v2/custom-tabs", json("POST", { id, label: "Two", url: "https://example.invalid" })),
      "conflict"
    );
    await api(`/api/v2/custom-tabs/${id}`, json("DELETE"));
  });
});

// ── the three surfaces with no page of their own ──────────────────────────

describe("GET /api/v2/extras", () => {
  it("returns the curated catalog", async () => {
    const res = await req("/api/v2/extras");
    assert.equal(res.status, 200, JSON.stringify(res.body));
    assert.ok(res.body.skills.length > 0 && res.body.plugins.length > 0);
    assert.ok(res.body.skills.every((e) => typeof e.repo === "string" && e.repo.length > 0));
  });
});

describe("POST /api/v2/extras/installs", () => {
  it("rejects a source that is neither owner/repo nor a git URL", async () => {
    // Validation only: a real install is a `git clone` over the network.
    assertError(
      await req("/api/v2/extras/installs", json("POST", { group: "skills", url: "not a repo" })),
      "invalid_request"
    );
    assertError(
      await req("/api/v2/extras/installs", json("POST", { group: "wat", url: "owner/repo" })),
      "invalid_request"
    );
  });
});

describe("GET /api/v2/morning-warm/routines", () => {
  it("answers with the connected routines — none, by default", async () => {
    // `trigger_ids` is empty out of the box, so this makes no call to claude.ai.
    const res = await req("/api/v2/morning-warm/routines");
    assert.equal(res.status, 200, JSON.stringify(res.body));
    assert.deepEqual(res.body, { items: [], trigger_ids: [] });
  });

  it("validates the write bodies without reaching the platform", async () => {
    assertError(
      await req("/api/v2/morning-warm/routines", json("POST", { action: "add", time: "25:00" })),
      "invalid_request"
    );
    assertError(await req("/api/v2/morning-warm/routines", json("POST", {})), "invalid_request");
    assertError(
      await req("/api/v2/morning-warm/routines/whatever", json("PATCH", { time: "nope" })),
      "invalid_request"
    );
  });

  it("404s on a routine StackBoard has not connected", async () => {
    assertError(await req("/api/v2/morning-warm/routines/sb-v2-unknown"), "not_found");
  });
});

describe("GET /api/v2/lan-https", () => {
  it("returns the URLs and no pre-rendered QR", async () => {
    const res = await req("/api/v2/lan-https");
    assert.equal(res.status, 200, JSON.stringify(res.body));
    assert.equal(typeof res.body.port, "number");
    assert.equal(typeof res.body.root_ca_ready, "boolean");
    // The legacy route ships `appQr` / `certQr` data-URLs; a QR is a rendering
    // of a string the payload already carries, so it is the client's to draw.
    assert.deepEqual(
      Object.keys(res.body).filter((k) => /qr/i.test(k)),
      [],
      "a pre-rendered QR is presentation"
    );
    if (res.body.ip !== null) {
      assert.ok(res.body.app_url.startsWith("https://"), "the app URL is the TLS one");
      assert.ok(res.body.cert_url.startsWith("http://"), "the cert download dodges the TLS warning");
    }
  });
});

// ── installed tools and the host ──────────────────────────────────────────

describe("GET /api/v2/installed-tools", () => {
  it("returns the three groups, each item tagged with its source", async () => {
    const res = await req("/api/v2/installed-tools");
    assert.equal(res.status, 200, JSON.stringify(res.body));
    for (const group of ["mcp", "plugins", "skills"]) {
      assert.ok(Array.isArray(res.body[group]), `${group} should be an array`);
      for (const item of res.body[group]) {
        assert.equal(typeof item.name, "string");
        assert.equal(typeof item.source, "string");
      }
    }
    // The legacy route ships an `errors` array that is never written to.
    assert.ok(!("errors" in res.body), "a dead field should not cross into v2");
  });
});

describe("POST /api/v2/host/restart", () => {
  it("resolves the trigger without firing it", async () => {
    // dry_run only. The real path would restart the host running this suite.
    const res = await req("/api/v2/host/restart", json("POST", { dry_run: true }));
    assert.equal(res.status, 200, JSON.stringify(res.body));
    assert.equal(res.body.restarting, false);
    assert.ok(["signal", "channel"].includes(res.body.trigger));
    assert.equal(typeof res.body.supervised, "boolean");
    // The harness boots the host under `npm run dev`, i.e. dev-with-log.mjs.
    assert.equal(res.body.supervised, true, "the harness host runs under a supervisor");
  });
});
