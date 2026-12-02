/**
 * The Google Meet copilot routes (lib/meet.ts) on the harness host.
 *
 * The harness has no API-key launcher, so the suggester's `runOneShot` answers
 * an error and `suggestions` stays empty — asserted as such. What IS pinned is
 * the ingest contract the Chrome extension relies on: a heartbeat starts a call,
 * a re-sent block id replaces its text, the code is validated before it names a
 * file, and the transcript lands on disk.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { after, before, describe, it } from "node:test";
import { BASE_URL, DB_PATH, PORT, api, startHost, stopHost } from "../helpers/host.mjs";

let host;
before(async () => {
  host = await startHost();
});
after(async () => {
  await stopHost(host);
});

describe("meet", () => {
  const code = "abc-defg-hij";

  it("the extension is unseen until it says hello", async () => {
    const before = await api("/api/v2/meet");
    // A caption batch is a hello too (`ingestMeetLines`), and another file on
    // this shared host (extensions.test.mjs) posts one — so "unseen" holds only
    // when nothing captioned first; the stamp moving forward holds always.
    assert.ok(before.extension_seen_at === null || Number.isInteger(before.extension_seen_at));
    assert.ok(before.extension_path.endsWith("chrome-extension"));
    assert.deepEqual(await api("/api/v2/meet/extension", { method: "POST" }), { ok: true });
    const after = await api("/api/v2/meet");
    assert.ok(Number.isInteger(after.extension_seen_at));
    assert.ok(after.extension_seen_at >= (before.extension_seen_at ?? 0));
    assert.ok(fs.existsSync(path.join(path.dirname(DB_PATH), "meet", "extension.json")));
  });

  it("the app's auto-start verdict rides the meet state and survives in the marker", async () => {
    assert.equal((await api("/api/v2/meet")).autostart, null, "null until the pet has reported");
    const post = (body) => api("/api/v2/meet/autostart", { method: "POST", body: JSON.stringify(body) });
    assert.deepEqual(await post({ ok: false, hint: "needs the Chrome switch" }), { ok: true });
    let v = (await api("/api/v2/meet")).autostart;
    assert.equal(v.ok, false);
    assert.equal(v.hint, "needs the Chrome switch");
    assert.ok(Number.isInteger(v.at));
    // ok drops any hint, and the verdict is persisted beside the hello.
    await post({ ok: true, hint: "stale" });
    v = (await api("/api/v2/meet")).autostart;
    assert.equal(v.ok, true);
    assert.equal(v.hint, null);
    const marker = JSON.parse(fs.readFileSync(path.join(path.dirname(DB_PATH), "meet", "extension.json"), "utf8"));
    assert.equal(marker.autostart.ok, true);
    assert.ok(Number.isInteger(marker.seen_at), "the hello is kept, not clobbered");
  });

  it("a heartbeat starts the call", async () => {
    assert.deepEqual(await api("/api/v2/meet/transcript", {
      method: "POST",
      body: JSON.stringify({ code, lines: [] }),
    }), { ok: true, pending: [] });
    const state = await api("/api/v2/meet");
    assert.equal(state.in_call, true);
    assert.equal(state.code, code);
    assert.equal(state.title, null, "an unnamed call is shown by its code alone");
    assert.deepEqual(state.lines, []);
    assert.deepEqual(state.suggestions, []);
    assert.deepEqual(state.suggestion_history, []);
  });

  it("de-doubles the title Meet's heading hands over, and the code is unnamed", async () => {
    const post = (title) =>
      api("/api/v2/meet/transcript", { method: "POST", body: JSON.stringify({ code, lines: [], title }) });
    // An unnamed room doubles its CODE in that heading — which is why the
    // script's own "the heading is just the code" test never matched, and every
    // such call was named after itself.
    await post(`${code}${code}`);
    assert.equal((await api("/api/v2/meet")).title, null, "the code alone is an unnamed call");
    // Meet's level-1 heading carries a measuring clone of the name beside the
    // name, so the caption script reads it twice over.
    await post("B2B Program UpdatesB2B Program Updates");
    assert.equal((await api("/api/v2/meet")).title, "B2B Program Updates");
    // A name that is genuinely two of something is not a doubled one.
    await post("Sync Sync");
    assert.equal((await api("/api/v2/meet")).title, "Sync Sync");
  });

  it("a re-sent block id replaces its text instead of duplicating it", async () => {
    const post = (lines) =>
      api("/api/v2/meet/transcript", { method: "POST", body: JSON.stringify({ code, lines }) });
    await post([{ id: "b1", speaker: "Alice", text: "we should ship the" }]);
    const ack = await post([
      { id: "b1", speaker: "Alice", text: "we should ship the extension today" },
      { id: "b2", speaker: "Bob", text: "agreed" },
    ]);
    // The ack's `pending` is the host's dirty set — the caption script tints
    // its COMPLEMENT green in Meet itself, as the Meetings screen tints `sent`.
    // No copilot here, so nothing is ever consumed and both stay pending.
    assert.deepEqual(ack, { ok: true, pending: ["b1", "b2"] });
    const state = await api("/api/v2/meet");
    const { lines } = state;
    assert.deepEqual(
      lines.map((l) => [l.id, l.speaker, l.text]),
      [["b1", "Alice", "we should ship the extension today"], ["b2", "Bob", "agreed"]]
    );
    assert.ok(lines.every((l) => Number.isInteger(l.at)));
    // Nothing has been handed to a copilot (the harness spawns none), so every
    // line is unprocessed — what the Meetings screen leaves untinted.
    assert.ok(lines.every((l) => l.sent === false));

    // The meeting is an INSTANCE on record: listed live, readable whole by id.
    assert.match(state.id, new RegExp(`^${code}-\\d{4}-\\d{2}-\\d{2}T\\d{2}-\\d{2}-\\d{2}$`));
    const { items } = await api("/api/v2/meet/meetings");
    const listed = items.find((m) => m.id === state.id);
    assert.ok(listed, "the live call is in the list");
    assert.equal(listed.live, true);
    assert.equal(listed.line_count, 2);
    const whole = await api(`/api/v2/meet/meetings/${state.id}`);
    assert.deepEqual(whole.lines, lines);
    assert.equal(whole.live, true);
    await assert.rejects(api(`/api/v2/meet/meetings/${code}-2000-01-01T00-00-00`), /404/);

    // The transcript file is the deliverable: written whole on every ingest.
    const dir = path.join(path.dirname(DB_PATH), "meet"); // STACKBOARD_MEET_DIR, set by the harness
    const files = fs.existsSync(dir) ? fs.readdirSync(dir).filter((f) => f.startsWith(code) && f.endsWith(".md")) : [];
    assert.equal(files.length, 1, `expected one transcript under ${dir}`);
    const md = fs.readFileSync(path.join(dir, files[0]), "utf8");
    assert.match(md, /\*\*Alice\*\*: we should ship the extension today\n\*\*Bob\*\*: agreed/);
  });

  it("`analyze` (the Meet page's Analyze now button) is accepted and inert without a copilot", async () => {
    // The harness spawns no copilot, so the forced turn has nobody to go to:
    // the flag must neither start, end nor rewrite the call, and the lines stay pending.
    const ack = await api("/api/v2/meet/transcript", {
      method: "POST",
      body: JSON.stringify({ code, lines: [], analyze: true }),
    });
    assert.deepEqual(ack, { ok: true, pending: ["b1", "b2"] });
    assert.equal((await api("/api/v2/meet")).in_call, true);
  });

  it("carries the room's name, the code with it", async () => {
    // The script reads it off the Meet tab's title and sends it with every
    // batch; the name lands on the state, both meeting routes and the header of
    // the transcript file.
    await api("/api/v2/meet/transcript", {
      method: "POST",
      body: JSON.stringify({
        code,
        title: "Weekly sync",
        lines: [{ id: "b3", speaker: "Alice", text: "and that is the plan" }],
      }),
    });
    const state = await api("/api/v2/meet");
    assert.equal(state.title, "Weekly sync");
    const { items } = await api("/api/v2/meet/meetings");
    assert.equal(items.find((m) => m.id === state.id)?.title, "Weekly sync");
    assert.equal((await api(`/api/v2/meet/meetings/${state.id}`)).title, "Weekly sync");
    const dir = path.join(path.dirname(DB_PATH), "meet");
    const md = fs.readFileSync(path.join(dir, `${state.id}.md`), "utf8");
    assert.match(md, new RegExp(`^# Meet Weekly sync \\(${code}\\)`));
  });

  it("folds a second script's copy of a caption onto the first, refinements included", async () => {
    const post = (lines) =>
      api("/api/v2/meet/transcript", { method: "POST", body: JSON.stringify({ code, lines }) });
    await post([{ id: "x1", speaker: "Carol", text: "let's move the" }]);
    await post([{ id: "y1", speaker: "Carol", text: "let's move the" }]); // the twin
    await post([{ id: "y1", speaker: "Carol", text: "let's move the standup" }]); // refined via the twin's id
    const { lines } = await api("/api/v2/meet");
    const carol = lines.filter((l) => l.speaker === "Carol");
    assert.deepEqual(carol.map((l) => [l.id, l.text]), [["x1", "let's move the standup"]]);
  });

  it("a `left` ends the call at once, and never starts one", async () => {
    const post = (body) =>
      api("/api/v2/meet/transcript", { method: "POST", body: JSON.stringify({ code, ...body }) });
    assert.equal((await api("/api/v2/meet")).in_call, true);
    await post({ lines: [], left: true });
    const ended = await api("/api/v2/meet");
    assert.equal(ended.in_call, false);
    const { items } = await api("/api/v2/meet/meetings");
    assert.ok(Number.isInteger(items.find((m) => m.id === ended.id)?.ended_at), "the record says when");
    // A stray `left` for a room with no live call is not a join.
    await post({ lines: [], left: true });
    assert.equal((await api("/api/v2/meet")).in_call, false);
    // The next heartbeat is a NEW instance of the room, not the old one revived.
    await post({ lines: [] });
    const again = await api("/api/v2/meet");
    assert.equal(again.in_call, true);
    assert.notEqual(again.id, ended.id);
  });

  it("answers the bookmarklet's CORS + private-network preflight, for Meet only", async () => {
    const preflight = (origin) =>
      fetch(`${BASE_URL}/api/v2/meet/transcript`, {
        method: "OPTIONS",
        headers: {
          origin,
          "access-control-request-method": "POST",
          "access-control-request-headers": "content-type",
          "access-control-request-private-network": "true",
        },
      });
    const meet = await preflight("https://meet.google.com");
    assert.equal(meet.status, 204);
    assert.equal(meet.headers.get("access-control-allow-origin"), "https://meet.google.com");
    assert.equal(meet.headers.get("access-control-allow-private-network"), "true");
    assert.match(meet.headers.get("access-control-allow-headers"), /content-type/);
    assert.equal((await preflight("https://evil.example")).status, 403);

    // The real response carries the origin back too, or the browser drops it.
    const res = await fetch(`${BASE_URL}/api/v2/meet/extension`, {
      method: "POST",
      headers: { origin: "https://meet.google.com" },
    });
    assert.equal(res.status, 200);
    assert.equal(res.headers.get("access-control-allow-origin"), "https://meet.google.com");
    // And a same-origin caller sees no CORS header at all.
    const plain = await fetch(`${BASE_URL}/api/v2/meet/extension`, { method: "POST" });
    assert.equal(plain.headers.get("access-control-allow-origin"), null);
  });

  it("serves the caption script with this host baked in, for the loader bookmarklet", async () => {
    const res = await fetch(`${BASE_URL}/api/v2/meet/script`, {
      headers: { origin: "https://meet.google.com" },
    });
    assert.equal(res.status, 200);
    assert.match(res.headers.get("content-type"), /javascript/);
    assert.equal(res.headers.get("access-control-allow-origin"), "https://meet.google.com");
    const src = await res.text();
    // Next normalises `req.url`'s host to its configured hostname, so the origin
    // baked in is `http://localhost:<port>` whatever name the caller used — the
    // one the loader bookmarklet fetches from, so the two agree.
    const origin = `http://localhost:${PORT}`;
    const host = /const HOST = '([^']*)'/.exec(src)?.[1];
    assert.equal(host, origin, "__HOST__ is replaced with the request's origin");
    // Byte-for-byte the served file, bar the substitution.
    const file = fs.readFileSync(path.join(path.dirname(new URL(import.meta.url).pathname), "..", "..", "public", "meet-content.js"), "utf8");
    assert.equal(src, file.replaceAll("__HOST__", origin));
  });

  it("has its knobs under settings.meet, edited from the page", async () => {
    const before = await api("/api/v2/settings");
    assert.deepEqual(before.meet, {
      enabled: true,
      suggest_every_sec: 20,
      repo_ids: [],
      max_suggestion_chars: 80,
    });
    const next = { enabled: false, suggest_every_sec: 45, repo_ids: [7], max_suggestion_chars: 120 };
    const patched = await api("/api/v2/settings", { method: "PATCH", body: JSON.stringify({ meet: next }) });
    assert.deepEqual(patched.meet, next);
    assert.deepEqual((await api("/api/v2/settings")).meet, patched.meet);
    // Back to the defaults so nothing else in the suite sees them.
    await api("/api/v2/settings", { method: "PATCH", body: JSON.stringify({ meet: before.meet }) });
  });

  it("accepts suggestions only from the current call's own meeting agent", async () => {
    // No repo is chosen on the harness, so no agent was spawned for this call
    // (a real `claude` would be) — and nobody else may speak for it.
    assert.equal((await api("/api/v2/meet")).agent_task_id, null);
    await assert.rejects(
      api("/api/v2/meet/suggestions?run=999999", {
        method: "POST",
        body: JSON.stringify({ questions: [{ text: "anything", why: "a test" }] }),
      }),
      /400/
    );
  });

  it("rejects a code that is not a Meet code", async () => {
    await assert.rejects(
      api("/api/v2/meet/transcript", {
        method: "POST",
        body: JSON.stringify({ code: "../etc", lines: [] }),
      }),
      /400/
    );
  });
});
