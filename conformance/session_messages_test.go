//go:build conformance

package conformance_test

// Session messages: one agent session's words to another task's session (message_session), parked
// for the user like every outward send. The properties that matter: (1) nothing reaches the recipient
// before the user approves it, (2) an approved message lands in the recipient's PTY through its message
// queue, framed as another session's words with the way back, (3) the sender reads its peers and their
// context, and can withdraw what it queued, and (4) a decided row is decided — a second approve is a 409.

import (
	"fmt"
	"strings"
	"testing"
	"time"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

func TestSessionMessages(t *testing.T) {
	from := SeedTask(t, "session-message sender").Get("id").Int()
	fromRun := Exec(t, `INSERT INTO agent_run (task_id) VALUES (?)`, from)
	to := SeedTask(t, "session-message recipient").Get("id").Int()
	MoveTask(t, to, "in_progress")
	toRun, _ := SeedRun(t, to, "stty raw -echo; printf '%s\\n' "+PtyReadyMarker+"; exec cat")
	buffer := func() string { return smokeBuffer(t, toRun).Get("data").Str() }
	Until(t, "the recipient's replay to reach the host", 20*time.Second, func() bool {
		return strings.Contains(buffer(), PtyReadyMarker)
	})
	send := func(t *testing.T, to int64, message string) Res {
		return Do(t, "POST", fmt.Sprintf("/api/v2/session-messages?run=%d", fromRun), J{"to": to, "message": message})
	}

	t.Run("the sender reads its peers", func(t *testing.T) {
		peers := Get(t, fmt.Sprintf("/api/v2/session-messages/peers?run=%d", fromRun)).Get("items")
		peer := peers.Find(func(p V) bool { return p.Get("task_id").Is(to) })
		Eq(t, peer.Get("run_id"), toRun)
		Eq(t, peer.Get("title"), "session-message recipient")
		True(t, peers.Find(func(p V) bool { return p.Get("task_id").Is(from) }).Null(), "the caller is not its own peer")

		ctx := Get(t, fmt.Sprintf("/api/v2/session-messages/peers/%d", to))
		True(t, strings.Contains(ctx.Get("context").Str(), "session-message recipient"), "context names the task: %s", ctx.Get("context").Str())
		Status(t, Do(t, "GET", "/api/v2/session-messages/peers/999999", nil), 404)
	})

	t.Run("refuses a message to itself, to no task, or with no words", func(t *testing.T) {
		Status(t, send(t, from, "hello me"), 400)
		Status(t, send(t, 999999, "hello nobody"), 404)
		Status(t, send(t, to, "   "), 400)
	})

	t.Run("an agent withdraws what it queued", func(t *testing.T) {
		r := send(t, to, "never mind")
		Status(t, r, 200)
		id := r.JSON.Get("id").Int()
		out := API(t, "POST", fmt.Sprintf("/api/v2/outbound/cancel?run=%d", fromRun), J{"kind": "session_message", "id": id})
		Eq(t, out.Get("status"), "cancelled")
		Status(t, Do(t, "POST", fmt.Sprintf("/api/v2/session-messages/%d/cancel", id), nil), 409)
	})

	t.Run("the user cancels one", func(t *testing.T) {
		id := send(t, to, "drop this").JSON.Get("id").Int()
		Eq(t, API(t, "POST", fmt.Sprintf("/api/v2/session-messages/%d/cancel", id), nil).Get("status"), "cancelled")
	})

	t.Run("waits for approval, then reaches the recipient's session", func(t *testing.T) {
		body := "The auth fixture moved to testdata/auth " + Uniq("m")
		r := send(t, to, body)
		Status(t, r, 200)
		row := r.JSON
		id := row.Get("id").Int()
		Eq(t, row.Get("kind"), "session_message")
		Eq(t, row.Get("status"), "pending")
		Eq(t, row.Get("task_id"), from)
		Eq(t, row.Get("to_task_id"), to)
		Eq(t, row.Get("target"), fmt.Sprintf("#%d session-message recipient", to))

		pending := Get(t, "/api/v2/outbound/pending").Get("items").Find(func(i V) bool {
			return i.Get("kind").Is("session_message") && i.Get("id").Is(id)
		})
		Eq(t, pending.Get("to_task_id"), to)
		focus := Get(t, "/api/v2/priority").Get("items").Find(func(i V) bool {
			return i.Get("kind").Is("session_message") && i.Get("ref_id").Is(id)
		})
		Eq(t, focus.Get("signal"), "approval")
		time.Sleep(time.Second)
		True(t, !strings.Contains(buffer(), body), "nothing reaches the recipient before the approve")

		Eq(t, API(t, "POST", fmt.Sprintf("/api/v2/session-messages/%d/approve", id), nil).Get("status"), "sent")
		Until(t, "the message to reach the recipient's PTY", 20*time.Second, func() bool { return strings.Contains(buffer(), body) })
		got := buffer()
		True(t, strings.Contains(got, fmt.Sprintf(`<stackboard-message from="%d">`, from)), "framed as another session's words: %q", got)
		True(t, strings.Contains(got, fmt.Sprintf("message_session with to=%d", from)), "names the way back: %q", got)

		Status(t, Do(t, "POST", fmt.Sprintf("/api/v2/session-messages/%d/approve", id), nil), 409)
		mine := Get(t, fmt.Sprintf("/api/v2/outbound?run=%d", fromRun)).Get("items").Find(func(i V) bool {
			return i.Get("kind").Is("session_message") && i.Get("id").Is(id)
		})
		Eq(t, mine.Get("status"), "sent")
	})
}
