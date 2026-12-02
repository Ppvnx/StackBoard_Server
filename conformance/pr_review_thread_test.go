//go:build conformance

package conformance_test

// The task page's link to the Slack thread a PR's review was asked in (`GET /api/v2/tasks/{id}/ci`).
// A review channel driven by a Workflow Builder form posts under the workflow's own identity, so the
// trigger hands back no ts and `pr_ask_review.slack_url` stays null. The thread is found in the
// activity feed by the PR url inside it, and the url boundary is the part that can silently point at
// the wrong PR: `…/pull/75` is a prefix of `…/pull/751`.

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

func prReviewThreadSeed(t *testing.T, url, ts, permalink string) {
	t.Helper()
	msgs, _ := json.Marshal(A{J{"text": fmt.Sprintf("*PR link*\n<%s|%s>", url, url)}})
	sec, _ := strconv.Atoi(strings.Split(ts, ".")[0])
	Exec(t, `INSERT INTO slack_activity
	           (dedup_key, kind, channel, channel_name, text, permalink, ts, thread_ts, messages, created_at)
	         VALUES (?, 'channel', 'C0REVIEW', 'pr-reviews', '', ?, ?, ?, ?, ?)`,
		"C0REVIEW:"+ts, permalink, ts, ts, string(msgs), sec)
}

func TestPrReviewThread(t *testing.T) {
	const pr = "https://github.com/Acme/widgets/pull/75"
	t.Run("a PR's review thread", func(t *testing.T) {
		// The longer-numbered PR's thread is seeded NEWEST, so a prefix match would win the ORDER BY
		// and hand the task page the wrong thread.
		prReviewThreadSeed(t, pr, "1795000001.000100", "https://x.slack.com/archives/C0REVIEW/p1795000001000100")
		prReviewThreadSeed(t, pr+"1", "1795000002.000100", "https://x.slack.com/archives/C0REVIEW/p1795000002000100")
		task := SeedTask(t, "PR review thread fixture").Get("id").Int()
		API(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/prs", task), J{"url": pr})

		t.Run("links the thread whose message carries this PR's url", func(t *testing.T) {
			ci := Get(t, fmt.Sprintf("/api/v2/tasks/%d/ci", task))
			p := ci.Get("prs").Find(func(p V) bool { return p.Get("url").Str() == pr })
			True(t, !p.Null(), "the attached PR is in the task's CI status")
			Eq(t, p.Get("ask_review_slack_url"), "https://x.slack.com/archives/C0REVIEW/p1795000001000100",
				"the thread for …/pull/751 must not answer for …/pull/75")
			Eq(t, p.Get("ask_review_channel"), "#pr-reviews")
		})
	})
}
