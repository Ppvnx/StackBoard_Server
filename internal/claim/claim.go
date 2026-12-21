// Package claim is a BBot Chat taking a card on: while it holds the claim, every Action Items row of
// that card is ALSO that chat's to settle. The row stays the user's too — on their queue and their badge,
// marked `claimed` — and whichever of them acts first settles it; BBot Triage leaves it alone. The host
// types each new row into the chat that claimed the card, resuming that conversation when it is not running,
// and the outbound guard lets that chat make the row's moves itself — approve and merge too (Moves).
//
// A claim belongs to a CONVERSATION — the Claude session of the chat tab that made it — not to a chat
// id, which is a process-local counter that starts again at 1 after a host bounce. The chat it is
// delivered to is found by its live id while that chat lives (so a /clear, which rotates the session
// id, carries the claim along) and by its session id after a bounce — or by the conversation it CONTINUES, when a
// restart crossed to another harness and carried the conversation to a new id (chat.Wire.Continues).
package claim

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/priority"
	"github.com/Ppvnx/StackBoard_Server/internal/triage"
)

// Agent is the builtin agent whose chats may claim a card (chat.Opts.Agent).
const Agent = "bbot"

const (
	tickEvery  = 30 * time.Second
	bootGrace  = 20 * time.Second // a chat younger than this is still drawing its TUI
	restartGap = 5 * time.Minute  // a claiming chat that keeps dying is not resumed in a loop
)

// Chat is one live chat as the claim sees it (chat.Wire's fields).
type Chat struct {
	ID        int64
	StartedAt int64 // ms
	Agent     string
	Session   string // its Claude session id; "" until the first hook reports it
	Continues string // the conversation it carried over from another harness (chat.Wire.Continues)
}

// Claim is one bbot_claim row.
type Claim struct {
	TaskID    int64  `json:"task_id"`
	Session   string `json:"session"`
	ChatID    *int64 `json:"chat_id"` // the live chat holding it, nil when that conversation is not running
	ClaimedAt int64  `json:"claimed_at"`
}

// Service is the claims. Queue and Chats are required; a nil Resume/Submit is a host that cannot
// reach a chat, so rows are marked but never told.
type Service struct {
	DB  *sql.DB
	Bus *bus.Bus // nil = bus.Default
	// Queue is priority.Service.List.
	Queue func(ctx context.Context) ([]priority.Row, error)
	// Chats is every live chat.
	Chats func() []Chat
	// Resume starts BBot Chat on a conversation again (or answers the chat already on it).
	Resume func(session string) error
	// Submit types a line into a chat and presses Enter once it has landed (chat.Manager.SubmitTo).
	Submit func(id int64, text string) bool

	table sync.Once

	mu      sync.Mutex
	told    map[string]int64     // ref|signal → the row's `since` when its chat was told
	resumed map[string]time.Time // session → when it was last resumed
}

