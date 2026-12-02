/**
 * The v2 notes group: create → list → patch → delete, over the live wire.
 * A 2xx here IS the schema assertion — the route wrapper 500s on a miss.
 */
import assert from "node:assert/strict";
import { after, before, describe, it } from "node:test";
import { startHost, stopHost } from "../helpers/host.mjs";

let host;
before(async () => {
  host = await startHost();
});
after(async () => {
  await stopHost(host);
});

const call = async (method, path, body) => {
  const res = await fetch(`${host.baseUrl}${path}`, {
    method,
    headers: body === undefined ? undefined : { "content-type": "application/json" },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  return { status: res.status, json: await res.json() };
};

describe("/api/v2/notes", () => {
  it("round-trips a note's text and drawing, and deletes it", async () => {
    const stroke = { color: "red", width: 0.01, points: [0.1, 0.2, 0.3, 0.4] };
    const created = await call("POST", "/api/v2/notes", { title: "Plan", strokes: [stroke] });
    assert.equal(created.status, 200);
    assert.equal(created.json.title, "Plan");
    assert.equal(created.json.body, "");
    assert.deepEqual(created.json.strokes, [stroke]);
    const id = created.json.id;

    // Only what is sent changes: the drawing survives a text-only patch.
    const patched = await call("PATCH", `/api/v2/notes/${id}`, { body: "buy milk" });
    assert.equal(patched.status, 200);
    assert.equal(patched.json.body, "buy milk");
    assert.equal(patched.json.title, "Plan");
    assert.deepEqual(patched.json.strokes, [stroke]);

    const list = await call("GET", "/api/v2/notes");
    assert.ok(list.json.items.some((n) => n.id === id && n.body === "buy milk"));

    assert.deepEqual((await call("DELETE", `/api/v2/notes/${id}`)).json, { deleted: true });
    assert.equal((await call("DELETE", `/api/v2/notes/${id}`)).status, 404);
    assert.equal((await call("PATCH", `/api/v2/notes/${id}`, { body: "x" })).status, 404);
  });

  it("refuses a stroke with no colour", async () => {
    const res = await call("POST", "/api/v2/notes", { strokes: [{ width: 0.01, points: [] }] });
    assert.equal(res.status, 400);
  });
});
