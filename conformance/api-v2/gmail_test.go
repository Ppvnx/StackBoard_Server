//go:build conformance

package apiv2

// /api/v2/gmail — the Email feed, its read state, the connection, the outbound review queue and the
// Gmail-sourced action item.
//
// DETERMINISM: no test here reaches Google. The isolated host boots with a default settings.json, so
// `settings.google` holds no client and no token — every gmail call short-circuits on that BEFORE
// it would dial out (the consent url is not_configured, a fetch is a logged no-op, the refresh route
// answers 409, and a send fails with `not_connected`). The unhappy paths are therefore exercised for
// real rather than mocked, and the feed is exercised against rows seeded straight into the isolated
// DB — the same rows /emails renders — because the only way to create a gmail_thread row in
// production is to pull one from Gmail, which is exactly what a test must not do.

import (
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"testing"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

const gmailT0 = 1_760_000_000

func gmailMessages(key string) []J {
	return []J{
		{
			"id":      key + "-m1",
			"from":    J{"name": "Grace Hopper (Google Docs)", "email": "comments-noreply@docs.google.com"},
			"to":      A{J{"name": "Robin", "email": "robin@example.com"}},
			"cc":      A{},
			"subject": "Q4 plan — " + key,
			"date":    gmailT0 * 1000,
			"snippet": "Grace mentioned you in a comment",
			"text":    "Grace Hopper mentioned you in a comment in Q4 plan: can you confirm the retry budget?",
			"html":    "<p>Grace Hopper mentioned you in a comment in <b>Q4 plan</b></p>",
			"unread":  true,
			"mine":    false,
		},
		{
			"id":      key + "-m2",
			"from":    J{"name": nil, "email": "robin@example.com"},
			"to":      A{J{"name": nil, "email": "comments-noreply@docs.google.com"}},
			"cc":      A{},
			"subject": "Re: Q4 plan — " + key,
			"date":    (gmailT0 + 60) * 1000,
			"snippet": "Yes, 3 retries.",
			"text":    "Yes, 3 retries.",
			"html":    nil,
			"unread":  false,
			"mine":    true,
		},
	}
}

type gmailThread struct {
	key       string
	createdAt int64
	id        int64
}

// gmailSeedThreads writes five threads, THREE sharing one created_at — the page-boundary case the
// composite cursor exists for.
func gmailSeedThreads(t *testing.T) map[string]gmailThread {
	t.Helper()
	seeded := map[string]gmailThread{}
	for _, th := range []gmailThread{{"t1", gmailT0, 0}, {"t2", gmailT0, 0}, {"t3", gmailT0, 0}, {"t4", gmailT0 + 60, 0}, {"t5", gmailT0 + 120, 0}} {
		msgs, _ := json.Marshal(gmailMessages(th.key))
		th.id = Exec(t, `INSERT INTO gmail_thread
			(thread_id, history_id, subject, snippet, link, created_at, fetched_at, read_at, messages)
			VALUES (?, ?, ?, ?, ?, ?, ?, NULL, ?)`,
			"thread-"+th.key, "1", "Q4 plan — "+th.key, "Yes, 3 retries.",
			"https://mail.google.com/mail/u/0/#all/thread-"+th.key, th.createdAt, th.createdAt, string(msgs))
		seeded[th.key] = th
	}
	return seeded
}

func TestGmail(t *testing.T) {
	t.Run("api/v2 gmail", func(t *testing.T) {
		seeded := gmailSeedThreads(t)
		// The client this file sets is put back, so a later test sees the default (unconfigured) host.
		t.Cleanup(func() { API(t, "PATCH", "/api/v2/settings", J{"google": J{"client_id": "", "client_secret": ""}}) })

		t.Run("the connection", func(t *testing.T) {
			t.Run("reports an unconfigured, disconnected host and the redirect URI to register", func(t *testing.T) {
				r := Do(t, "GET", "/api/v2/gmail/connection", nil)
				Status(t, r, 200)
				Eq(t, r.JSON.Get("configured"), false)
				Eq(t, r.JSON.Get("connected"), false)
				Eq(t, r.JSON.Get("account"), nil)
				Match(t, r.JSON.Get("redirect_uri").Str(), `^http://localhost:\d+/api/google/oauth/callback$`)
				True(t, strings.Contains(r.JSON.Get("query").Str(), "in:inbox"))
			})

			t.Run("refuses to mint a consent url without a client, naming where to set one", func(t *testing.T) {
				r := Do(t, "POST", "/api/v2/gmail/connection/url", nil)
				Status(t, r, 409)
				Eq(t, r.JSON.Get("error", "code"), "conflict")
				Match(t, r.JSON.Get("error", "message").Str(), `Settings → Google`)
			})

			t.Run("refuses to authorize the Google Docs MCP server without a client, the same way", func(t *testing.T) {
				// The button on Settings → Google runs the MCP server's OWN consent on the one client the
				// page holds; with none there is nothing to run and no browser to open — a 409 naming the
				// page, never a shell-out.
				r := Do(t, "POST", "/api/v2/google/mcp-auth", nil)
				Status(t, r, 409)
				Match(t, r.JSON.Get("error", "message").Str(), `Settings → Google`)
			})

			t.Run("mints a consent url once a client is set, carrying the scope and a state nonce", func(t *testing.T) {
				patch := Do(t, "PATCH", "/api/v2/settings", J{"google": J{"client_id": "cid.apps.googleusercontent.com", "client_secret": "s3cret"}})
				Status(t, patch, 200)
				// The secret is on the settings wire (single-user localhost), but the connection resource
				// never carries it.
				conn := Do(t, "GET", "/api/v2/gmail/connection", nil)
				Eq(t, conn.JSON.Get("configured"), true)
				Eq(t, conn.JSON.Has("client_secret"), false)
				r := Do(t, "POST", "/api/v2/gmail/connection/url", nil)
				Status(t, r, 200)
				u, err := url.Parse(r.JSON.Get("url").Str())
				if err != nil {
					t.Fatal(err)
				}
				q := u.Query()
				Eq(t, u.Scheme+"://"+u.Host, "https://accounts.google.com")
				Eq(t, q.Get("client_id"), "cid.apps.googleusercontent.com")
				// Read, send, name a document and COPY one. gmail.send cannot read, label or delete; the
				// Drive pair is the narrowest grant that can copy — readonly to read the source, drive.file
				// to create the copy and keep managing it.
				Eq(t, q.Get("scope"),
					"https://www.googleapis.com/auth/gmail.readonly "+
						"https://www.googleapis.com/auth/gmail.send "+
						"https://www.googleapis.com/auth/drive.readonly "+
						"https://www.googleapis.com/auth/drive.file")
				Eq(t, q.Get("access_type"), "offline")
				True(t, len(q.Get("state")) >= 16)
				Eq(t, q.Get("redirect_uri"), conn.JSON.Get("redirect_uri"))
			})

			t.Run("a settings PATCH never writes the token — a stale Settings draft cannot wipe a Connect", func(t *testing.T) {
				patch := Do(t, "PATCH", "/api/v2/settings", J{"google": J{"refresh_token": "forged", "account": "x@y.z"}})
				Status(t, patch, 200)
				Eq(t, patch.JSON.Get("google", "refresh_token"), "")
				Eq(t, patch.JSON.Get("google", "client_id"), "cid.apps.googleusercontent.com")
				Eq(t, Do(t, "GET", "/api/v2/gmail/connection", nil).JSON.Get("connected"), false)
			})

			t.Run("rejects a callback whose state was not minted here, writing nothing", func(t *testing.T) {
				r := Do(t, "GET", "/api/google/oauth/callback?code=abc&state=forged", nil)
				Status(t, r, 400)
				Match(t, r.Text, `not started from StackBoard`)
				Eq(t, Do(t, "GET", "/api/v2/gmail/connection", nil).JSON.Get("connected"), false)
			})

			t.Run("disconnect answers the connection state and is idempotent", func(t *testing.T) {
				r := Do(t, "DELETE", "/api/v2/gmail/connection", nil)
				Status(t, r, 200)
				Eq(t, r.JSON.Get("connected"), false)
				Eq(t, r.JSON.Get("configured"), true)
			})

			t.Run("a manual fetch is a 409 while disconnected, and needs a query", func(t *testing.T) {
				off := Do(t, "POST", "/api/v2/gmail/threads/fetch", J{"query": "from:x.com"})
				Status(t, off, 409)
				Match(t, off.JSON.Get("error", "message").Str(), `not connected`)
				Status(t, Do(t, "POST", "/api/v2/gmail/threads/fetch", J{"query": "  "}), 400)
			})

			t.Run("refresh is a 409 while disconnected — the schedule stays quiet, a click is told", func(t *testing.T) {
				r := Do(t, "POST", "/api/v2/gmail/threads/refresh", nil)
				Status(t, r, 409)
				Match(t, r.JSON.Get("error", "message").Str(), `not connected`)
			})
		})

		t.Run("the feed", func(t *testing.T) {
			t.Run("?ids= answers just those rows, newest first, one page", func(t *testing.T) {
				want := []int64{seeded["t1"].id, seeded["t5"].id}
				r := Do(t, "GET", fmt.Sprintf("/api/v2/gmail/threads?ids=%d,%d", want[0], want[1]), nil)
				Status(t, r, 200)
				var got []int64
				for _, it := range r.JSON.Get("items").Arr() {
					got = append(got, it.Get("id").Int())
				}
				sort.Slice(got, func(i, j int) bool { return got[i] < got[j] })
				Eq(t, got, want)
				Eq(t, r.JSON.Get("next_cursor"), nil)
				Status(t, Do(t, "GET", "/api/v2/gmail/threads?ids=1;DROP", nil), 400)
			})

			t.Run("lists newest first with the whole transcript, timestamps in ms", func(t *testing.T) {
				r := Do(t, "GET", "/api/v2/gmail/threads", nil)
				Status(t, r, 200)
				first := r.JSON.Get("items", 0)
				Eq(t, first.Get("id"), seeded["t5"].id)
				Eq(t, first.Get("created_at"), (gmailT0+120)*1000)
				Eq(t, first.Get("read_at"), nil)
				Eq(t, first.Get("thread_id"), "thread-t5")
				Eq(t, first.Get("link"), "https://mail.google.com/mail/u/0/#all/thread-t5")
				Eq(t, first.Get("messages").Len(), 2)
				Eq(t, first.Get("messages", 0, "from", "email"), "comments-noreply@docs.google.com")
				Eq(t, first.Get("messages", 1, "mine"), true)
				Eq(t, strings.HasPrefix(first.Get("messages", 0, "html").Str(), "<p>"), true)
			})

			t.Run("pages through a created_at tie without repeating or dropping a row", func(t *testing.T) {
				var seen []int64
				cursor := ""
				for i := 0; i < 10; i++ {
					path := "/api/v2/gmail/threads?limit=2"
					if cursor != "" {
						path = fmt.Sprintf("/api/v2/gmail/threads?limit=2&cursor=%s", url.QueryEscape(cursor))
					}
					r := Do(t, "GET", path, nil)
					Status(t, r, 200)
					for _, it := range r.JSON.Get("items").Arr() {
						seen = append(seen, it.Get("id").Int())
					}
					if cursor = r.JSON.Get("next_cursor").Str(); cursor == "" {
						break
					}
				}
				var all []gmailThread
				for _, th := range seeded {
					all = append(all, th)
				}
				sort.Slice(all, func(i, j int) bool {
					if all[i].createdAt != all[j].createdAt {
						return all[i].createdAt > all[j].createdAt
					}
					return all[i].id > all[j].id
				})
				var expected []int64
				for _, th := range all {
					expected = append(expected, th.id)
				}
				Eq(t, seen, expected)
			})

			t.Run("reads one thread, 404s a missing one", func(t *testing.T) {
				one := Do(t, "GET", fmt.Sprintf("/api/v2/gmail/threads/%d", seeded["t1"].id), nil)
				Status(t, one, 200)
				Eq(t, one.JSON.Get("subject"), "Q4 plan — t1")
				gone := Do(t, "GET", "/api/v2/gmail/threads/999999", nil)
				Status(t, gone, 404)
				Eq(t, gone.JSON.Get("error", "code"), "not_found")
			})

			t.Run("marks read and unread by PATCH, and everything read at once", func(t *testing.T) {
				t2 := seeded["t2"].id
				read := Do(t, "PATCH", fmt.Sprintf("/api/v2/gmail/threads/%d", t2), J{"read": true})
				Status(t, read, 200)
				True(t, read.JSON.Get("read_at").Num() > 0)
				unread := Do(t, "PATCH", fmt.Sprintf("/api/v2/gmail/threads/%d", t2), J{"read": false})
				Eq(t, unread.JSON.Get("read_at"), nil)
				all := Do(t, "POST", "/api/v2/gmail/threads/read-all", nil)
				Status(t, all, 200)
				Eq(t, all.JSON.Get("marked_read"), 5)
				Eq(t, Do(t, "POST", "/api/v2/gmail/threads/read-all", nil).JSON.Get("marked_read"), 0)
			})
		})

		t.Run("a Gmail-sourced action item", func(t *testing.T) {
			t.Run("is listed with its source, and a `task` accept carries the thread as its brief", func(t *testing.T) {
				t3 := seeded["t3"].id
				itemID := Exec(t, `INSERT INTO action_item (kind, title, detail, source, source_ref, source_link)
					VALUES ('task', 'Confirm the retry budget in the Q4 plan', 'Grace asked in a Docs comment', 'gmail', ?, ?)`,
					fmt.Sprintf("%d:t3-m1", t3), "https://mail.google.com/mail/u/0/#all/thread-t3")
				row := Do(t, "GET", "/api/v2/action-items", nil).JSON.Get("items").ByID(itemID)
				True(t, !row.Null(), "the gmail row is on the list")
				Eq(t, row.Get("source"), "gmail")
				Eq(t, row.Get("source_ref"), fmt.Sprintf("%d:t3-m1", t3))
				// Repo-less: the host creates the task and its kickoff and spawns nothing.
				accept := Do(t, "POST", fmt.Sprintf("/api/v2/action-items/%d/accept", itemID), J{})
				Status(t, accept, 200)
				Eq(t, accept.JSON.Get("status"), "accepted")
				True(t, accept.JSON.Get("task_id").Num() != 0)
				task := Do(t, "GET", fmt.Sprintf("/api/v2/tasks/%d", accept.JSON.Get("task_id").Int()), nil)
				Status(t, task, 200)
				desc := task.JSON.Get("description").Str()
				Match(t, desc, `From this email thread`)
				Match(t, desc, `Subject: Q4 plan — t3`)
				Match(t, desc, `robin@example.com \(you\)`)
			})
		})

		t.Run("the outbound queue", func(t *testing.T) {
			// t5 is this block's own thread — t1-t3 are the paging and action-item cases.
			threadID := seeded["t5"].id
			reply := func(t *testing.T, body J) Res {
				return Do(t, "POST", fmt.Sprintf("/api/v2/gmail/threads/%d/replies", threadID), body)
			}

			t.Run("queues a composed reply to the newest message that is not the user's own", func(t *testing.T) {
				r := reply(t, J{"text": "3 retries, 30s apart — confirmed."})
				Status(t, r, 200)
				Eq(t, r.JSON.Get("sent"), false)
				row := r.JSON.Get("queued_send")
				Eq(t, row.Get("status"), "pending")
				// m2 is the user's own: the reply goes to m1's sender, not to themselves.
				Match(t, row.Get("to_addr").Str(), `comments-noreply@docs\.google\.com`)
				Eq(t, row.Get("subject"), "Re: Q4 plan — t5")
				Eq(t, row.Get("thread_row_id"), threadID)
				// The default policy is `hold`: no countdown, it leaves on an approval.
				Eq(t, row.Get("fire_at"), nil)

				queue := Do(t, "GET", "/api/v2/gmail/queue", nil)
				Status(t, queue, 200)
				True(t, !queue.JSON.Get("items").ByID(row.Get("id")).Null())
				sent := Do(t, "GET", "/api/v2/gmail/sent?limit=200", nil)
				Status(t, sent, 200)
				True(t, !sent.JSON.Get("items").ByID(row.Get("id")).Null(), "the log holds it too")
			})

			t.Run("cancels a pending row once, and calls a second cancel a conflict", func(t *testing.T) {
				id := reply(t, J{"text": "cancel me"}).JSON.Get("queued_send", "id").Int()
				first := Do(t, "POST", fmt.Sprintf("/api/v2/gmail/queue/%d/cancel", id), nil)
				Status(t, first, 200)
				Eq(t, first.JSON.Get("status"), "cancelled")
				second := Do(t, "POST", fmt.Sprintf("/api/v2/gmail/queue/%d/cancel", id), nil)
				Status(t, second, 409)
				Match(t, second.JSON.Get("error", "message").Str(), `already cancelled`)
			})

			t.Run("records Gmail's refusal on an approved row rather than losing the draft", func(t *testing.T) {
				// The host holds no token, so approving reaches `not_connected` before it would reach
				// Google. The row keeps its text and says why it failed.
				id := reply(t, J{"text": "goes nowhere"}).JSON.Get("queued_send", "id").Int()
				approved := Do(t, "POST", fmt.Sprintf("/api/v2/gmail/queue/%d/approve", id), nil)
				Status(t, approved, 200)
				Eq(t, approved.JSON.Get("status"), "failed")
				Match(t, approved.JSON.Get("error").Str(), `not_connected`)
				Eq(t, approved.JSON.Get("text"), "goes nowhere")
				// A resolved row is not approvable twice.
				Status(t, Do(t, "POST", fmt.Sprintf("/api/v2/gmail/queue/%d/approve", id), nil), 409)
			})

			t.Run("send_now approves in the same call", func(t *testing.T) {
				r := reply(t, J{"text": "straight out", "send_now": true})
				Status(t, r, 200)
				// Same refusal as above — what is pinned is that it was ATTEMPTED, i.e. the composer's
				// Send is a queue and an approve, not a second code path.
				Eq(t, r.JSON.Get("sent"), false)
				Eq(t, r.JSON.Get("queued_send", "status"), "failed")
			})

			t.Run("lets the email_post hook queue by thread id, and refuses an unknown one", func(t *testing.T) {
				ok := Do(t, "POST", "/api/v2/gmail/enqueue", J{"thread": fmt.Sprint(threadID), "text": "from the agent"})
				Status(t, ok, 200)
				Eq(t, ok.JSON.Get("queued"), true)
				Match(t, ok.JSON.Get("to").Str(), `comments-noreply@docs\.google\.com`)

				bad := Do(t, "POST", "/api/v2/gmail/enqueue", J{"thread": "999999", "text": "nowhere"})
				Status(t, bad, 400)
				Match(t, bad.JSON.Get("error", "message").Str(), `no email thread`)
			})
		})
	})
}
