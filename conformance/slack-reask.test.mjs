/**
 * The action-item proposer's re-ask gate (lib/slack_reask).
 *
 * Pinned on its own because both failure modes are SILENT: a gate that never
 * re-opens means a re-review request asked in a DM is never shown to the model
 * at all (the bug this fixed — a DM is one `slack_activity` row per partner for
 * life, so discovery-only asking asked about it exactly once, ever), and a gate
 * with no recency bound replays a week of never-asked history as fresh action
 * items the first time the host boots with the watermark column.
 */
import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  SLACK_REASK_WINDOW_SEC,
  shouldAskSlackConversation,
} from "../lib/slack_reask.mjs";

const NOW = 1_791_300_000;
const ask = (c) => shouldAskSlackConversation({ discovered: false, now: NOW, ...c });

describe("slack re-ask gate", () => {
  it("asks about a conversation the poll just discovered, however old", () => {
    assert.equal(
      ask({ newestTs: String(NOW - 30 * 86400), proposedTs: null, discovered: true }),
      true,
      "discovery has no recency bound — that is the behaviour it had before the watermark"
    );
  });

  it("re-asks when somebody added a message past the watermark", () => {
    // The whole bug: the DM row existed, so the message never reached the model.
    assert.equal(ask({ newestTs: String(NOW - 60), proposedTs: String(NOW - 3600) }), true);
  });

  it("does not re-ask a conversation whose newest message is already shown", () => {
    const ts = String(NOW - 60);
    assert.equal(ask({ newestTs: ts, proposedTs: ts }), false, "equal is seen");
    assert.equal(ask({ newestTs: ts, proposedTs: String(NOW - 10) }), false);
  });

  it("does not re-ask a stale thread, watermark or not", () => {
    // Without this every pre-existing row — all NULL watermarks — reads as
    // never-asked and the upgrade replays seven days of Slack as action items.
    const stale = String(NOW - SLACK_REASK_WINDOW_SEC - 1);
    assert.equal(ask({ newestTs: stale, proposedTs: null }), false);
    assert.equal(ask({ newestTs: stale, proposedTs: String(NOW - 10 * 86400) }), false);
    // The boundary itself is inside the window.
    assert.equal(ask({ newestTs: String(NOW - SLACK_REASK_WINDOW_SEC), proposedTs: null }), true);
  });

  it("keeps offering a never-asked row the discovering pass never reached", () => {
    // SLACK_MAX_PER_PASS cut the backfill off: 25 threads discovered in one
    // pass, 10 asked, and `discovered` does not survive the pass — so without
    // this the other 15 are orphaned the moment they age out of the re-ask
    // window. 12 review requests in #infra-integrations-pr-reviews were.
    const week = 7 * 86400;
    const stale = String(NOW - 3 * 86400);
    assert.equal(ask({ newestTs: stale, proposedTs: null, backfillSec: week }), true);
    // Only a row nothing has EVER been asked about: a watermark means the model
    // has seen these messages, and a day-old answer is not re-bought.
    assert.equal(
      ask({ newestTs: stale, proposedTs: String(NOW - 4 * 86400), backfillSec: week }),
      false
    );
    // …and never past what the fetcher itself pulls, so nothing replays that
    // the feed is not already re-discovering.
    assert.equal(ask({ newestTs: String(NOW - week - 1), proposedTs: null, backfillSec: week }), false);
  });

  it("says no when nobody else has written", () => {
    // `newestTs` is the newest message that is NOT the user's own; "0" means the
    // transcript is theirs alone, which is nobody asking them anything.
    assert.equal(ask({ newestTs: "0", proposedTs: null }), false);
    assert.equal(ask({ newestTs: null, proposedTs: null, discovered: true }), false);
  });
});
