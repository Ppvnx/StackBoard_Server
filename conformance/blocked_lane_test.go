//go:build conformance

package conformance_test

// The Blocked lane: the third Awaiting column, and the only one whose REASON is part of the move.
//
// Blocked means "stuck on something neither the agent nor the user can do" — next to Awaiting Answers
// (the agent asked YOU something) and Awaiting User Action (you can do the next step). Because the
// status alone does not say WHICH outside thing is in the way, a move into it carries an optional
// reason which the host keeps on the card AND mirrors onto the Jira ticket.
//
// The comment body itself is internal/blocked's TestCommentBody. Here is the write path over /api/v2,
// which is where "a human's reason is kept for `blocked` and dropped everywhere else" is observable.
// The harness host has no Jira configured, so the comment itself is a no-op.

import (
	"fmt"
	"testing"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

func TestBlockedLane(t *testing.T) {
	path := func(id int64) string { return fmt.Sprintf("/api/v2/tasks/%d", id) }

	t.Run("the Blocked lane", func(t *testing.T) {
		t.Run("PATCH /api/v2/tasks/{id}", func(t *testing.T) {
			t.Run("keeps a human's reason for blocked, as the card's own verdict", func(t *testing.T) {
				id := SeedTask(t, "blocked with a reason").Get("id").Int()
				API(t, "PATCH", path(id), J{"column_id": "blocked", "column_reason": "waiting on the platform team (OPS-412)"})
				updated := Get(t, path(id))
				Eq(t, updated.Get("column_id"), "blocked")
				Eq(t, updated.Get("judge_last_reason"), "waiting on the platform team (OPS-412)")
				Eq(t, updated.Get("judge_last_source"), "user")
			})

			t.Run("moves with no verdict when no reason is given — the reason is optional", func(t *testing.T) {
				id := SeedTask(t, "blocked, reason-less").Get("id").Int()
				API(t, "PATCH", path(id), J{"column_id": "blocked"})
				updated := Get(t, path(id))
				Eq(t, updated.Get("column_id"), "blocked")
				Eq(t, updated.Get("judge_last_reason"), nil)
			})

			t.Run("refuses an agent session — Blocked is the user's lane (#4820)", func(t *testing.T) {
				// Its reason would be posted on the Jira ticket as a comment nobody approved. The CLI
				// sends the header from inside a PTY, and for a BBot Triage proposal the host carries out.
				const hdr, val = "x-stackboard-session", "1"
				id := SeedTask(t, "agent tries to block").Get("id").Int()
				r := Do(t, "PATCH", path(id), J{"column_id": "blocked", "column_reason": "waiting on infra"}, hdr, val)
				Status(t, r, 409)
				Match(t, r.Text, `awaiting_user_action`)
				updated := Get(t, path(id))
				Ne(t, updated.Get("column_id"), "blocked")
				Eq(t, updated.Get("judge_last_reason"), nil)
				// …and the lanes it DOES have still move, its reason stamped as an agent's verdict.
				API(t, "PATCH", path(id), J{"column_id": "awaiting_user_action", "column_reason": "waiting on infra"}, hdr, val)
				updated = Get(t, path(id))
				Eq(t, updated.Get("column_id"), "awaiting_user_action")
				Eq(t, updated.Get("judge_last_source"), "agent")
				Eq(t, updated.Get("judge_last_reason"), "waiting on infra")
			})

			t.Run("still ignores a human's reason on every other column", func(t *testing.T) {
				id := SeedTask(t, "not blocked").Get("id").Int()
				API(t, "PATCH", path(id), J{"column_id": "in_review", "column_reason": "should not stick"})
				updated := Get(t, path(id))
				Eq(t, updated.Get("column_id"), "in_review")
				Eq(t, updated.Get("judge_last_reason"), nil)
			})
		})
	})
}
