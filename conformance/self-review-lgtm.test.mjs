/**
 * The self-LGTM loop the Focus page's **Quick Post** button closes.
 *
 * One click posts a COMMENT (GitHub refuses an `approve` on your own PR), the
 * poller stores it on `pr_snapshot`, and `lib/priority.ts` reads it back
 * through `isSelfReviewed` — so the row that said "you have not LGTM'd it"
 * stops saying so. These are the two ends of that loop: the word the button
 * posts has to be one the check matches, and a commit landing after it has to
 * un-review the PR again (else a push during review would ship unread).
 */
import assert from "node:assert/strict";
import { describe, it } from "node:test";
import { buildSelfReviewRegex, isSelfReviewed } from "../lib/self_review.ts";

const ME = "octocat";
// The shipped `settings.slack.self_review_words`.
const re = buildSelfReviewRegex(["lgtm", "self-review"]);

describe("a self-review is a comment carrying the word", () => {
  it("counts the comment the Quick Post button posts", () => {
    assert.equal(
      isSelfReviewed(
        { comments: [{ author: { login: ME }, body: "LGTM", createdAt: "2026-10-22T10:00:00Z" }] },
        ME,
        re
      ),
      true
    );
  });

  it("does not count someone else saying it", () => {
    assert.equal(
      isSelfReviewed(
        { comments: [{ author: { login: "someone" }, body: "LGTM", createdAt: "2026-10-22T10:00:00Z" }] },
        ME,
        re
      ),
      false
    );
  });

  it("does not count an unrelated comment of yours", () => {
    assert.equal(
      isSelfReviewed(
        { comments: [{ author: { login: ME }, body: "rebased", createdAt: "2026-10-22T10:00:00Z" }] },
        ME,
        re
      ),
      false
    );
  });

  it("is undone by a commit that lands after it", () => {
    const pr = {
      comments: [{ author: { login: ME }, body: "LGTM", createdAt: "2026-10-22T10:00:00Z" }],
      lastCommitAt: "2026-10-22T11:00:00Z",
    };
    assert.equal(isSelfReviewed(pr, ME, re), false, "new code is unreviewed code");
    pr.lastCommitAt = "2026-10-22T09:00:00Z";
    assert.equal(isSelfReviewed(pr, ME, re), true);
  });

  it("cannot tell without a login — which the caller must read as unknown", () => {
    assert.equal(
      isSelfReviewed(
        { comments: [{ author: { login: ME }, body: "LGTM", createdAt: "2026-10-22T10:00:00Z" }] },
        null,
        re
      ),
      false
    );
  });
});
