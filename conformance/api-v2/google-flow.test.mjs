/**
 * The v2 google_flow group: the Google Flow extension's Sign in button and the
 * `generate_image` tool's host half.
 *
 * Both drive gflow-cli, which opens Chrome on the machine running the host, so
 * the harness pins STACKBOARD_GFLOW to a file that is not there
 * (test/helpers/host.mjs) and every POST here answers before anything opens.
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

const post = (path, body) =>
  fetch(`${host.baseUrl}${path}`, {
    method: "POST",
    headers: { "content-type": "application/json" },
    body: body === undefined ? undefined : JSON.stringify(body),
  });

describe("POST /api/v2/google-flow/login", () => {
  it("without gflow-cli, fails the step and installs nothing (the binary is pinned)", async () => {
    const res = await post("/api/v2/google-flow/login");
    assert.equal(res.status, 200);
    const body = await res.json();
    assert.equal(body.ok, false);
    assert.match(body.detail, /not installed/);
  });

  it("is what the google-flow extension's setup step calls, and the step gates it", async () => {
    const items = (await (await fetch(`${host.baseUrl}/api/v2/extensions`)).json()).items;
    const flow = items.find((e) => e.id === "google-flow");
    assert.ok(flow, "google-flow is a bundled extension");
    assert.equal(flow.setup?.action?.path, "/api/v2/google-flow/login");
    assert.equal(flow.setup?.action?.method, "POST");
    assert.equal(flow.enabled, false, "never signed in = off");
    assert.equal(flow.setup_pending, true);
  });
});

describe("POST /api/v2/google-flow/images", () => {
  it("while the extension is off, refuses without running gflow", async () => {
    const res = await post("/api/v2/google-flow/images", { prompt: "a red apple", cwd: "/tmp" });
    assert.equal(res.status, 200);
    const body = await res.json();
    assert.deepEqual({ ok: body.ok, path: body.path }, { ok: false, path: null });
    assert.match(body.detail, /extension is off/);
  });

  it("rejects a body with no prompt", async () => {
    const res = await post("/api/v2/google-flow/images", { prompt: "", cwd: "/tmp" });
    assert.equal(res.status, 400);
  });
});
