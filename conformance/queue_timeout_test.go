//go:build conformance

package conformance_test

// What the four review queues do with a row nobody approved or cancelled — `settings.*.on_timeout`.
// `hold` is the default: nothing leaves the queue without an approval, so a row that is already
// overdue stays `pending` through the sweep. `post` fires it. This pins `hold` and `reject`, the two
// branches that do NOT dial out — the posting branch would reach Slack / GitHub / Jira for real.
// The settings go back to `hold` (the default) afterwards: a queue left on `reject` would silently
// cancel every later test's rows.

import (
	"fmt"
	"testing"
	"time"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

func queueTimeoutSet(t *testing.T, value string) {
	t.Helper()
	API(t, "PATCH", "/api/v2/settings", J{
		"slack": J{"send_on_timeout": value, "pr_comment_on_timeout": value},
		"jira":  J{"update_on_timeout": value},
		"gmail": J{"send_on_timeout": value},
	})
}

// queueTimeoutRunCron runs one builtin cron job now and waits for it to leave `running`.
func queueTimeoutRunCron(t *testing.T, key string) {
	t.Helper()
	job := Get(t, "/api/v2/cron-jobs").Get("items").Find(func(j V) bool { return j.Get("key").Str() == key })
	True(t, !job.Null(), "no cron job "+key)
	id := job.Get("id").Int()
	Status(t, Do(t, "POST", fmt.Sprintf("/api/v2/cron-jobs/%d/run", id), nil), 200, "could not start "+key)
	Until(t, key+" to finish", 10*time.Second, func() bool {
		return Get(t, "/api/v2/cron-jobs").Get("items").ByID(id).Get("last_status").Str() != "running"
	})
}

func TestQueueTimeout(t *testing.T) {
	sweeps := []string{"builtin:slack-queue-sweep", "builtin:pr-comment-queue-sweep", "builtin:jira-update-queue-sweep", "builtin:gmail-queue-sweep"}

	t.Run("review queues: on_timeout", func(t *testing.T) {
		// `hold` FIRST, then seed: these rows go in already overdue and the per-minute sweeps run on
		// their own, so whatever policy is live between the seed and the first assertion is the one
		// that gets to them. `hold` is the one policy that leaves them alone.
		queueTimeoutSet(t, "hold")
		t.Cleanup(func() { queueTimeoutSet(t, "hold") })
		task := SeedTask(t, "queue timeout").Get("id").Int()
		due := time.Now().Unix() - 60
		ids := map[string]int64{
			"slack": Exec(t, `INSERT INTO slack_sent (channel, text, status, fire_at) VALUES ('C1', 'hi', 'pending', ?)`, due),
			"pr": Exec(t, `INSERT INTO pr_comment (pr_url, body, action, status, fire_at)
			                 VALUES ('https://github.com/acme/app/pull/1', 'note', 'comment', 'pending', ?)`, due),
			"jira": Exec(t, `INSERT INTO jira_update (task_id, jira_key, kind, body, context_hash, status, fire_at)
			                   VALUES (?, 'ABC-1', 'comment', 'note', 'hash-timeout', 'pending', ?)`, task, due),
			"gmail": Exec(t, `INSERT INTO gmail_sent (thread_id, to_addr, subject, text, status, fire_at)
			                    VALUES ('t1', 'grace@example.com', 'Re: hi', 'note', 'pending', ?)`, due),
		}
		statuses := func() J {
			out := J{}
			for k, table := range map[string]string{"slack": "slack_sent", "pr": "pr_comment", "jira": "jira_update", "gmail": "gmail_sent"} {
				out[k] = Row(t, fmt.Sprintf("SELECT status FROM %s WHERE id = ?", table), ids[k]).Get("status")
			}
			return out
		}

		t.Run("holds the due row in each queue when on_timeout is hold", func(t *testing.T) {
			for _, key := range sweeps {
				queueTimeoutRunCron(t, key)
			}
			Eq(t, statuses(), J{"slack": "pending", "pr": "pending", "jira": "pending", "gmail": "pending"})
		})

		t.Run("cancels the due row in each queue instead of sending it", func(t *testing.T) {
			// Flipped here and not above, so the window in which an unattended per-minute sweep could
			// reach these rows is this test's own.
			queueTimeoutSet(t, "reject")
			for _, key := range sweeps {
				queueTimeoutRunCron(t, key)
			}
			Eq(t, statuses(), J{"slack": "cancelled", "pr": "cancelled", "jira": "cancelled", "gmail": "cancelled"})
		})
	})
}
