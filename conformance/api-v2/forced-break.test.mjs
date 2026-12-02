/**
 * The v2 forced_break group: the Forced Break extension's clock.
 *
 * The extension is `default_enabled: false`, so the route 404s until this file
 * switches it on — with a 60 ms work stretch, so a break comes due inside the
 * test, and a minute-long break, so the "a whole break with no input counts as
 * one" rule never fires between two reads here.
 *
 * The suite host reads no keyboard (`STACKBOARD_FORCED_BREAK_HID=0`), so the
 * only input is what a client reports; an `end_break` outside a break is a bare
 * tap — input that, unlike `typing`, holds no due break.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import { after, before, describe, it } from "node:test";
import { startHost, stopHost } from "../helpers/host.mjs";

let host;
before(async () => {
  host = await startHost();
});
after(async () => {
  await patchExt({ enabled: false, config: { work_minutes: null, break_minutes: null } });
  await stopHost(host);
});

const patchExt = (body) =>
  fetch(`${host.baseUrl}/api/v2/extensions/forced-break`, {
    method: "PATCH",
    headers: { "content-type": "application/json" },
    body: JSON.stringify(body),
  }).then((r) => r.text());
const get = () => fetch(`${host.baseUrl}/api/v2/forced-break`);
const post = (event) =>
  fetch(`${host.baseUrl}/api/v2/forced-break`, {
    method: "POST",
    headers: { "content-type": "application/json" },
    body: JSON.stringify({ event }),
  }).then((r) => r.json());
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

describe("/api/v2/forced-break", () => {
  it("is withdrawn while the extension is off, which is its default", async () => {
    const res = await get();
    assert.equal(res.status, 404);
    await res.text();
  });

  it("waits for the first input, starts a due break, ends it on end_break, and holds one while typing", async () => {
    await patchExt({ enabled: true, config: { work_minutes: 0.001, break_minutes: 1 } });

    const first = await (await get()).json();
    assert.equal(first.work_ms, 60);
    assert.equal(first.break_ms, 60_000);
    assert.equal(first.on_break, false);
    assert.equal(first.idle, true, "nobody has touched anything, so the timer waits");
    await sleep(100);
    const still = await (await get()).json();
    assert.equal(still.idle, true);
    assert.equal(still.elapsed_ms, 0, "an open window is not work");

    const tapped = await post("end_break");
    assert.equal(tapped.idle, false, "the first input starts the stretch");
    await sleep(100);
    const due = await (await get()).json();
    assert.equal(due.on_break, true, "past work_ms with no typing and no call, the break starts");
    assert.equal(due.held, null);
    assert.ok(due.break_left_ms > 0 && due.break_left_ms <= 60_000);

    const ended = await post("end_break");
    assert.equal(ended.on_break, false, "the click-through ends the break");
    assert.ok(ended.elapsed_ms < 60, "and starts a fresh work stretch");

    await sleep(100);
    const held = await post("typing");
    assert.equal(held.on_break, false, "a keystroke in the last 10 s holds a due break");
    assert.equal(held.held, "typing");
    assert.ok(held.elapsed_ms >= 60, "the timer runs on past work_ms while held");
  });

  it("goes idle, the timer back to zero, after a break's length with no input", async () => {
    await patchExt({ config: { work_minutes: 1, break_minutes: 0.005 } });
    const working = await post("typing");
    assert.equal(working.idle, false);

    await sleep(400);
    const idle = await (await get()).json();
    assert.equal(idle.idle, true, "300 ms untouched is the break");
    assert.equal(idle.elapsed_ms, 0);
    assert.equal(idle.on_break, false, "and it is taken, not locked");

    const back = await post("typing");
    assert.equal(back.idle, false);
    assert.ok(back.elapsed_ms < 300, "a fresh stretch from the next keystroke");
  });

  // The manifest's `default` is what the Extensions page shows before a save,
  // and lib/forced_break.ts keeps its own fallback; the two must agree.
  it("falls back to the manifest's defaults when nothing is saved", async () => {
    const manifest = JSON.parse(
      fs.readFileSync(new URL("../../extensions/forced-break/stackboard-extension.json", import.meta.url), "utf8")
    );
    const dflt = (path) => manifest.settings.find((f) => f.path === path).default;
    await patchExt({ config: { work_minutes: null, break_minutes: null } });
    const clock = await (await get()).json();
    assert.equal(clock.work_ms, dflt("work_minutes") * 60_000);
    assert.equal(clock.break_ms, dflt("break_minutes") * 60_000);

    const ext = (await (await fetch(`${host.baseUrl}/api/v2/extensions`)).json()).items.find(
      (e) => e.id === "forced-break"
    );
    assert.deepEqual(
      ext.settings.map((f) => [f.path, f.default]),
      [
        ["work_minutes", 30],
        ["break_minutes", 5],
      ],
      "the Extensions page's form is handed 30 and 5"
    );
  });

  it("refuses an unknown event", async () => {
    const res = await fetch(`${host.baseUrl}/api/v2/forced-break`, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ event: "nap" }),
    });
    assert.equal(res.status, 400);
    await res.text();
  });
});
