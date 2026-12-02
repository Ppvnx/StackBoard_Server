/**
 * /api/v2/slack — the Activity feed, the send queue, the sent log, the
 * workspace users and the connection state (M0-F14, D11).
 *
 * DETERMINISM: no test here reaches Slack. The isolated host boots with a
 * default settings.json, so `settings.slack.user_token` is empty — and every
 * `lib/slack` call short-circuits on that BEFORE it would `fetch`
 * (`postMessage` returns `{ok:false}`, `listGroupTeammates` throws
 * `SlackApiError("not_configured")`, `fetchActivity` throws, `slackTeamId` and
 * `slackUserId` return null). So the unhappy Slack paths are exercised for real
 * rather than mocked, and the happy paths are exercised against rows seeded
 * straight into the isolated DB — the same rows /slack renders.
 *
 * Fixture rows are written with better-sqlite3 rather than through a route
 * because the only way to create a slack_activity row in production is to pull
 * one from Slack, which is exactly what a test must not do (test/helpers/seed
 * writes the run fixture directly for the same reason).
 */
import assert from "node:assert/strict";
import { after, before, describe, it } from "node:test";
import Database from "better-sqlite3";
import { BASE_URL, DB_PATH, startHost, stopHost } from "../helpers/host.mjs";
import { seedTask } from "../helpers/seed.mjs";

/** A v2 request. Returns status and parsed body without throwing on non-2xx —
 *  the error shape is as much a part of the contract as the success shape. */
async function v2(pathname, init = {}) {
  const res = await fetch(`${BASE_URL}${pathname}`, {
    ...init,
    headers: { "content-type": "application/json", ...init.headers },
  });
  const text = await res.text();
  let body;
  try {
    body = text ? JSON.parse(text) : null;
  } catch {
    body = text;
  }
  return { status: res.status, body };
}

/**
 * Subscribe to the process-wide event bus (through the React UI's SSE hub),
 * run `trigger`, and resolve with the first `type` frame `match` accepts.
 * Bounded by a timeout, so a write that emits nothing FAILS this test instead
 * of hanging the suite. No sleep: the hub's `ping` frame is the signal that the
 * subscription is attached, so a write made after it cannot be missed.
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
    let triggered;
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
        if (kind === "ping" && !fired) {
          fired = true;
          triggered = await trigger();
          continue;
        }
        if (kind !== type || !data) continue;
        const payload = JSON.parse(data);
        if (match(payload)) return { payload, triggered };
      }
    }
  } finally {
    clearTimeout(timer);
    abort.abort();
  }
}

// ── fixtures ──────────────────────────────────────────────────────────────

/** Epoch SECONDS, which is what both slack tables store. Fixed, not `now`, so
 *  the ordering these tests assert is the same on every run. */
const T0 = 1781800000;

const MESSAGES = [
  {
    author: "U_ADA",
    authorName: "Ada",
    authorAvatar: "https://slack.example/ada.png",
    text: "can someone look at <@U_BOB|Bob>'s deploy?",
    ts: "1781800000.000100",
  },
  {
    author: "U_BOT",
    authorName: "CI",
    authorAvatar: null,
    text: "build failed",
    ts: "1781800001.000200",
    attachments: [{ color: "#e01e5a", text: "*staging* — 3 checks red" }],
  },
];

/**
 * Five conversations. THREE of them deliberately share one `created_at`: that
 * is the case a `created_at`-only cursor gets wrong, repeating one row and
 * dropping another at the page boundary, and it is what the pagination test
 * below exists to pin.
 */
const CONVERSATIONS = [
  { key: "c1", kind: "mention", created_at: T0, text: "oldest of the tie" },
  { key: "c2", kind: "participating", created_at: T0, text: "middle of the tie" },
  { key: "c3", kind: "dm", created_at: T0, text: "newest of the tie" },
  { key: "c4", kind: "mention", created_at: T0 + 60, text: "second newest" },
  { key: "c5", kind: "mention", created_at: T0 + 120, text: "newest overall" },
];

const open = () => new Database(DB_PATH);

function seedConversations() {
  const db = open();
  try {
    const insert = db.prepare(
      `INSERT INTO slack_activity
         (dedup_key, kind, channel, channel_name, author, author_name, text,
          permalink, ts, thread_ts, created_at, fetched_at, read_at, resolved_at,
          suggestion, jira_key, messages)
       VALUES (?, ?, 'C_TEST', 'sb-f14', 'U_ADA', 'Ada', ?, ?, ?, ?, ?, ?, NULL,
               NULL, ?, NULL, ?)`
    );
    return CONVERSATIONS.map((c) => {
      const ts = `${c.created_at}.000100`;
      const id = Number(
        insert.run(
          `C_TEST:${c.key}:${ts}`,
          c.kind,
          c.text,
          `https://slack.example/archives/C_TEST/p${c.created_at}000100`,
          ts,
          c.kind === "dm" ? null : ts,
          c.created_at,
          c.created_at,
          JSON.stringify({ reply: `drafted answer for ${c.key}` }),
          JSON.stringify(MESSAGES)
        ).lastInsertRowid
      );
      return { ...c, id, ts };
    });
  } finally {
    db.close();
  }
}

