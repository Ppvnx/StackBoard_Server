/**
 * The Google AI Studio gauge — what the Status page and the nav rail draw.
 *
 * The bar is Google's spend report (a budget's Pub/Sub notification: cost,
 * budget and currency, all Google's); the one estimate — StackBoard's own count
 * of calls made SINCE the report — rides in the detail line, labelled, and is
 * never added into the bar. Nothing is typed in by anyone, which is the whole
 * contract: a generic install with a Google connection gets the same honest
 * gauge in any currency.
 *
 * Against the PURE LEAF, not the host: reaching it through
 * `/api/v2/status/usage` means seeding `oneshot_run`, and those rows bill a day
 * in the shared test host's ledger, which breaks the Costs page's own test.
 */
import assert from "node:assert/strict";
import { describe, it } from "node:test";
import { geminiCreditSeat } from "../lib/gemini_credits.mjs";

const MONTH = new Date(2026, 10, 1).getTime(); // Nov 1, local
const NEXT = new Date(2026, 11, 1).getTime();
const NOW = new Date(2026, 10, 8, 14, 0).getTime();
const PACIFIC_NOV_1 = Date.parse("2026-11-01T07:00:00Z"); // Google's month starts here
const AT = new Date(2026, 10, 8, 9, 30).getTime();

const report = (extra = {}) => ({
  cost: 0.42,
  budget: 11,
  currency: "CAD",
  intervalStartMs: PACIFIC_NOV_1,
  at: AT,
  ...extra,
});
/** `spendSince` records which window it was asked for, so a test can see the
 *  estimate covers exactly what Google has not reported. */
const gauge = (rep, usdSince = 0, connected = true) => {
  const asked = [];
  const seats = geminiCreditSeat({
    connected,
    report: rep,
    spendSince: (from) => (asked.push(from), usdSince),
    now: NOW,
    monthStartMs: MONTH,
    nextMonthMs: NEXT,
  });
  return { seats, asked, bucket: seats[0]?.buckets[0] };
};
const time = (at) => new Date(at).toLocaleTimeString("en-US", { hour: "numeric", minute: "2-digit" });

describe("the Google AI Studio gauge", () => {
  it("draws nothing without a connection", () => {
    assert.deepEqual(gauge(report(), 1, false).seats, []);
  });

  it("is Google's spend against Google's budget, in Google's currency", () => {
    const { seats, bucket } = gauge(report());
    assert.equal(seats[0].label, "Google AI Studio");
    assert.equal(bucket.label, "CA$0.42 of CA$11.00");
    assert.ok(Math.abs(bucket.utilization - (0.42 / 11) * 100) < 1e-9);
    assert.equal(bucket.detail, `Google ${time(AT)}`);
    assert.equal(bucket.resetsAt, new Date(NEXT).toISOString());
  });

  it("counts StackBoard's estimate only from Google's report on — and never into the bar", () => {
    const { bucket, asked } = gauge(report(), 0.031);
    assert.deepEqual(asked, [AT], "the estimate covers what Google has not reported, nothing before");
    assert.equal(bucket.label, "CA$0.42 of CA$11.00", "the bar stays Google's");
    assert.equal(bucket.detail, `Google ${time(AT)} + ~$0.03 since`, "labelled, in the price list's currency");
  });

  it("dates a report from an earlier day, since a bare time would read as today", () => {
    const yesterday = new Date(2026, 10, 7, 20, 15).getTime();
    assert.equal(gauge(report({ at: yesterday })).bucket.detail, `Google Nov 7, ${time(yesterday)}`);
  });

  it("says plainly when Google has not reported this month yet", () => {
    for (const rep of [null, report({ intervalStartMs: Date.parse("2026-10-01T07:00:00Z") })]) {
      const { bucket, asked } = gauge(rep, 0.08);
      assert.deepEqual(asked, [MONTH], "the estimate then covers the whole month");
      assert.equal(bucket.label, "~$0.08 this month");
      assert.equal(bucket.utilization, 0, "no budget of Google's to fill against");
      assert.equal(bucket.detail, "estimate · waiting for Google's first report");
    }
  });

  it("stops the bar at the end of the bar when spend passes the budget", () => {
    const { bucket } = gauge(report({ cost: 12.5 }));
    assert.equal(bucket.utilization, 100);
    assert.equal(bucket.label, "CA$12.50 of CA$11.00", "the dollars still say it went over");
  });

  it("works in any currency Google reports — none is assumed", () => {
    assert.equal(gauge(report({ currency: "EUR", cost: 3, budget: 20 })).bucket.label, "€3.00 of €20.00");
    assert.equal(gauge(report({ currency: "USD", cost: 3, budget: 20 })).bucket.label, "$3.00 of $20.00");
  });
});
