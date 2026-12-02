//go:build conformance

package apiv2

// The integrations group — PRs, Jira, notifications, nag, push (M0-F15, D11 + D14).
//
// A 200 here is never just "the route answered": the host validated the real payload against its
// declared schema before shipping it, and a mismatch would have been a 500. The checks below then go
// further and pin what the payload actually says.
//
// DETERMINISM — this group is the one that talks to the outside world, so the rules it plays by are
// worth stating:
//
//   - No `gh`, no Jira, no Slack, no push, ever. Jira is unconfigured on the test host (temp
//     settings.json, blank email/token), so every Jira route rejects before its first request — which
//     is exactly the branch asserted here.
//   - PR fixtures are seeded into `pr_snapshot` directly, because that is what the poller writes and
//     what `GET /api/v2/prs` reads. One is MERGED (terminal — the poller drops it) and the other has a
//     non-github.com url (never parsed as a PR, so never fetched), which is what makes
//     `POST /api/v2/prs` — a real cron refresh — provably network-free here.
//   - Reads are asserted against what the WRITE returned, row for row (notifications): the seeded
//     row is the oracle.

import (
	"fmt"
	"regexp"
	"testing"
	"time"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

// integrationsPresentation is the presentation check's pattern, applied to LIVE payload keys.
var integrationsPresentation = regexp.MustCompile(`(?i)display|formatted|_html|_text`)

// integrationsMsFloor is epoch ms for 2001-09-09. Anything below it is a seconds value in disguise.
const integrationsMsFloor = 1_000_000_000_000

const (
	// Terminal state ⇒ the poller never polls it, so a refresh makes no call.
	integrationsMergedPR = "https://github.com/stackboard-fixture/repo/pull/7"
	// Not a github.com url ⇒ never parsed as a PR, so it is never fetched.
	integrationsUnpolledPR = "https://git.invalid/stackboard-fixture/repo/pull/9"

	integrationsTrackedAt     = 1_780_000_000 // unix seconds, fixed
	integrationsCheckedAt     = 1_780_000_600
	integrationsAskedAt       = 1_780_000_300
	integrationsMergedAtISO   = "2026-08-01T12:00:00.000Z"
	integrationsClosedAtISO   = "2026-08-01T12:00:00.000Z"
	integrationsLastCommitISO = "2026-07-31T09:30:00.000Z"
	integrationsReviewedAtISO = "2026-07-31T10:00:00.000Z"
	integrationsCommentedISO  = "2026-07-30T09:00:00.000Z"

	integrationsToken = "sb-m3f9-token-abcdef123456"
)

var integrationsLabels = A{
	J{"name": "ready-to-merge", "color": "0e8a16"},
	J{"name": "no-colour", "color": nil},
}

func integrationsError(t *testing.T, r Res, code string) {
	t.Helper()
	Eq(t, r.JSON.Get("error", "code"), code, fmt.Sprintf("expected %s, got %d: %.300s", code, r.Status, r.Text))
	Eq(t, r.JSON.Get("error", "message").Type(), "string")
}

func integrationsNoPresentationKeys(t *testing.T, obj V) {
	t.Helper()
	bad := A{}
	for _, k := range obj.Keys() {
		if integrationsPresentation.MatchString(k) {
			bad = append(bad, k)
		}
	}
	Eq(t, bad, A{}, "presentation-shaped key(s) on a live v2 payload")
}

func integrationsMs(t *testing.T, iso string) int64 {
	t.Helper()
	at, err := time.Parse(time.RFC3339, iso)
	if err != nil {
		t.Fatal(err)
	}
	return at.UnixMilli()
}

func integrationsPR(t *testing.T, url string) V {
	t.Helper()
	return Get(t, "/api/v2/prs").Get("items").Find(func(p V) bool { return p.Get("url").Str() == url })
}

func TestIntegrations(t *testing.T) {
	prTask := SeedTask(t, "M0-F15 PR fixture")
	backfillTask := SeedTask(t, "M0-F15 backfill fixture")

	Exec(t, "INSERT INTO task_pr (task_id, url, created_at) VALUES (?, ?, ?)", prTask.Get("id").Int(), integrationsMergedPR, integrationsTrackedAt)
	Exec(t, "INSERT INTO task_pr (task_id, url, created_at) VALUES (?, ?, ?)", prTask.Get("id").Int(), integrationsUnpolledPR, integrationsTrackedAt-60)
	Exec(t, `INSERT INTO pr_snapshot
	           (url, state, review_decision, merged_at, closed_at, checked_at,
	            pr_number, title, author, is_draft, mergeable, merge_state_status,
	            checks_passed, checks_failed, checks_pending,
	            reviews_json, comments_json, last_commit_at, labels_json)
	         VALUES (?, 'MERGED', 'APPROVED', ?, ?, ?, 7, 'Fixture PR', 'the-author', 0,
	                 'MERGEABLE', 'CLEAN', 3, 1, 2, ?, ?, ?, ?)`,
		integrationsMergedPR, integrationsMergedAtISO, integrationsClosedAtISO, integrationsCheckedAt,
		Of(A{J{"author": J{"login": "a-reviewer"}, "state": "APPROVED", "body": "lgtm", "submittedAt": integrationsReviewedAtISO}}).String(),
		Of(A{J{"author": J{"login": "the-author"}, "body": "pending work: needs tests", "createdAt": integrationsCommentedISO}}).String(),
		integrationsLastCommitISO, Of(integrationsLabels).String())
	Exec(t, `INSERT INTO pr_ask_review (url, slack_url, channel, ts, channel_id, asked_at)
	         VALUES (?, 'https://slack.example/archives/C1/p1', '#eng-reviews', '1.2', 'C1', ?)`,
		integrationsMergedPR, integrationsAskedAt)

	// ── PRs ──

	t.Run("GET /api/v2/prs", func(t *testing.T) {
		t.Run("reports the later of the record's checked_at and the fetch ledger's", func(t *testing.T) {
			// The poller moves `pr_checked` on EVERY fetch and rewrites the ~6 KB pr_snapshot record
			// only when something changed, so a quiet PR's "checked N ago" must come from the small
			// table, not the stale record.
			Exec(t, "INSERT INTO pr_checked (url, checked_at) VALUES (?, ?)", integrationsMergedPR, integrationsCheckedAt+600)
			defer Exec(t, "DELETE FROM pr_checked WHERE url = ?", integrationsMergedPR)
			Eq(t, integrationsPR(t, integrationsMergedPR).Get("checked_at"), (integrationsCheckedAt+600)*1000)
		})

		t.Run("returns the snapshot's facts for a tracked PR", func(t *testing.T) {
			pr := integrationsPR(t, integrationsMergedPR)
			True(t, !pr.Null(), "the seeded PR is missing from the list")
			integrationsNoPresentationKeys(t, pr)

			Eq(t, pr.Get("task_id"), prTask.Get("id"))
			Eq(t, pr.Get("task_title"), "M0-F15 PR fixture")
			Eq(t, pr.Get("jira_key"), prTask.Get("jira_key"))
			Eq(t, pr.Get("task_column"), "backlog")
			Eq(t, pr.Get("tracked_at"), integrationsTrackedAt*1000)

			Eq(t, pr.Get("snapshotted"), true)
			Eq(t, pr.Get("checked_at"), integrationsCheckedAt*1000)
			Eq(t, pr.Get("number"), 7)
			Eq(t, pr.Get("title"), "Fixture PR")
			Eq(t, pr.Get("state"), "MERGED")
			Eq(t, pr.Get("is_draft"), false)
			Eq(t, pr.Get("author"), "the-author")
			Eq(t, pr.Get("review_decision"), "APPROVED")
			Eq(t, pr.Get("mergeable"), "MERGEABLE")
			Eq(t, pr.Get("merge_state_status"), "CLEAN")
			Eq(t, pr.Get("checks"), J{"passed": 3, "failed": 1, "pending": 2})
			Eq(t, pr.Get("labels"), integrationsLabels)
		})

		t.Run("converts every GitHub ISO timestamp to epoch milliseconds", func(t *testing.T) {
			pr := integrationsPR(t, integrationsMergedPR)
			for _, f := range [][2]string{
				{"merged_at", integrationsMergedAtISO},
				{"closed_at", integrationsClosedAtISO},
				{"last_commit_at", integrationsLastCommitISO},
			} {
				Eq(t, pr.Get(f[0]), integrationsMs(t, f[1]), f[0]+" should be epoch ms")
				True(t, pr.Get(f[0]).Num() > integrationsMsFloor, f[0]+" looks like seconds, not ms")
			}
			Eq(t, pr.Get("reviews", 0, "submitted_at"), integrationsMs(t, integrationsReviewedAtISO))
			Eq(t, pr.Get("comments", 0, "created_at"), integrationsMs(t, integrationsCommentedISO))
		})

		t.Run("flattens reviews and comments to their author login", func(t *testing.T) {
			pr := integrationsPR(t, integrationsMergedPR)
			var reviews, comments A
			for _, r := range pr.Get("reviews").Arr() {
				reviews = append(reviews, A{r.Get("author"), r.Get("state"), r.Get("body")})
			}
			for _, c := range pr.Get("comments").Arr() {
				comments = append(comments, A{c.Get("author"), c.Get("body")})
			}
			Eq(t, reviews, A{A{"a-reviewer", "APPROVED", "lgtm"}})
			Eq(t, comments, A{A{"the-author", "pending work: needs tests"}})
		})

		t.Run("carries the persisted ask-review state as stored", func(t *testing.T) {
			Eq(t, integrationsPR(t, integrationsMergedPR).Get("ask_review"), J{
				"posted":    true,
				"slack_url": "https://slack.example/archives/C1/p1",
				"channel":   "#eng-reviews",
				"asked_at":  integrationsAskedAt * 1000,
			})
		})

		t.Run("marks a PR the poller has never fetched as un-snapshotted", func(t *testing.T) {
			pr := integrationsPR(t, integrationsUnpolledPR)
			True(t, !pr.Null(), "the un-snapshotted PR is missing from the list")
			Eq(t, pr.Get("snapshotted"), false)
			Eq(t, pr.Get("checked_at"), nil)
			Eq(t, pr.Get("state"), nil)
			Eq(t, pr.Get("is_draft"), false)
			Eq(t, pr.Get("checks"), J{"passed": 0, "failed": 0, "pending": 0})
			Eq(t, pr.Get("labels"), A{})
			Eq(t, pr.Get("reviews"), A{})
			Eq(t, pr.Get("comments"), A{})
			// The task_pr row is still real, so the tracking side is fully populated.
			Eq(t, pr.Get("task_id"), prTask.Get("id"))
			Eq(t, pr.Get("tracked_at"), (integrationsTrackedAt-60)*1000)
		})

		t.Run("orders newest-tracked first, as `task_pr` does", func(t *testing.T) {
			var urls A
			for _, p := range Get(t, "/api/v2/prs").Get("items").Filter(func(p V) bool { return p.Get("task_id").Is(prTask.Get("id")) }) {
				urls = append(urls, p.Get("url"))
			}
			Eq(t, urls, A{integrationsMergedPR, integrationsUnpolledPR})
		})
	})

	t.Run("POST /api/v2/prs", func(t *testing.T) {
		t.Run("refreshes and answers with the same collection", func(t *testing.T) {
			// Both fixtures are unpollable by construction (see the file header), so this exercises
			// the real cron refresh with no GitHub call in it.
			merged := func(p V) bool { return p.Get("url").Str() == integrationsMergedPR }
			refreshed := API(t, "POST", "/api/v2/prs", nil)
			listed := Get(t, "/api/v2/prs")
			Eq(t, refreshed.Get("items").Find(merged), listed.Get("items").Find(merged))
		})
	})

	t.Run("GET /api/v2/prs/involving", func(t *testing.T) {
		// Live `gh search prs`, so the CONTENTS depend on the machine's gh login and the network —
		// but the route degrades to `{ items: [] }` on any gh failure and never 500s, and a 200 means
		// the payload already passed its schema. So the assertion is the shape, not the rows.
		// `?force=1` is the Refresh path.
		t.Run("answers with a well-formed collection whether or not gh has results", func(t *testing.T) {
			for _, path := range []string{"/api/v2/prs/involving", "/api/v2/prs/involving?force=1"} {
				items := Get(t, path).Get("items")
				Eq(t, items.Type(), "array", path+" should return an items array")
				for _, pr := range items.Arr() {
					Eq(t, pr.Get("url").Type(), "string")
					Eq(t, pr.Get("repo").Type(), "string")
					Eq(t, pr.Get("relations", "mine").Type(), "boolean")
					Eq(t, pr.Get("teams").Type(), "array")
				}
			}
		})
	})

	// ── Jira ──

	t.Run("jira", func(t *testing.T) {
		t.Run("rejects an issue lookup with no key", func(t *testing.T) {
			integrationsError(t, Do(t, "GET", "/api/v2/jira/issues", nil), "invalid_request")
		})

		t.Run("surfaces an unconfigured Jira as a 400, not a 500", func(t *testing.T) {
			res := Do(t, "GET", "/api/v2/jira/issues?key=ABC-929", nil)
			integrationsError(t, res, "invalid_request")
			Match(t, res.JSON.Get("error", "message").Str(), `(?i)jira not configured`)
		})

		t.Run("validates the create body before reaching Jira", func(t *testing.T) {
			res := Do(t, "POST", "/api/v2/jira/issues", J{"summary": "   "})
			integrationsError(t, res, "invalid_request")
			Eq(t, res.JSON.Get("error", "details").Type(), "array", "zod issues should be attached")
		})

		t.Run("reports an unconfigured Jira when creating too", func(t *testing.T) {
			res := Do(t, "POST", "/api/v2/jira/issues", J{"summary": "A fixture issue"})
			integrationsError(t, res, "invalid_request")
			Match(t, res.JSON.Get("error", "message").Str(), `(?i)jira not configured`)
		})

		t.Run("refuses to sync without full credentials", func(t *testing.T) {
			res := Do(t, "POST", "/api/v2/jira/sync", nil)
			integrationsError(t, res, "invalid_request")
			Match(t, res.JSON.Get("error", "message").Str(), `(?i)required`)
		})

		t.Run("validates connection-test credentials before dialling out", func(t *testing.T) {
			res := Do(t, "POST", "/api/v2/jira/connection-test", J{"host": "https://example.atlassian.net", "email": "a@b.c"})
			integrationsError(t, res, "invalid_request")
		})

		t.Run("previews the Slack-link backfill from the DB alone", func(t *testing.T) {
			Exec(t, "UPDATE task SET slack_permalink = ? WHERE id = ?", "https://slack.example/archives/C9/p99", backfillTask.Get("id").Int())
			// The task list is memoised briefly inside the host, and the write above bypassed it.
			// Creating a task through the API invalidates it — a deterministic flush, unlike a sleep.
			SeedTask(t, "M0-F15 cache flush")

			candidate := Get(t, "/api/v2/jira/slack-link-backfill").Get("items").Find(func(c V) bool {
				return c.Get("task_id").Is(backfillTask.Get("id"))
			})
			True(t, !candidate.Null(), "the seeded candidate is missing")
			Eq(t, candidate, J{
				"task_id":         backfillTask.Get("id"),
				"task_title":      "M0-F15 backfill fixture",
				"jira_key":        backfillTask.Get("jira_key"),
				"slack_permalink": "https://slack.example/archives/C9/p99",
			})
		})

		t.Run("runs the backfill with nothing to do", func(t *testing.T) {
			// Clear this file's candidate first, so the pass has nothing to do for it and still
			// proves the response shape.
			Exec(t, "UPDATE task SET slack_permalink = NULL WHERE id = ?", backfillTask.Get("id").Int())
			SeedTask(t, "M0-F15 cache flush 2")

			// Scoped to THIS test's fixture rather than the whole candidate list: the candidates are
			// a global read, and another test may link a board task to a conversation on the shared
			// host. The safety the global assertion was reaching for still holds: the test host has
			// no Jira credentials, so the backfill fails "jira not configured" before it opens a
			// socket, and a stray candidate can never reach the network.
			preview := Get(t, "/api/v2/jira/slack-link-backfill")
			True(t, preview.Get("items").Find(func(c V) bool { return c.Get("task_id").Is(backfillTask.Get("id")) }).Null(),
				"the cleared fixture is still a backfill candidate")
			run := API(t, "POST", "/api/v2/jira/slack-link-backfill", nil)
			Eq(t, run.Get("items").Type(), "array", "the run did not answer with an items array")
			True(t, run.Get("items").Find(func(r V) bool { return r.Get("jira_key").Is(backfillTask.Get("jira_key")) }).Null(),
				"the cleared fixture was backfilled anyway")
		})
	})

	// ── notifications ──

	t.Run("notifications", func(t *testing.T) {
		var created V

		t.Run("fires a test notification and answers with the row and the send result", func(t *testing.T) {
			created = API(t, "POST", "/api/v2/notifications/test", nil)
			integrationsNoPresentationKeys(t, created)
			Eq(t, created.Get("type"), "test")
			Eq(t, created.Get("read_at"), nil)
			Eq(t, created.Get("task_id"), nil)
			Eq(t, created.Get("orchestrator_project_id"), nil)
			True(t, created.Get("created_at").Num() > integrationsMsFloor, "created_at must be epoch ms, not seconds")
			// M3-F9 (D7): the endpoint also reports what the push channels DID, because a closed phone
			// cannot be verified any other way. The test host has no Firebase service account, so the
			// honest answer is "not configured" — never a bare 200 and never a faked success.
			Eq(t, created.Get("fcm", "configured"), false, "no Firebase project on the harness host")
			Match(t, created.Get("fcm", "reason").Str(), `(?i)service account`, "it must say WHY nothing was sent")
			Eq(t, created.Get("fcm", "results"), A{})
		})

		t.Run("still writes the hub row when FCM is not configured", func(t *testing.T) {
			// FCM being inert must not cost the host a notification: the hub row and its SSE emit are
			// unconditional, and only DELIVERY is gated.
			True(t, !Get(t, "/api/v2/notifications").Get("items").ByID(created.Get("id")).Null(),
				"the hub row survives an unconfigured FCM")
		})

		t.Run("lists it, row for row with what the write returned", func(t *testing.T) {
			v2 := Get(t, "/api/v2/notifications")
			mine := v2.Get("items").ByID(created.Get("id"))
			True(t, !mine.Null(), "the test notification is missing from the collection")
			// `fcm` is what the SEND did, not a field of the row — the hub neither stores it nor could
			// answer with it.
			True(t, !created.Get("fcm").Null(), "the write reports the send")
			written := J{}
			for _, k := range created.Keys() {
				if k != "fcm" {
					written[k] = created.Get(k)
				}
			}
			Eq(t, mine, written, "write then read returns the written row")
			Eq(t, v2.Get("unread").Type(), "number")
		})

		t.Run("honours ?limit=", func(t *testing.T) {
			Eq(t, Get(t, "/api/v2/notifications?limit=1").Get("items").Len(), 1)
			integrationsError(t, Do(t, "GET", "/api/v2/notifications?limit=0", nil), "invalid_request")
		})

		t.Run("marks one read — and the row stays read on the next read", func(t *testing.T) {
			API(t, "PATCH", "/api/v2/notifications", J{"read_id": created.Get("id")})
			v2 := Get(t, "/api/v2/notifications?limit=500")
			mine := v2.Get("items").ByID(created.Get("id"))
			True(t, !mine.Get("read_at").Null(), "the row is still unread after being marked read")
			True(t, mine.Get("read_at").Num() > integrationsMsFloor, "read_at is epoch ms, not seconds")
			// …and the count agrees, read out of the SAME response: `unread` is the whole host's
			// count, on a host every test shares.
			Eq(t, v2.Get("unread"), len(v2.Get("items").Filter(func(n V) bool { return n.Get("read_at").Null() })),
				"…and it left the unread count")
		})

		t.Run("resurfaces one as unread again", func(t *testing.T) {
			API(t, "PATCH", "/api/v2/notifications", J{"unread_id": created.Get("id")})
			Eq(t, Get(t, "/api/v2/notifications").Get("items").ByID(created.Get("id")).Get("read_at"), nil)
		})

		t.Run("marks a task's notifications read", func(t *testing.T) {
			res := API(t, "PATCH", "/api/v2/notifications", J{"read_task_id": prTask.Get("id")})
			Eq(t, res.Get("unread").Type(), "number")
		})

		t.Run("marks everything read", func(t *testing.T) {
			API(t, "PATCH", "/api/v2/notifications", J{"read_all": true})
			True(t, !Get(t, "/api/v2/notifications").Get("items").ByID(created.Get("id")).Get("read_at").Null())
		})

		t.Run("requires exactly one intent", func(t *testing.T) {
			integrationsError(t, Do(t, "PATCH", "/api/v2/notifications", "{}"), "invalid_request")
			integrationsError(t, Do(t, "PATCH", "/api/v2/notifications", J{"read_all": true, "read_id": created.Get("id")}), "invalid_request")
		})
	})

	// ── nag ──

	t.Run("GET /api/v2/nag", func(t *testing.T) {
		t.Run("answers with the desired loop state", func(t *testing.T) {
			nag := Get(t, "/api/v2/nag")
			Eq(t, nag.Keys(), A{"background_only", "playing", "sound"})
			Eq(t, nag.Get("playing").Type(), "boolean")
			Eq(t, nag.Get("background_only").Type(), "boolean")
			True(t, nag.Get("sound").Len() > 0)

			// The desired state is the host's own settings, not a second opinion.
			settings := Get(t, "/api/v2/settings")
			Eq(t, nag.Get("sound"), settings.Get("notifications", "nag_sound"))
			Eq(t, nag.Get("background_only"), settings.Get("notifications", "nag_background_only"))
		})
	})

	// ── FCM (M3-F9, D7) ──

	t.Run("fcm devices", func(t *testing.T) {
		tail := integrationsToken[len(integrationsToken)-12:]

		t.Run("registers a device, lists it, and never returns the token itself", func(t *testing.T) {
			registered := API(t, "POST", "/api/v2/notifications/devices", J{"token": integrationsToken, "platform": "ios", "label": "Harness iPhone"})
			integrationsNoPresentationKeys(t, registered)
			Eq(t, registered.Get("platform"), "ios")
			Eq(t, registered.Get("label"), "Harness iPhone")
			Eq(t, registered.Get("token_tail"), tail)
			True(t, registered.Get("created_at").Num() > integrationsMsFloor, "created_at must be epoch ms, not seconds")

			mine := Get(t, "/api/v2/notifications/devices").Get("items").ByID(registered.Get("id"))
			True(t, !mine.Null(), "the registered device is missing from the list")
			Eq(t, mine, registered, "write then read returns the written row")
			// A registration token is a capability to push to that device, exactly as a Web Push
			// endpoint is — the same rule, asserted the same way.
			for _, key := range mine.Keys() {
				True(t, key != "token" && mine.Get(key).Str() != integrationsToken, key+" leaks the whole registration token")
			}
		})

		t.Run("upserts on the token rather than accumulating a duplicate row", func(t *testing.T) {
			before := Get(t, "/api/v2/notifications/devices").Get("items")
			again := API(t, "POST", "/api/v2/notifications/devices", J{"token": integrationsToken, "platform": "android", "label": "Renamed"})
			after := Get(t, "/api/v2/notifications/devices").Get("items")
			Eq(t, after.Len(), before.Len(), "the same token must not add a row")
			Eq(t, again.Get("platform"), "android", "re-registering updates the row")
			Eq(t, after.ByID(again.Get("id")).Get("label"), "Renamed")
		})

		t.Run("rejects a registration with no token", func(t *testing.T) {
			integrationsError(t, Do(t, "POST", "/api/v2/notifications/devices", J{"platform": "ios"}), "invalid_request")
		})

		t.Run("takes exactly one of id and token on DELETE", func(t *testing.T) {
			for _, body := range []J{{}, {"id": 1, "token": integrationsToken}} {
				integrationsError(t, Do(t, "DELETE", "/api/v2/notifications/devices", body), "invalid_request")
			}
		})

		t.Run("forgets a device by its own token, and 404s an unknown row id", func(t *testing.T) {
			integrationsError(t, Do(t, "DELETE", "/api/v2/notifications/devices", J{"id": 99999999}), "not_found")
			Eq(t, API(t, "DELETE", "/api/v2/notifications/devices", J{"token": integrationsToken}), J{"deleted": true})
			True(t, !Get(t, "/api/v2/notifications/devices").Get("items").Some(func(d V) bool { return d.Get("token_tail").Str() == tail }))
			// Unregistering yourself is idempotent: a token that is not registered is already in the
			// state the caller asked for.
			Eq(t, API(t, "DELETE", "/api/v2/notifications/devices", J{"token": integrationsToken}), J{"deleted": true})
		})

		t.Run("sends nothing at all, and writes no hub row, for a muted category", func(t *testing.T) {
			// `ci_failed` is muted in the default settings, so this asserts the real gate on an
			// untouched host — no settings write.
			res := Do(t, "POST", "/api/v2/notifications/test", J{"type": "ci_failed"})
			integrationsError(t, res, "conflict")
			Match(t, res.JSON.Get("error", "message").Str(), `muted`, "it must say the category is muted")

			// Nothing in the suite creates a ci_failed row, and this feed is newest-first — so had the
			// gate let one through, it would be at the top.
			True(t, !Get(t, "/api/v2/notifications").Get("items").Some(func(n V) bool { return n.Get("type").Str() == "ci_failed" }),
				"a muted category is silenced everywhere, not just on the phone — no hub "+
					"row, and therefore nothing for either push channel to deliver")
		})

		t.Run("fires an ENABLED category through the same endpoint — the gate, not the type", func(t *testing.T) {
			// The mirror of the check above: without this, "no row" could just mean the endpoint
			// refuses every type but `test`.
			row := API(t, "POST", "/api/v2/notifications/test", J{"type": "pr_merged"})
			Eq(t, row.Get("type"), "pr_merged", "pr_merged is enabled by default and must land")
			Eq(t, row.Get("fcm", "configured"), false, "and still reports the send honestly")
			True(t, !Get(t, "/api/v2/notifications").Get("items").ByID(row.Get("id")).Null())

			// Put the shared hub back where it was: a row left unread here moves the host's count.
			API(t, "PATCH", "/api/v2/notifications", J{"read_id": row.Get("id")})
		})

		t.Run("carries the epic's project id into the row the delivery path is handed", func(t *testing.T) {
			// The REGRESSION this pins is in the caller, not the builder: the payload builder passed
			// the project id through fine, but nothing ever handed it one. `orchestrator_project_id`
			// is computed on read, not a column, so the raw row the create used to return carried
			// null on BOTH delivery paths — and M3-F10's deep link would have opened the task page for
			// every project epic, silently. The route builds its answer and delivers ONE `created`
			// row, so the id surviving into the response is the id the push payload was handed.
			epic := SeedTask(t, "M3-F9 project epic fixture")
			Exec(t, "UPDATE task SET orchestrator = ? WHERE id = ?", `{"kind":"project"}`, epic.Get("id").Int())

			fired := API(t, "POST", "/api/v2/notifications/test", J{"taskId": epic.Get("id")})
			Eq(t, fired.Get("task_id"), epic.Get("id"))
			Eq(t, fired.Get("orchestrator_project_id"), epic.Get("id"),
				"a project epic's notification must route to /orchestrator, not the task page")

			// The other half of the same map: an ORDINARY task stays null, so the check above cannot
			// pass by stamping every notification with its task id.
			plain := SeedTask(t, "M3-F9 ordinary task fixture")
			plainFired := API(t, "POST", "/api/v2/notifications/test", J{"taskId": plain.Get("id")})
			Eq(t, plainFired.Get("task_id"), plain.Get("id"))
			Eq(t, plainFired.Get("orchestrator_project_id"), nil)

			// Leave the shared hub as we found it.
			for _, row := range []V{fired, plainFired} {
				API(t, "PATCH", "/api/v2/notifications", J{"read_id": row.Get("id")})
			}
		})

		t.Run("404s a taskId that is not a task", func(t *testing.T) {
			integrationsError(t, Do(t, "POST", "/api/v2/notifications/test", J{"taskId": 99999999}), "not_found")
		})

		t.Run("rejects a type that is not a notification category", func(t *testing.T) {
			integrationsError(t, Do(t, "POST", "/api/v2/notifications/test", J{"type": "not-a-category"}), "invalid_request")
		})
	})
}
