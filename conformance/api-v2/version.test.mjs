/**
 * The worked endpoint for the /api/v2 kit (M0-F6, D6): GET /api/v2/version.
 *
 * This is the end-to-end half of the card — the static conventions checks live
 * in conventions.test.mjs. It runs against the isolated harness host, so a 200
 * here is not just "the route answered": the route wrapper validated the real
 * payload against `versionSchema` before shipping it, and a mismatch would have
 * been a 500. The assertions below then check that what arrived is domain data.
 */
import assert from "node:assert/strict";
import { after, before, describe, it } from "node:test";
import { BASE_URL, startHost, stopHost } from "../helpers/host.mjs";

/** The presentation check's pattern, applied to a LIVE payload's keys. */
const PRESENTATION = /display|formatted|_html|_text/i;

describe("GET /api/v2/version", () => {
  let host;
  let status;
  let body;

  before(async () => {
    host = await startHost();
    const res = await fetch(`${BASE_URL}/api/v2/version`);
    status = res.status;
    body = await res.json();
  });

  after(async () => {
    await stopHost(host);
  });

  it("validates against its declared schema", () => {
    // A payload that missed versionSchema would come back 500 from the wrapper,
    // carrying the failing paths — so surface them if that happens.
    assert.equal(status, 200, `expected 200, got ${status}: ${JSON.stringify(body)}`);
  });

  it("returns exactly the declared fields", () => {
    // zod strips what a schema does not declare, so the response can only ever
    // carry the documented surface — no stray internals leak through.
    assert.deepEqual(Object.keys(body).sort(), ["behind", "comparable", "upstream"]);
  });

  it("returns the upstream comparison as domain facts", () => {
    assert.ok(
      Number.isInteger(body.behind) && body.behind >= 0,
      `behind should be a non-negative integer, got ${JSON.stringify(body.behind)}`
    );
    assert.equal(typeof body.upstream, "string");
    assert.ok(body.upstream.length > 0);
    assert.equal(typeof body.comparable, "boolean");
  });

  it("omits `available` — the client computes it from `behind`", () => {
    assert.ok(
      !("available" in body),
      "`available` is exactly `behind > 0`; a derivable flag is presentation, not domain data"
    );
  });

  it("carries no presentation-shaped field", () => {
    const bad = Object.keys(body).filter((k) => PRESENTATION.test(k));
    assert.deepEqual(bad, [], `presentation-shaped key(s) on a live v2 payload: ${bad.join(", ")}`);
  });

  it("is the only /api/version — the legacy route is retired", async () => {
    // M1-F22 deleted it, and `available` went with it: a client computes
    // `behind > 0` for itself.
    const res = await fetch(`${BASE_URL}/api/version`);
    assert.equal(res.status, 404);
  });
});
