/**
 * The task page's link to the Slack thread a PR's review was asked in
 * (lib/slack_activity `prReviewThread` → `GET /api/v2/tasks/{id}/ci`).
 *
 * A review channel driven by a Workflow Builder form posts under the workflow's
 * own identity, so the trigger hands back no ts and `pr_ask_review.slack_url`
 * stays null — every PR asked that way had NO link to its thread anywhere in
 * the UI. The thread is found in the activity feed by the PR url inside it, and
 * the url boundary is the part that can silently point at the wrong PR:
 * `…/pull/75` is a prefix of `…/pull/751`.
 */
import assert from "node:assert/strict";
import Database from "better-sqlite3";
import { after, before, describe, it } from "node:test";
import { api, DB_PATH, startHost, stopHost } from "./helpers/host.mjs";
import { seedTask } from "./helpers/seed.mjs";

const PR = "https://github.com/Acme/widgets/pull/75";
const LONGER = `${PR}1`;

function seedChannelThread(url, { ts, permalink }) {
  const db = new Database(DB_PATH);
  try {
    db.prepare(
      `INSERT INTO slack_activity
         (dedup_key, kind, channel, channel_name, text, permalink, ts, thread_ts, messages, created_at)
       VALUES (?, 'channel', 'C0REVIEW', 'pr-reviews', '', ?, ?, ?, ?, ?)`
    ).run(
      `C0REVIEW:${ts}`,
      permalink,
      ts,
      ts,
      JSON.stringify([{ text: `*PR link*\n<${url}|${url}>` }]),
      Number(ts.split(".")[0])
    );
  } finally {
    db.close();
  }
}

describe("a PR's review thread", () => {
  let taskId;

  before(async () => {
    await startHost();
    // The longer-numbered PR's thread is seeded NEWEST, so a prefix match would
    // win the ORDER BY and hand the task page the wrong thread.
    seedChannelThread(PR, { ts: "1795000001.000100", permalink: "https://x.slack.com/archives/C0REVIEW/p1795000001000100" });
    seedChannelThread(LONGER, { ts: "1795000002.000100", permalink: "https://x.slack.com/archives/C0REVIEW/p1795000002000100" });
    taskId = (await seedTask({ title: "PR review thread fixture" })).id;
    await api(`/api/v2/tasks/${taskId}/prs`, {
      method: "POST",
      body: JSON.stringify({ url: PR }),
    });
  });

  after(async () => {
    await stopHost();
  });

  it("links the thread whose message carries this PR's url", async () => {
    const ci = await api(`/api/v2/tasks/${taskId}/ci`);
    const pr = ci.prs.find((p) => p.url === PR);
    assert.ok(pr, "the attached PR is in the task's CI status");
    assert.equal(
      pr.ask_review_slack_url,
      "https://x.slack.com/archives/C0REVIEW/p1795000001000100",
      "the thread for …/pull/751 must not answer for …/pull/75"
    );
    assert.equal(pr.ask_review_channel, "#pr-reviews");
  });
});
