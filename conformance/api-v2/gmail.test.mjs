/**
 * /api/v2/gmail — the Email feed, its read state, the connection, the outbound
 * review queue and the Gmail-sourced action item.
 *
 * DETERMINISM: no test here reaches Google. The isolated host boots with a
 * default settings.json, so `settings.google` holds no client and no token —
 * every `lib/gmail` call short-circuits on that BEFORE it would `fetch`
 * (`gmailConnectUrl` throws not_configured, `fetchGmail` is a logged no-op,
 * the refresh route answers 409, and a send fails with `not_connected` before
 * it would dial out). The unhappy paths are therefore exercised
 * for real rather than mocked, and the feed is exercised against rows seeded
 * straight into the isolated DB — the same rows /emails renders — because the
 * only way to create a gmail_thread row in production is to pull one from
 * Gmail, which is exactly what a test must not do.
 */
import assert from "node:assert/strict";
import { after, before, describe, it } from "node:test";
import Database from "better-sqlite3";
import { BASE_URL, DB_PATH, startHost, stopHost } from "../helpers/host.mjs";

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

const T0 = 1_760_000_000;
const open = () => new Database(DB_PATH);

const MESSAGES = (key) => [
  {
    id: `${key}-m1`,
    from: { name: "Grace Hopper (Google Docs)", email: "comments-noreply@docs.google.com" },
    to: [{ name: "Robin", email: "robin@example.com" }],
    cc: [],
    subject: `Q4 plan — ${key}`,
    date: T0 * 1000,
    snippet: "Grace mentioned you in a comment",
    text: "Grace Hopper mentioned you in a comment in Q4 plan: can you confirm the retry budget?",
    html: "<p>Grace Hopper mentioned you in a comment in <b>Q4 plan</b></p>",
    unread: true,
    mine: false,
  },
  {
    id: `${key}-m2`,
    from: { name: null, email: "robin@example.com" },
    to: [{ name: null, email: "comments-noreply@docs.google.com" }],
    cc: [],
    subject: `Re: Q4 plan — ${key}`,
    date: (T0 + 60) * 1000,
    snippet: "Yes, 3 retries.",
    text: "Yes, 3 retries.",
    html: null,
    unread: false,
    mine: true,
  },
];

/** Five threads, THREE sharing one created_at — the page-boundary case the
 *  composite cursor exists for. */
const THREADS = [
  { key: "t1", created_at: T0 },
  { key: "t2", created_at: T0 },
  { key: "t3", created_at: T0 },
  { key: "t4", created_at: T0 + 60 },
  { key: "t5", created_at: T0 + 120 },
];

function seedThreads() {
  const db = open();
  try {
    const insert = db.prepare(
      `INSERT INTO gmail_thread
         (thread_id, history_id, subject, snippet, link, created_at, fetched_at, read_at, messages)
       VALUES (?, ?, ?, ?, ?, ?, ?, NULL, ?)`
    );
    return THREADS.map((t) => {
      const id = Number(
        insert.run(
          `thread-${t.key}`,
          "1",
          `Q4 plan — ${t.key}`,
          "Yes, 3 retries.",
          `https://mail.google.com/mail/u/0/#all/thread-${t.key}`,
          t.created_at,
          t.created_at,
          JSON.stringify(MESSAGES(t.key))
        ).lastInsertRowid
      );
      return { ...t, id };
    });
  } finally {
    db.close();
  }
}

