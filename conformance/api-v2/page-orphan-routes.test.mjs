/**
 * Seven v2 routes whose only test requester used to be the React page tests
 * (`test/pages/`). Those tests were deleted with the React UI, and the
 * completeness gate (`completeness.test.mjs`) then flagged these routes as
 * requested by nothing — a v2 route no test hits never has its live response
 * validated against its declared schema.
 *
 * They are host endpoints the native client still uses, so they need a home in
 * the api-v2 suite. Rather than split them across four group files, they are
 * re-homed here as pure API coverage — the assertions are ported verbatim in
 * intent from the deleted page tests (prs / slack / settings / task-detail),
 * minus the page-render half. A 200 from `api()` IS the schema assertion: the
 * route wrapper validates every payload against its declared schema and answers
 * 500 on a miss.
 *
 * Determinism: every request is offline. `github/viewer` asserts the CONTRACT,
 * not a login (gh may or may not be authenticated). `slack/emoji` short-circuits
 * on the empty token. The ssh host is `nonexistent-host.invalid` — the reserved
 * `.invalid` TLD never resolves, so every probe fails fast on the DNS lookup
 * rather than hanging on a connect timeout.
 */
import assert from "node:assert/strict";
import { after, before, describe, it } from "node:test";
import { BASE_URL, api, startHost, stopHost } from "../helpers/host.mjs";
import { seedTask } from "../helpers/seed.mjs";

const SSH_HOST = "nonexistent-host.invalid";

/** Raw request — `api()` throws on non-2xx, and `ok:false` cases are 200s. */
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

const post = (payload) => ({ method: "POST", body: JSON.stringify(payload) });

let host;
let task;

before(async () => {
  host = await startHost();
  task = await seedTask({ title: "orphan-routes fixture" });
});

after(async () => {
  await stopHost(host);
});

describe("routes re-homed from the deleted page tests", () => {
  it("GET /api/v2/github/viewer answers who gh says you are", async () => {
    const viewer = await api("/api/v2/github/viewer");
    assert.deepEqual(Object.keys(viewer), ["login"]);
    assert.ok(
      viewer.login === null || (typeof viewer.login === "string" && viewer.login.length > 0),
      `expected a login or null, got ${JSON.stringify(viewer.login)}`
    );
  });

  it("GET /api/v2/hooks folds the registry, the live command and the disabled list", async () => {
    const { items } = await api("/api/v2/hooks");
    assert.ok(items.length > 0, "the hook registry is empty");
    for (const hook of items) {
      assert.equal(typeof hook.id, "string");
      assert.equal(typeof hook.label, "string");
      assert.equal(typeof hook.command, "string", "command is absent, not just blank");
      assert.equal(typeof hook.essential, "boolean");
      assert.equal(typeof hook.enabled, "boolean");
    }
  });

  it("GET /api/v2/slack/emoji serves an empty collection with no token", async () => {
    const { items } = await api("/api/v2/slack/emoji");
    assert.deepEqual(items, [], "expected no custom emoji on a token-less host");
  });

  it("GET /api/v2/ssh-hosts/{host} answers 200 with ok:false for a host it cannot reach", async () => {
    const { status, body } = await req(`/api/v2/ssh-hosts/${SSH_HOST}`);
    assert.equal(status, 200, "an unreachable host is an ANSWER, not a failed request");
    assert.equal(body.ok, false);
    assert.equal(typeof body.error, "string", "no reason was given for the failure");
    assert.deepEqual(body.tools, {}, "nothing could have been probed on a host that never resolved");
    assert.equal(body.needs_key, false, "'could not resolve hostname' is not an auth failure");
  });

  it("POST /api/v2/ssh-hosts/{host}/tools reports what it installed", async () => {
    const { status, body } = await req(`/api/v2/ssh-hosts/${SSH_HOST}/tools`, post({}));
    assert.equal(status, 200);
    assert.deepEqual(body.installed, [], "nothing is installable on a host that never resolved");
  });

  it("POST /api/v2/ssh-hosts/{host}/key requires a password and reports the outcome", async () => {
    const bad = await req(`/api/v2/ssh-hosts/${SSH_HOST}/key`, post({}));
    assert.equal(bad.status, 400, "a key install with no password is a bad request");
    assert.equal(bad.body.error.code, "invalid_request");

    const { status, body } = await req(`/api/v2/ssh-hosts/${SSH_HOST}/key`, post({ password: "nope" }));
    assert.equal(status, 200, "a refused install is an outcome, not a failed request");
    assert.equal(body.ok, false, "a host that cannot resolve accepted a key install");
    assert.equal(typeof body.error, "string", "no reason was given for the refusal");
  });

  it("GET /api/v2/tasks/{id}/workspace-paths describes the task's workspaces on disk", async () => {
    const { items } = await api(`/api/v2/tasks/${task.id}/workspace-paths`);
    assert.ok(Array.isArray(items), "workspace-paths did not return an items array");
  });
});
