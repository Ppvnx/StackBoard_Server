/**
 * Slack Web API pacing (lib/slack_rate), the math behind `slackFetch`.
 *
 * Pinned because the only other way to verify it is to hit Slack and watch for
 * 429s, and because that is exactly how it was found: the activity poll's DM
 * step fired one `conversations.history` per DM back-to-back, Slack began
 * answering 429 around call 270 of 418, and the caller's bare
 * `catch { continue }` reported every throttled DM as idle. A group DM at index
 * 412 sat three days stale with its row marked read.
 */
import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  DEFAULT_RATE_PER_MIN,
  RATE_PER_MIN,
  backoff,
  claimSlot,
  methodOf,
} from "../lib/slack_rate.mjs";

const HISTORY = "conversations.history";
const GAP = 60_000 / RATE_PER_MIN[HISTORY]; // 1200ms at 50/min

describe("slack rate pacing", () => {
  it("names the method the limit belongs to", () => {
    assert.equal(methodOf("https://slack.com/api/conversations.history?channel=C1"), HISTORY);
    assert.equal(methodOf("https://slack.com/api/chat.postMessage"), "chat.postMessage");
  });

  it("spaces same-method calls by the method's documented gap", () => {
    const state = new Map();
    const now = 1_000_000;
    assert.equal(claimSlot(state, HISTORY, now), 0, "first call waits for nothing");
    assert.equal(claimSlot(state, HISTORY, now), GAP);
    assert.equal(claimSlot(state, HISTORY, now), 2 * GAP);
  });

  it("gives concurrent claimers distinct slots", () => {
    // The point of claiming BEFORE awaiting. If the slot were only recorded
    // after the call returned, these three would all read "free now" and fire
    // together — which is the burst that produced the 429s.
    const state = new Map();
    const now = 2_000_000;
    const waits = [0, 0, 0].map(() => claimSlot(state, HISTORY, now));
    assert.deepEqual(waits, [0, GAP, 2 * GAP]);
    assert.equal(new Set(waits).size, 3);
  });

  it("holds the real DM sweep under the documented limit", () => {
    // 418 conversations.history calls — the sweep that broke — now spans
    // 418/50 min instead of arriving in one burst.
    const state = new Map();
    const start = 3_000_000;
    let last = 0;
    for (let i = 0; i < 418; i++) last = claimSlot(state, HISTORY, start);
    const perMin = 418 / ((last + GAP) / 60_000);
    assert.ok(perMin <= RATE_PER_MIN[HISTORY], `paced to ${perMin.toFixed(1)}/min`);
  });

  it("budgets each method separately", () => {
    const state = new Map();
    const now = 4_000_000;
    claimSlot(state, HISTORY, now);
    assert.equal(claimSlot(state, "search.messages", now), 0, "a different limit entirely");
    assert.equal(claimSlot(state, "unknown.method", now), 0);
    assert.equal(
      claimSlot(state, "unknown.method", now),
      60_000 / DEFAULT_RATE_PER_MIN,
      "an unlisted method paces at the conservative Tier-2 rate, not unpaced"
    );
  });

  it("does not bank credit while idle", () => {
    // An hour of quiet must buy ONE immediate call, not an hour's worth of
    // them — `Math.max(now, earliest)` is what drops the stale slot.
    const state = new Map();
    claimSlot(state, HISTORY, 5_000_000);
    const later = 5_000_000 + 3_600_000;
    assert.equal(claimSlot(state, HISTORY, later), 0);
    assert.equal(claimSlot(state, HISTORY, later), GAP);
  });

  it("backs the whole method off past retry-after on a 429", () => {
    const state = new Map();
    const now = 6_000_000;
    claimSlot(state, HISTORY, now);
    assert.equal(backoff(state, HISTORY, "10", now), 10_250, "Slack's figure plus a margin");
    // A call already queued behind the throttled one waits it out too, rather
    // than marching into the same wall one gap later.
    assert.equal(claimSlot(state, HISTORY, now), 10_000 + GAP);
  });

  it("falls back to a second when Slack sends no usable retry-after", () => {
    const state = new Map();
    assert.equal(backoff(state, HISTORY, null, 7_000_000), 1_250);
    assert.equal(backoff(state, HISTORY, "", 7_000_000), 1_250);
  });
});
