package slack

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/actionitems"
	"github.com/Ppvnx/StackBoard_Server/internal/notify"
)

// test/slack-reask.test.mjs, re-expressed.
func TestShouldAsk(t *testing.T) {
	const now = 1_791_300_000.0
	s := func(f float64) *string { v := fmt.Sprint(int64(f)); return &v }
	ask := func(newest, proposed *string, discovered bool, backfill float64) bool {
		n := ""
		if newest != nil {
			n = *newest
		}
		return ShouldAsk(n, proposed, discovered, now, backfill)
	}
	week := 7 * 86400.0
	stale := s(now - reaskWindowSec - 1)
	for i, c := range []struct {
		got, want bool
	}{
		{ask(s(now-30*86400), nil, true, 0), true}, // discovery has no recency bound
		{ask(s(now-60), s(now-3600), false, 0), true},
		{ask(s(now-60), s(now-60), false, 0), false}, // equal is seen
		{ask(s(now-60), s(now-10), false, 0), false},
		{ask(stale, nil, false, 0), false},
		{ask(stale, s(now-10*86400), false, 0), false},
		{ask(s(now-reaskWindowSec), nil, false, 0), true}, // the boundary is inside
		{ask(s(now-3*86400), nil, false, week), true},     // never asked, still pulled
		{ask(s(now-3*86400), s(now-4*86400), false, week), false},
		{ask(s(now-week-1), nil, false, week), false},
		{ask(s(0), nil, false, 0), false}, // nobody else has written
		{ask(nil, nil, true, 0), false},
	} {
		if c.got != c.want {
			t.Errorf("case %d: %v, want %v", i, c.got, c.want)
		}
	}
}

func TestSweepRepliedItems(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, `{"slack":{"user_token":"xoxp-test"}}`)
	h.svc.Items = &actionitems.Service{DB: h.db, Settings: h.store.Get, Tasks: h.svc.Tasks,
		Notify: &notify.Service{DB: h.db, Bus: h.bus, Settings: h.store.Get}}
	base := time.Now().Unix() - 600
	me, other := "UME", "U2"
	msgs := func(extra ...ThreadMessage) string {
		return MessagesJSON(append([]ThreadMessage{{Author: &other, Text: "can you?", TS: fmt.Sprintf("%d.0", base)}}, extra...))
	}
	conv := func(key, m string) int64 {
		res, err := h.db.Exec(`INSERT INTO slack_activity (dedup_key, kind, channel, text, ts, messages) VALUES (?, 'dm', 'D1', '', '1', ?)`, key, m)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	item := func(convID int64) int64 {
		res, err := h.db.Exec(`INSERT INTO action_item (kind, title, detail, source, source_ref) VALUES ('reply', 'r', '', 'slack', ?)`,
			fmt.Sprintf("%d:%d.0", convID, base))
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	answered := item(conv("dm:a", msgs(ThreadMessage{Author: &me, Text: "yes", TS: fmt.Sprintf("%d.0", base+5)})))
	reacted := item(conv("dm:b", MessagesJSON([]ThreadMessage{{Author: &other, Text: "ok?", TS: fmt.Sprintf("%d.0", base), Reacted: true}})))
	waiting := item(conv("dm:c", msgs()))
	// A 👍 on an EARLIER message is not this answer.
	earlier := item(conv("dm:d", MessagesJSON([]ThreadMessage{
		{Author: &other, Text: "older", TS: fmt.Sprintf("%d.0", base-100), Reacted: true},
		{Author: &other, Text: "can you?", TS: fmt.Sprintf("%d.0", base)}})))
	if n := h.svc.SweepRepliedItems(ctx); n != 2 {
		t.Fatalf("closed %d", n)
	}
	status := func(id int64) (s string) {
		_ = h.db.QueryRow(`SELECT status FROM action_item WHERE id = ?`, id).Scan(&s)
		return
	}
	if status(answered) != "done" || status(reacted) != "done" || status(waiting) != "pending" || status(earlier) != "pending" {
		t.Fatal(status(answered), status(reacted), status(waiting), status(earlier))
	}
}
