package outbound

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/prcomments"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/suffix"
)

// Gmail is the fourth review buffer's table side (lib/gmail_queue.ts): EVERY outbound mail is a
// gmail_sent row first — the agent's email_post and the composer's "Send now" (enqueue + approve in
// one call) alike — so there is exactly one code path to Gmail. The Gmail API call itself and the
// address parsing belong to the google subsystem (Send).
//
// Two asymmetries with the PR buffer, kept on purpose: the claim is PENDING ONLY (a failed mail row
// cannot be re-approved or cancelled through the queue), and the pending list sorts NULL fire_at LAST.
type Gmail struct {
	DB       *sql.DB
	Settings func() settings.Settings
	Bus      *bus.Bus
	// Send delivers one reply (sendGmailReply over parseAddressList(row.ToAddr)) with text as the body
	// and answers Gmail's message id. nil: nothing is claimed — an approve is a no-op and the sweep
	// leaves due rows pending, so no draft is burned on a host that cannot send.
	Send func(ctx context.Context, row GmailRow, text string) (messageID string, err error)
	// FinishTask closes the email_reply task that queued a row once it has actually gone (send time,
	// never queue time). Called with nil for the composer's own rows, as TS does.
	FinishTask func(taskID *int64)
}

// GmailRow is one gmail_sent row; times are unix SECONDS.
type GmailRow struct {
	ID            int64
	TaskID        *int64
	ThreadRowID   *int64
	ThreadID      string
	InReplyTo     *string
	ToAddr        string
	Subject       string
	Text          string
	Link          string
	SentMessageID *string
	Status        string
	FireAt        *int64
	Error         *string
	CreatedAt     int64
}

const gmailCols = `id, task_id, thread_row_id, thread_id, in_reply_to, to_addr, subject, text, link,
  sent_message_id, status, fire_at, error, created_at`

func scanGmail(sc interface{ Scan(...any) error }) (GmailRow, error) {
	var r GmailRow
	var link *string
	err := sc.Scan(&r.ID, &r.TaskID, &r.ThreadRowID, &r.ThreadID, &r.InReplyTo, &r.ToAddr, &r.Subject, &r.Text,
		&link, &r.SentMessageID, &r.Status, &r.FireAt, &r.Error, &r.CreatedAt)
	if link != nil {
		r.Link = *link
	}
	return r, err
}

// GmailInput is one reply to queue.
type GmailInput struct {
	TaskID      *int64
	ThreadRowID *int64
	ThreadID    string
	InReplyTo   *string
	ToAddr      string // the header form: "Grace Hopper <grace@example.com>"
	Subject     string
	Text        string
	Link        string
}

func (g *Gmail) bus() *bus.Bus {
	if g.Bus != nil {
		return g.Bus
	}
	return bus.Default
}

func (g *Gmail) settings() settings.Settings {
	if g.Settings == nil {
		return settings.Settings{}
	}
	return g.Settings()
}

func (g *Gmail) emit() {
	g.bus().Emit(bus.GmailQueueChanged, bus.Pending{Pending: g.PendingCount()})
}

// Enqueue parks one reply behind the buffer (fire_at: nil under `hold`, else now + delay).
func (g *Gmail) Enqueue(in GmailInput) (int64, *int64, error) {
	s := g.settings()
	policy, _ := s.Lookup("gmail", "send_on_timeout").(string)
	fireAt := prcomments.FireAt(policy, s.Lookup("gmail", "send_delay_minutes"), time.Now())
	res, err := g.DB.Exec(`INSERT INTO gmail_sent
         (task_id, thread_row_id, thread_id, in_reply_to, to_addr, subject, text, link, status, fire_at)
       VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?)`,
		in.TaskID, in.ThreadRowID, in.ThreadID, in.InReplyTo, in.ToAddr, in.Subject, in.Text, in.Link, fireAt)
	if err != nil {
		return 0, nil, err
	}
	id, _ := res.LastInsertId()
	g.emit()
	return id, fireAt, nil
}

