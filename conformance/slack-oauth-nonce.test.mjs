// The Slack OAuth handshake's nonce (`lib/slack.ts`).
//
// This is what stands between a page the user happened to visit and a POST to
// `/slack/connected` that silently repoints their Slack at someone else's
// workspace. A pure leaf over one globalThis slot, so it is assertable with no
// host — which is why it is a leaf at all.
import { test } from "node:test";
import assert from "node:assert/strict";

import { mintSlackOauthNonce, consumeSlackOauthNonce } from "../lib/slack_oauth_nonce.mjs";

test("the minted nonce is accepted exactly once", () => {
  const nonce = mintSlackOauthNonce();
  assert.match(nonce, /^[0-9a-f]{32}$/);
  assert.equal(consumeSlackOauthNonce(nonce), true);
  // Consumed whatever the answer — a replayed callback must not be a second
  // chance at the same write.
  assert.equal(consumeSlackOauthNonce(nonce), false);
});

test("a nonce this host did not mint is refused", () => {
  mintSlackOauthNonce();
  assert.equal(consumeSlackOauthNonce("deadbeef"), false);
});

// The regression this file exists for. Burning the nonce on a MISMATCH reads
// like the safer choice and is the opposite: the POST it guards is reachable
// by any page the user has open, so one wrong guess would kill a handshake the
// user is in the middle of. The first end-to-end run did exactly that to
// itself — a hostile POST, then the real callback refused.
test("a wrong guess does not kill the attempt in flight", () => {
  const nonce = mintSlackOauthNonce();
  assert.equal(consumeSlackOauthNonce("wrong"), false);
  assert.equal(consumeSlackOauthNonce(nonce), true, "the real callback still lands");
});

test("an empty state never matches, even with one pending", () => {
  mintSlackOauthNonce();
  assert.equal(consumeSlackOauthNonce(""), false);
});

test("nothing pending refuses everything", () => {
  const nonce = mintSlackOauthNonce();
  consumeSlackOauthNonce(nonce);
  assert.equal(consumeSlackOauthNonce(nonce), false);
});

test("only the newest attempt stands", () => {
  const first = mintSlackOauthNonce();
  const second = mintSlackOauthNonce();
  assert.equal(consumeSlackOauthNonce(first), false, "the abandoned attempt is dead");
  assert.notEqual(first, second);
});
