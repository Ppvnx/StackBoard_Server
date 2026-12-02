//go:build conformance

package conformance_test

// Done closes the card's hub rows. A "PR Merged" / "CI Failed" / "agent is waiting" row is a thing to
// click about a card still in flight; once the card reaches Done (or Obsolete) the rows resolve
// themselves. The resolve hangs off `task.column_changed`, which EVERY move emits — board drag, API,
// judge, poller — so this covers all of them.

import (
	"testing"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

// doneReadAt is a hub row's read_at as the list serves it.
func doneReadAt(t *testing.T, id int64) V {
	t.Helper()
	return Get(t, "/api/v2/notifications?limit=500").Get("items").ByID(id).Get("read_at")
}

func TestDoneResolvesNotifications(t *testing.T) {
	// Also the install point: GET /api/v2/notifications wires the subscribers if boot-time restore hasn't.
	Get(t, "/api/v2/notifications?limit=1")

	t.Run("a task reaching a terminal column", func(t *testing.T) {
		t.Run("resolves its unread notifications", func(t *testing.T) {
			task := SeedTask(t, "Done resolves notifications").Get("id").Int()
			row, _ := SeedNotification(t, task, 0)
			True(t, doneReadAt(t, row).Null())

			MoveTask(t, task, "in_review")
			True(t, doneReadAt(t, row).Null(), "a non-terminal move resolves nothing")

			MoveTask(t, task, "done")
			True(t, !doneReadAt(t, row).Null(), "Done left the row unread")
		})

		t.Run("leaves other tasks' rows alone", func(t *testing.T) {
			mine := SeedTask(t, "Untouched by a neighbour's Done").Get("id").Int()
			row, _ := SeedNotification(t, mine, 0)
			other := SeedTask(t, "The neighbour").Get("id").Int()
			MoveTask(t, other, "done")
			True(t, doneReadAt(t, row).Null())
		})
	})
}