func (s *Service) ensure(ctx context.Context) {
	s.table.Do(func() {
		// chat_id/chat_started name the live chat holding it — both, since a chat id repeats after a bounce.
		if _, err := s.DB.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS bbot_claim (
      task_id INTEGER PRIMARY KEY,
      session TEXT NOT NULL,
      chat_id INTEGER,
      chat_started INTEGER,
      claimed_at INTEGER NOT NULL DEFAULT (unixepoch())
    )`); err != nil {
			log.Printf("[claim] bbot_claim: %v", err)
		}
	})
}

type row struct {
	Claim
	chatStarted *int64
}

func (s *Service) rows(ctx context.Context) []row {
	s.ensure(ctx)
	out := []row{}
	rs, err := s.DB.QueryContext(ctx, `SELECT task_id, session, chat_id, chat_started, claimed_at FROM bbot_claim ORDER BY task_id`)
	if err != nil {
		log.Printf("[claim] %v", err)
		return out
	}
	defer rs.Close()
	for rs.Next() {
		var r row
		if rs.Scan(&r.TaskID, &r.Session, &r.ChatID, &r.chatStarted, &r.ClaimedAt) == nil {
			r.ClaimedAt *= 1000
			out = append(out, r)
		}
	}
	return out
}

// Claimed is the claimed cards, by id (priority.Deps.Claimed).
func (s *Service) Claimed(ctx context.Context) map[int64]bool {
	out := map[int64]bool{}
	for _, r := range s.rows(ctx) {
		out[r.TaskID] = true
	}
	return out
}

// List is every claim, its live chat filled in.
func (s *Service) List(ctx context.Context) []Claim {
	live := s.Chats()
	out := []Claim{}
	for _, r := range s.rows(ctx) {
		c := r.Claim
		c.ChatID = nil
		if ch := holder(r, live); ch != nil {
			c.ChatID = &ch.ID
		}
		out = append(out, c)
	}
	return out
}

// holder is the live chat holding a claim: the chat it was last seen in, while that chat lives, else
// the chat on its conversation.
func holder(r row, live []Chat) *Chat {
	for i, c := range live {
		if c.Agent == Agent && r.ChatID != nil && r.chatStarted != nil && c.ID == *r.ChatID && c.StartedAt == *r.chatStarted {
			return &live[i]
		}
	}
	for i, c := range live {
		if c.Agent == Agent && c.Session != "" && (c.Session == r.Session || c.Continues == r.Session) {
			return &live[i]
		}
	}
	return nil
}

// Moves are the API paths of the usual moves (triage.Actions) on every row of the cards the live BBot
// Chat on `session` holds — the user's own buttons there, approve and merge included. The outbound guard
// lets that chat's shell write exactly these (outbound.Except): claiming a card hands its rows over.
func (s *Service) Moves(ctx context.Context, session string) []string {
	if session == "" {
		return nil
	}
	live := s.Chats()
	mine := map[int64]bool{}
	for _, r := range s.rows(ctx) {
		if ch := holder(r, live); ch != nil && ch.Session == session {
			mine[r.TaskID] = true
		}
	}
	if len(mine) == 0 {
		return nil
	}
	queue, err := s.Queue(ctx)
	if err != nil {
		return nil
	}
	var out []string
	for _, r := range queue {
		if r.TaskID == nil || !mine[*r.TaskID] {
			continue
		}
		for _, a := range triage.Actions(r, nil) {
			if len(a.Command) > 2 && a.Command[0] == "api" {
				if p, ok := a.Command[2].(string); ok {
					out = append(out, p)
				}
			}
		}
	}
	return out
}

var errNotBBot = errors.New("only a BBot Chat claims a card: send its own chat id, `{\"chat\": $STACKBOARD_CHAT_ID}`")

// Claim hands a card's rows to the BBot Chat `chatID` — from whichever chat held it before.
func (s *Service) Claim(ctx context.Context, taskID, chatID int64) (*Claim, error) {
	var ch *Chat
	for _, c := range s.Chats() {
		if c.ID == chatID && c.Agent == Agent {
			ch = &c
			break
		}
	}
	if ch == nil {
		return nil, errNotBBot
	}
	if ch.Session == "" {
		return nil, fmt.Errorf("chat %d has not reported its session yet — try again in a moment", chatID)
	}
	var exists bool
	if err := s.DB.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM task WHERE id = ?)`, taskID).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("no card #%d", taskID)
	}
	s.ensure(ctx)
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO bbot_claim (task_id, session, chat_id, chat_started) VALUES (?, ?, ?, ?)
       ON CONFLICT (task_id) DO UPDATE SET session = excluded.session, chat_id = excluded.chat_id,
         chat_started = excluded.chat_started, claimed_at = unixepoch()`, taskID, ch.Session, ch.ID, ch.StartedAt); err != nil {
		return nil, err
	}
	s.forget(taskID) // its waiting rows are told to the new holder on the next pass
	s.changed()
	for _, c := range s.List(ctx) {
		if c.TaskID == taskID {
			return &c, nil
		}
	}
	return nil, nil
}

// Release hands a card's rows back to the user; false when it was not claimed.
func (s *Service) Release(ctx context.Context, taskID int64) (bool, error) {
	s.ensure(ctx)
	res, err := s.DB.ExecContext(ctx, `DELETE FROM bbot_claim WHERE task_id = ?`, taskID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		s.forget(taskID)
		s.changed()
	}
	return n > 0, nil
}

func (s *Service) forget(taskID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.told {
		if strings.HasSuffix(k, fmt.Sprintf("#%d", taskID)) {
			delete(s.told, k)
		}
	}
}

func (s *Service) changed() {
	b := s.Bus
	if b == nil {
		b = bus.Default
	}
	b.Emit(bus.PriorityChanged, bus.PriorityChangedPayload{})
}

// Install starts the loop that tells each claiming chat its new rows (internal/boot's signature).
func (s *Service) Install(ctx context.Context) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		// ponytail: a poll, like BBot Triage's — half the queue's signals are clocks and raise no event.
		t := time.NewTicker(tickEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.Tick(ctx, time.Now())
			}
		}
	}()
	return cancel
}

