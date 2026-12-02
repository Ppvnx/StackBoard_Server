/**
 * One notification per standing fault (lib/notify_once.mjs).
 *
 * The bug this file exists for: four health jobs each re-announced hourly for
 * as long as their fault stood, so a board with the gateway, the vault, Okta
 * and NetBird all down produced ~96 rows a day and the hub was unreadable.
 * `createNotification`'s `once` replaced the clock with the UNREAD row itself,
 * and this is the decision behind it — pure, so it needs no host.
 */
import test from "node:test";
import assert from "node:assert/strict";
import { alreadySaid } from "../lib/notify_once.mjs";

const unread = (title) => ({ title, read_at: null });
const read = (title) => ({ title, read_at: 1_700_000_000 });

test("an unread row for the same fault silences the repeat", () => {
  assert.equal(alreadySaid([unread("NetBird is signed out and StackBoard could not renew it (x)")],
    "NetBird is signed out"), true);
  assert.equal(alreadySaid([], "NetBird is signed out"), false);
});

test("the prefix is what matches, because the tail moves", () => {
  // The whole reason this is not the existing identical-title dedup: the count
  // and the error text change on every pass, so no two rows are ever equal.
  const rows = [unread("Agent LLM calls failing — 517 in a row (groomer: fetch failed)")];
  assert.equal(alreadySaid(rows, "Agent LLM calls failing"), true);
});

test("reading it re-arms: a fault that is still down says so again", () => {
  assert.equal(alreadySaid([read("MemEcho is not working — vault unreachable")],
    "MemEcho is not working"), false);
});

test("a different fault of the same type is not silenced", () => {
  // Both SSO credentials notify as `session_crashed`, so matching on the type
  // alone would let a signed-out NetBird hide a signed-out StrongDM.
  const rows = [unread("NetBird is signed out and StackBoard could not renew it (x)")];
  assert.equal(alreadySaid(rows, "StrongDM is signed out"), false);
});

test("a prefix is never a wildcard", () => {
  // `startsWith`, not SQL LIKE: `_` and `%` in a title prefix are literal.
  assert.equal(alreadySaid([unread("MemEcho is not working")], "MemEcho_is not working"), false);
  assert.equal(alreadySaid([unread("MemEcho is not working")], "%"), false);
  assert.equal(alreadySaid([unread("x")], ""), false);
  assert.equal(alreadySaid([null, undefined, { title: null, read_at: null }], "x"), false);
});

// The other half of the rule, and the defect the first version shipped with:
// an unread row suppresses a repeat, so a fault that RECOVERS leaves a row
// standing that silently swallows the next outage of the same thing. The
// host's `clearOnce` marks it read on recovery; this is the predicate that
// makes the difference observable.
test("a recovered fault must leave no row behind, or it swallows the next one", () => {
  const prefix = "NetBird is signed out";
  const row = unread(`${prefix} and StackBoard could not renew it (x)`);

  // While it stands, the repeat is suppressed — which is the point…
  assert.equal(alreadySaid([row], prefix), true);
  // …and the moment it is read (clearOnce, or the user), the NEXT outage
  // announces again.
  assert.equal(alreadySaid([{ ...row, read_at: 1_700_000_000 }], prefix), false);
});
