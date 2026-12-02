//go:build conformance

package conformance_test

// "Recently processed": `GET /api/v2/priority` serves the last rows to LEAVE the queue as `recent`,
// newest first, capped at three — and a row that comes back is no longer one of them.

import (
	"fmt"
	"sort"
	"testing"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

func priorityRecentIs(id int64) func(V) bool {
	return func(r V) bool { return r.Get("kind").Str() == "action_item" && r.Get("ref_id").Is(id) }
}

func TestPriorityRecent(t *testing.T) {
	queue := func() V { return Get(t, "/api/v2/priority") }

	t.Run("recently processed", func(t *testing.T) {
		t.Run("lists a row once it has left the queue, and only the newest three", func(t *testing.T) {
			ids, titles := make([]int64, 4), make([]string, 4)
			for i := range ids {
				ids[i], titles[i] = SeedActionItem(t, "other")
			}
			first := queue()
			for _, id := range ids {
				True(t, first.Get("items").Some(priorityRecentIs(id)))
				True(t, !first.Get("recent").Some(priorityRecentIs(id)), "a row still on the list is not processed")
			}

			for _, id := range ids {
				API(t, "POST", fmt.Sprintf("/api/v2/action-items/%d/dismiss", id), nil)
				queue() // each read is what notices the row left
			}

			q := queue()
			True(t, q.Get("recent").Len() <= 3, "recent is capped at three")
			var at []float64
			for _, r := range q.Get("recent").Arr() {
				at = append(at, r.Get("processed_at").Num())
			}
			True(t, sort.IsSorted(sort.Reverse(sort.Float64Slice(at))), "newest first")
			True(t, !q.Get("recent").Some(priorityRecentIs(ids[0])), "three newer removals push the oldest off")
			row := q.Get("recent").Find(priorityRecentIs(ids[3]))
			True(t, !row.Null(), "the latest removal is listed")
			Eq(t, row.Get("title"), titles[3])
			True(t, row.Get("processed_at").Num() > 1e12, "processed_at is epoch ms on the wire")
		})

		t.Run("drops a row that comes back onto the list", func(t *testing.T) {
			id, _ := SeedActionItem(t, "other")
			queue()
			API(t, "POST", fmt.Sprintf("/api/v2/action-items/%d/dismiss", id), nil)
			True(t, queue().Get("recent").Some(priorityRecentIs(id)))

			API(t, "POST", fmt.Sprintf("/api/v2/action-items/%d/undismiss", id), nil)
			q := queue()
			True(t, q.Get("items").Some(priorityRecentIs(id)))
			True(t, !q.Get("recent").Some(priorityRecentIs(id)), "a row back on the list is not processed")
		})
	})
}
