/**
 * `lib/flow_match.mjs` — the `slack.message` trigger's match decision.
 *
 * Why this is the thing pinned: it is the whole gate between "somebody posted
 * in a channel" and "StackBoard spawned a Claude session on a fresh board
 * card". Both failure directions cost real money — a regex that stops matching
 * silently stops the automation, and one that matches everything starts an
 * agent per message — and neither shows up anywhere but here.
 */
import { test } from "node:test";
import assert from "node:assert/strict";

import { flowMatchesSlackMessage } from "../lib/flow_match.mjs";

const msg = (over = {}) => ({ channel: "C123", message: "Integration tests failed", ...over });

test("no conditions at all fires on every message", () => {
  assert.equal(flowMatchesSlackMessage(undefined, msg()), true);
  assert.equal(flowMatchesSlackMessage({}, msg()), true);
});

test("a flow only sees its own channel", () => {
  assert.equal(flowMatchesSlackMessage({ slackChannel: "C123" }, msg()), true);
  // The sweep offers every watched channel's messages to every flow on the
  // event, so without this a second flow fires on a sibling's channel.
  assert.equal(flowMatchesSlackMessage({ slackChannel: "C999" }, msg()), false);
});

test("the regex is case-insensitive and matches anywhere in the body", () => {
  const c = { textRegex: "Integration tests? failed" };
  assert.equal(flowMatchesSlackMessage(c, msg({ message: "FYI: integration test FAILED on main" })), true);
  assert.equal(flowMatchesSlackMessage(c, msg({ message: "deploy succeeded" })), false);
});

test("an unparseable regex matches NOTHING, not everything", () => {
  // The dangerous direction: a typo that fired an agent on every message would
  // be an unbounded spawn loop.
  assert.equal(flowMatchesSlackMessage({ textRegex: "([" }, msg()), false);
});

test("both conditions must hold, and a missing message is not a match", () => {
  const c = { slackChannel: "C123", textRegex: "failed" };
  assert.equal(flowMatchesSlackMessage(c, msg()), true);
  assert.equal(flowMatchesSlackMessage(c, msg({ channel: "C999" })), false);
  assert.equal(flowMatchesSlackMessage(c, { channel: "C123" }), false);
});
