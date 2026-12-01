// lib/claude_platform_cost.mjs — the Claude Platform spend read, on a fake fetch.
import assert from "node:assert/strict";
import { describe, it } from "node:test";
import { monthSpendUsd } from "../lib/claude_platform_cost.mjs";

const answer = (status, body) => async (url, init) => {
  answer.last = { url: String(url), headers: init.headers };
  return new Response(JSON.stringify(body), { status });
};

describe("monthSpendUsd", () => {
  it("asks for this UTC month on the analytics beta and turns cents into dollars", async () => {
    const usd = await monthSpendUsd(
      "sk-ant-admin-x",
      new Date("2026-11-28T12:00:00Z"),
      answer(200, { data: [{ cost: { amount: "41280.000000" } }, { cost: { amount: "20.500000" } }] })
    );
    assert.ok(Math.abs(usd - 413.005) < 1e-9, String(usd));
    assert.equal(answer.last.url, "https://api.anthropic.com/v1/organizations/analytics/cost?starting_at=2026-11-01T00:00:00.000Z");
    assert.equal(answer.last.headers["x-api-key"], "sk-ant-admin-x");
    assert.equal(answer.last.headers["anthropic-beta"], "analytics-usage-cost-2026-08-24");
  });

  it("throws Anthropic's own message — an inference key is refused", async () => {
    const msg = "The Admin API requires an Admin API key or an organization-scoped API key.";
    await assert.rejects(
      monthSpendUsd("sk-ant-api-x", new Date("2026-11-28T12:00:00Z"), answer(401, { error: { message: msg } })),
      { message: msg }
    );
  });

  it("is zero, unasked, in the month's first hour (an empty range once both ends round down)", async () => {
    const usd = await monthSpendUsd("k", new Date("2026-12-01T00:30:00Z"), () => assert.fail("no request"));
    assert.equal(usd, 0);
  });

  it("is zero when no data has landed yet", async () => {
    assert.equal(await monthSpendUsd("k", new Date("2026-11-02T00:00:00Z"), answer(200, { data: [], data_refreshed_at: null })), 0);
  });
});
