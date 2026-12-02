//go:build conformance

package conformance_test

// A notification that ANNOUNCES an action item folds into that item's row. The SSO keeper files both
// for one Okta outage: the item, which carries the act ("Sign in to Okta"), and the hub row that says
// so. So the announcement is counted on the item — and read when the item is answered, or it unfolds
// straight back into the Mark-read row this removed.

import (
	"fmt"
	"testing"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

func TestPriorityNotificationFold(t *testing.T) {
	Get(t, "/api/v2/notifications?limit=1") // the subscriber install point
	rows := func() V { return Get(t, "/api/v2/priority").Get("items") }
	listed := func(all V, id int64) bool {
		return all.Some(func(r V) bool { return r.Get("kind").Str() == "notification" && r.Get("ref_id").Is(id) })
	}

	t.Run("an announcement with an action item behind it", func(t *testing.T) {
		t.Run("is counted on the item's row, not listed beside it", func(t *testing.T) {
			item, _ := SeedActionItem(t, "other")
			plain, _ := SeedNotification(t, 0, 0)
			said, _ := SeedNotification(t, 0, item)

			all := rows()
			itemRow := all.Find(priorityRecentIs(item))
			True(t, !itemRow.Null(), "the pending item is not on the queue at all")
			Eq(t, itemRow.Get("unread"), 1, "the announcement was not folded into the item")
			True(t, !listed(all, said), "the announcement was listed as a second row")
			True(t, listed(all, plain), "an unlinked task-less row must still be its own")
		})

		t.Run("is read once the item is answered", func(t *testing.T) {
			item, _ := SeedActionItem(t, "other")
			said, _ := SeedNotification(t, 0, item)
			True(t, doneReadAt(t, said).Null())

			API(t, "POST", fmt.Sprintf("/api/v2/action-items/%d/dismiss", item), nil)

			True(t, !doneReadAt(t, said).Null(), "answering the item left its announcement unread")
			True(t, !listed(rows(), said), "it unfolded back into a Mark-read row")
		})
	})
}
