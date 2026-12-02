import { strict as assert } from "node:assert";
import test from "node:test";
import { withAgentSuffix } from "../lib/agent_suffix.ts";

test("the badge is one paragraph after the body", () => {
  assert.equal(withAgentSuffix("ship it", "🤖 by a robot"), "ship it\n\n🤖 by a robot");
});

test("a blank badge leaves the body exactly as it is", () => {
  assert.equal(withAgentSuffix("ship it\n", "  "), "ship it\n");
  assert.equal(withAgentSuffix("ship it", undefined), "ship it");
});

test("a body that already ends with the badge isn't doubled", () => {
  const once = withAgentSuffix("ship it", "🤖 by a robot");
  assert.equal(withAgentSuffix(once, "🤖 by a robot"), once);
  // The model wrote it itself, on one line rather than two.
  assert.equal(withAgentSuffix("ship it\n🤖 by a robot", "🤖 by a robot"), "ship it\n🤖 by a robot");
});

test("an empty body IS the badge — an approve with no words", () => {
  assert.equal(withAgentSuffix("", "🤖 by a robot"), "🤖 by a robot");
  assert.equal(withAgentSuffix("   \n", "🤖 by a robot"), "🤖 by a robot");
});

test("{me} is whoever the send goes out as", () => {
  assert.equal(withAgentSuffix("ship it", "🤖 Reviewed by {me}", "@octo"), "ship it\n\n🤖 Reviewed by @octo");
  assert.equal(
    withAgentSuffix("ship it", ":claude: Reviewed by {me} :stackboard:", "@pat"),
    "ship it\n\n:claude: Reviewed by @pat :stackboard:"
  );
  // A suffix the user typed without the placeholder is theirs, untouched.
  assert.equal(withAgentSuffix("ship it", "🤖 Reviewed by @someone", "@octo"), "ship it\n\n🤖 Reviewed by @someone");
});

test("{me} with nobody to name goes, and takes its dangling `by` with it", () => {
  assert.equal(withAgentSuffix("ship it", "🤖 Reviewed by {me}"), "ship it\n\n🤖 Reviewed");
  assert.equal(withAgentSuffix("ship it", "🤖 Reviewed by {me}", "  "), "ship it\n\n🤖 Reviewed");
  assert.equal(
    withAgentSuffix("ship it", ":claude: Reviewed by {me} :stackboard:", null),
    "ship it\n\n:claude: Reviewed :stackboard:"
  );
  // A suffix that is ONLY the placeholder becomes no badge at all.
  assert.equal(withAgentSuffix("ship it", "{me}"), "ship it");
});

test("a body already carrying the FILLED badge isn't doubled", () => {
  const once = withAgentSuffix("ship it", "🤖 Reviewed by {me}", "@octo");
  assert.equal(withAgentSuffix(once, "🤖 Reviewed by {me}", "@octo"), once);
});
