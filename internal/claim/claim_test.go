package claim

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/Ppvnx/StackBoard_Server/internal/priority"
	"github.com/Ppvnx/StackBoard_Server/internal/triage"
)

func i64(v int64) *int64 { return &v }

// One claim, end to end: the claiming chat is told its card's waiting rows once per episode, a /clear
// (new session id, same chat) keeps the claim, a dead chat is resumed by its session, a release hands
// the rows back, and Triage never sees a claimed row as pending.
func TestClaim(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	if _, err := db.Exec(`CREATE TABLE task (id INTEGER PRIMARY KEY); INSERT INTO task (id) VALUES (7), (8)`); err != nil {
		t.Fatal(err)
	}
	chats := []Chat{{ID: 1, StartedAt: 0, Agent: "bbot", Session: "s1"}, {ID: 2, Agent: "", Session: "x"}}
	queue := []priority.Row{
		{Candidate: priority.Candidate{Kind: "task", RefID: 7, TaskID: i64(7), Title: "SkyCraft 3", Signal: "awaiting_feedback", Reason: "asks", Since: 100}},
		{Candidate: priority.Candidate{Kind: "session_message", RefID: 4, TaskID: i64(7), Title: "msg", Signal: "approval", Since: 100}},
		{Candidate: priority.Candidate{Kind: "task", RefID: 8, TaskID: i64(8), Title: "other", Signal: "awaiting_feedback", Since: 100}},
		{Candidate: priority.Candidate{Kind: "task", RefID: 7, TaskID: i64(7), Signal: "session_idle", Since: 100}},
	}
	typed := map[int64][]string{}
	var resumed []string
	s := &Service{DB: db,
		Queue: func(context.Context) ([]priority.Row, error) { return queue, nil },
		Chats: func() []Chat { return chats },
		Resume: func(session string) error {
			resumed = append(resumed, session)
			return nil
		},
		Submit: func(id int64, text string) bool {
			typed[id] = append(typed[id], text)
			return true
		},
	}
	if _, err := s.Claim(ctx, 7, 2); err == nil {
		t.Fatal("a chat that is not BBot's claimed a card")
	}
	if _, err := s.Claim(ctx, 7, 1); err != nil {
		t.Fatal(err)
	}
	if got := s.Claimed(ctx); !got[7] || got[8] {
		t.Fatalf("claimed %v", got)
	}
	// The claiming chat may make its card's moves — the session message's approve too — and no other's.
	moves := strings.Join(s.Moves(ctx, "s1"), " ")
	if !strings.Contains(moves, "/api/v2/session-messages/4/approve") || strings.Contains(moves, "/tasks/8") {
		t.Fatalf("moves for s1: %s", moves)
	}
	if m := s.Moves(ctx, "x"); len(m) != 0 {
		t.Fatalf("a chat that holds nothing has moves: %v", m)
	}

	now := time.UnixMilli(0).Add(time.Hour)
	s.Tick(ctx, now)
	if len(typed[1]) != 1 || !strings.Contains(typed[1][0], "task:7 (SkyCraft 3)") ||
		!strings.Contains(typed[1][0], "session_message:4 on #7") || strings.Contains(typed[1][0], "task:8") {
		t.Fatalf("told %q", typed[1])
	}
	s.Tick(ctx, now)
	if len(typed[1]) != 1 {
		t.Fatalf("told the same episode twice: %q", typed[1])
	}
	queue[0].Since = 200 // a second question
	s.Tick(ctx, now)
	if len(typed[1]) != 2 || !strings.Contains(typed[1][1], "task:7") || strings.Contains(typed[1][1], "session_message") {
		t.Fatalf("new episode: %q", typed[1])
	}

	chats[0].Session = "s2" // a /clear in the same chat
	s.Tick(ctx, now)
	if c := s.List(ctx); len(c) != 1 || c[0].Session != "s2" || c[0].ChatID == nil || *c[0].ChatID != 1 {
		t.Fatalf("after /clear: %+v", c)
	}

	chats = nil // the chat died
	queue[0].Since = 300
	s.Tick(ctx, now)
	if len(resumed) != 1 || resumed[0] != "s2" {
		t.Fatalf("resumed %v", resumed)
	}
	chats = []Chat{{ID: 1, StartedAt: now.UnixMilli() - time.Minute.Milliseconds(), Agent: "bbot", Session: "s2"}} // back, after a bounce
	s.Tick(ctx, now)
	if len(typed[1]) != 3 {
		t.Fatalf("not told after the resume: %q", typed[1])
	}

	// A restart whose launcher now resolves to another harness carries the conversation to a new id.
	chats = []Chat{{ID: 9, StartedAt: now.UnixMilli() - time.Minute.Milliseconds(), Agent: "bbot", Session: "s3", Continues: "s2"}}
	s.Tick(ctx, now)
	if c := s.List(ctx); len(c) != 1 || c[0].Session != "s3" || c[0].ChatID == nil || *c[0].ChatID != 9 {
		t.Fatalf("after a harness crossing: %+v", c)
	}

	for _, r := range queue {
		r.Claimed = r.TaskID != nil && s.Claimed(ctx)[*r.TaskID]
		if triage.Pending(r) != (*r.TaskID == 8) {
			t.Fatalf("triage pending on %+v", r)
		}
	}
	if ok, _ := s.Release(ctx, 7); !ok || len(s.Claimed(ctx)) != 0 {
		t.Fatal("not released")
	}
	if m := s.Moves(ctx, "s3"); len(m) != 0 {
		t.Fatalf("a released card's moves stayed open: %v", m)
	}
}
