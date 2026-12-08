package notify

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

func newHub(t *testing.T, settingsJSON string) (*Service, *bus.Bus) {
	t.Helper()
	dir := t.TempDir()
	d, err := db.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	sp := filepath.Join(dir, "settings.json")
	if settingsJSON != "" {
		if err := os.WriteFile(sp, []byte(settingsJSON), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	st, err := settings.Open(sp, settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	b := bus.New()
	return &Service{DB: d, Bus: b, Settings: st.Get}, b
}

func unread(title string) *Notification { return &Notification{Title: title} }

// notify-once.test.mjs, pinned.
func TestAlreadySaid(t *testing.T) {
	read := func(title string) *Notification { at := int64(1); return &Notification{Title: title, ReadAt: &at} }
	cases := []struct {
		rows   []*Notification
		prefix string
		want   bool
	}{
		{[]*Notification{unread("NetBird is signed out and could not renew (x)")}, "NetBird is signed out", true},
		{nil, "NetBird is signed out", false},
		{[]*Notification{unread("Agent LLM calls failing — 517 in a row (groomer: fetch failed)")}, "Agent LLM calls failing", true},
		{[]*Notification{read("MemEcho is not working — vault unreachable")}, "MemEcho is not working", false},
		{[]*Notification{unread("NetBird is signed out (x)")}, "StrongDM is signed out", false},
		{[]*Notification{unread("MemEcho is not working")}, "MemEcho_is not working", false},
		{[]*Notification{unread("MemEcho is not working")}, "%", false},
		{[]*Notification{unread("x")}, "", false},
		{[]*Notification{nil}, "x", false},
	}
	for i, c := range cases {
		if got := AlreadySaid(c.rows, c.prefix); got != c.want {
			t.Errorf("case %d: got %v", i, got)
		}
	}
}

// notification-item.test.mjs, pinned.
func TestNotificationItem(t *testing.T) {
	got := NotificationItem("extension", 0, 0, 41, "MemEcho is not working — vault unreachable", "", "", "")
	want := &Item{Kind: "other", Title: "MemEcho is not working — vault unreachable", Source: "notification", SourceRef: "41"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v", got)
	}
	if NotificationItem("extension", 7, 0, 41, "t", "", "", "") != nil || NotificationItem("extension", 0, 3, 41, "t", "", "", "") != nil {
		t.Fatal("a card's or an item's notification is not filed")
	}
	if NotificationItem("test", 0, 0, 41, "t", "", "", "") != nil {
		t.Fatal("test is never filed")
	}
	it := NotificationItem("extension", 0, 0, 41, "t", "Get MemEcho working again ", " Open Extensions. ", "/extensions")
	if it.Title != "Get MemEcho working again" || it.Detail != "Open Extensions." || *it.SourceLink != "/extensions" {
		t.Fatalf("%+v", it)
	}
}

func TestCreateGatesAndItem(t *testing.T) {
	ctx := context.Background()
	s, b := newHub(t, `{"notifications":{"categories":{"pr_merged":false}}}`)
	var created []bus.NotificationCreatedPayload
	b.On(bus.NotificationCreated, func(p any) { created = append(created, p.(bus.NotificationCreatedPayload)) })
	var pending []int64
	b.On(bus.ActionItemChanged, func(p any) { pending = append(pending, p.(bus.Pending).Pending) })

	if s.Create(ctx, Opts{Category: "pr_merged", Title: "muted"}) != nil {
		t.Fatal("a muted category writes nothing")
	}
	a := s.Create(ctx, Opts{Category: "session_crashed", Once: "Vault down", Title: "Vault down — 1"})
	if a == nil || a.ActionItemID == nil {
		t.Fatalf("a card-less row is filed as an item: %+v", a)
	}
	if len(created) != 1 || created[0].Unread != 1 || created[0].ActionItemID == nil {
		t.Fatalf("created %+v", created)
	}
	if len(pending) != 1 || pending[0] != 1 {
		t.Fatalf("action_item.changed before the created emit: %v", pending)
	}
	if again := s.Create(ctx, Opts{Category: "session_crashed", Once: "Vault down", Title: "Vault down — 2"}); again.ID != a.ID {
		t.Fatal("once: the standing unread row swallows the repeat")
	}
	if dup := s.Create(ctx, Opts{Category: "auto_start", Title: "same"}); dup == nil {
		t.Fatal("first insert")
	} else if again := s.Create(ctx, Opts{Category: "auto_start", Title: "same"}); again.ID != dup.ID {
		t.Fatal("30 s dedup returns the row it collapsed onto")
	}
	t1 := s.Create(ctx, Opts{Category: "test", Title: "T"})
	t2 := s.Create(ctx, Opts{Category: "test", Title: "T"})
	if t1.ID == t2.ID || t1.ActionItemID != nil {
		t.Fatal("test bypasses the dedup and is never filed")
	}

	// clearOnce reads the row AND closes its item: the next outage announces again.
	if n := s.ClearOnce(ctx, "session_crashed", "Vault down"); n != 1 {
		t.Fatalf("cleared %d", n)
	}
	var status string
	_ = s.DB.QueryRow(`SELECT status FROM action_item WHERE id = ?`, *a.ActionItemID).Scan(&status)
	if status != "done" {
		t.Fatalf("item %s", status)
	}
	if next := s.Create(ctx, Opts{Category: "session_crashed", Once: "Vault down", Title: "Vault down — 3"}); next.ID == a.ID {
		t.Fatal("a recovered fault leaves no row behind to swallow the next one")
	}
	// Unread again ⇒ its item reopens.
	s.MarkUnread(ctx, a.ID)
	_ = s.DB.QueryRow(`SELECT status FROM action_item WHERE id = ?`, *a.ActionItemID).Scan(&status)
	if status != "pending" {
		t.Fatalf("item %s after markUnread", status)
	}
	// ClearOnce through Opts.
	s.Create(ctx, Opts{Category: "session_crashed", Once: "Vault down", ClearOnce: true})
	if s.UnreadCount(ctx) != 3 { // auto_start + two tests
		t.Fatalf("unread %d", s.UnreadCount(ctx))
	}
}

func TestFanOutPrunesOnlyDeadTokens(t *testing.T) {
	devs := []Device{{ID: 1, Token: "aaaaaaaaaaaaaaaaaaaaaaaa1"}, {ID: 2, Token: "b2"}, {ID: 3, Token: "c3"}}
	var pruned []int64
	r := fanOut(devs, func([]string) ([]answer, error) {
		return []answer{{ok: true}, {code: "messaging/registration-token-not-registered"}, {code: "messaging/internal-error"}}, nil
	}, func(d Device) { pruned = append(pruned, d.ID) })
	if !reflect.DeepEqual(pruned, []int64{2}) || !r.Results[0].OK || r.Results[0].TokenTail != "aaaaaaaaaaa1" || *r.Results[2].Error != "messaging/internal-error" {
		t.Fatalf("%+v %v", r, pruned)
	}
	pruned = nil
	r = fanOut(devs, func([]string) ([]answer, error) { return nil, errors.New("offline") }, func(d Device) { pruned = append(pruned, d.ID) })
	if len(pruned) != 0 || r.Results[1].OK {
		t.Fatal("a failed transport prunes nothing")
	}
	if r := fanOut(nil, nil, nil); !r.Configured || *r.Reason != "no device is registered" {
		t.Fatal("no devices")
	}
}

// A keyed fix (host.notify's fix.key) shares ONE item: the StackAdapt SSO keeper's "Sign in to
// StackAdapt Portal" stands for the Okta outage AND every credential it left unrenewed, and closes only
// once all of them have cleared.
func TestSharedFixKey(t *testing.T) {
	ctx := context.Background()
	s, _ := newHub(t, "")
	portal := func(category, once string) *Notification {
		return s.Create(ctx, Opts{Category: category, Once: once, Title: once + " — detail",
			FixTitle: "Sign in to StackAdapt Portal", Link: "/api/v2/sso/idp", FixKey: "stackadapt:okta"})
	}
	status := func(id int64) (st string) {
		_ = s.DB.QueryRow(`SELECT status FROM action_item WHERE id = ?`, id).Scan(&st)
		return
	}
	pending := func() (n int) {
		_ = s.DB.QueryRow(`SELECT COUNT(*) FROM action_item WHERE status = 'pending'`).Scan(&n)
		return
	}

	okta := portal("extension_setup", "Okta is signed out")
	if okta == nil || okta.ActionItemID == nil {
		t.Fatalf("the first keyed row files the item: %+v", okta)
	}
	item := *okta.ActionItemID
	var title, ref string
	_ = s.DB.QueryRow(`SELECT title, source_ref FROM action_item WHERE id = ?`, item).Scan(&title, &ref)
	if title != "Sign in to StackAdapt Portal" || ref != "key:stackadapt:okta" {
		t.Fatalf("item %q %q", title, ref)
	}
	aws := portal("session_crashed", "AWS SSO is signed out")
	nb := portal("session_crashed", "NetBird is signed out")
	if *aws.ActionItemID != item || *nb.ActionItemID != item || pending() != 1 {
		t.Fatalf("every keyed row folds into the one item: aws %d nb %d pending %d", *aws.ActionItemID, *nb.ActionItemID, pending())
	}
	if other := s.Create(ctx, Opts{Category: "session_crashed", Once: "Vault down", Title: "Vault down",
		FixKey: "other:vault"}); *other.ActionItemID == item {
		t.Fatal("another key is another item")
	}

	// Open while ANY folded row is unread: AWS renews, then Okta signs back in — NetBird still failing.
	s.ClearOnce(ctx, "session_crashed", "AWS SSO is signed out")
	s.ClearOnce(ctx, "extension_setup", "Okta is signed out")
	if status(item) != "pending" {
		t.Fatalf("closed with NetBird still down: %s", status(item))
	}
	s.ClearOnce(ctx, "session_crashed", "NetBird is signed out")
	if status(item) != "done" {
		t.Fatalf("the last clear closes it: %s", status(item))
	}

	// The next outage files a fresh item rather than reopening the done one.
	// (A different title: an identical one within 30 s is the dedup's, not a new outage.)
	again := s.Create(ctx, Opts{Category: "extension_setup", Once: "Okta is signed out", Title: "Okta is signed out — later",
		FixTitle: "Sign in to StackAdapt Portal", FixKey: "stackadapt:okta"})
	if again.ActionItemID == nil || *again.ActionItemID == item || status(*again.ActionItemID) != "pending" {
		t.Fatalf("next outage: %+v", again)
	}
}

// The phone buzzes only while the owner is Away, on both the immediate and the held path. A push
// attempted with no service account trips the fcm warn-once flag, which is what this reads.
func TestPushOnlyWhileAway(t *testing.T) {
	tried := func(s *Service) bool { s.push.mu.Lock(); defer s.push.mu.Unlock(); return s.push.warned }
	for _, delay := range []float64{0, 0.05} {
		for _, away := range []string{"false", "true"} {
			s, _ := newHub(t, `{"away":`+away+`,"notifications":{"fcm_service_account":"/nonexistent/sa.json"}}`)
			row := s.Create(context.Background(), Opts{Category: "test", Title: "x", DeliverNow: true})
			if row == nil {
				t.Fatal("no row written")
			}
			s.schedulePush(row, delay)
			// DeliverPush runs on a goroutine or a timer: give either case time to reach it.
			deadline := time.Now().Add(500 * time.Millisecond)
			for !tried(s) && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if got := tried(s); got != (away == "true") {
				t.Errorf("delay=%v away=%s: push attempted = %v", delay, away, got)
			}
		}
	}
}