/** Linked conversations for the `?linked=1` paging case. Four share ONE
 *  `created_at` and a fifth is a second older — the shape a Slack discovery
 *  batch actually writes, since `slack_activity.created_at` defaults to
 *  `unixepoch()`. `jira_key` is a key no task owns, so these rows are visible
 *  to the linked filter without disturbing any task's Slack links. */
function seedLinked(key) {
  const db = open();
  try {
    const insert = db.prepare(
      `INSERT INTO slack_activity
         (dedup_key, kind, channel, channel_name, author, author_name, text,
          permalink, ts, thread_ts, created_at, fetched_at, read_at, resolved_at,
          suggestion, jira_key, messages)
       VALUES (?, 'mention', 'C_TEST', 'sb-f14', 'U_ADA', 'Ada', ?, NULL, ?, NULL,
               ?, ?, NULL, NULL, NULL, ?, '[]')`
    );
    return [T0 + 300, T0 + 300, T0 + 300, T0 + 300, T0 + 299].map((created_at, i) => {
      const ts = `${created_at}.0001${i}0`;
      return Number(
        insert.run(`C_TEST:${key}:${i}:${ts}`, `linked ${i}`, ts, created_at, created_at, key)
          .lastInsertRowid
      );
    });
  } finally {
    db.close();
  }
}

function dropRows(ids) {
  const db = open();
  try {
    db.prepare(`DELETE FROM slack_activity WHERE id IN (${ids.map(() => "?").join(",")})`).run(
      ...ids
    );
  } finally {
    db.close();
  }
}

/** A queued send. `fire_at` is an hour out so the per-minute queue sweep cannot
 *  reach it mid-test and change the row out from under an assertion. */
function seedQueued(text) {
  const db = open();
  try {
    return Number(
      db
        .prepare(
          `INSERT INTO slack_sent
             (task_id, task_key, channel, channel_name, text, thread_ts, status, fire_at, created_at)
           VALUES (NULL, NULL, 'C_TEST', 'sb-f14', ?, NULL, 'pending', ?, ?)`
        )
        .run(text, Math.floor(Date.now() / 1000) + 3600, T0).lastInsertRowid
    );
  } finally {
    db.close();
  }
}

const sentRow = (id) => {
  const db = open();
  try {
    return db.prepare(`SELECT * FROM slack_sent WHERE id = ?`).get(id) ?? null;
  } finally {
    db.close();
  }
};

const activityRow = (id) => {
  const db = open();
  try {
    return db.prepare(`SELECT * FROM slack_activity WHERE id = ?`).get(id) ?? null;
  } finally {
    db.close();
  }
};

