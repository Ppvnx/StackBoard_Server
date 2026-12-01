/**
 * `sweepRepliedGmailItems` (lib/action_items): a pending `reply` action item the
 * user answered in Gmail THEMSELVES resolves itself, so accepting it later
 * cannot spawn the email_reply agent to send a second answer. The Gmail twin of
 * the Slack sweep, and the decision is mirrored here (the
 * test/jira-sync-candidates.test.mjs precedent) because it reads two different
 * clocks: GmailMessage.date is epoch MILLIseconds, action_item.created_at is
 * seconds. A divergence here means the rule moved.
 */
import { test } from "node:test";
import assert from "node:assert/strict";

/** Kept identical to the predicate in sweepRepliedGmailItems. */
const replied = ({ msgs, askId, createdAt }) => {
  const asked = msgs.find((m) => m.id === askId)?.date || createdAt * 1000;
  return msgs.some((m) => m.mine && m.date > asked);
};

const T = Date.UTC(2026, 9, 22, 12, 0, 0); // the ask
const msgs = [
  { id: "m0", mine: true, date: T - 60_000 }, // my message BEFORE the ask
  { id: "m1", mine: false, date: T }, // the ask itself
];
const createdAt = Math.floor(T / 1000);

test("my reply after the asking message closes the item", () => {
  assert.equal(replied({ msgs: [...msgs, { id: "m2", mine: true, date: T + 60_000 }], askId: "m1", createdAt }), true);
});

test("my message from BEFORE the ask does not", () => {
  assert.equal(replied({ msgs, askId: "m1", createdAt }), false);
});

test("somebody else's later message does not", () => {
  assert.equal(replied({ msgs: [...msgs, { id: "m2", mine: false, date: T + 60_000 }], askId: "m1", createdAt }), false);
});

test("an asking message that aged out of the thread falls back to created_at — in SECONDS", () => {
  // The fallback is the item's own created_at, which is seconds: forget the ×1000
  // and every stored message looks newer than it, closing items nobody answered.
  const aged = [{ id: "m9", mine: true, date: T - 60_000 }]; // mine, but BEFORE the ask
  assert.equal(replied({ msgs: aged, askId: "gone", createdAt }), false);
  assert.equal(
    replied({ msgs: [{ id: "m9", mine: true, date: T + 60_000 }], askId: "gone", createdAt }),
    true
  );
});