func (g *Gmail) rows(q string, args ...any) ([]GmailRow, error) {
	rs, err := g.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	out := []GmailRow{}
	for rs.Next() {
		r, err := scanGmail(rs)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rs.Err()
}

// Cursor is the (created_at, id) keyset position of the Sent pane.
type Cursor struct{ CreatedAt, ID int64 }

// List is the outbound history, newest first, after before when set.
func (g *Gmail) List(limit int, before *Cursor) ([]GmailRow, error) {
	if before != nil {
		return g.rows(`SELECT `+gmailCols+` FROM gmail_sent WHERE (created_at, id) < (?, ?)
            ORDER BY created_at DESC, id DESC LIMIT ?`, before.CreatedAt, before.ID, limit)
	}
	return g.rows(`SELECT `+gmailCols+` FROM gmail_sent ORDER BY created_at DESC, id DESC LIMIT ?`, limit)
}

// Get is one row; nil when there is none.
func (g *Gmail) Get(id int64) (*GmailRow, error) {
	r, err := scanGmail(g.DB.QueryRow(`SELECT `+gmailCols+` FROM gmail_sent WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// Pending is everything still waiting, soonest first — a NULL fire_at (hold) sorts LAST.
func (g *Gmail) Pending() ([]GmailRow, error) {
	return g.rows(`SELECT ` + gmailCols + ` FROM gmail_sent WHERE status = 'pending'
        ORDER BY fire_at IS NULL, fire_at ASC, id ASC`)
}

// PendingCount rides gmail.queue_changed.
func (g *Gmail) PendingCount() int64 {
	var n int64
	_ = g.DB.QueryRow(`SELECT COUNT(*) FROM gmail_sent WHERE status = 'pending'`).Scan(&n)
	return n
}

// SendRow sends one row (approve and sweep share it): claim pending → sent, badge (task rows only —
// a task-less row is the user's own typing; `{me}` is google.account), send; on success store Gmail's
// id and the text that actually left, then finish the reply task; on failure the row is `failed`.
func (g *Gmail) SendRow(ctx context.Context, r GmailRow) bool {
	if g.Send == nil {
		return false
	}
	res, err := g.DB.Exec(`UPDATE gmail_sent SET status = 'sent' WHERE id = ? AND status = 'pending'`, r.ID)
	if err != nil {
		return false
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false
	}
	text := r.Text
	if r.TaskID != nil {
		s := g.settings()
		sfx, _ := s.Lookup("gmail", "agent_reply_suffix").(string)
		me, _ := s.Lookup("google", "account").(string)
		text = suffix.With(r.Text, sfx, me)
	}
	id, err := g.Send(ctx, r, text)
	if err != nil {
		if _, e := g.DB.Exec(`UPDATE gmail_sent SET status = 'failed', error = ? WHERE id = ?`, err.Error(), r.ID); e != nil {
			log.Printf("[gmail-queue] fail %d: %v", r.ID, e)
		}
		g.emit()
		return false
	}
	if _, e := g.DB.Exec(`UPDATE gmail_sent SET sent_message_id = ?, text = ? WHERE id = ?`, id, text, r.ID); e != nil {
		log.Printf("[gmail-queue] record %d: %v", r.ID, e)
	}
	if g.FinishTask != nil {
		g.FinishTask(r.TaskID)
	}
	g.emit()
	return true
}

// Approve sends a pending row now; a no-op on any other.
func (g *Gmail) Approve(ctx context.Context, id int64) bool {
	r, err := g.Get(id)
	if err != nil || r == nil || r.Status != "pending" {
		return false
	}
	return g.SendRow(ctx, *r)
}

// Cancel moves a pending row to cancelled; a no-op on any other.
func (g *Gmail) Cancel(id int64) bool {
	res, err := g.DB.Exec(`UPDATE gmail_sent SET status = 'cancelled' WHERE id = ? AND status = 'pending'`, id)
	if err != nil {
		return false
	}
	if n, _ := res.RowsAffected(); n > 0 {
		g.emit()
		return true
	}
	return false
}

// Sweep resolves every pending row whose fire_at has passed — sending it, or cancelling it under
// `reject`; under `hold` it does nothing. The cron builtin gmail-queue-sweep, every minute.
func (g *Gmail) Sweep(ctx context.Context, logf func(string)) error {
	if logf == nil {
		logf = func(string) {}
	}
	policy, _ := g.settings().Lookup("gmail", "send_on_timeout").(string)
	if policy == "hold" {
		logf("holding for approval")
		return nil
	}
	due, err := g.rows(`SELECT `+gmailCols+` FROM gmail_sent WHERE status = 'pending' AND fire_at IS NOT NULL AND fire_at <= ?
        ORDER BY fire_at ASC, id ASC`, time.Now().Unix())
	if err != nil {
		return err
	}
	if len(due) == 0 {
		logf("nothing due")
		return nil
	}
	if policy == "reject" {
		n := 0
		for _, r := range due {
			if g.Cancel(r.ID) {
				n++
			}
		}
		logf(fmt.Sprintf("rejected %d", n))
		return nil
	}
	if g.Send == nil {
		logf("gmail send is not wired — leaving due rows pending")
		return nil
	}
	sent, failed := 0, 0
	for _, r := range due {
		if g.SendRow(ctx, r) {
			sent++
		} else {
			failed++
		}
	}
	logf(fmt.Sprintf("sent %d, failed %d", sent, failed))
	return nil
}