// Tick is one pass: keep each claim pointed at its live chat (a /clear rotates the session id), drop
// the claims whose card is gone, and tell each claiming chat the rows of its cards it has not heard of
// this episode — in one line, resuming the conversation first when it is not running.
func (s *Service) Tick(ctx context.Context, now time.Time) {
	claims := s.rows(ctx)
	if len(claims) == 0 {
		return
	}
	_, _ = s.DB.ExecContext(ctx, `DELETE FROM bbot_claim WHERE task_id NOT IN (SELECT id FROM task)`)
	queue, err := s.Queue(ctx)
	if err != nil {
		return
	}
	live := s.Chats()
	bySession := map[string]*Chat{} // a claim's session (as stored) → its live chat
	sessionOf := map[int64]string{} // claimed card → its claim's session
	for _, r := range claims {
		ch := holder(r, live)
		if ch != nil && ch.Session != "" && (ch.Session != r.Session || r.ChatID == nil || *r.ChatID != ch.ID) {
			_, _ = s.DB.ExecContext(ctx, `UPDATE bbot_claim SET session = ?, chat_id = ?, chat_started = ? WHERE task_id = ?`,
				ch.Session, ch.ID, ch.StartedAt, r.TaskID)
			r.Session = ch.Session
		}
		sessionOf[r.TaskID] = r.Session
		if ch != nil || bySession[r.Session] == nil {
			bySession[r.Session] = ch
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.told == nil {
		s.told, s.resumed = map[string]int64{}, map[string]time.Time{}
	}
	news := map[string][]priority.Row{}
	for _, r := range queue {
		if r.TaskID == nil || !priority.Waiting(r) {
			continue
		}
		session, ok := sessionOf[*r.TaskID]
		if !ok || s.told[tellKey(r)] == r.Since {
			continue
		}
		news[session] = append(news[session], r)
	}
	for session, rows := range news {
		ch := bySession[session]
		if ch == nil {
			if s.Resume != nil && now.Sub(s.resumed[session]) > restartGap {
				s.resumed[session] = now
				if err := s.Resume(session); err != nil {
					log.Printf("[claim] could not resume BBot Chat %s: %v", session, err)
				}
			}
			continue // told on a later pass, once it is up
		}
		if s.Submit == nil || now.Sub(time.UnixMilli(ch.StartedAt)) < bootGrace {
			continue
		}
		if s.Submit(ch.ID, Line(rows)) {
			for _, r := range rows {
				s.told[tellKey(r)] = r.Since
			}
		}
	}
}

// tellKey names a row's episode slot; `#<task>` lets forget() find every row of one card.
func tellKey(r priority.Row) string {
	return fmt.Sprintf("%s|%s#%d", priority.RefOf(r.Kind, r.Extension, r.RefID), r.Signal, *r.TaskID)
}

// Line is what the chat is told: one line, since a pasted newline would leave it in the composer.
func Line(rows []priority.Row) string {
	parts := make([]string, len(rows))
	for i, r := range rows {
		card := ""
		if r.Kind != "task" {
			card = fmt.Sprintf(" on #%d", *r.TaskID)
		}
		parts[i] = fmt.Sprintf("%s%s (%s) — %s", priority.RefOf(r.Kind, r.Extension, r.RefID), card,
			strings.Join(strings.Fields(r.Title), " "), r.Reason)
	}
	return "[StackBoard] Action Items on cards you claimed — settle them; the user sees them too and may get there first: " +
		strings.Join(parts, "; ") +
		". `stackboard api GET /api/v2/triage/rows/<ref>` shows each with its usual moves (a 404: it is settled already)."
}
