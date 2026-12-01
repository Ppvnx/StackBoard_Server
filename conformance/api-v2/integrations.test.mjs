/**
 * The integrations group — PRs, Jira, notifications, nag, push
 * (M0-F15, D11 + D14).
 *
 * Every assertion runs against the isolated harness host, so a 200 is never
 * just "the route answered": the route wrapper validated the real payload
 * against its declared schema before shipping it, and a mismatch would have
 * been a 500. That is what satisfies D14's "one assertion per v2 endpoint that
 * its live response validates against its declared schema"; the checks below
 * then go further and pin what the payload actually says.
 *
 * DETERMINISM — this group is the one that talks to the outside world, so the
 * rules it plays by are worth stating:
 *
 *   - **No `gh`, no Jira, no Slack, no push, ever.** Jira is unconfigured on
 *     the harness host (temp settings.json, blank email/token), so every Jira
 *     route rejects before its first `fetch` — which is exactly the branch
 *     asserted here.
 *   - **PR fixtures are seeded into `pr_snapshot` directly**, because that is
 *     what the poller writes and what `GET /api/v2/prs` reads. One is MERGED
 *     (terminal — `tickPrs` drops it from polling) and the other has a
 *     non-github.com url (`parsePrUrl` returns null, so it is never fetched),
 *     which is what makes `POST /api/v2/prs` — a real cron refresh — provably
 *     network-free here.
 *   - **Reads are asserted against what the WRITE returned**, row for row
 *     (notifications) — the acceptance criterion's "content matching
 *     what /notifications shows for the same rows", asserted
 *     rather than asserted-about. Until M1-F22 these compared against the
 *     legacy routes, which are retired; the seeded row is the oracle now.
 */
import assert from "node:assert/strict";
import Database from "better-sqlite3";
import { after, before, describe, it } from "node:test";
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

/** Assert the v2 error shape, and that it carries the code we expect. */
function assertError(res, code) {
  assert.equal(
    res.body?.error?.code,
    code,
    `expected ${code}, got ${res.status}: ${JSON.stringify(res.body).slice(0, 300)}`
  );
  assert.equal(typeof res.body.error.message, "string");
}

function assertNoPresentationKeys(obj) {
  const bad = Object.keys(obj).filter((k) => PRESENTATION.test(k));
  assert.deepEqual(bad, [], `presentation-shaped key(s) on a live v2 payload: ${bad.join(", ")}`);
}

function withDb(fn) {
  const db = new Database(DB_PATH);
  try {
    return fn(db);
  } finally {
    db.close();
  }
}

// ── PR fixtures ───────────────────────────────────────────────────────────

/** Terminal state ⇒ `tickPrs` never polls it, so a refresh makes no call. */
const MERGED_PR = "https://github.com/stackboard-fixture/repo/pull/7";
/** Not a github.com url ⇒ `parsePrUrl` returns null and it is never fetched. */
const UNPOLLED_PR = "https://git.invalid/stackboard-fixture/repo/pull/9";

const TRACKED_AT = 1_780_000_000; // unix seconds, fixed
const CHECKED_AT = 1_780_000_600;
const ASKED_AT = 1_780_000_300;
const MERGED_AT_ISO = "2026-08-01T12:00:00.000Z";
const CLOSED_AT_ISO = "2026-08-01T12:00:00.000Z";
const LAST_COMMIT_ISO = "2026-07-31T09:30:00.000Z";
const REVIEWED_AT_ISO = "2026-07-31T10:00:00.000Z";
const COMMENTED_AT_ISO = "2026-07-30T09:00:00.000Z";

const FIXTURE_LABELS = [
  { name: "ready-to-merge", color: "0e8a16" },
  { name: "no-colour", color: null },
];
const FIXTURE_REVIEWS = [
  {
    author: { login: "a-reviewer" },
    state: "APPROVED",
    body: "lgtm",
    submittedAt: REVIEWED_AT_ISO,
  },
];
const FIXTURE_COMMENTS = [
  { author: { login: "the-author" }, body: "pending work: needs tests", createdAt: COMMENTED_AT_ISO },
];