describe("api/v2 gmail", () => {
  let host;
  let seeded;
  before(async () => {
    host = await startHost();
    seeded = seedThreads();
  });
  after(async () => {
    await stopHost(host);
  });

  describe("the connection", () => {
    it("reports an unconfigured, disconnected host and the redirect URI to register", async () => {
      const { status, body } = await v2("/api/v2/gmail/connection");
      assert.equal(status, 200);
      assert.equal(body.configured, false);
      assert.equal(body.connected, false);
      assert.equal(body.account, null);
      assert.match(body.redirect_uri, /^http:\/\/localhost:\d+\/api\/google\/oauth\/callback$/);
      assert.ok(body.query.includes("in:inbox"));
    });

    it("refuses to mint a consent url without a client, naming where to set one", async () => {
      const { status, body } = await v2("/api/v2/gmail/connection/url", { method: "POST" });
      assert.equal(status, 409);
      assert.equal(body.error.code, "conflict");
      assert.match(body.error.message, /Settings → Google/);
    });

    it("refuses to authorize the Google Docs MCP server without a client, the same way", async () => {
      // The button on Settings → Google runs the MCP server's OWN consent on
      // the one client the page holds; with none there is nothing to run and
      // no browser to open — a 409 naming the page, never a shell-out.
      const { status, body } = await v2("/api/v2/google/mcp-auth", { method: "POST" });
      assert.equal(status, 409);
      assert.match(body.error.message, /Settings → Google/);
    });

    it("mints a consent url once a client is set, carrying the scope and a state nonce", async () => {
      const patch = await v2("/api/v2/settings", {
        method: "PATCH",
        body: JSON.stringify({ google: { client_id: "cid.apps.googleusercontent.com", client_secret: "s3cret" } }),
      });
      assert.equal(patch.status, 200);
      // The secret is on the settings wire (single-user localhost), but the
      // connection resource never carries it.
      const conn = await v2("/api/v2/gmail/connection");
      assert.equal(conn.body.configured, true);
      assert.equal("client_secret" in conn.body, false);
      const { status, body } = await v2("/api/v2/gmail/connection/url", { method: "POST" });
      assert.equal(status, 200);
      const url = new URL(body.url);
      assert.equal(url.origin, "https://accounts.google.com");
      assert.equal(url.searchParams.get("client_id"), "cid.apps.googleusercontent.com");
      // Read, send, name a document and COPY one. gmail.send cannot read, label
      // or delete; the Drive pair is the narrowest grant that can copy —
      // readonly to read the source, drive.file to create the copy and keep
      // managing it, which is where a document the user grants an agent write
      // on should live.
      assert.equal(
        url.searchParams.get("scope"),
        "https://www.googleapis.com/auth/gmail.readonly " +
          "https://www.googleapis.com/auth/gmail.send " +
          "https://www.googleapis.com/auth/drive.readonly " +
          "https://www.googleapis.com/auth/drive.file"
      );
      assert.equal(url.searchParams.get("access_type"), "offline");
      assert.ok(url.searchParams.get("state").length >= 16);
      assert.equal(url.searchParams.get("redirect_uri"), conn.body.redirect_uri);
    });

    it("a settings PATCH never writes the token — a stale Settings draft cannot wipe a Connect", async () => {
      const patch = await v2("/api/v2/settings", {
        method: "PATCH",
        body: JSON.stringify({ google: { refresh_token: "forged", account: "x@y.z" } }),
      });
      assert.equal(patch.status, 200);
      assert.equal(patch.body.google.refresh_token, "");
      assert.equal(patch.body.google.client_id, "cid.apps.googleusercontent.com");
      const conn = await v2("/api/v2/gmail/connection");
      assert.equal(conn.body.connected, false);
    });

    it("rejects a callback whose state was not minted here, writing nothing", async () => {
      const res = await fetch(`${BASE_URL}/api/google/oauth/callback?code=abc&state=forged`);
      assert.equal(res.status, 400);
      assert.match(await res.text(), /not started from StackBoard/);
      const conn = await v2("/api/v2/gmail/connection");
      assert.equal(conn.body.connected, false);
    });

    it("disconnect answers the connection state and is idempotent", async () => {
      const { status, body } = await v2("/api/v2/gmail/connection", { method: "DELETE" });
      assert.equal(status, 200);
      assert.equal(body.connected, false);
      assert.equal(body.configured, true);
    });

    it("a manual fetch is a 409 while disconnected, and needs a query", async () => {
      const off = await v2("/api/v2/gmail/threads/fetch", { method: "POST", body: JSON.stringify({ query: "from:x.com" }) });
      assert.equal(off.status, 409);
      assert.match(off.body.error.message, /not connected/);
      const empty = await v2("/api/v2/gmail/threads/fetch", { method: "POST", body: JSON.stringify({ query: "  " }) });
      assert.equal(empty.status, 400);
    });

    it("refresh is a 409 while disconnected — the schedule stays quiet, a click is told", async () => {
      const { status, body } = await v2("/api/v2/gmail/threads/refresh", { method: "POST" });
      assert.equal(status, 409);
      assert.match(body.error.message, /not connected/);
    });
  });

  describe("the feed", () => {
    it("?ids= answers just those rows, newest first, one page", async () => {
      const want = seeded.filter((t) => t.key === "t5" || t.key === "t1").map((t) => t.id);
      const { status, body } = await v2(`/api/v2/gmail/threads?ids=${want.join(",")}`);
      assert.equal(status, 200);
      assert.deepEqual(body.items.map((t) => t.id).sort(), [...want].sort());
      assert.equal(body.next_cursor, null);
      const bad = await v2("/api/v2/gmail/threads?ids=1;DROP");
      assert.equal(bad.status, 400);
    });

    it("lists newest first with the whole transcript, timestamps in ms", async () => {
      const { status, body } = await v2("/api/v2/gmail/threads");
      assert.equal(status, 200);
      const ids = body.items.map((t) => t.id);
      const t5 = seeded.find((t) => t.key === "t5");
      assert.equal(ids[0], t5.id);
      const first = body.items[0];
      assert.equal(first.created_at, (T0 + 120) * 1000);
      assert.equal(first.read_at, null);
      assert.equal(first.thread_id, "thread-t5");
      assert.equal(first.link, "https://mail.google.com/mail/u/0/#all/thread-t5");
      assert.equal(first.messages.length, 2);
      assert.equal(first.messages[0].from.email, "comments-noreply@docs.google.com");
      assert.equal(first.messages[1].mine, true);
      assert.equal(first.messages[0].html.startsWith("<p>"), true);
    });

    it("pages through a created_at tie without repeating or dropping a row", async () => {
      const seen = [];
      let cursor;
      for (let i = 0; i < 10; i++) {
        const { status, body } = await v2(
          `/api/v2/gmail/threads?limit=2${cursor ? `&cursor=${encodeURIComponent(cursor)}` : ""}`
        );
        assert.equal(status, 200);
        seen.push(...body.items.map((t) => t.id));
        if (!body.next_cursor) break;
        cursor = body.next_cursor;
      }
      const expected = [...seeded].sort((a, b) => b.created_at - a.created_at || b.id - a.id).map((t) => t.id);
      assert.deepEqual(seen, expected);
    });

    it("reads one thread, 404s a missing one", async () => {
      const t1 = seeded.find((t) => t.key === "t1");
      const one = await v2(`/api/v2/gmail/threads/${t1.id}`);
      assert.equal(one.status, 200);
      assert.equal(one.body.subject, "Q4 plan — t1");
      const gone = await v2("/api/v2/gmail/threads/999999");
      assert.equal(gone.status, 404);
      assert.equal(gone.body.error.code, "not_found");
    });

    it("marks read and unread by PATCH, and everything read at once", async () => {
      const t2 = seeded.find((t) => t.key === "t2");
      const read = await v2(`/api/v2/gmail/threads/${t2.id}`, {
        method: "PATCH",
        body: JSON.stringify({ read: true }),
      });
      assert.equal(read.status, 200);
      assert.ok(read.body.read_at > 0);
      const unread = await v2(`/api/v2/gmail/threads/${t2.id}`, {
        method: "PATCH",
        body: JSON.stringify({ read: false }),
      });
      assert.equal(unread.body.read_at, null);
      const all = await v2("/api/v2/gmail/threads/read-all", { method: "POST" });
      assert.equal(all.status, 200);
      assert.equal(all.body.marked_read, 5);
      const again = await v2("/api/v2/gmail/threads/read-all", { method: "POST" });
      assert.equal(again.body.marked_read, 0);
    });
  });

  describe("a Gmail-sourced action item", () => {
    it("is listed with its source, and a `task` accept carries the thread as its brief", async () => {
      const t3 = seeded.find((t) => t.key === "t3");
      const db = open();
      let itemId;
      try {
        itemId = Number(
          db
            .prepare(
              `INSERT INTO action_item (kind, title, detail, source, source_ref, source_link)
               VALUES ('task', 'Confirm the retry budget in the Q4 plan', 'Grace asked in a Docs comment', 'gmail', ?, ?)`
            )
            .run(`${t3.id}:t3-m1`, `https://mail.google.com/mail/u/0/#all/thread-t3`).lastInsertRowid
        );
      } finally {
        db.close();
      }
      const list = await v2("/api/v2/action-items");
      const row = list.body.items.find((r) => r.id === itemId);
      assert.ok(row, "the gmail row is on the list");
      assert.equal(row.source, "gmail");
      assert.equal(row.source_ref, `${t3.id}:t3-m1`);
      // Repo-less: the host creates the task and its kickoff and spawns nothing.
      const accept = await v2(`/api/v2/action-items/${itemId}/accept`, {
        method: "POST",
        body: JSON.stringify({}),
      });
      assert.equal(accept.status, 200, JSON.stringify(accept.body));
      assert.equal(accept.body.status, "accepted");
      assert.ok(accept.body.task_id);
      const task = await v2(`/api/v2/tasks/${accept.body.task_id}`);
      assert.equal(task.status, 200);
      assert.match(task.body.description, /From this email thread/);
      assert.match(task.body.description, /Subject: Q4 plan — t3/);
      assert.match(task.body.description, /robin@example.com \(you\)/);
    });
  });

  describe("the outbound queue", () => {
    /** t5 is this block's own thread — t1-t3 are the paging and action-item
     *  cases, and a reply would move nothing there but is noise all the same.
     *  Resolved into a plain id: the coverage check reads request paths out of
     *  this source, and a `${…}` holding a call is not one it can parse. */
    let threadId;
    before(() => {
      threadId = seeded.find((t) => t.key === "t5").id;
    });

    const reply = (body) =>
      v2(`/api/v2/gmail/threads/${threadId}/replies`, {
        method: "POST",
        body: JSON.stringify(body),
      });

    it("queues a composed reply to the newest message that is not the user's own", async () => {
      const { status, body } = await reply({ text: "3 retries, 30s apart — confirmed." });
      assert.equal(status, 200, JSON.stringify(body));
      assert.equal(body.sent, false);
      const row = body.queued_send;
      assert.equal(row.status, "pending");
      // m2 is the user's own: the reply goes to m1's sender, not to themselves.
      assert.match(row.to_addr, /comments-noreply@docs\.google\.com/);
      assert.equal(row.subject, "Re: Q4 plan — t5");
      assert.equal(row.thread_row_id, threadId);
      // The default policy is `hold`: no countdown, it leaves on an approval.
      assert.equal(row.fire_at, null);

      const queue = await v2("/api/v2/gmail/queue");
      assert.equal(queue.status, 200);
      assert.ok(queue.body.items.some((r) => r.id === row.id));
      const sent = await v2("/api/v2/gmail/sent?limit=200");
      assert.equal(sent.status, 200);
      assert.ok(sent.body.items.some((r) => r.id === row.id), "the log holds it too");
    });

    it("cancels a pending row once, and calls a second cancel a conflict", async () => {
      const queued = await reply({ text: "cancel me" });
      const id = queued.body.queued_send.id;
      const first = await v2(`/api/v2/gmail/queue/${id}/cancel`, { method: "POST" });
      assert.equal(first.status, 200);
      assert.equal(first.body.status, "cancelled");
      const second = await v2(`/api/v2/gmail/queue/${id}/cancel`, { method: "POST" });
      assert.equal(second.status, 409);
      assert.match(second.body.error.message, /already cancelled/);
    });

    it("records Gmail's refusal on an approved row rather than losing the draft", async () => {
      // The host holds no token, so approving reaches `not_connected` before it
      // would reach Google. The row keeps its text and says why it failed.
      const queued = await reply({ text: "goes nowhere" });
      const id = queued.body.queued_send.id;
      const approved = await v2(`/api/v2/gmail/queue/${id}/approve`, { method: "POST" });
      assert.equal(approved.status, 200, JSON.stringify(approved.body));
      assert.equal(approved.body.status, "failed");
      assert.match(approved.body.error, /not_connected/);
      assert.equal(approved.body.text, "goes nowhere");
      // A resolved row is not approvable twice.
      const again = await v2(`/api/v2/gmail/queue/${id}/approve`, { method: "POST" });
      assert.equal(again.status, 409);
    });

    it("send_now approves in the same call", async () => {
      const { status, body } = await reply({ text: "straight out", send_now: true });
      assert.equal(status, 200);
      // Same refusal as above — what is pinned is that it was ATTEMPTED, i.e.
      // the composer's Send is a queue and an approve, not a second code path.
      assert.equal(body.sent, false);
      assert.equal(body.queued_send.status, "failed");
    });

    it("lets the email_post hook queue by thread id, and refuses an unknown one", async () => {
      const ok = await v2("/api/v2/gmail/enqueue", {
        method: "POST",
        body: JSON.stringify({ thread: String(threadId), text: "from the agent" }),
      });
      assert.equal(ok.status, 200, JSON.stringify(ok.body));
      assert.equal(ok.body.queued, true);
      assert.match(ok.body.to, /comments-noreply@docs\.google\.com/);

      const bad = await v2("/api/v2/gmail/enqueue", {
        method: "POST",
        body: JSON.stringify({ thread: "999999", text: "nowhere" }),
      });
      assert.equal(bad.status, 400);
      assert.match(bad.body.error.message, /no email thread/);
    });
  });
});
