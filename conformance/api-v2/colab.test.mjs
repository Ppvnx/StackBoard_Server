/**
 * The v2 colab group: the Colab extension's Connect button.
 *
 * Connect opens a browser on the machine running the host, so the only POST
 * exercised is the one this harness makes safe by construction: its settings
 * carry no Google OAuth client, and Connect answers before opening anything.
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

describe("POST /api/v2/colab/connect", () => {
  it("without a Google OAuth client, says where to add one instead of opening a browser", async () => {
    const res = await fetch(`${host.baseUrl}/api/v2/colab/connect`, { method: "POST" });
    assert.equal(res.status, 200);
    const body = await res.json();
    assert.equal(body.ok, false);
    assert.match(body.detail, /Settings → Google/);
  });

  it("is what the colab extension's setup step calls, and the step gates it", async () => {
    const items = (await (await fetch(`${host.baseUrl}/api/v2/extensions`)).json()).items;
    const colab = items.find((e) => e.id === "colab");
    assert.ok(colab, "colab is a bundled extension");
    assert.equal(colab.setup?.action?.path, "/api/v2/colab/connect");
    assert.equal(colab.setup?.action?.method, "POST");
    assert.equal(colab.enabled, false, "never connected = off");
    assert.equal(colab.setup_pending, true);
  });
});

describe("GET /api/google/oauth/callback — a Colab state", () => {
  it("that no Connect is waiting on writes nothing and says so", async () => {
    const res = await fetch(`${host.baseUrl}/api/google/oauth/callback?state=colab:forged&code=x`);
    assert.equal(res.status, 400);
    assert.match(await res.text(), /Colab was not connected[\s\S]*not started from StackBoard/);
  });
});
