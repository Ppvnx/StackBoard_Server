//go:build conformance

package apiv2

// /api/v2/slack — the Activity feed, the send queue, the sent log, the workspace users and the
// connection state (M0-F14, D11).
//
// DETERMINISM: no test here reaches Slack. The isolated host boots with a default settings.json, so
// `settings.slack.user_token` is empty — and every Slack call short-circuits on that BEFORE it would
// dial out (a post returns `{ok:false}`, listing teammates is `not_configured`, a feed fetch fails,
// the team and user ids are null). So the unhappy Slack paths are exercised for real rather than
// mocked, and the happy paths are exercised against rows seeded straight into the isolated DB — the
// same rows /slack renders — because the only way to create a slack_activity row in production is
// to pull one from Slack, which is exactly what a test must not do.

import (
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

// slackT0 is epoch SECONDS, which is what both slack tables store. Fixed, not `now`, so the ordering
// these tests assert is the same on every run.
const slackT0 = 1781800000

var slackMessages = A{
	J{
		"author":       "U_ADA",
		"authorName":   "Ada",
		"authorAvatar": "https://slack.example/ada.png",
		"text":         "can someone look at <@U_BOB|Bob>'s deploy?",
		"ts":           "1781800000.000100",
	},
	J{
		"author":       "U_BOT",
		"authorName":   "CI",
		"authorAvatar": nil,
		"text":         "build failed",
		"ts":           "1781800001.000200",
		"attachments":  A{J{"color": "#e01e5a", "text": "*staging* — 3 checks red"}},
	},
}

type slackConvo struct {
	key, kind string
	createdAt int64
	text      string
	id        int64
	ts        string
}

// slackSeedConversations writes five conversations. THREE of them deliberately share one
// `created_at`: that is the case a `created_at`-only cursor gets wrong, repeating one row and
// dropping another at the page boundary, and it is what the pagination test exists to pin.
func slackSeedConversations(t *testing.T) []slackConvo {
	t.Helper()
	convos := []slackConvo{
		{key: "c1", kind: "mention", createdAt: slackT0, text: "oldest of the tie"},
		{key: "c2", kind: "participating", createdAt: slackT0, text: "middle of the tie"},
		{key: "c3", kind: "dm", createdAt: slackT0, text: "newest of the tie"},
		{key: "c4", kind: "mention", createdAt: slackT0 + 60, text: "second newest"},
		{key: "c5", kind: "mention", createdAt: slackT0 + 120, text: "newest overall"},
	}
	msgs, _ := json.Marshal(slackMessages)
	for i := range convos {
		c := &convos[i]
		c.ts = fmt.Sprintf("%d.000100", c.createdAt)
		var threadTS any = c.ts
		if c.kind == "dm" {
			threadTS = nil
		}
		suggestion, _ := json.Marshal(J{"reply": "drafted answer for " + c.key})
		c.id = Exec(t, `INSERT INTO slack_activity
			(dedup_key, kind, channel, channel_name, author, author_name, text,
			 permalink, ts, thread_ts, created_at, fetched_at, read_at, resolved_at,
			 suggestion, jira_key, messages)
			VALUES (?, ?, 'C_TEST', 'sb-f14', 'U_ADA', 'Ada', ?, ?, ?, ?, ?, ?, NULL,
			        NULL, ?, NULL, ?)`,
			fmt.Sprintf("C_TEST:%s:%s", c.key, c.ts), c.kind, c.text,
			fmt.Sprintf("https://slack.example/archives/C_TEST/p%d000100", c.createdAt),
			c.ts, threadTS, c.createdAt, c.createdAt, string(suggestion), string(msgs))
	}
	return convos
}

// slackSeedLinked writes linked conversations for the `?linked=1` paging case. Four share ONE
// `created_at` and a fifth is a second older — the shape a Slack discovery batch actually writes.
// `jira_key` is a key no task owns, so these rows are visible to the linked filter without
// disturbing any task's Slack links.
func slackSeedLinked(t *testing.T, key string) []int64 {
	t.Helper()
	var ids []int64
	for i, createdAt := range []int64{slackT0 + 300, slackT0 + 300, slackT0 + 300, slackT0 + 300, slackT0 + 299} {
		ts := fmt.Sprintf("%d.0001%d0", createdAt, i)
		ids = append(ids, Exec(t, `INSERT INTO slack_activity
			(dedup_key, kind, channel, channel_name, author, author_name, text,
			 permalink, ts, thread_ts, created_at, fetched_at, read_at, resolved_at,
			 suggestion, jira_key, messages)
			VALUES (?, 'mention', 'C_TEST', 'sb-f14', 'U_ADA', 'Ada', ?, NULL, ?, NULL,
			        ?, ?, NULL, NULL, NULL, ?, '[]')`,
			fmt.Sprintf("C_TEST:%s:%d:%s", key, i, ts), fmt.Sprintf("linked %d", i), ts, createdAt, createdAt, key))
	}
	return ids
}

func slackDropRows(t *testing.T, ids ...int64) {
	t.Helper()
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	Exec(t, fmt.Sprintf("DELETE FROM slack_activity WHERE id IN (%s)", strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")), args...)
}

// slackSeedQueued writes a queued send. `fire_at` is an hour out so the per-minute queue sweep
// cannot reach it mid-test and change the row out from under an assertion.
func slackSeedQueued(t *testing.T, text string) int64 {
	t.Helper()
	return Exec(t, `INSERT INTO slack_sent
		(task_id, task_key, channel, channel_name, text, thread_ts, status, fire_at, created_at)
		VALUES (NULL, NULL, 'C_TEST', 'sb-f14', ?, NULL, 'pending', ?, ?)`,
		text, time.Now().Unix()+3600, slackT0)
}

func slackSentRow(t *testing.T, id int64) V {
	t.Helper()
	return Row(t, "SELECT * FROM slack_sent WHERE id = ?", id)
}

func slackActivityRow(t *testing.T, id int64) V {
	t.Helper()
	return Row(t, "SELECT * FROM slack_activity WHERE id = ?", id)
}

func slackIDs(items V) []int64 {
	var ids []int64
	for _, i := range items.Arr() {
		ids = append(ids, i.Get("id").Int())
	}
	return ids
}

// slackWalk pages through page (a path ending in `limit=2`) and returns the ids in walk order,
// asserting each page stays within its limit and the walk ends on a null cursor.
func slackWalk(t *testing.T, first string) []int64 {
	t.Helper()
	var walked []int64
	cursor := V{}
	for guard := 0; guard < 50; guard++ {
		page := first
		if !cursor.Null() {
			page = fmt.Sprintf("%s&cursor=%s", first, url.QueryEscape(cursor.Str()))
		}
		r := Do(t, "GET", page, nil)
		Status(t, r, 200)
		True(t, r.JSON.Get("items").Len() <= 2, "a page never exceeds its limit")
		walked = append(walked, slackIDs(r.JSON.Get("items"))...)
		if cursor = r.JSON.Get("next_cursor"); cursor.Null() {
			break
		}
	}
	Eq(t, cursor, nil, "the walk terminated on a null cursor")
	uniq := map[int64]bool{}
	for _, id := range walked {
		uniq[id] = true
	}
	Eq(t, len(uniq), len(walked), "no id appeared on two pages")
	return walked
}

func TestSlack(t *testing.T) {
	t.Run("api/v2 slack resources", func(t *testing.T) {
		// The seeded feed, oldest-first as declared; the mutation cases act on the newest (`c5`).
		convos := slackSeedConversations(t)
		subject := convos[4]
		subjectPath := fmt.Sprintf("/api/v2/slack/conversations/%d", subject.id)

		// ── the feed ──────────────────────────────────────────────────────

		t.Run("GET /api/v2/slack/conversations", func(t *testing.T) {
			t.Run("returns the feed newest first, with its transcript", func(t *testing.T) {
				r := Do(t, "GET", "/api/v2/slack/conversations", nil)
				Status(t, r, 200)
				Eq(t, r.JSON.Get("items").Type(), "array")

				item := r.JSON.Get("items").ByID(subject.id)
				True(t, !item.Null(), "the newest seeded conversation is on the first page")
				Eq(t, item.Get("kind"), "mention")
				Eq(t, item.Get("channel"), "C_TEST")
				Eq(t, item.Get("channel_name"), "sb-f14")
				Eq(t, item.Get("text"), subject.text)
				Eq(t, item.Get("ts"), subject.ts)
				Eq(t, item.Get("thread_ts"), subject.ts)
				Eq(t, item.Get("task_key"), nil)
				Eq(t, item.Get("task_id"), nil)
				Eq(t, item.Get("suggestion"), "drafted answer for "+subject.key)

				// The stored transcript, snake_cased at the boundary — camelCase in the JSON column,
				// snake_case on the wire like every other v2 field.
				Eq(t, item.Get("messages"), A{
					J{
						"author":        "U_ADA",
						"author_name":   "Ada",
						"author_avatar": "https://slack.example/ada.png",
						"text":          "can someone look at <@U_BOB|Bob>'s deploy?",
						"ts":            "1781800000.000100",
						"attachments":   A{},
					},
					J{
						"author":        "U_BOT",
						"author_name":   "CI",
						"author_avatar": nil,
						"text":          "build failed",
						"ts":            "1781800001.000200",
						"attachments":   A{J{"color": "#e01e5a", "text": "*staging* — 3 checks red"}},
					},
				})
			})

			t.Run("serves a watched-channel conversation under kind 'channel'", func(t *testing.T) {
				// settings.slack.activity.channels tracks every thread in a watched channel, named or not,
				// and is written as kind 'channel'. The response schema validates on the way OUT, so a
				// kind the enum has not been taught 500s the whole feed rather than dropping one row —
				// which is the failure this pins.
				ts := fmt.Sprintf("%d.000100", slackT0+200)
				id := Exec(t, `INSERT INTO slack_activity
					(dedup_key, kind, channel, channel_name, author, author_name, text,
					 permalink, ts, thread_ts, created_at, fetched_at, messages)
					VALUES (?, 'channel', 'C_WATCH', 'infra-integrations-pr-reviews',
					        'U_ADA', 'Ada', 'can someone review this?', NULL, ?, ?, ?, ?, '[]')`,
					"C_WATCH:"+ts, ts, ts, slackT0+200, slackT0+200)
				defer slackDropRows(t, id)
				r := Do(t, "GET", "/api/v2/slack/conversations", nil)
				Status(t, r, 200)
				item := r.JSON.Get("items").ByID(id)
				True(t, !item.Null(), "the watched-channel conversation is on the feed")
				Eq(t, item.Get("kind"), "channel")
				Eq(t, item.Get("channel_name"), "infra-integrations-pr-reviews")
			})

			t.Run("reports timestamps as epoch milliseconds, not the stored seconds", func(t *testing.T) {
				item := Get(t, "/api/v2/slack/conversations").Get("items").ByID(subject.id)
				Eq(t, item.Get("created_at"), subject.createdAt*1000)
				Eq(t, item.Get("fetched_at"), subject.createdAt*1000)
				Eq(t, item.Get("read_at"), nil)
				Eq(t, item.Get("resolved_at"), nil)
			})

			t.Run("carries the same content the stored rows hold", func(t *testing.T) {
				// Compare against the `slack_activity` rows themselves — what /slack has always rendered —
				// rather than against the fixture only.
				rows := Query(t, "SELECT * FROM slack_activity ORDER BY created_at DESC, id DESC LIMIT 500")
				items := Get(t, "/api/v2/slack/conversations?limit=500").Get("items")

				compared := 0
				for _, row := range rows.Arr() {
					item := items.ByID(row.Get("id"))
					if item.Null() {
						continue
					}
					compared++
					Eq(t, item.Get("kind"), row.Get("kind"))
					Eq(t, item.Get("channel"), row.Get("channel"))
					Eq(t, item.Get("channel_name"), row.Get("channel_name"))
					Eq(t, item.Get("text"), row.Get("text"))
					Eq(t, item.Get("permalink"), row.Get("permalink"))
					Eq(t, item.Get("ts"), row.Get("ts"))
					Eq(t, item.Get("thread_ts"), row.Get("thread_ts"))
					Eq(t, item.Get("task_key"), row.Get("jira_key"))
					Eq(t, item.Get("created_at"), row.Get("created_at").Int()*1000)
					if row.Get("read_at").Null() {
						Eq(t, item.Get("read_at"), nil)
					} else {
						Eq(t, item.Get("read_at"), row.Get("read_at").Int()*1000)
					}
					stored := "[]"
					if !row.Get("messages").Null() {
						stored = row.Get("messages").Str()
					}
					Eq(t, item.Get("messages").Len(), Parse([]byte(stored)).Len(), "the whole stored transcript ships, not a preview of it")
				}
				True(t, compared >= len(convos), "compared %d rows", compared)
			})

			t.Run("pages without overlap or gaps, including across a shared timestamp", func(t *testing.T) {
				all := slackIDs(Get(t, "/api/v2/slack/conversations?limit=500").Get("items"))
				True(t, len(all) >= len(convos))

				walked := slackWalk(t, "/api/v2/slack/conversations?limit=2")
				// Over the rows `all` captured, not over whatever the feed holds by now: a newer row
				// inserted between the unpaged read and this walk sorts to the HEAD of the walk.
				// Filtering to the captured set still fails on a row the paging DROPS or reorders.
				captured := slices.DeleteFunc(slices.Clone(walked), func(id int64) bool { return !slices.Contains(all, id) })
				Eq(t, captured, all, "the paged walk reproduces the unpaged feed exactly")

				// The three rows sharing one created_at are the reason the cursor is composite; a
				// created_at-only cursor loses one of them here.
				for _, c := range convos {
					if c.createdAt == slackT0 {
						True(t, slices.Contains(walked, c.id), "row %d survived the tie", c.id)
					}
				}
			})

			t.Run("pages ?linked=1 without overlap or gaps across a shared timestamp", func(t *testing.T) {
				// The linked page is cut in memory on the same (created_at, id) cursor, so the linked read
				// has to ORDER BY both. With `created_at DESC` alone SQLite hands back the tied rows in
				// insertion order, the filter walks them the other way, and a page boundary inside the tie
				// repeats one row while dropping the rest.
				ids := slackSeedLinked(t, "SB-LINKPAGE")
				defer slackDropRows(t, ids...)
				all := slackIDs(Get(t, "/api/v2/slack/conversations?linked=1&limit=500").Get("items"))
				for _, id := range ids {
					True(t, slices.Contains(all, id), "seeded row %d is in the linked set", id)
				}
				walked := slackWalk(t, "/api/v2/slack/conversations?linked=1&limit=2")
				Eq(t, walked, all, "the paged walk reproduces the unpaged linked set exactly")
			})

			t.Run("rejects a malformed cursor and an out-of-range limit", func(t *testing.T) {
				bad := Do(t, "GET", "/api/v2/slack/conversations?cursor=nonsense", nil)
				Status(t, bad, 400)
				Eq(t, bad.JSON.Get("error", "code"), "invalid_request")

				huge := Do(t, "GET", "/api/v2/slack/conversations?limit=99999", nil)
				Status(t, huge, 400)
				Eq(t, huge.JSON.Get("error", "code"), "invalid_request")
			})
		})

		t.Run("GET /api/v2/slack/conversations/{id}", func(t *testing.T) {
			t.Run("returns one conversation", func(t *testing.T) {
				r := Do(t, "GET", subjectPath, nil)
				Status(t, r, 200)
				Eq(t, r.JSON.Get("id"), subject.id)
				Eq(t, r.JSON.Get("text"), subject.text)
			})

			t.Run("404s an id that does not exist and 400s one that is not a number", func(t *testing.T) {
				missing := Do(t, "GET", "/api/v2/slack/conversations/99999999", nil)
				Status(t, missing, 404)
				Eq(t, missing.JSON.Get("error", "code"), "not_found")

				junk := Do(t, "GET", "/api/v2/slack/conversations/not-a-number", nil)
				Status(t, junk, 400)
				Eq(t, junk.JSON.Get("error", "code"), "invalid_request")
			})
		})

		// ── conversation edits ────────────────────────────────────────────

		t.Run("PATCH /api/v2/slack/conversations/{id}", func(t *testing.T) {
			patch := func(t *testing.T, body J) Res {
				return Do(t, "PATCH", fmt.Sprintf("/api/v2/slack/conversations/%d", subject.id), body)
			}

			t.Run("marks read and unread", func(t *testing.T) {
				read := patch(t, J{"read": true})
				Status(t, read, 200)
				True(t, read.JSON.Get("read_at").Num() > 0, "read_at is stamped")
				Eq(t, read.JSON.Get("read_at"), slackActivityRow(t, subject.id).Get("read_at").Int()*1000)

				unread := patch(t, J{"read": false})
				Eq(t, unread.JSON.Get("read_at"), nil)
				Eq(t, slackActivityRow(t, subject.id).Get("read_at"), nil)
			})

			t.Run("marks resolved and unresolved", func(t *testing.T) {
				done := patch(t, J{"resolved": true})
				Status(t, done, 200)
				True(t, done.JSON.Get("resolved_at").Num() > 0)
				Eq(t, patch(t, J{"resolved": false}).JSON.Get("resolved_at"), nil)
			})

			t.Run("is partial — an unsent field is left alone", func(t *testing.T) {
				patch(t, J{"read": true})
				r := patch(t, J{"resolved": true})
				True(t, r.JSON.Get("read_at").Num() > 0, "marking resolved did not clear read_at")
				True(t, r.JSON.Get("resolved_at").Num() > 0)

				// Leave the row as the other cases expect to find it.
				patch(t, J{"read": false, "resolved": false})
			})

			t.Run("links a board task and unlinks with null", func(t *testing.T) {
				// A locally-minted SB- key: those never round-trip to Jira, so the link and unlink stay
				// entirely local — no network from this test.
				task := SeedTask(t, "F14 link target")
				key := task.Get("jira_key").Str()
				True(t, strings.HasPrefix(key, "SB-"), "expected a local key, got %s", key)

				linked := patch(t, J{"task_id": task.Get("id")})
				Status(t, linked, 200)
				Eq(t, linked.JSON.Get("task_key"), key)
				Eq(t, linked.JSON.Get("task_id"), task.Get("id"))
				Eq(t, slackActivityRow(t, subject.id).Get("jira_key"), key)

				unlinked := patch(t, J{"task_id": nil})
				Eq(t, unlinked.JSON.Get("task_key"), nil)
				Eq(t, unlinked.JSON.Get("task_id"), nil)
				Eq(t, slackActivityRow(t, subject.id).Get("jira_key"), nil)

				// Take the fixture away with us. Linking wrote this conversation's permalink onto the task
				// and unlinking does not clear it, so the task is left with BOTH a jira_key and a
				// slack_permalink — exactly what `GET /api/v2/jira/slack-link-backfill` reports as a
				// candidate, which the integrations tests' "nothing to do" case must not see.
				Do(t, "DELETE", fmt.Sprintf("/api/v2/tasks/%d", task.Get("id").Int()), nil)
			})

			t.Run("404s a task that does not exist, and rejects a malformed body", func(t *testing.T) {
				Status(t, patch(t, J{"task_id": 99999999}), 404)

				bad := patch(t, J{"read": "yes"})
				Status(t, bad, 400)
				Eq(t, bad.JSON.Get("error", "code"), "invalid_request")
				Eq(t, bad.JSON.Get("error", "details").Type(), "array")
			})
		})

		t.Run("POST /api/v2/slack/conversations/read-all", func(t *testing.T) {
			t.Run("marks every unread conversation read and says how many", func(t *testing.T) {
				unread := func(i V) bool { return i.Get("read_at").Null() }
				before := Get(t, "/api/v2/slack/conversations?limit=500").Get("items").Filter(unread)
				True(t, len(before) > 0, "there are unread rows to clear")

				r := Do(t, "POST", "/api/v2/slack/conversations/read-all", nil)
				Status(t, r, 200)

				// Over the rows this test SAW unread, not over a count the whole host has to hold still
				// for: another writer can add an unread row between the count and the POST. Asserting
				// each row we saw is now read still catches a read-all that skips rows or under-reports.
				True(t, r.JSON.Get("marked_read").Int() >= int64(len(before)),
					"marked_read %v is fewer than the %d rows seen unread", r.JSON.Get("marked_read"), len(before))
				still := Get(t, "/api/v2/slack/conversations?limit=500").Get("items")
				for _, row := range before {
					left := still.Some(func(i V) bool { return i.Get("id").Is(row.Get("id")) && unread(i) })
					True(t, !left, "conversation %v was left unread", row.Get("id"))
				}
			})
		})

		// ── replies and the send queue ────────────────────────────────────

		t.Run("POST /api/v2/slack/conversations/{id}/replies", func(t *testing.T) {
			repliesPath := fmt.Sprintf("/api/v2/slack/conversations/%d/replies", subject.id)

			t.Run("parks a queued reply in the send queue and emits slack.queue_changed", func(t *testing.T) {
				var triggered Res
				payload := EventFrom(t, "/api/events/stream", "slack.queue_changed",
					func(p V) bool { return p.Get("pending").Type() == "number" },
					func() { triggered = Do(t, "POST", repliesPath, J{"text": "queued from v2", "queued": true}) },
					20*time.Second)
				Status(t, triggered, 200)
				Eq(t, triggered.JSON.Get("queued"), true)
				Eq(t, triggered.JSON.Get("message"), nil)
				True(t, payload.Get("pending").Num() >= 1, "the event carries the live pending count")

				queued := triggered.JSON.Get("queued_send")
				True(t, !queued.Null(), "the created queue row comes back")
				Eq(t, queued.Get("status"), "pending")
				Eq(t, queued.Get("channel"), "C_TEST")
				Eq(t, queued.Get("text"), "queued from v2")
				// The reply targets the conversation's OWN thread, never a caller-named one.
				Eq(t, queued.Get("thread_ts"), subject.ts)
				row := slackSentRow(t, queued.Get("id").Int())
				Eq(t, row.Get("status"), "pending")
				// Under the default `hold` policy there is no deadline at all; a host left on a timeout
				// policy carries one, in epoch ms.
				if row.Get("fire_at").Null() {
					Eq(t, queued.Get("fire_at"), nil)
				} else {
					Eq(t, queued.Get("fire_at"), row.Get("fire_at").Int()*1000)
				}

				True(t, !Get(t, "/api/v2/slack/queue").Get("items").ByID(queued.Get("id")).Null(), "it shows in the queue")

				// Leave the queue as the other cases found it.
				Do(t, "POST", fmt.Sprintf("/api/v2/slack/queue/%d/cancel", queued.Get("id").Int()), nil)
			})

			t.Run("reports a Slack refusal as a conflict rather than posting blind", func(t *testing.T) {
				// No token is configured on the isolated host, so the post refuses before it would reach
				// the network — the immediate path's failure mode.
				r := Do(t, "POST", repliesPath, J{"text": "posted now"})
				Status(t, r, 409)
				Eq(t, r.JSON.Get("error", "code"), "conflict")
				Match(t, r.JSON.Get("error", "message").Str(), `user_token not configured`)
			})

			t.Run("rejects an empty reply and 404s an unknown conversation", func(t *testing.T) {
				empty := Do(t, "POST", repliesPath, J{"text": "   "})
				Status(t, empty, 400)
				Eq(t, empty.JSON.Get("error", "code"), "invalid_request")

				Status(t, Do(t, "POST", "/api/v2/slack/conversations/99999999/replies", J{"text": "hello"}), 404)
			})
		})

		t.Run("GET /api/v2/slack/queue", func(t *testing.T) {
			t.Run("returns pending rows only, soonest to fire first", func(t *testing.T) {
				later := slackSeedQueued(t, "fires later")
				// Pull one row's fire_at back so the ordering has something to sort.
				Exec(t, "UPDATE slack_sent SET fire_at = fire_at - 600 WHERE id = ?", later)
				sooner := slackSeedQueued(t, "fires sooner")
				Exec(t, "UPDATE slack_sent SET fire_at = fire_at - 1200 WHERE id = ?", sooner)

				r := Do(t, "GET", "/api/v2/slack/queue", nil)
				Status(t, r, 200)
				items := r.JSON.Get("items")
				True(t, !items.Some(func(i V) bool { return i.Get("status").Str() != "pending" }), "only pending rows")

				arr := items.Arr()
				for i := 1; i < len(arr); i++ {
					True(t, arr[i-1].Get("fire_at").Num() <= arr[i].Get("fire_at").Num(), "soonest first: %s", items)
				}

				idx := func(id int64) int {
					return slices.IndexFunc(arr, func(i V) bool { return i.Get("id").Int() == id })
				}
				True(t, idx(sooner) >= 0 && idx(later) >= 0)
				True(t, idx(sooner) < idx(later), "the sooner row is ahead of the later one")

				for _, id := range []int64{sooner, later} {
					Do(t, "POST", fmt.Sprintf("/api/v2/slack/queue/%d/cancel", id), nil)
				}
			})
		})

		t.Run("POST /api/v2/slack/queue/{id}/cancel", func(t *testing.T) {
			t.Run("cancels the row the web UI shows, and emits slack.queue_changed", func(t *testing.T) {
				id := slackSeedQueued(t, "cancel me")
				var triggered Res
				EventFrom(t, "/api/events/stream", "slack.queue_changed",
					func(p V) bool { return p.Get("pending").Type() == "number" },
					func() { triggered = Do(t, "POST", fmt.Sprintf("/api/v2/slack/queue/%d/cancel", id), nil) },
					20*time.Second)
				Status(t, triggered, 200)
				Eq(t, triggered.JSON.Get("status"), "cancelled")
				// The same row, in the same table, that /slack's Send view reads.
				Eq(t, slackSentRow(t, id).Get("status"), "cancelled")

				True(t, Get(t, "/api/v2/slack/queue").Get("items").ByID(id).Null(), "it left the queue")
			})

			t.Run("409s a row that is no longer pending, 404s one that never existed", func(t *testing.T) {
				id := slackSeedQueued(t, "cancel twice")
				Status(t, Do(t, "POST", fmt.Sprintf("/api/v2/slack/queue/%d/cancel", id), nil), 200)

				again := Do(t, "POST", fmt.Sprintf("/api/v2/slack/queue/%d/cancel", id), nil)
				Status(t, again, 409)
				Eq(t, again.JSON.Get("error", "code"), "conflict")

				Status(t, Do(t, "POST", "/api/v2/slack/queue/99999999/cancel", nil), 404)
			})
		})

		t.Run("POST /api/v2/slack/queue/{id}/approve", func(t *testing.T) {
			t.Run("takes the row out of the queue and emits slack.queue_changed", func(t *testing.T) {
				id := slackSeedQueued(t, "approve me")
				var triggered Res
				EventFrom(t, "/api/events/stream", "slack.queue_changed",
					func(p V) bool { return p.Get("pending").Type() == "number" },
					func() { triggered = Do(t, "POST", fmt.Sprintf("/api/v2/slack/queue/%d/approve", id), nil) },
					20*time.Second)
				Status(t, triggered, 200)

				// With no token, the post is refused before the network — so the row leaves `pending` as
				// `failed`, carrying Slack's reason. The point pinned is that approve moved the row and
				// told the truth about where it landed.
				Eq(t, triggered.JSON.Get("status"), "failed")
				Match(t, triggered.JSON.Get("error").Str(), `user_token not configured`)
				Eq(t, slackSentRow(t, id).Get("status"), "failed")

				True(t, Get(t, "/api/v2/slack/queue").Get("items").ByID(id).Null(), "it left the queue")
			})

			t.Run("409s a row that is no longer pending, 404s one that never existed", func(t *testing.T) {
				id := slackSeedQueued(t, "approve twice")
				Status(t, Do(t, "POST", fmt.Sprintf("/api/v2/slack/queue/%d/approve", id), nil), 200)
				Status(t, Do(t, "POST", fmt.Sprintf("/api/v2/slack/queue/%d/approve", id), nil), 409)
				Status(t, Do(t, "POST", "/api/v2/slack/queue/99999999/approve", nil), 404)
			})
		})

		// ── the sent log ──────────────────────────────────────────────────

		t.Run("GET /api/v2/slack/sent", func(t *testing.T) {
			t.Run("returns every outbound row, newest first, in every state", func(t *testing.T) {
				r := Do(t, "GET", "/api/v2/slack/sent?limit=500", nil)
				Status(t, r, 200)
				items := r.JSON.Get("items").Arr()
				True(t, len(items) > 0)

				states := map[string]bool{}
				for _, i := range items {
					states[i.Get("status").Str()] = true
				}
				True(t, states["cancelled"] && states["failed"], "saw %v", states)

				for i := 1; i < len(items); i++ {
					True(t, items[i-1].Get("created_at").Num() >= items[i].Get("created_at").Num(), "newest first")
				}

				row := items[0]
				Eq(t, row.Get("channel").Type(), "string")
				Eq(t, row.Get("created_at"), slackSentRow(t, row.Get("id").Int()).Get("created_at").Int()*1000)
			})

			t.Run("pages without overlap", func(t *testing.T) {
				all := slackIDs(Get(t, "/api/v2/slack/sent?limit=500").Get("items"))
				Eq(t, slackWalk(t, "/api/v2/slack/sent?limit=2"), all)
			})
		})

		// ── connection, users, refresh ────────────────────────────────────

		t.Run("the workspace connection", func(t *testing.T) {
			t.Run("reports an unconfigured workspace as a fact, not an error", func(t *testing.T) {
				r := Do(t, "GET", "/api/v2/slack/connection", nil)
				Status(t, r, 200)
				Eq(t, r.JSON.Get("user_token_configured"), false)
				Eq(t, r.JSON.Get("bot_token_configured"), false)
				Eq(t, r.JSON.Get("team_id"), nil)
				Eq(t, r.JSON.Get("user_id"), nil)
				// Never the tokens themselves.
				True(t, !r.JSON.Has("user_token") && !r.JSON.Has("bot_token"))
			})

			t.Run("rejects a connection test with no token before it reaches Slack", func(t *testing.T) {
				empty := Do(t, "POST", "/api/v2/slack/connection-test", J{})
				Status(t, empty, 400)
				Eq(t, empty.JSON.Get("error", "code"), "invalid_request")

				Status(t, Do(t, "POST", "/api/v2/slack/connection-test", J{"user_token": "   "}), 400)
			})

			t.Run("reports an unusable token as a conflict when listing users", func(t *testing.T) {
				r := Do(t, "GET", "/api/v2/slack/users", nil)
				Status(t, r, 409)
				Eq(t, r.JSON.Get("error", "code"), "conflict")
				Match(t, r.JSON.Get("error", "message").Str(), `not_configured`)
			})

			t.Run("surfaces a failed feed refresh instead of pretending it worked", func(t *testing.T) {
				// The feed fetch fails on a missing token before any request, so this runs the real cron
				// path with no network.
				r := Do(t, "POST", "/api/v2/slack/conversations/refresh", nil)
				Status(t, r, 500)
				Eq(t, r.JSON.Get("error", "code"), "internal")
				Match(t, r.JSON.Get("error", "message").Str(), `user_token not configured`)
			})

			t.Run("404s a refetch of a conversation that does not exist", func(t *testing.T) {
				r := Do(t, "POST", "/api/v2/slack/conversations/99999999/refetch", nil)
				Status(t, r, 404)
				Eq(t, r.JSON.Get("error", "code"), "not_found")
			})
		})

		// ── the agent-backed actions ──────────────────────────────────────

		t.Run("the agent-backed actions", func(t *testing.T) {
			// `jira-issue`, `title-suggestion`, `link-suggestion` and `reply-suggestion` each spawn a real
			// one-shot agent (and, for the first, file a real Jira issue) on their happy path — network, a
			// seat, and no determinism at all. What IS deterministic, and what a client depends on, is
			// that each resolves its conversation FIRST and refuses a missing one before doing any of
			// that. A regression that moved the lookup after the agent call would hang the suite instead
			// of 404ing, which is exactly the failure worth catching.
			for _, action := range []string{"jira-issue", "title-suggestion", "link-suggestion", "reply-suggestion"} {
				t.Run(fmt.Sprintf("404s %s for a conversation that does not exist", action), func(t *testing.T) {
					r := Do(t, "POST", fmt.Sprintf("/api/v2/slack/conversations/99999999/%s", action), J{})
					Status(t, r, 404)
					Eq(t, r.JSON.Get("error", "code"), "not_found")
					Match(t, r.JSON.Get("error", "message").Str(), `slack conversation 99999999`)
				})
			}

			t.Run("400s a non-numeric conversation id rather than 404ing it", func(t *testing.T) {
				r := Do(t, "POST", "/api/v2/slack/conversations/not-a-number/jira-issue", J{})
				Status(t, r, 400)
				Eq(t, r.JSON.Get("error", "code"), "invalid_request")
			})

			t.Run("link_jira:false files no Jira issue — the task takes a local SB-<n>", func(t *testing.T) {
				// A row of its own: linking it gives it a jira_key, which the feed cases above must not
				// see. The test host has no Jira, so a create-issue call here would 409 — reaching 200 is
				// the proof Jira was skipped.
				id := Exec(t, `INSERT INTO slack_activity
					(dedup_key, kind, channel, channel_name, author, author_name, text, ts, messages)
					VALUES ('C_TEST:local:1', 'mention', 'C_TEST', 'sb-f14', 'U_ADA', 'Ada', 'local only', '1.0', '[]')`)
				defer slackDropRows(t, id)
				r := Do(t, "POST", fmt.Sprintf("/api/v2/slack/conversations/%d/jira-issue", id), J{"title": "Local only", "link_jira": false})
				Status(t, r, 200)
				Match(t, r.JSON.Get("task_key").Str(), `^SB-\d+$`)
				Eq(t, r.JSON.Get("task_id").Type(), "number")
				Eq(t, slackActivityRow(t, id).Get("jira_key"), r.JSON.Get("task_key"), "the thread links to the local task")
			})

			t.Run("validates the jira-issue body before it looks anything up", func(t *testing.T) {
				r := Do(t, "POST", "/api/v2/slack/conversations/99999999/jira-issue", J{"repo_id": "the first one"})
				Status(t, r, 400)
				Eq(t, r.JSON.Get("error", "code"), "invalid_request")
				Eq(t, r.JSON.Get("error", "details").Type(), "array", "the schema issues ride along as details")
			})
		})
	})
}
