/**
 * The Blocked lane: the third Awaiting column, and the only one whose REASON is
 * part of the move.
 *
 * Blocked means "stuck on something neither the agent nor the user can do" —
 * next to Awaiting Answers (the agent asked YOU something) and Awaiting User
 * Action (you can do the next step). Because the status alone does not say
 * WHICH outside thing is in the way, a move into it carries an optional reason
 * which the host keeps on the card AND mirrors onto the Jira ticket.
 *
 * Two halves, matching where the logic lives:
 *
 *   - `blockedCommentBody` (`lib/blocked_comment.ts`), the pure leaf deciding
 *     whether there is a comment to post at all.
 *   - the write path over `/api/v2`, which is where "a human's reason is kept
 *     for `blocked` and dropped everywhere else" is actually observable. The
 *     harness host has no Jira configured, so the comment itself is a no-op
 *     here — the same deliberate gap `jira-update-queue.test.mjs` documents.
 */
import assert from "node:assert/strict";
import { after, before, describe, it } from "node:test";
import { api, startHost, stopHost } from "./helpers/host.mjs";
import { seedTask } from "./helpers/seed.mjs";
import { blockedCommentBody } from "../lib/blocked_comment.ts";

const TEMPLATE = "Blocked due to: {reason}";

describe("the Blocked lane", () => {
  describe("blockedCommentBody", () => {
    it("renders the template with the reason", () => {
      assert.equal(
        blockedCommentBody("waiting on OPS-412", TEMPLATE),
        "Blocked due to: waiting on OPS-412"
      );
    });

    it("posts nothing without a reason — the reason is optional, the comment follows it", () => {
      assert.equal(blockedCommentBody(undefined, TEMPLATE), "");
      assert.equal(blockedCommentBody("   ", TEMPLATE), "");
    });

    it("posts nothing when the template is cleared — that is how the feature is turned off", () => {
      assert.equal(blockedCommentBody("waiting on OPS-412", ""), "");
      assert.equal(blockedCommentBody("waiting on OPS-412", "   "), "");
    });

    it("still posts a template that omits {reason} — 'just say it is blocked'", () => {
      assert.equal(blockedCommentBody("anything", "This is parked."), "This is parked.");
    });
  });

  describe("PATCH /api/v2/tasks/{id}", () => {
    let booted = false;
    before(async () => {
      booted = await startHost();
    });
    after(async () => {
      if (booted) await stopHost();
    });

    it("keeps a human's reason for blocked, as the card's own verdict", async () => {
      const task = await seedTask({ title: "blocked with a reason" });
      await api(`/api/v2/tasks/${task.id}`, {
        method: "PATCH",
        body: JSON.stringify({
          column_id: "blocked",
          column_reason: "waiting on the platform team (OPS-412)",
        }),
      });
      const updated = await api(`/api/v2/tasks/${task.id}`);
      assert.equal(updated.column_id, "blocked");
      assert.equal(updated.judge_last_reason, "waiting on the platform team (OPS-412)");
      assert.equal(updated.judge_last_source, "user");
    });

    it("moves with no verdict when no reason is given — the reason is optional", async () => {
      const task = await seedTask({ title: "blocked, reason-less" });
      await api(`/api/v2/tasks/${task.id}`, {
        method: "PATCH",
        body: JSON.stringify({ column_id: "blocked" }),
      });
      const updated = await api(`/api/v2/tasks/${task.id}`);
      assert.equal(updated.column_id, "blocked");
      assert.equal(updated.judge_last_reason, null);
    });

    it("still ignores a human's reason on every other column", async () => {
      const task = await seedTask({ title: "not blocked" });
      await api(`/api/v2/tasks/${task.id}`, {
        method: "PATCH",
        body: JSON.stringify({ column_id: "in_review", column_reason: "should not stick" }),
      });
      const updated = await api(`/api/v2/tasks/${task.id}`);
      assert.equal(updated.column_id, "in_review");
      assert.equal(updated.judge_last_reason, null);
    });
  });
});