describe("api/v2 slack resources", () => {
  let host;
  /** The seeded feed, oldest-first as declared above. */
  let convos;
  /** The conversation the mutation cases act on (`c5`, newest). */
  let subject;

  before(async () => {
    host = await startHost();
    // lib/db.ts opens the SQLite file and runs its migrations LAZILY, on the
    // first getDb() — and the harness's readiness probe (`/api/version`) never
    // touches the DB. So ask the host for the feed once before seeding: that
    // request is what creates the tables this file then writes into. A sleep
    // would be the wrong fix; this is the actual precondition.
    assert.equal((await v2("/api/v2/slack/conversations?limit=1")).status, 200);
    convos = seedConversations();
    subject = convos[4];
  });

  after(async () => {
    await stopHost(host);
  });

  // ── the feed ────────────────────────────────────────────────────────────

  describe("GET /api/v2/slack/conversations", () => {
    it("returns the feed newest first, with its transcript", async () => {
      const { status, body } = await v2("/api/v2/slack/conversations");
      assert.equal(status, 200);
      assert.ok(Array.isArray(body.items));

      const item = body.items.find((i) => i.id === subject.id);
      assert.ok(item, "the newest seeded conversation is on the first page");
      assert.equal(item.kind, "mention");
      assert.equal(item.channel, "C_TEST");
      assert.equal(item.channel_name, "sb-f14");
      assert.equal(item.text, subject.text);
      assert.equal(item.ts, subject.ts);
      assert.equal(item.thread_ts, subject.ts);
      assert.equal(item.task_key, null);
      assert.equal(item.task_id, null);
      assert.equal(item.suggestion, `drafted answer for ${subject.key}`);

      // The stored transcript, snake_cased at the boundary — camelCase in the
      // JSON column, snake_case on the wire like every other v2 field.
      assert.deepEqual(item.messages, [
        {
          author: "U_ADA",
          author_name: "Ada",
          author_avatar: "https://slack.example/ada.png",
          text: MESSAGES[0].text,
          ts: MESSAGES[0].ts,
          attachments: [],
        },
        {
          author: "U_BOT",
          author_name: "CI",
          author_avatar: null,
          text: "build failed",
          ts: MESSAGES[1].ts,
          attachments: [{ color: "#e01e5a", text: "*staging* — 3 checks red" }],
        },
      ]);
    });

    it("serves a watched-channel conversation under kind 'channel'", async () => {
      // settings.slack.activity.channels tracks every thread in a watched
      // channel, named or not, and `upsertThread` writes kind 'channel' for it.
      // The response schema validates on the way OUT (lib/api_v2), so a kind
      // the enum has not been taught 500s the whole feed rather than dropping
      // one row — which is the failure this pins.
      const db = open();
      let id;
      try {
        id = Number(
          db
            .prepare(
              `INSERT INTO slack_activity
                 (dedup_key, kind, channel, channel_name, author, author_name, text,
                  permalink, ts, thread_ts, created_at, fetched_at, messages)
               VALUES (?, 'channel', 'C_WATCH', 'infra-integrations-pr-reviews',
                       'U_ADA', 'Ada', 'can someone review this?', NULL, ?, ?, ?, ?, '[]')`
            )
            .run(`C_WATCH:${T0 + 200}.000100`, `${T0 + 200}.000100`, `${T0 + 200}.000100`,
                 T0 + 200, T0 + 200).lastInsertRowid
        );
      } finally {
        db.close();
      }
      try {
        const { status, body } = await v2("/api/v2/slack/conversations");
        assert.equal(status, 200);
        const item = body.items.find((i) => i.id === id);
        assert.ok(item, "the watched-channel conversation is on the feed");
        assert.equal(item.kind, "channel");
        assert.equal(item.channel_name, "infra-integrations-pr-reviews");
      } finally {
        dropRows([id]);
      }
    });

    it("reports timestamps as epoch milliseconds, not the stored seconds", async () => {
      const { body } = await v2("/api/v2/slack/conversations");
      const item = body.items.find((i) => i.id === subject.id);
      assert.equal(item.created_at, subject.created_at * 1000);
      assert.equal(item.fetched_at, subject.created_at * 1000);
      assert.equal(item.read_at, null);
      assert.equal(item.resolved_at, null);
    });

    it("carries the same content the stored rows hold", async () => {
      // Compare against the `slack_activity` rows themselves — what /slack has
      // always rendered — rather than against the fixture only. (Until M1-F22
      // this read the legacy /api/slack/activity route, which handed the React
      // page those same raw lib/ rows.)
      const db = new Database(DB_PATH, { readonly: true });
      let rows;
      try {
        // The same read `listActivity()` performs, which is what /slack renders.
        rows = db
          .prepare("SELECT * FROM slack_activity ORDER BY created_at DESC, id DESC LIMIT 500")
          .all();
      } finally {
        db.close();
      }
      const { body } = await v2("/api/v2/slack/conversations?limit=500");
      const byId = new Map(body.items.map((i) => [i.id, i]));

      let compared = 0;
      for (const row of rows) {
        const item = byId.get(row.id);
        if (!item) continue;
        compared++;
        assert.equal(item.kind, row.kind);
        assert.equal(item.channel, row.channel);
        assert.equal(item.channel_name, row.channel_name);
        assert.equal(item.text, row.text);
        assert.equal(item.permalink, row.permalink);
        assert.equal(item.ts, row.ts);
        assert.equal(item.thread_ts, row.thread_ts);
        assert.equal(item.task_key, row.jira_key);
        assert.equal(item.created_at, row.created_at * 1000);
        assert.equal(item.read_at, row.read_at === null ? null : row.read_at * 1000);
        assert.equal(
          item.messages.length,
          JSON.parse(row.messages ?? "[]").length,
          "the whole stored transcript ships, not a preview of it"
        );
      }
      assert.ok(compared >= CONVERSATIONS.length, `compared ${compared} rows`);
    });

    it("pages without overlap or gaps, including across a shared timestamp", async () => {
      const all = (await v2("/api/v2/slack/conversations?limit=500")).body.items.map((i) => i.id);
      assert.ok(all.length >= CONVERSATIONS.length);

      const walked = [];
      let cursor;
      for (let guard = 0; guard < 50; guard++) {
        const qs = cursor ? `?limit=2&cursor=${encodeURIComponent(cursor)}` : "?limit=2";
        const { status, body } = await v2(`/api/v2/slack/conversations${qs}`);
        assert.equal(status, 200);
        assert.ok(body.items.length <= 2, "a page never exceeds its limit");
        walked.push(...body.items.map((i) => i.id));
        cursor = body.next_cursor;
        if (cursor === null) break;
      }
      assert.equal(cursor, null, "the walk terminated on a null cursor");
      assert.equal(new Set(walked).size, walked.length, "no id appeared on two pages");
      // Over the rows `all` captured, not over whatever the feed holds by now: the
      // suite shares one host, so another file can insert an activity row between
      // the unpaged read and this walk, and a newer row sorts to the HEAD of the
      // walk. Filtering to the captured set still fails on a row the paging DROPS
      // (it would be missing here) or reorders, which is what this asserts.
      const captured = new Set(all);
      assert.deepEqual(
        walked.filter((id) => captured.has(id)),
        all,
        "the paged walk reproduces the unpaged feed exactly"
      );

      // The three rows sharing one created_at are the reason the cursor is
      // composite; a created_at-only cursor loses one of them here.
      const tied = convos.filter((c) => c.created_at === T0).map((c) => c.id);
      for (const id of tied) assert.ok(walked.includes(id), `row ${id} survived the tie`);
    });

    it("pages ?linked=1 without overlap or gaps across a shared timestamp", async () => {
      // The linked page is cut in memory on the same (created_at, id) cursor,
      // so listLinkedActivity() has to ORDER BY both. With `created_at DESC`
      // alone SQLite hands back the tied rows in insertion order, the filter
      // walks them the other way, and a page boundary inside the tie repeats
      // one row while dropping the rest.
      const ids = seedLinked("SB-LINKPAGE");
      try {
        const all = (await v2("/api/v2/slack/conversations?linked=1&limit=500")).body.items.map(
          (i) => i.id
        );
        for (const id of ids) assert.ok(all.includes(id), `seeded row ${id} is in the linked set`);

        const walked = [];
        let cursor;
        for (let guard = 0; guard < 50; guard++) {
          const qs = cursor
            ? `?linked=1&limit=2&cursor=${encodeURIComponent(cursor)}`
            : "?linked=1&limit=2";
          const { status, body } = await v2(`/api/v2/slack/conversations${qs}`);
          assert.equal(status, 200);
          assert.ok(body.items.length <= 2, "a page never exceeds its limit");
          walked.push(...body.items.map((i) => i.id));
          cursor = body.next_cursor;
          if (cursor === null) break;
        }
        assert.equal(cursor, null, "the walk terminated on a null cursor");
        assert.equal(new Set(walked).size, walked.length, "no id appeared on two pages");
        assert.deepEqual(walked, all, "the paged walk reproduces the unpaged linked set exactly");
      } finally {
        dropRows(ids);
      }
    });

    it("rejects a malformed cursor and an out-of-range limit", async () => {
      const bad = await v2("/api/v2/slack/conversations?cursor=nonsense");
      assert.equal(bad.status, 400);
      assert.equal(bad.body.error.code, "invalid_request");

      const huge = await v2("/api/v2/slack/conversations?limit=99999");
      assert.equal(huge.status, 400);
      assert.equal(huge.body.error.code, "invalid_request");
    });
  });

  describe("GET /api/v2/slack/conversations/{id}", () => {
    it("returns one conversation", async () => {
      const { status, body } = await v2(`/api/v2/slack/conversations/${subject.id}`);
      assert.equal(status, 200);
      assert.equal(body.id, subject.id);
      assert.equal(body.text, subject.text);
    });

    it("404s an id that does not exist and 400s one that is not a number", async () => {
      const missing = await v2("/api/v2/slack/conversations/99999999");
      assert.equal(missing.status, 404);
      assert.equal(missing.body.error.code, "not_found");

      const junk = await v2("/api/v2/slack/conversations/not-a-number");
      assert.equal(junk.status, 400);
      assert.equal(junk.body.error.code, "invalid_request");
    });
  });

  // ── conversation edits ──────────────────────────────────────────────────

  describe("PATCH /api/v2/slack/conversations/{id}", () => {
    it("marks read and unread", async () => {
      const read = await v2(`/api/v2/slack/conversations/${subject.id}`, {
        method: "PATCH",
        body: JSON.stringify({ read: true }),
      });
      assert.equal(read.status, 200);
      assert.ok(read.body.read_at > 0, "read_at is stamped");
      assert.equal(read.body.read_at, activityRow(subject.id).read_at * 1000);

      const unread = await v2(`/api/v2/slack/conversations/${subject.id}`, {
        method: "PATCH",
        body: JSON.stringify({ read: false }),
      });
      assert.equal(unread.body.read_at, null);
      assert.equal(activityRow(subject.id).read_at, null);
    });

    it("marks resolved and unresolved", async () => {
      const done = await v2(`/api/v2/slack/conversations/${subject.id}`, {
        method: "PATCH",
        body: JSON.stringify({ resolved: true }),
      });
      assert.equal(done.status, 200);
      assert.ok(done.body.resolved_at > 0);

      const undone = await v2(`/api/v2/slack/conversations/${subject.id}`, {
        method: "PATCH",
        body: JSON.stringify({ resolved: false }),
      });
      assert.equal(undone.body.resolved_at, null);
    });

    it("is partial — an unsent field is left alone", async () => {
      await v2(`/api/v2/slack/conversations/${subject.id}`, {
        method: "PATCH",
        body: JSON.stringify({ read: true }),
      });
      const { body } = await v2(`/api/v2/slack/conversations/${subject.id}`, {
        method: "PATCH",
        body: JSON.stringify({ resolved: true }),
      });
      assert.ok(body.read_at > 0, "marking resolved did not clear read_at");
      assert.ok(body.resolved_at > 0);

      // Leave the row as the other cases expect to find it.
      await v2(`/api/v2/slack/conversations/${subject.id}`, {
        method: "PATCH",
        body: JSON.stringify({ read: false, resolved: false }),
      });
    });

    it("links a board task and unlinks with null", async () => {
      // A locally-minted SB- key: those never round-trip to Jira, so the link
      // and unlink stay entirely local — no network from this test.
      const task = await seedTask({ title: "F14 link target" });
      assert.ok(task.jira_key.startsWith("SB-"), `expected a local key, got ${task.jira_key}`);

      const linked = await v2(`/api/v2/slack/conversations/${subject.id}`, {
        method: "PATCH",
        body: JSON.stringify({ task_id: task.id }),
      });
      assert.equal(linked.status, 200);
      assert.equal(linked.body.task_key, task.jira_key);
      assert.equal(linked.body.task_id, task.id);
      assert.equal(activityRow(subject.id).jira_key, task.jira_key);

      const unlinked = await v2(`/api/v2/slack/conversations/${subject.id}`, {
        method: "PATCH",
        body: JSON.stringify({ task_id: null }),
      });
      assert.equal(unlinked.body.task_key, null);
      assert.equal(unlinked.body.task_id, null);
      assert.equal(activityRow(subject.id).jira_key, null);

      // Take the fixture away with us. Linking wrote this conversation's
      // permalink onto the task (`backfillTaskSlackPermalink`) and unlinking
      // does not clear it, so the row is left as a task with BOTH a jira_key
      // and a slack_permalink — which is exactly the shape
      // `GET /api/v2/jira/slack-link-backfill` reports as a candidate. The
      // suite shares one host, so integrations.test.mjs's "nothing to do" case
      // then sees a candidate it never seeded and a POST there would dial out.
      await v2(`/api/v2/tasks/${task.id}`, { method: "DELETE" });
    });

    it("404s a task that does not exist, and rejects a malformed body", async () => {
      const missing = await v2(`/api/v2/slack/conversations/${subject.id}`, {
        method: "PATCH",
        body: JSON.stringify({ task_id: 99999999 }),
      });
      assert.equal(missing.status, 404);

      const bad = await v2(`/api/v2/slack/conversations/${subject.id}`, {
        method: "PATCH",
        body: JSON.stringify({ read: "yes" }),
      });
      assert.equal(bad.status, 400);
      assert.equal(bad.body.error.code, "invalid_request");
      assert.ok(Array.isArray(bad.body.error.details));
    });
  });

  describe("POST /api/v2/slack/conversations/read-all", () => {
    it("marks every unread conversation read and says how many", async () => {
      const before = (await v2("/api/v2/slack/conversations?limit=500")).body.items.filter(
        (i) => i.read_at === null
      );
      assert.ok(before.length > 0, "there are unread rows to clear");

      const { status, body } = await v2("/api/v2/slack/conversations/read-all", {
        method: "POST",
      });
      assert.equal(status, 200);

      // Over the rows this test SAW unread, not over a count the whole host has
      // to hold still for: the suite shares one host, so another file can add an
      // unread row between the count above and the POST, and read-all then
      // legitimately marks one more than we counted. Asserting each row we saw is
      // now read still catches a read-all that skips rows or under-reports.
      assert.ok(
        body.marked_read >= before.length,
        `marked_read ${body.marked_read} is fewer than the ${before.length} rows seen unread`
      );
      const stillUnread = new Set(
        (await v2("/api/v2/slack/conversations?limit=500")).body.items
          .filter((i) => i.read_at === null)
          .map((i) => i.id)
      );
      for (const row of before) {
        assert.ok(!stillUnread.has(row.id), `conversation ${row.id} was left unread`);
      }
    });
  });

  // ── replies and the send queue ──────────────────────────────────────────

  describe("POST /api/v2/slack/conversations/{id}/replies", () => {
    it("parks a queued reply in the send queue and emits slack.queue_changed", async () => {
      const { payload, triggered } = await eventFrom(
        "slack.queue_changed",
        (p) => typeof p.pending === "number",
        () =>
          v2(`/api/v2/slack/conversations/${subject.id}/replies`, {
            method: "POST",
            body: JSON.stringify({ text: "queued from v2", queued: true }),
          })
      );
      assert.equal(triggered.status, 200);
      assert.equal(triggered.body.queued, true);
      assert.equal(triggered.body.message, null);
      assert.ok(payload.pending >= 1, "the event carries the live pending count");

      const queued = triggered.body.queued_send;
      assert.ok(queued, "the created queue row comes back");
      assert.equal(queued.status, "pending");
      assert.equal(queued.channel, "C_TEST");
      assert.equal(queued.text, "queued from v2");
      // The reply targets the conversation's OWN thread, never a caller-named one.
      assert.equal(queued.thread_ts, subject.ts);
      const row = sentRow(queued.id);
      assert.equal(row.status, "pending");
      // Under the default `hold` policy there is no deadline at all; a host left
      // on a timeout policy carries one, in epoch ms.
      assert.equal(queued.fire_at, row.fire_at === null ? null : row.fire_at * 1000);

      const { body: queue } = await v2("/api/v2/slack/queue");
      assert.ok(queue.items.some((i) => i.id === queued.id), "it shows in the queue");

      // Leave the queue as the other cases found it.
      await v2(`/api/v2/slack/queue/${queued.id}/cancel`, { method: "POST" });
    });

    it("reports a Slack refusal as a conflict rather than posting blind", async () => {
      // No token is configured on the isolated host, so postMessage refuses
      // before it would reach the network — the immediate path's failure mode.
      const { status, body } = await v2(
        `/api/v2/slack/conversations/${subject.id}/replies`,
        { method: "POST", body: JSON.stringify({ text: "posted now" }) }
      );
      assert.equal(status, 409);
      assert.equal(body.error.code, "conflict");
      assert.match(body.error.message, /user_token not configured/);
    });

    it("rejects an empty reply and 404s an unknown conversation", async () => {
      const empty = await v2(`/api/v2/slack/conversations/${subject.id}/replies`, {
        method: "POST",
        body: JSON.stringify({ text: "   " }),
      });
      assert.equal(empty.status, 400);
      assert.equal(empty.body.error.code, "invalid_request");

      const missing = await v2("/api/v2/slack/conversations/99999999/replies", {
        method: "POST",
        body: JSON.stringify({ text: "hello" }),
      });
      assert.equal(missing.status, 404);
    });
  });

  describe("GET /api/v2/slack/queue", () => {
    it("returns pending rows only, soonest to fire first", async () => {
      const later = seedQueued("fires later");
      const db = open();
      try {
        // Pull one row's fire_at back so the ordering has something to sort.
        db.prepare(`UPDATE slack_sent SET fire_at = fire_at - 600 WHERE id = ?`).run(later);
      } finally {
        db.close();
      }
      const sooner = seedQueued("fires sooner");
      const db2 = open();
      try {
        db2.prepare(`UPDATE slack_sent SET fire_at = fire_at - 1200 WHERE id = ?`).run(sooner);
      } finally {
        db2.close();
      }

      const { status, body } = await v2("/api/v2/slack/queue");
      assert.equal(status, 200);
      assert.ok(body.items.every((i) => i.status === "pending"), "only pending rows");

      const fireAts = body.items.map((i) => i.fire_at);
      assert.deepEqual(fireAts, [...fireAts].sort((a, b) => a - b), "soonest first");

      const idx = (id) => body.items.findIndex((i) => i.id === id);
      assert.ok(idx(sooner) >= 0 && idx(later) >= 0);
      assert.ok(idx(sooner) < idx(later), "the sooner row is ahead of the later one");

      for (const id of [sooner, later]) {
        await v2(`/api/v2/slack/queue/${id}/cancel`, { method: "POST" });
      }
    });
  });

  describe("POST /api/v2/slack/queue/{id}/cancel", () => {
    it("cancels the row the web UI shows, and emits slack.queue_changed", async () => {
      const id = seedQueued("cancel me");
      const { triggered } = await eventFrom(
        "slack.queue_changed",
        (p) => typeof p.pending === "number",
        () => v2(`/api/v2/slack/queue/${id}/cancel`, { method: "POST" })
      );
      assert.equal(triggered.status, 200);
      assert.equal(triggered.body.status, "cancelled");
      // The same row, in the same table, that /slack's Send view reads.
      assert.equal(sentRow(id).status, "cancelled");

      const { body: queue } = await v2("/api/v2/slack/queue");
      assert.ok(!queue.items.some((i) => i.id === id), "it left the queue");
    });

    it("409s a row that is no longer pending, 404s one that never existed", async () => {
      const id = seedQueued("cancel twice");
      assert.equal((await v2(`/api/v2/slack/queue/${id}/cancel`, { method: "POST" })).status, 200);

      const again = await v2(`/api/v2/slack/queue/${id}/cancel`, { method: "POST" });
      assert.equal(again.status, 409);
      assert.equal(again.body.error.code, "conflict");

      const missing = await v2("/api/v2/slack/queue/99999999/cancel", { method: "POST" });
      assert.equal(missing.status, 404);
    });
  });

  describe("POST /api/v2/slack/queue/{id}/approve", () => {
    it("takes the row out of the queue and emits slack.queue_changed", async () => {
      const id = seedQueued("approve me");
      const { triggered } = await eventFrom(
        "slack.queue_changed",
        (p) => typeof p.pending === "number",
        () => v2(`/api/v2/slack/queue/${id}/approve`, { method: "POST" })
      );
      assert.equal(triggered.status, 200);

      // With no token, chat.postMessage is refused before the network — so the
      // row leaves `pending` as `failed`, carrying Slack's reason. That is the
      // real behaviour of an approve on an unconnected workspace, and the point
      // the assertion pins is that approve moved the row and told the truth
      // about where it landed.
      assert.equal(triggered.body.status, "failed");
      assert.match(triggered.body.error, /user_token not configured/);
      assert.equal(sentRow(id).status, "failed");

      const { body: queue } = await v2("/api/v2/slack/queue");
      assert.ok(!queue.items.some((i) => i.id === id), "it left the queue");
    });

    it("409s a row that is no longer pending, 404s one that never existed", async () => {
      const id = seedQueued("approve twice");
      assert.equal((await v2(`/api/v2/slack/queue/${id}/approve`, { method: "POST" })).status, 200);

      const again = await v2(`/api/v2/slack/queue/${id}/approve`, { method: "POST" });
      assert.equal(again.status, 409);

      const missing = await v2("/api/v2/slack/queue/99999999/approve", { method: "POST" });
      assert.equal(missing.status, 404);
    });
  });

  // ── the sent log ────────────────────────────────────────────────────────

  describe("GET /api/v2/slack/sent", () => {
    it("returns every outbound row, newest first, in every state", async () => {
      const { status, body } = await v2("/api/v2/slack/sent?limit=500");
      assert.equal(status, 200);
      assert.ok(body.items.length > 0);

      const states = new Set(body.items.map((i) => i.status));
      assert.ok(states.has("cancelled") && states.has("failed"), `saw ${[...states]}`);

      const createdAt = body.items.map((i) => i.created_at);
      assert.deepEqual(createdAt, [...createdAt].sort((a, b) => b - a), "newest first");

      const row = body.items[0];
      assert.equal(typeof row.channel, "string");
      assert.equal(row.created_at, sentRow(row.id).created_at * 1000);
    });

    it("pages without overlap", async () => {
      const all = (await v2("/api/v2/slack/sent?limit=500")).body.items.map((i) => i.id);
      const walked = [];
      let cursor;
      for (let guard = 0; guard < 50; guard++) {
        const qs = cursor ? `?limit=2&cursor=${encodeURIComponent(cursor)}` : "?limit=2";
        const { body } = await v2(`/api/v2/slack/sent${qs}`);
        walked.push(...body.items.map((i) => i.id));
        cursor = body.next_cursor;
        if (cursor === null) break;
      }
      assert.equal(cursor, null);
      assert.equal(new Set(walked).size, walked.length, "no id appeared on two pages");
      assert.deepEqual(walked, all);
    });
  });

  // ── connection, users, refresh ──────────────────────────────────────────

  describe("the workspace connection", () => {
    it("reports an unconfigured workspace as a fact, not an error", async () => {
      const { status, body } = await v2("/api/v2/slack/connection");
      assert.equal(status, 200);
      assert.equal(body.user_token_configured, false);
      assert.equal(body.bot_token_configured, false);
      assert.equal(body.team_id, null);
      assert.equal(body.user_id, null);
      // Never the tokens themselves.
      assert.ok(!("user_token" in body) && !("bot_token" in body));
    });

    it("rejects a connection test with no token before it reaches Slack", async () => {
      const empty = await v2("/api/v2/slack/connection-test", {
        method: "POST",
        body: JSON.stringify({}),
      });
      assert.equal(empty.status, 400);
      assert.equal(empty.body.error.code, "invalid_request");

      const blank = await v2("/api/v2/slack/connection-test", {
        method: "POST",
        body: JSON.stringify({ user_token: "   " }),
      });
      assert.equal(blank.status, 400);
    });

    it("reports an unusable token as a conflict when listing users", async () => {
      const { status, body } = await v2("/api/v2/slack/users");
      assert.equal(status, 409);
      assert.equal(body.error.code, "conflict");
      assert.match(body.error.message, /not_configured/);
    });

    it("surfaces a failed feed refresh instead of pretending it worked", async () => {
      // fetchActivity throws on a missing token before any fetch, so this runs
      // the real cron path with no network.
      const { status, body } = await v2("/api/v2/slack/conversations/refresh", {
        method: "POST",
      });
      assert.equal(status, 500);
      assert.equal(body.error.code, "internal");
      assert.match(body.error.message, /user_token not configured/);
    });

    it("404s a refetch of a conversation that does not exist", async () => {
      const { status, body } = await v2("/api/v2/slack/conversations/99999999/refetch", {
        method: "POST",
      });
      assert.equal(status, 404);
      assert.equal(body.error.code, "not_found");
    });
  });

  // ── the three agent-backed actions ──────────────────────────────────────

  describe("the agent-backed actions", () => {
    /**
     * `jira-issue`, `title-suggestion`, `link-suggestion` and `reply-suggestion`
     * each spawn a real
     * one-shot agent (and, for the first, file a real Jira issue) on their happy
     * path — network, a seat, and no determinism at all. What IS deterministic,
     * and what a client depends on, is that each resolves its conversation
     * FIRST and refuses a missing one before doing any of that. Asserted here;
     * a regression that moved the lookup after the agent call would hang the
     * suite instead of 404ing, which is exactly the failure worth catching.
     */
    for (const action of [
      "jira-issue",
      "title-suggestion",
      "link-suggestion",
      "reply-suggestion",
    ]) {
      it(`404s ${action} for a conversation that does not exist`, async () => {
        const { status, body } = await v2(`/api/v2/slack/conversations/99999999/${action}`, {
          method: "POST",
          body: JSON.stringify({}),
        });
        assert.equal(status, 404, `expected 404, got ${status}: ${JSON.stringify(body)}`);
        assert.equal(body.error.code, "not_found");
        assert.match(body.error.message, /slack conversation 99999999/);
      });
    }

    it("400s a non-numeric conversation id rather than 404ing it", async () => {
      const { status, body } = await v2("/api/v2/slack/conversations/not-a-number/jira-issue", {
        method: "POST",
        body: JSON.stringify({}),
      });
      assert.equal(status, 400);
      assert.equal(body.error.code, "invalid_request");
    });

    it("link_jira:false files no Jira issue — the task takes a local SB-<n>", async () => {
      // A row of its own: linking it gives it a jira_key, which the feed cases
      // above must not see. The test host has no Jira, so a createIssue call
      // here would 409 — reaching 200 is the proof Jira was skipped.
      const db = open();
      let id;
      try {
        id = Number(
          db
            .prepare(
              `INSERT INTO slack_activity
                 (dedup_key, kind, channel, channel_name, author, author_name, text, ts, messages)
               VALUES ('C_TEST:local:1', 'mention', 'C_TEST', 'sb-f14', 'U_ADA', 'Ada', 'local only', '1.0', '[]')`
            )
            .run().lastInsertRowid
        );
      } finally {
        db.close();
      }
      try {
        const { status, body } = await v2(`/api/v2/slack/conversations/${id}/jira-issue`, {
          method: "POST",
          body: JSON.stringify({ title: "Local only", link_jira: false }),
        });
        assert.equal(status, 200, JSON.stringify(body));
        assert.match(body.task_key, /^SB-\d+$/);
        assert.equal(typeof body.task_id, "number");
        assert.equal(activityRow(id).jira_key, body.task_key, "the thread links to the local task");
      } finally {
        dropRows([id]);
      }
    });

    it("validates the jira-issue body before it looks anything up", async () => {
      const { status, body } = await v2("/api/v2/slack/conversations/99999999/jira-issue", {
        method: "POST",
        body: JSON.stringify({ repo_id: "the first one" }),
      });
      assert.equal(status, 400);
      assert.equal(body.error.code, "invalid_request");
      assert.ok(Array.isArray(body.error.details), "zod issues ride along as details");
    });
  });
});
