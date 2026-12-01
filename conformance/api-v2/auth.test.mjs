/**
 * The host's token gate (scripts/host-gate.mjs → lib/host_auth.mjs) and the
 * sign-in requests that hand a device its token (lib/sign_in_requests.ts).
 *
 * The harness host runs under the real supervisor, so the gate here is the
 * preload production runs. "Another machine" is simulated the way the LAN TLS
 * proxy names one: `x-stackboard-remote` on a loopback request — the one place
 * the gate believes a header over the socket.
 */
import assert from "node:assert/strict";
import http from "node:http";
import { after, before, describe, it } from "node:test";
import { BASE_URL, startHost, stopHost } from "../helpers/host.mjs";

const LAN = { "x-stackboard-remote": "192.0.2.10" }; // TEST-NET-1: never this machine

async function call(method, path, { headers = {}, body } = {}) {
  const res = await fetch(`${BASE_URL}${path}`, {
    method,
    headers: { ...headers, ...(body ? { "content-type": "application/json" } : {}) },
    body: body ? JSON.stringify(body) : undefined,
  });
  const text = await res.text();
  let json = null;
  try {
    json = JSON.parse(text);
  } catch {
    /* not json */
  }
  return { status: res.status, body: json, text };
}

const bearer = (token) => ({ ...LAN, authorization: `Bearer ${token}` });

/** An upgrade request's status line, as the gate answers it. */
function upgradeStatus(path, headers) {
  return new Promise((resolve, reject) => {
    const req = http.request(`${BASE_URL}${path}`, {
      headers: {
        ...headers,
        connection: "Upgrade",
        upgrade: "websocket",
        "sec-websocket-version": "13",
        "sec-websocket-key": "dGhlIHNhbXBsZSBub25jZQ==",
      },
    });
    req.on("response", (res) => {
      res.resume();
      resolve(res.statusCode);
    });
    req.on("upgrade", (res, socket) => {
      socket.destroy();
      resolve(res.statusCode);
    });
    req.on("error", reject);
    req.end();
  });
}

describe("host token gate", () => {
  let host;
  before(async () => {
    host = await startHost();
  });
  after(async () => {
    await stopHost(host);
  });

  it("lets this machine in with no token", async () => {
    const r = await call("GET", "/api/v2/version");
    assert.equal(r.status, 200, r.text);
  });

  it("refuses another machine without a token, in the v2 error shape", async () => {
    const r = await call("GET", "/api/v2/version", { headers: LAN });
    assert.equal(r.status, 401, r.text);
    assert.equal(r.body?.error?.code, "unauthorized");
  });

  it("refuses a wrong token", async () => {
    const r = await call("GET", "/api/v2/version", { headers: bearer("sbt_nope") });
    assert.equal(r.status, 401);
  });

  it("refuses a terminal WebSocket from another machine before it upgrades", async () => {
    assert.equal(await upgradeStatus("/api/runs/1/ws", LAN), 401);
  });

  it("keeps the front door open: hello", async () => {
    const r = await call("GET", "/api/v2/auth/hello", { headers: LAN });
    assert.equal(r.status, 200, r.text);
    assert.equal(r.body.app, "stackboard");
    assert.equal(typeof r.body.name, "string");
  });

  it("does not open the pending list to another machine", async () => {
    const r = await call("GET", "/api/v2/auth/requests", { headers: LAN });
    assert.equal(r.status, 401);
  });

  it("approve: the device collects a token once, and it works", async () => {
    const created = await call("POST", "/api/v2/auth/requests", { headers: LAN, body: { name: "Test Phone" } });
    assert.equal(created.status, 200, created.text);
    const { id, secret } = created.body;

    const pending = await call("GET", "/api/v2/auth/requests");
    assert.equal(pending.status, 200, pending.text);
    const row = pending.body.requests.find((r) => r.id === id);
    assert.ok(row, "the request is listed for every client");
    assert.equal(row.name, "Test Phone");
    assert.equal(row.address, "192.0.2.10", "the address is the device's, not the proxy's loopback");

    const wrong = await call("GET", `/api/v2/auth/requests/${id}?secret=wrong`, { headers: LAN });
    assert.equal(wrong.status, 404, "a wrong secret is indistinguishable from no request");

    const waiting = await call("GET", `/api/v2/auth/requests/${id}?secret=${secret}`, { headers: LAN });
    assert.deepEqual(waiting.body, { status: "pending" });

    const approved = await call("POST", `/api/v2/auth/requests/${id}`, { body: { decision: "approve" } });
    assert.equal(approved.status, 200, approved.text);
    const again = await call("POST", `/api/v2/auth/requests/${id}`, { body: { decision: "approve" } });
    assert.equal(again.status, 409, "only the first answer counts");

    const collected = await call("GET", `/api/v2/auth/requests/${id}?secret=${secret}`, { headers: LAN });
    assert.equal(collected.body.status, "approved");
    assert.match(collected.body.token, /^sbt_/);
    const twice = await call("GET", `/api/v2/auth/requests/${id}?secret=${secret}`, { headers: LAN });
    assert.equal(twice.status, 404, "the token is handed over exactly once");

    const in_ = await call("GET", "/api/v2/version", { headers: bearer(collected.body.token) });
    assert.equal(in_.status, 200, in_.text);
  });

  it("deny: the device hears no, and gets nothing", async () => {
    const { body } = await call("POST", "/api/v2/auth/requests", { headers: LAN, body: { name: "Stranger" } });
    const denied = await call("POST", `/api/v2/auth/requests/${body.id}`, { body: { decision: "deny" } });
    assert.equal(denied.status, 200, denied.text);
    const poll = await call("GET", `/api/v2/auth/requests/${body.id}?secret=${body.secret}`, { headers: LAN });
    assert.deepEqual(poll.body, { status: "denied" });
  });

  it("a token minted by hand works until it is revoked", async () => {
    const minted = await call("POST", "/api/v2/auth/tokens", { body: { name: "headless test" } });
    assert.equal(minted.status, 200, minted.text);
    const { id, token } = minted.body;

    const listed = await call("GET", "/api/v2/auth/tokens");
    assert.ok(listed.body.tokens.some((t) => t.id === id && !("token" in t) && !("hash" in t)), "listed, value never");

    assert.equal((await call("GET", "/api/v2/version", { headers: bearer(token) })).status, 200);
    assert.equal((await call("DELETE", `/api/v2/auth/tokens/${id}`)).status, 200);
    assert.equal((await call("GET", "/api/v2/version", { headers: bearer(token) })).status, 401);
    assert.equal((await call("DELETE", `/api/v2/auth/tokens/${id}`)).status, 404);
  });
});
