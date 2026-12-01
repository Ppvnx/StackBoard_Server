// A daemon retire resumes EXACTLY the ordinary working sessions it dropped —
// the one exception to "the server never resumes a conversation by itself".
// Every other dropped run stays stopped, as a user Stop would leave it.
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { retireResumeTitle } from "../lib/retire_resume.mjs";

const WORKING = ["in_progress", "in_testing"];
const run = (over = {}) => ({ role: null, claude_session_id: "run-title", ...over });
const task = (over = {}) => ({
  archived: false,
  orchestrator: null,
  auto_resume_suppressed: false,
  column_id: "in_progress",
  claude_session_id: "abc-1457-s3-table-actual-deletion",
  ...over,
});

describe("retireResumeTitle", () => {
  it("resumes an ordinary working session by the task's canonical title", () => {
    assert.equal(retireResumeTitle(run(), task(), WORKING), "abc-1457-s3-table-actual-deletion");
    assert.equal(retireResumeTitle(run({ role: "worker" }), task({ column_id: "in_testing" }), WORKING), "abc-1457-s3-table-actual-deletion");
  });
  it("falls back to the run's own transcript id, and gives up with neither", () => {
    assert.equal(retireResumeTitle(run(), task({ claude_session_id: null }), WORKING), "run-title");
    assert.equal(retireResumeTitle(run({ claude_session_id: null }), task({ claude_session_id: "" }), WORKING), null);
  });
  it("leaves a task parked by an explicit Stop alone", () => {
    assert.equal(retireResumeTitle(run(), task({ auto_resume_suppressed: true }), WORKING), null);
    assert.equal(retireResumeTitle(run(), task({ auto_resume_suppressed: 1 }), WORKING), null);
  });
  it("leaves orchestrator cards to the monitor and service agents to their own lifecycles", () => {
    assert.equal(retireResumeTitle(run(), task({ orchestrator: '{"kind":"child"}' }), WORKING), null);
    for (const role of ["pr_reviewer", "verifier", "researcher", "keeper", "meeting", "pr_review", "slack_reply"])
      assert.equal(retireResumeTitle(run({ role }), task(), WORKING), null, role);
  });
  it("only brings back sessions that were WORKING — a parked column was idle", () => {
    for (const column_id of ["in_review", "awaiting_feedback", "awaiting_user_action", "backlog", "done"])
      assert.equal(retireResumeTitle(run(), task({ column_id }), WORKING), null, column_id);
  });
  it("never resumes an archived task, and tolerates missing rows", () => {
    assert.equal(retireResumeTitle(run(), task({ archived: true }), WORKING), null);
    assert.equal(retireResumeTitle(undefined, task(), WORKING), null);
    assert.equal(retireResumeTitle(run(), undefined, WORKING), null);
  });
});
