/**
 * The Google AI Studio connection — `/api/v2/google-ai-studio/*`.
 *
 * Neither request here may reach a real Google account: this suite runs on a
 * developer's machine, where gcloud is installed and signed in. So `options` is
 * asked for a login that cannot exist (refused after the LOCAL `gcloud auth
 * list`, before any token is minted), and `connect` is only ever sent bodies the
 * route refuses before it runs a single step. What a real Connect does is proven
 * by running it, not here.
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

const post = (body) =>
  fetch(`${host.baseUrl}/api/v2/google-ai-studio/connect`, {
    method: "POST",
    headers: { "content-type": "application/json" },
    body: JSON.stringify(body),
  });

describe("GET /api/v2/google-ai-studio/options", () => {
  it("never swaps an unknown login for another account's billing and projects", async () => {
    const res = await fetch(
      `${host.baseUrl}/api/v2/google-ai-studio/options?account=${encodeURIComponent("nobody@example.invalid")}`
    );
    const body = await res.json();
    if (res.status === 200) {
      // No gcloud on this machine: the form is told why, with nothing to offer.
      assert.equal(body.available, false);
      assert.ok(body.reason, "says why");
      assert.deepEqual(body.billing_accounts, []);
      assert.deepEqual(body.connection.spend_report, "", "a fresh install is not connected");
    } else {
      assert.equal(res.status, 400, JSON.stringify(body));
      assert.equal(body.error.code, "invalid_request");
      assert.match(body.error.message, /not a gcloud login on this machine/);
    }
  });
});

describe("POST /api/v2/google-ai-studio/connect", () => {
  const good = {
    account: "someone@example.com",
    billing_account: "0123AB-4567CD-89EF01",
    project: null,
    monthly_budget: 10,
    spend_cap: true,
  };

  it("refuses a budget of nothing — the report has to be measured against something", async () => {
    for (const monthly_budget of [0, -5]) {
      const res = await post({ ...good, monthly_budget });
      assert.equal(res.status, 400);
      assert.equal((await res.json()).error.code, "invalid_request");
    }
  });

  it("refuses values that are not what they claim, before running any step", async () => {
    for (const bad of [
      { account: "not-an-email" },
      { account: "a@b.com; curl evil" },
      { billing_account: "my-billing" },
      { project: "Bad Project ID" },
    ]) {
      const res = await post({ ...good, ...bad });
      const body = await res.json();
      assert.equal(res.status, 400, `${JSON.stringify(bad)} → ${JSON.stringify(body)}`);
      assert.equal(body.error.code, "invalid_request");
    }
  });
});

// The switch. Kept in THIS file because the host is shared across test files:
// no other file toggles `google-ai-studio`, so only this one can race the route
// tests above — and this suite is last and runs its own tests one at a time.
// Other files DO rewrite `providers` wholesale (the waterfall test restores the
// list it saved), so each read re-plants our fixtures and re-asserts its premise.
describe("the google-ai-studio switch", { concurrency: 1 }, () => {
  const api = async (path, init = {}) => {
    const res = await fetch(`${host.baseUrl}${path}`, {
      ...init,
      headers: { "content-type": "application/json" },
    });
    return { status: res.status, body: await res.json() };
  };
  const send = (method, path, body) => api(path, { method, body: JSON.stringify(body) });
  const setOn = (enabled) => send("PATCH", "/api/v2/extensions/google-ai-studio", { enabled });
  const off = async () => (await api("/api/v2/launchers")).body.off;

  const GEMINI = "sb-gas-gemini";
  const OTHER = "sb-gas-other";
  const GEM_L = "sb-gas-gemini-launcher";
  const OTHER_L = "sb-gas-other-launcher";
  const ALIAS = "sb-gas-alias";
  const mine = new Set([GEMINI, OTHER]);

  /** Upsert our providers and launchers — only ours: other files add and
   *  remove providers of their own on this host at the same time. */
  const plant = async () => {
    const { providers } = (await api("/api/v2/settings")).body;
    await send("PATCH", "/api/v2/settings", {
      providers: [
        ...providers.filter((p) => !mine.has(p.id)),
        {
          id: GEMINI,
          label: "Gemini",
          type: "openai-api",
          env: { OPENAI_BASE_URL: "https://generativelanguage.googleapis.com/v1beta/openai", OPENAI_API_KEY: "x" },
        },
        { id: OTHER, label: "Other", type: "openai-api", env: { OPENAI_BASE_URL: "https://example.invalid/v1" } },
      ],
    });
    // A 409 is "already there", which is what we want.
    await send("POST", "/api/v2/launchers", { name: GEM_L, provider: GEMINI, model: "gemini-x" });
    await send("POST", "/api/v2/launchers", { name: OTHER_L, provider: OTHER, model: "m" });
    await send("POST", "/api/v2/launchers", { name: ALIAS, waterfall: [GEM_L, OTHER_L] });
  };
  /** `off` read with the switch off and our fixtures in place — twice at most,
   *  since a sibling's wholesale write can land between the PATCH and the GET. */
  const offWhileOff = async () => {
    let o = {};
    for (let i = 0; i < 2 && !o[GEM_L]; i++) {
      await plant();
      await setOn(false);
      o = await off();
    }
    return o;
  };

  before(plant);

  after(async () => {
    await setOn(true);
    for (const n of [ALIAS, GEM_L, OTHER_L]) await api(`/api/v2/launchers/${n}`, { method: "DELETE" });
    const { providers } = (await api("/api/v2/settings")).body;
    await send("PATCH", "/api/v2/settings", { providers: providers.filter((p) => !mine.has(p.id)) });
  });

  it("switches off every launcher on a Gemini API provider, and no other API launcher", async () => {
    await setOn(true);
    assert.equal((await off())[GEM_L], undefined, "on: the Gemini launcher runs");
    const o = await offWhileOff();
    assert.equal(o[GEM_L], "google-ai-studio");
    assert.equal(o[OTHER_L], undefined, "a non-Google API provider belongs to no extension");
    assert.equal(o[ALIAS], undefined, "a waterfall stays on while any member is");
  });

  it("refuses its routes while off", async () => {
    await setOn(false);
    const res = await api("/api/v2/google-ai-studio/options");
    // Not there at all (`owns.api`) — off reads as never built.
    assert.equal(res.status, 404, JSON.stringify(res.body));
    await setOn(true);
  });
});