describe("api/v2 integrations", () => {
  let host;
  let prTask;
  let backfillTask;

  before(async () => {
    host = await startHost();
    prTask = await seedTask({ title: "M0-F15 PR fixture" });
    backfillTask = await seedTask({ title: "M0-F15 backfill fixture" });

    withDb((db) => {
      const trackPr = db.prepare(
        "INSERT INTO task_pr (task_id, url, created_at) VALUES (?, ?, ?)"
      );
      trackPr.run(prTask.id, MERGED_PR, TRACKED_AT);
      trackPr.run(prTask.id, UNPOLLED_PR, TRACKED_AT - 60);

      db.prepare(
        `INSERT INTO pr_snapshot
           (url, state, review_decision, merged_at, closed_at, checked_at,
            pr_number, title, author, is_draft, mergeable, merge_state_status,
            checks_passed, checks_failed, checks_pending,
            reviews_json, comments_json, last_commit_at, labels_json)
         VALUES (?, 'MERGED', 'APPROVED', ?, ?, ?, 7, 'Fixture PR', 'the-author', 0,
                 'MERGEABLE', 'CLEAN', 3, 1, 2, ?, ?, ?, ?)`
      ).run(
        MERGED_PR,
        MERGED_AT_ISO,
        CLOSED_AT_ISO,
        CHECKED_AT,
        JSON.stringify(FIXTURE_REVIEWS),
        JSON.stringify(FIXTURE_COMMENTS),
        LAST_COMMIT_ISO,
        JSON.stringify(FIXTURE_LABELS)
      );

      db.prepare(
        `INSERT INTO pr_ask_review (url, slack_url, channel, ts, channel_id, asked_at)
         VALUES (?, 'https://slack.example/archives/C1/p1', '#eng-reviews', '1.2', 'C1', ?)`
      ).run(MERGED_PR, ASKED_AT);
    });
  });

  after(async () => {
    await stopHost(host);
  });

  // ── PRs ─────────────────────────────────────────────────────────────────

  describe("GET /api/v2/prs", () => {
    it("reports the later of the record's checked_at and the fetch ledger's", async () => {
      // The poller moves `pr_checked` on EVERY fetch and rewrites the ~6 KB
      // pr_snapshot record only when something changed, so a quiet PR's
      // "checked N ago" must come from the small table, not the stale record.
      withDb((db) => {
        db.prepare("INSERT INTO pr_checked (url, checked_at) VALUES (?, ?)").run(
          MERGED_PR,
          CHECKED_AT + 600
        );
      });
      try {
        const { items } = await api("/api/v2/prs");
        const pr = items.find((p) => p.url === MERGED_PR);
        assert.equal(pr.checked_at, (CHECKED_AT + 600) * 1000);
      } finally {
        withDb((db) => db.prepare("DELETE FROM pr_checked WHERE url = ?").run(MERGED_PR));
      }
    });

    it("returns the snapshot's facts for a tracked PR", async () => {
      const { items } = await api("/api/v2/prs");
      const pr = items.find((p) => p.url === MERGED_PR);
      assert.ok(pr, "the seeded PR is missing from the list");
      assertNoPresentationKeys(pr);

      assert.equal(pr.task_id, prTask.id);
      assert.equal(pr.task_title, "M0-F15 PR fixture");
      assert.equal(pr.jira_key, prTask.jira_key);
      assert.equal(pr.task_column, "backlog");
      assert.equal(pr.tracked_at, TRACKED_AT * 1000);

      assert.equal(pr.snapshotted, true);
      assert.equal(pr.checked_at, CHECKED_AT * 1000);
      assert.equal(pr.number, 7);
      assert.equal(pr.title, "Fixture PR");
      assert.equal(pr.state, "MERGED");
      assert.equal(pr.is_draft, false);
      assert.equal(pr.author, "the-author");
      assert.equal(pr.review_decision, "APPROVED");
      assert.equal(pr.mergeable, "MERGEABLE");
      assert.equal(pr.merge_state_status, "CLEAN");
      assert.deepEqual(pr.checks, { passed: 3, failed: 1, pending: 2 });
      assert.deepEqual(pr.labels, FIXTURE_LABELS);
    });

    it("converts every GitHub ISO timestamp to epoch milliseconds", async () => {
      const { items } = await api("/api/v2/prs");
      const pr = items.find((p) => p.url === MERGED_PR);
      for (const [field, iso] of [
        ["merged_at", MERGED_AT_ISO],
        ["closed_at", CLOSED_AT_ISO],
        ["last_commit_at", LAST_COMMIT_ISO],
      ]) {
        assert.equal(pr[field], Date.parse(iso), `${field} should be epoch ms`);
        assert.ok(pr[field] > MS_FLOOR, `${field} looks like seconds, not ms`);
      }
      assert.equal(pr.reviews[0].submitted_at, Date.parse(REVIEWED_AT_ISO));
      assert.equal(pr.comments[0].created_at, Date.parse(COMMENTED_AT_ISO));
    });

    it("flattens reviews and comments to their author login", async () => {
      const { items } = await api("/api/v2/prs");
      const pr = items.find((p) => p.url === MERGED_PR);
      assert.deepEqual(
        pr.reviews.map((r) => [r.author, r.state, r.body]),
        [["a-reviewer", "APPROVED", "lgtm"]]
      );
      assert.deepEqual(
        pr.comments.map((c) => [c.author, c.body]),
        [["the-author", "pending work: needs tests"]]
      );
    });

    it("carries the persisted ask-review state as stored", async () => {
      const { items } = await api("/api/v2/prs");
      const pr = items.find((p) => p.url === MERGED_PR);
      assert.deepEqual(pr.ask_review, {
        posted: true,
        slack_url: "https://slack.example/archives/C1/p1",
        channel: "#eng-reviews",
        asked_at: ASKED_AT * 1000,
      });
    });

    it("marks a PR the poller has never fetched as un-snapshotted", async () => {
      const { items } = await api("/api/v2/prs");
      const pr = items.find((p) => p.url === UNPOLLED_PR);
      assert.ok(pr, "the un-snapshotted PR is missing from the list");
      assert.equal(pr.snapshotted, false);
      assert.equal(pr.checked_at, null);
      assert.equal(pr.state, null);
      assert.equal(pr.is_draft, false);
      assert.deepEqual(pr.checks, { passed: 0, failed: 0, pending: 0 });
      assert.deepEqual(pr.labels, []);
      assert.deepEqual(pr.reviews, []);
      assert.deepEqual(pr.comments, []);
      // The task_pr row is still real, so the tracking side is fully populated.
      assert.equal(pr.task_id, prTask.id);
      assert.equal(pr.tracked_at, (TRACKED_AT - 60) * 1000);
    });

    it("orders newest-tracked first, as `task_pr` does", async () => {
      const { items } = await api("/api/v2/prs");
      const urls = items.filter((p) => p.task_id === prTask.id).map((p) => p.url);
      assert.deepEqual(urls, [MERGED_PR, UNPOLLED_PR]);
    });
  });

  describe("POST /api/v2/prs", () => {
    it("refreshes and answers with the same collection", async () => {
      // Both fixtures are unpollable by construction (see the file header), so
      // this exercises the real cron refresh with no GitHub call in it.
      const refreshed = await api("/api/v2/prs", { method: "POST" });
      const listed = await api("/api/v2/prs");
      assert.deepEqual(
        refreshed.items.find((p) => p.url === MERGED_PR),
        listed.items.find((p) => p.url === MERGED_PR)
      );
    });
  });

  describe("GET /api/v2/prs/involving", () => {
    // Live `gh search prs`, so the CONTENTS depend on the machine's gh login and
    // the network — but the route degrades to `{ items: [] }` on any gh failure
    // and never 500s, and a 200 means the payload already passed
    // `involvingPrsSchema` in the route wrapper. So the assertion is the shape,
    // not the rows. The relation-tagging logic is pinned hermetically in
    // test/pr-search.test.mjs. `?force=1` is the Refresh path.
    it("answers with a well-formed collection whether or not gh has results", async () => {
      for (const path of ["/api/v2/prs/involving", "/api/v2/prs/involving?force=1"]) {
        const { items } = await api(path);
        assert.ok(Array.isArray(items), `${path} should return an items array`);
        for (const pr of items) {
          assert.equal(typeof pr.url, "string");
          assert.equal(typeof pr.repo, "string");
          assert.equal(typeof pr.relations.mine, "boolean");
          assert.ok(Array.isArray(pr.teams));
        }
      }
    });
  });

  // ── Jira ────────────────────────────────────────────────────────────────

  describe("jira", () => {
    it("rejects an issue lookup with no key", async () => {
      assertError(await req("/api/v2/jira/issues"), "invalid_request");
    });

    it("surfaces an unconfigured Jira as a 400, not a 500", async () => {
      const res = await req("/api/v2/jira/issues?key=ABC-929");
      assertError(res, "invalid_request");
      assert.match(res.body.error.message, /jira not configured/i);
    });

    it("validates the create body before reaching Jira", async () => {
      const res = await req("/api/v2/jira/issues", {
        method: "POST",
        body: JSON.stringify({ summary: "   " }),
      });
      assertError(res, "invalid_request");
      assert.ok(Array.isArray(res.body.error.details), "zod issues should be attached");
    });

    it("reports an unconfigured Jira when creating too", async () => {
      const res = await req("/api/v2/jira/issues", {
        method: "POST",
        body: JSON.stringify({ summary: "A fixture issue" }),
      });
      assertError(res, "invalid_request");
      assert.match(res.body.error.message, /jira not configured/i);
    });

    it("refuses to sync without full credentials", async () => {
      const res = await req("/api/v2/jira/sync", { method: "POST" });
      assertError(res, "invalid_request");
      assert.match(res.body.error.message, /required/i);
    });

    it("validates connection-test credentials before dialling out", async () => {
      const res = await req("/api/v2/jira/connection-test", {
        method: "POST",
        body: JSON.stringify({ host: "https://example.atlassian.net", email: "a@b.c" }),
      });
      assertError(res, "invalid_request");
    });

    it("previews the Slack-link backfill from the DB alone", async () => {
      withDb((db) =>
        db
          .prepare("UPDATE task SET slack_permalink = ? WHERE id = ?")
          .run("https://slack.example/archives/C9/p99", backfillTask.id)
      );
      // `listTasks()` is memoised for 50ms inside the host process, and the
      // write above bypassed it. Creating a task through the API calls
      // `invalidateTaskCache()` there — a deterministic flush, unlike a sleep.
      await seedTask({ title: "M0-F15 cache flush" });

      const { items } = await api("/api/v2/jira/slack-link-backfill");
      const candidate = items.find((c) => c.task_id === backfillTask.id);
      assert.ok(candidate, "the seeded candidate is missing");
      assert.deepEqual(candidate, {
        task_id: backfillTask.id,
        task_title: "M0-F15 backfill fixture",
        jira_key: backfillTask.jira_key,
        slack_permalink: "https://slack.example/archives/C9/p99",
      });
    });

    it("runs the backfill with nothing to do", async () => {
      // Clear this file's candidate first, so the pass has nothing to do for it
      // and still proves the response shape.
      withDb((db) =>
        db.prepare("UPDATE task SET slack_permalink = NULL WHERE id = ?").run(backfillTask.id)
      );
      await seedTask({ title: "M0-F15 cache flush 2" });

      // Scoped to THIS file's fixture rather than the whole candidate list.
      // `candidates()` is a global read over `listTasks()`, and
      // `test/api-v2/slack.test.mjs` links a board task to a conversation on the
      // shared host — which stamps a permalink on that task for the length of
      // its own test. It is a real candidate this file neither created nor
      // controls, so asserting the list is empty was a race, not a claim.
      //
      // The safety the global assertion was reaching for still holds: the
      // harness host has no Jira credentials, so `appendSlackLinkToIssue`
      // throws "jira not configured" before it opens a socket (`jiraFetch`,
      // lib/jira.ts) and a stray candidate can never reach the network.
      const preview = await api("/api/v2/jira/slack-link-backfill");
      assert.equal(
        preview.items.find((c) => c.task_id === backfillTask.id),
        undefined,
        "the cleared fixture is still a backfill candidate"
      );
      const run = await api("/api/v2/jira/slack-link-backfill", { method: "POST" });
      assert.ok(Array.isArray(run.items), "the run did not answer with an items array");
      assert.equal(
        run.items.find((r) => r.jira_key === backfillTask.jira_key),
        undefined,
        "the cleared fixture was backfilled anyway"
      );
    });
  });

  // ── notifications ───────────────────────────────────────────────────────

  describe("notifications", () => {
    let created;

    it("fires a test notification and answers with the row and the send result", async () => {
      created = await api("/api/v2/notifications/test", { method: "POST" });
      assertNoPresentationKeys(created);
      assert.equal(created.type, "test");
      assert.equal(created.read_at, null);
      assert.equal(created.task_id, null);
      assert.equal(created.orchestrator_project_id, null);
      assert.ok(created.created_at > MS_FLOOR, "created_at must be epoch ms, not seconds");
      // M3-F9 (D7): the endpoint also reports what the push channels DID, because
      // a closed phone cannot be verified any other way. The harness host has no
      // Firebase service account, so the honest answer is "not configured" —
      // never a bare 200 and never a faked success.
      assert.equal(created.fcm.configured, false, "no Firebase project on the harness host");
      assert.match(created.fcm.reason, /service account/i, "it must say WHY nothing was sent");
      assert.deepEqual(created.fcm.results, []);
    });

    it("still writes the hub row when FCM is not configured", async () => {
      // lib/fcm.ts being inert must not cost the host a notification: the hub
      // row and its SSE emit are unconditional, and only DELIVERY is gated.
      const { items } = await api("/api/v2/notifications");
      assert.ok(
        items.some((n) => n.id === created.id),
        "the hub row survives an unconfigured FCM"
      );
    });

    it("lists it, row for row with what the write returned", async () => {
      const v2 = await api("/api/v2/notifications");
      const mine = v2.items.find((n) => n.id === created.id);
      assert.ok(mine, "the test notification is missing from the collection");
      // `fcm` is what the SEND did, not a field of the row — the hub neither
      // stores it nor could answer with it.
      const { fcm, ...writtenRow } = created;
      assert.ok(fcm, "the write reports the send");
      assert.deepEqual(mine, writtenRow, "write then read returns the written row");
      assert.equal(typeof v2.unread, "number");
    });

    it("honours ?limit=", async () => {
      const { items } = await api("/api/v2/notifications?limit=1");
      assert.equal(items.length, 1);
      assertError(await req("/api/v2/notifications?limit=0"), "invalid_request");
    });

    it("marks one read — and the row stays read on the next read", async () => {
      await api("/api/v2/notifications", {
        method: "PATCH",
        body: JSON.stringify({ read_id: created.id }),
      });
      const v2 = await api("/api/v2/notifications?limit=500");
      const mine = v2.items.find((n) => n.id === created.id);
      assert.ok(mine.read_at != null, "the row is still unread after being marked read");
      assert.ok(mine.read_at > MS_FLOOR, "read_at is epoch ms, not seconds");
      // …and the count agrees, read out of the SAME response. It used to be a
      // sample taken before the PATCH minus one — which is only true if no
      // other file touched a hub row in between, and `unread` is the whole
      // host's count on a host every file shares.
      assert.equal(
        v2.unread,
        v2.items.filter((n) => n.read_at == null).length,
        "…and it left the unread count"
      );
    });

    it("resurfaces one as unread again", async () => {
      await api("/api/v2/notifications", {
        method: "PATCH",
        body: JSON.stringify({ unread_id: created.id }),
      });
      const { items } = await api("/api/v2/notifications");
      assert.equal(items.find((n) => n.id === created.id).read_at, null);
    });

    it("marks a task's notifications read", async () => {
      const res = await api("/api/v2/notifications", {
        method: "PATCH",
        body: JSON.stringify({ read_task_id: prTask.id }),
      });
      assert.equal(typeof res.unread, "number");
    });

    it("marks everything read", async () => {
      await api("/api/v2/notifications", {
        method: "PATCH",
        body: JSON.stringify({ read_all: true }),
      });
      const { items } = await api("/api/v2/notifications");
      assert.equal(items.find((n) => n.id === created.id).read_at !== null, true);
    });

    it("requires exactly one intent", async () => {
      assertError(
        await req("/api/v2/notifications", { method: "PATCH", body: "{}" }),
        "invalid_request"
      );
      assertError(
        await req("/api/v2/notifications", {
          method: "PATCH",
          body: JSON.stringify({ read_all: true, read_id: created.id }),
        }),
        "invalid_request"
      );
    });
  });

  // ── nag ─────────────────────────────────────────────────────────────────

  describe("GET /api/v2/nag", () => {
    it("answers with the desired loop state", async () => {
      const nag = await api("/api/v2/nag");
      assert.deepEqual(Object.keys(nag).sort(), ["background_only", "playing", "sound"]);
      assert.equal(typeof nag.playing, "boolean");
      assert.equal(typeof nag.background_only, "boolean");
      assert.ok(nag.sound.length > 0);

      // The desired state is the host's own settings, not a second opinion.
      const settings = await api("/api/v2/settings");
      assert.equal(nag.sound, settings.notifications.nag_sound);
      assert.equal(nag.background_only, settings.notifications.nag_background_only);
    });
  });

  // ── FCM (M3-F9, D7) ─────────────────────────────────────────────────────

  describe("fcm devices", () => {
    const TOKEN = "sb-m3f9-token-abcdef123456";

    it("registers a device, lists it, and never returns the token itself", async () => {
      const registered = await api("/api/v2/notifications/devices", {
        method: "POST",
        body: JSON.stringify({ token: TOKEN, platform: "ios", label: "Harness iPhone" }),
      });
      assertNoPresentationKeys(registered);
      assert.equal(registered.platform, "ios");
      assert.equal(registered.label, "Harness iPhone");
      assert.equal(registered.token_tail, TOKEN.slice(-12));
      assert.ok(registered.created_at > MS_FLOOR, "created_at must be epoch ms, not seconds");

      const { items } = await api("/api/v2/notifications/devices");
      const mine = items.find((d) => d.id === registered.id);
      assert.ok(mine, "the registered device is missing from the list");
      assert.deepEqual(mine, registered, "write then read returns the written row");
      // A registration token is a capability to push to that device, exactly as
      // a Web Push endpoint is — the same rule, asserted the same way.
      for (const [key, value] of Object.entries(mine)) {
        assert.ok(
          !/^token$/.test(key) && String(value) !== TOKEN,
          `${key} leaks the whole registration token`
        );
      }
    });

    it("upserts on the token rather than accumulating a duplicate row", async () => {
      const before = (await api("/api/v2/notifications/devices")).items;
      const again = await api("/api/v2/notifications/devices", {
        method: "POST",
        body: JSON.stringify({ token: TOKEN, platform: "android", label: "Renamed" }),
      });
      const after = (await api("/api/v2/notifications/devices")).items;
      assert.equal(after.length, before.length, "the same token must not add a row");
      assert.equal(again.platform, "android", "re-registering updates the row");
      assert.equal(after.find((d) => d.id === again.id).label, "Renamed");
    });

    it("rejects a registration with no token", async () => {
      assertError(
        await req("/api/v2/notifications/devices", {
          method: "POST",
          body: JSON.stringify({ platform: "ios" }),
        }),
        "invalid_request"
      );
    });

    it("takes exactly one of id and token on DELETE", async () => {
      for (const body of [{}, { id: 1, token: TOKEN }]) {
        assertError(
          await req("/api/v2/notifications/devices", {
            method: "DELETE",
            body: JSON.stringify(body),
          }),
          "invalid_request"
        );
      }
    });

    it("forgets a device by its own token, and 404s an unknown row id", async () => {
      assertError(
        await req("/api/v2/notifications/devices", {
          method: "DELETE",
          body: JSON.stringify({ id: 99999999 }),
        }),
        "not_found"
      );
      assert.deepEqual(
        await api("/api/v2/notifications/devices", {
          method: "DELETE",
          body: JSON.stringify({ token: TOKEN }),
        }),
        { deleted: true }
      );
      const { items } = await api("/api/v2/notifications/devices");
      assert.equal(items.some((d) => d.token_tail === TOKEN.slice(-12)), false);
      // Unregistering yourself is idempotent: a token that is not registered is
      // already in the state the caller asked for.
      assert.deepEqual(
        await api("/api/v2/notifications/devices", {
          method: "DELETE",
          body: JSON.stringify({ token: TOKEN }),
        }),
        { deleted: true }
      );
    });

    it("sends nothing at all, and writes no hub row, for a muted category", async () => {
      // `ci_failed` is muted in DEFAULT_SETTINGS, so this asserts the real gate
      // on an untouched host — no settings write, and therefore no window in
      // which a parallel test file's settings PATCH could unmute it.
      const res = await req("/api/v2/notifications/test", {
        method: "POST",
        body: JSON.stringify({ type: "ci_failed" }),
      });
      assertError(res, "conflict");
      assert.match(res.body.error.message, /muted/, "it must say the category is muted");

      // Nothing in the suite creates a ci_failed row, and this feed is
      // newest-first — so had the gate let one through, it would be at the top.
      const { items } = await api("/api/v2/notifications");
      assert.equal(
        items.some((n) => n.type === "ci_failed"),
        false,
        "a muted category is silenced everywhere, not just on the phone — no hub " +
          "row, and therefore nothing for either push channel to deliver"
      );
    });

    it("fires an ENABLED category through the same endpoint — the gate, not the type", async () => {
      // The mirror of the check above: without this, "no row" could just mean
      // the endpoint refuses every type but `test`.
      const row = await api("/api/v2/notifications/test", {
        method: "POST",
        body: JSON.stringify({ type: "pr_merged" }),
      });
      assert.equal(row.type, "pr_merged", "pr_merged is enabled by default and must land");
      assert.equal(row.fcm.configured, false, "and still reports the send honestly");
      const { items } = await api("/api/v2/notifications");
      assert.ok(items.some((n) => n.id === row.id));

      // Put the shared hub back where it was. `test/pages/layout.test.mjs`
      // asserts the rendered unread badge against the served count, so a row
      // left unread here widens the window in which that comparison races.
      await api("/api/v2/notifications", {
        method: "PATCH",
        body: JSON.stringify({ read_id: row.id }),
      });
    });

    it("carries the epic's project id into the row the delivery path is handed", async () => {
      // The REGRESSION this pins is in the caller, not the builder: the payload
      // builder passed `orchestratorProjectId` through fine, but nothing ever
      // handed it one. `orchestrator_project_id` is computed on read, not a
      // column, so the raw `SELECT *` createNotification used to return carried
      // null on BOTH delivery paths — and M3-F10's deep link would have opened
      // the task page for every project epic, silently.
      //
      // This asserts the exact object the delivery path gets: the route builds
      // its answer and calls `deliverPush` on ONE `created` row, so the id
      // surviving into the response is the id `pushPayload` was handed.
      const epic = await seedTask({ title: "M3-F9 project epic fixture" });
      withDb((db) =>
        db
          .prepare("UPDATE task SET orchestrator = ? WHERE id = ?")
          .run(JSON.stringify({ kind: "project" }), epic.id)
      );

      const fired = await api("/api/v2/notifications/test", {
        method: "POST",
        body: JSON.stringify({ taskId: epic.id }),
      });
      assert.equal(fired.task_id, epic.id);
      assert.equal(
        fired.orchestrator_project_id,
        epic.id,
        "a project epic's notification must route to /orchestrator, not the task page"
      );

      // The other half of the same map: an ORDINARY task stays null, so the
      // check above cannot pass by stamping every notification with its task id.
      const plain = await seedTask({ title: "M3-F9 ordinary task fixture" });
      const plainFired = await api("/api/v2/notifications/test", {
        method: "POST",
        body: JSON.stringify({ taskId: plain.id }),
      });
      assert.equal(plainFired.task_id, plain.id);
      assert.equal(plainFired.orchestrator_project_id, null);

      // Leave the shared hub as we found it — test/pages/layout.test.mjs
      // compares the rendered unread badge against the served count.
      for (const row of [fired, plainFired]) {
        await api("/api/v2/notifications", {
          method: "PATCH",
          body: JSON.stringify({ read_id: row.id }),
        });
      }
    });

    it("404s a taskId that is not a task", async () => {
      assertError(
        await req("/api/v2/notifications/test", {
          method: "POST",
          body: JSON.stringify({ taskId: 99999999 }),
        }),
        "not_found"
      );
    });

    it("rejects a type that is not a notification category", async () => {
      assertError(
        await req("/api/v2/notifications/test", {
          method: "POST",
          body: JSON.stringify({ type: "not-a-category" }),
        }),
        "invalid_request"
      );
    });
  });
});
