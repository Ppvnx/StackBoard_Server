package slack

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// Activity is one slack_activity row: a tracked conversation (thread or DM) with its whole stored
// transcript. jira_key is really the linked TASK key (a local SB-n included); linked rows survive
// retention.
type Activity struct {
	ID          int64
	DedupKey    string
	Kind        string
	Channel     string
	ChannelName *string
	Author      *string
	AuthorName  *string
	Text        string
	Permalink   *string
	TS          string
	ThreadTS    *string
	CreatedAt   int64
	FetchedAt   int64
	ReadAt      *int64
	ResolvedAt  *int64
	Suggestion  *string
	JiraKey     *string
	Messages    *string
	ProposedTS  *string
}

const activityCols = `id, dedup_key, kind, channel, channel_name, author, author_name, text, permalink, ts, thread_ts,
  created_at, fetched_at, read_at, resolved_at, suggestion, jira_key, messages, proposed_ts`

func scanActivity(sc interface{ Scan(...any) error }) (*Activity, error) {
	var a Activity
	err := sc.Scan(&a.ID, &a.DedupKey, &a.Kind, &a.Channel, &a.ChannelName, &a.Author, &a.AuthorName, &a.Text,
		&a.Permalink, &a.TS, &a.ThreadTS, &a.CreatedAt, &a.FetchedAt, &a.ReadAt, &a.ResolvedAt, &a.Suggestion,
		&a.JiraKey, &a.Messages, &a.ProposedTS)
	return &a, err
}

// ThreadAttachment is an attachment flattened for display: a colour bar plus one mrkdwn body.
type ThreadAttachment struct {
	Color *string `json:"color"`
	Text  string  `json:"text"`
}

// ThreadMessage is one message of a stored conversation — camelCase in the JSON column, read by other
// subsystems (action items, people, the IRE summary). Attachments are omitted when empty, Reacted
// (the USER reacted to it — an emoji IS a reply) only when true.
type ThreadMessage struct {
	Author       *string            `json:"author"`
	AuthorName   *string            `json:"authorName"`
	AuthorAvatar *string            `json:"authorAvatar"`
	Text         string             `json:"text"`
	TS           string             `json:"ts"`
	Attachments  []ThreadAttachment `json:"attachments,omitempty"`
	Reacted      bool               `json:"reacted,omitempty"`
}

func strOrNull(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

// MessagesJSON is JSON.stringify(messages), byte for byte: key order author, authorName,
// authorAvatar, text, ts, attachments?, reacted?; no HTML escaping.
func MessagesJSON(msgs []ThreadMessage) string {
	arr := make([]any, len(msgs))
	for i, m := range msgs {
		o := settings.NewObj("author", strOrNull(m.Author), "authorName", strOrNull(m.AuthorName),
			"authorAvatar", strOrNull(m.AuthorAvatar), "text", m.Text, "ts", m.TS)
		if len(m.Attachments) > 0 {
			atts := make([]any, len(m.Attachments))
			for j, a := range m.Attachments {
				atts[j] = settings.NewObj("color", strOrNull(a.Color), "text", a.Text)
			}
			o.Set("attachments", atts)
		}
		if m.Reacted {
			o.Set("reacted", true)
		}
		arr[i] = o
	}
	return string(settings.Stringify(arr, ""))
}

// ParseMessages is parseMessages: the stored transcript, [] when absent or not an array.
func ParseMessages(raw *string) []ThreadMessage {
	if raw == nil || *raw == "" {
		return nil
	}
	var out []ThreadMessage
	if json.Unmarshal([]byte(*raw), &out) != nil {
		return nil
	}
	return out
}

// Sent is one slack_sent row: the outbound log AND the send queue. Status pending | sent | cancelled
// | failed; FireAt (secs) is when the sweep auto-sends a pending row, nil for approval-only.
type Sent struct {
	ID          int64
	TaskID      *int64
	TaskKey     *string
	Channel     string
	ChannelName *string
	Text        string
	ThreadTS    *string
	TS          *string
	Permalink   *string
	Status      string
	FireAt      *int64
	Error       *string
	CreatedAt   int64
}

const sentCols = `id, task_id, task_key, channel, channel_name, text, thread_ts, ts, permalink, status, fire_at, error, created_at`

func scanSent(sc interface{ Scan(...any) error }) (*Sent, error) {
	var s Sent
	err := sc.Scan(&s.ID, &s.TaskID, &s.TaskKey, &s.Channel, &s.ChannelName, &s.Text, &s.ThreadTS, &s.TS,
		&s.Permalink, &s.Status, &s.FireAt, &s.Error, &s.CreatedAt)
	return &s, err
}

// Store is the two tables.
type Store struct{ DB *sql.DB }

func (st *Store) activities(ctx context.Context, q string, args ...any) ([]*Activity, error) {
	rows, err := st.DB.QueryContext(ctx, `SELECT `+activityCols+` FROM slack_activity `+q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Activity
	for rows.Next() {
		a, err := scanActivity(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// Cursor is the composite feed/sent cursor `<created_at secs>.<id>`: created_at alone is not unique,
// and a page boundary inside one second would repeat a row and drop another.
type Cursor struct{ CreatedAt, ID int64 }

// ParseCursor is parseRowCursor; a malformed one is the 400 `invalid cursor: "<raw>"`.
func ParseCursor(raw *string) (*Cursor, error) {
	if raw == nil {
		return nil, nil
	}
	s := *raw
	dot := strings.LastIndex(s, ".")
	head, tail := "", s
	if dot >= 0 {
		head, tail = s[:dot], s[dot+1:]
	} else {
		head = s[:max(0, len(s)-1)] // slice(0, -1): Number of all but the last char
	}
	c, ok1 := api.JSInt(head)
	id, ok2 := api.JSInt(tail)
	if dot < 0 || !ok1 || !ok2 {
		q, _ := json.Marshal(s)
		return nil, api.Invalid("invalid cursor: "+string(q), nil)
	}
	return &Cursor{c, id}, nil
}

func cursorOf(createdAt, id int64) string { return fmt.Sprintf("%d.%d", createdAt, id) }

// List is listActivity: the feed, newest first, strictly below before when set.
func (st *Store) List(ctx context.Context, limit int, before *Cursor) ([]*Activity, error) {
	if before != nil {
		return st.activities(ctx, `WHERE (created_at, id) < (?, ?) ORDER BY created_at DESC, id DESC LIMIT ?`,
			before.CreatedAt, before.ID, limit)
	}
	return st.activities(ctx, `ORDER BY created_at DESC, id DESC LIMIT ?`, limit)
}

// Get is getActivityItem (nil when gone).
func (st *Store) Get(ctx context.Context, id int64) (*Activity, error) {
	a, err := scanActivity(st.DB.QueryRowContext(ctx, `SELECT `+activityCols+` FROM slack_activity WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return a, err
}

// ByKey is the row with dedup_key (nil when none).
func (st *Store) ByKey(ctx context.Context, key string) (*Activity, error) {
	a, err := scanActivity(st.DB.QueryRowContext(ctx, `SELECT `+activityCols+` FROM slack_activity WHERE dedup_key = ?`, key))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return a, err
}

// Linked is listLinkedActivity's read: every row linked to a task, newest first — the id DESC
// tiebreak is load-bearing (the ?linked=1 cursor assumes this exact order).
func (st *Store) Linked(ctx context.Context) ([]*Activity, error) {
	return st.activities(ctx, `WHERE jira_key IS NOT NULL ORDER BY created_at DESC, id DESC`)
}

// LinkedForKey is linkedConversationsForKey: the rows linked to ONE task, OLDEST first — slack_post's
// default reply target is the first.
func (st *Store) LinkedForKey(ctx context.Context, key string) ([]*Activity, error) {
	if key == "" {
		return nil, nil
	}
	return st.activities(ctx, `WHERE jira_key = ? ORDER BY created_at ASC`, key)
}

func (st *Store) exec(ctx context.Context, q string, args ...any) (int64, error) {
	res, err := st.DB.ExecContext(ctx, q, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func now() int64 { return time.Now().Unix() }

// SetSuggestion caches the AI draft ({"reply": …}).
func (st *Store) SetSuggestion(ctx context.Context, id int64, suggestion string) error {
	_, err := st.exec(ctx, `UPDATE slack_activity SET suggestion = ? WHERE id = ?`, suggestion, id)
	return err
}

// SetJiraKey stamps (nil: clears) the linked task's key.
func (st *Store) SetJiraKey(ctx context.Context, id int64, key *string) error {
	_, err := st.exec(ctx, `UPDATE slack_activity SET jira_key = ? WHERE id = ?`, key, id)
	return err
}

func stampOrNull(on bool) any {
	if on {
		return now()
	}
	return nil
}

// MarkResolved sets or clears resolved_at (cleared again when a newer message that is not the user's
// lands — upsertThread).
func (st *Store) MarkResolved(ctx context.Context, id int64, resolved bool) error {
	_, err := st.exec(ctx, `UPDATE slack_activity SET resolved_at = ? WHERE id = ?`, stampOrNull(resolved), id)
	return err
}

// MarkRead sets or clears read_at.
func (st *Store) MarkRead(ctx context.Context, id int64, read bool) error {
	_, err := st.exec(ctx, `UPDATE slack_activity SET read_at = ? WHERE id = ?`, stampOrNull(read), id)
	return err
}

// MarkAllRead marks every unread conversation read and answers how many flipped.
func (st *Store) MarkAllRead(ctx context.Context) (int64, error) {
	return st.exec(ctx, `UPDATE slack_activity SET read_at = ? WHERE read_at IS NULL`, now())
}

// tsNum is Math.floor(Number(ts)) || 0 — a ts's whole seconds.
func tsNum(ts string) int64 {
	f := api.JSNumber(ts)
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0
	}
	return int64(math.Floor(f))
}

// tsFloat is Number(ts) || 0.
func tsFloat(ts string) float64 {
	f := api.JSNumber(ts)
	if math.IsNaN(f) {
		return 0
	}
	return f
}

// AppendMessage reflects a just-posted reply in the stored transcript and bumps the preview to it,
// before the next re-poll pulls it back from Slack. A gone row is a no-op.
func (st *Store) AppendMessage(ctx context.Context, id int64, m ThreadMessage) error {
	it, err := st.Get(ctx, id)
	if err != nil || it == nil {
		return err
	}
	msgs := append(ParseMessages(it.Messages), m)
	created := tsNum(m.TS)
	if created == 0 {
		created = it.CreatedAt
	}
	_, err = st.exec(ctx, `UPDATE slack_activity
          SET messages = ?, text = ?, author = ?, author_name = ?,
              ts = ?, created_at = ?, fetched_at = unixepoch()
        WHERE id = ?`, MessagesJSON(msgs), m.Text, m.Author, m.AuthorName, m.TS, created, id)
	return err
}

// Upsert is one conversation as the feed pass (or a refetch / link) writes it.
type Upsert struct {
	DedupKey, Kind, Channel string
	ChannelName             *string
	Author, AuthorName      *string
	Text                    string
	Permalink               *string // nil keeps the stored one
	TS                      string
	ThreadTS                *string
	CreatedAt               int64
	// LatestIsMine: the newest message is the user's own — gates resurfacing.
	LatestIsMine bool
	Messages     []ThreadMessage
}

// UpsertThread is upsertThread: INSERT OR IGNORE; on conflict refresh the transcript and preview
// (permalink COALESCEd so a re-poll keeps the stored one), clearing read_at and resolved_at ONLY when
// a newer message that is not the user's arrived (`? > created_at` reads the OLD row). Then the
// mention-duplicate heal. Answers whether the row was inserted.
func (st *Store) UpsertThread(ctx context.Context, u Upsert) (bool, error) {
	msgs := MessagesJSON(u.Messages)
	n, err := st.exec(ctx, `INSERT OR IGNORE INTO slack_activity
         (dedup_key, kind, channel, channel_name, author, author_name, text,
          permalink, ts, thread_ts, created_at, messages)
       VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		u.DedupKey, u.Kind, u.Channel, u.ChannelName, u.Author, u.AuthorName, u.Text, u.Permalink, u.TS,
		u.ThreadTS, u.CreatedAt, msgs)
	if err != nil {
		return false, err
	}
	if n == 0 {
		resurface := 1
		if u.LatestIsMine {
			resurface = 0
		}
		if _, err := st.exec(ctx, `UPDATE slack_activity
        SET text = ?, permalink = COALESCE(?, permalink), channel_name = ?,
            author = ?, author_name = ?, thread_ts = ?, messages = ?,
            fetched_at = unixepoch(),
            read_at = CASE WHEN ? AND ? > created_at THEN NULL ELSE read_at END,
            resolved_at = CASE WHEN ? AND ? > created_at THEN NULL ELSE resolved_at END,
            created_at = ?
      WHERE dedup_key = ?`, u.Text, u.Permalink, u.ChannelName, u.Author, u.AuthorName, u.ThreadTS, msgs,
			resurface, u.CreatedAt, resurface, u.CreatedAt, u.CreatedAt, u.DedupKey); err != nil {
			return false, err
		}
	}
	return n > 0, st.heal(ctx, u)
}

// heal is healThreadDuplicates: a mention thread once stored under a matched REPLY's ts is deleted
// now that the thread is stored under its root.
func (st *Store) heal(ctx context.Context, u Upsert) error {
	if u.Kind != "mention" || len(u.Messages) == 0 {
		return nil
	}
	var tss []any
	for _, m := range u.Messages {
		if m.TS != "" {
			tss = append(tss, m.TS)
		}
	}
	if len(tss) == 0 {
		return nil
	}
	args := append([]any{u.Channel, u.DedupKey}, tss...)
	_, err := st.exec(ctx, `DELETE FROM slack_activity
        WHERE kind = 'mention' AND channel = ? AND dedup_key <> ?
          AND substr(dedup_key, instr(dedup_key, ':') + 1) IN (`+placeholders(len(tss))+`)`, args...)
	return err
}

func placeholders(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

// IDsFor are the row ids of dedup keys, ascending.
func (st *Store) IDsFor(ctx context.Context, keys []string) []int64 {
	if len(keys) == 0 {
		return nil
	}
	args := make([]any, len(keys))
	for i, k := range keys {
		args[i] = k
	}
	rows, err := st.DB.QueryContext(ctx, `SELECT id FROM slack_activity WHERE dedup_key IN (`+placeholders(len(keys))+`) ORDER BY id ASC`, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			out = append(out, id)
		}
	}
	return out
}

// ── the sent log / send queue ─────────────────────────────────────────────

func (st *Store) sents(ctx context.Context, q string, args ...any) ([]*Sent, error) {
	rows, err := st.DB.QueryContext(ctx, `SELECT `+sentCols+` FROM slack_sent `+q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Sent
	for rows.Next() {
		s, err := scanSent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// SentLog is listSent: every outbound row, newest first. [] if the table is missing.
func (st *Store) SentLog(ctx context.Context, limit int, before *Cursor) []*Sent {
	var out []*Sent
	if before != nil {
		out, _ = st.sents(ctx, `WHERE (created_at, id) < (?, ?) ORDER BY created_at DESC, id DESC LIMIT ?`, before.CreatedAt, before.ID, limit)
	} else {
		out, _ = st.sents(ctx, `ORDER BY created_at DESC, id DESC LIMIT ?`, limit)
	}
	return out
}

// GetSent is getSentRow (nil when there is no such row).
func (st *Store) GetSent(ctx context.Context, id int64) *Sent {
	s, err := scanSent(st.DB.QueryRowContext(ctx, `SELECT `+sentCols+` FROM slack_sent WHERE id = ?`, id))
	if err != nil {
		return nil
	}
	return s
}

// Pending is listPendingSends: the queue, soonest to fire first (a NULL fire_at sorts first).
func (st *Store) Pending(ctx context.Context) []*Sent {
	out, _ := st.sents(ctx, `WHERE status = 'pending' ORDER BY fire_at ASC, id ASC`)
	return out
}

// PendingCount is pendingSlackCount.
func (st *Store) PendingCount(ctx context.Context) int64 {
	var n int64
	_ = st.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM slack_sent WHERE status = 'pending'`).Scan(&n)
	return n
}

// Record is one already-sent message for the sent log (recordSent's row).
type Record struct {
	TaskID      *int64
	TaskKey     *string
	Channel     string
	ChannelName *string
	Text        string
	ThreadTS    *string
	TS          *string
	Permalink   *string
}

// ── presenters ────────────────────────────────────────────────────────────

// WireMessage is slackMessageSchema.
type WireMessage struct {
	Author       *string            `json:"author"`
	AuthorName   *string            `json:"author_name"`
	AuthorAvatar *string            `json:"author_avatar"`
	Text         string             `json:"text"`
	TS           string             `json:"ts"`
	Attachments  []ThreadAttachment `json:"attachments"`
}

// PresentMessage is presentMessage: camelCase storage → snake_case wire.
func PresentMessage(m ThreadMessage) WireMessage {
	atts := m.Attachments
	if atts == nil {
		atts = []ThreadAttachment{}
	}
	return WireMessage{m.Author, m.AuthorName, m.AuthorAvatar, m.Text, m.TS, atts}
}

// WireConversation is slackConversationSchema.
type WireConversation struct {
	ID          int64         `json:"id"`
	Kind        string        `json:"kind"`
	Channel     string        `json:"channel"`
	ChannelName *string       `json:"channel_name"`
	Author      *string       `json:"author"`
	AuthorName  *string       `json:"author_name"`
	Text        string        `json:"text"`
	Permalink   *string       `json:"permalink"`
	TS          string        `json:"ts"`
	ThreadTS    *string       `json:"thread_ts"`
	CreatedAt   int64         `json:"created_at"`
	FetchedAt   int64         `json:"fetched_at"`
	ReadAt      *int64        `json:"read_at"`
	ResolvedAt  *int64        `json:"resolved_at"`
	TaskKey     *string       `json:"task_key"`
	TaskID      *int64        `json:"task_id"`
	Suggestion  *string       `json:"suggestion"`
	Messages    []WireMessage `json:"messages"`
}

func suggestionReply(raw *string) *string {
	if raw == nil || *raw == "" {
		return nil
	}
	var v struct {
		Reply any `json:"reply"`
	}
	if json.Unmarshal([]byte(*raw), &v) != nil {
		return nil
	}
	if s, ok := v.Reply.(string); ok {
		return &s
	}
	return nil
}

func linkedID(key *string, taskIDs map[string]int64) *int64 {
	if key == nil || *key == "" {
		return nil
	}
	if id, ok := taskIDs[*key]; ok {
		return &id
	}
	return nil
}

// PresentConversation is presentConversation; taskIDs is the whole jira_key → task id map.
func PresentConversation(a *Activity, taskIDs map[string]int64) WireConversation {
	msgs := ParseMessages(a.Messages)
	wire := make([]WireMessage, len(msgs))
	for i, m := range msgs {
		wire[i] = PresentMessage(m)
	}
	return WireConversation{a.ID, a.Kind, a.Channel, a.ChannelName, a.Author, a.AuthorName, a.Text, a.Permalink,
		a.TS, a.ThreadTS, api.Ms(a.CreatedAt), api.Ms(a.FetchedAt), api.MsOrNull(a.ReadAt), api.MsOrNull(a.ResolvedAt),
		a.JiraKey, linkedID(a.JiraKey, taskIDs), suggestionReply(a.Suggestion), wire}
}

// WireSent is slackSentSchema.
type WireSent struct {
	ID           int64   `json:"id"`
	TaskID       *int64  `json:"task_id"`
	TaskKey      *string `json:"task_key"`
	LinkedTaskID *int64  `json:"linked_task_id"`
	Channel      string  `json:"channel"`
	ChannelName  *string `json:"channel_name"`
	Text         string  `json:"text"`
	ThreadTS     *string `json:"thread_ts"`
	TS           *string `json:"ts"`
	Permalink    *string `json:"permalink"`
	Status       string  `json:"status"`
	FireAt       *int64  `json:"fire_at"`
	Error        *string `json:"error"`
	CreatedAt    int64   `json:"created_at"`
}

// PresentSent is presentSent.
func PresentSent(s *Sent, taskIDs map[string]int64) WireSent {
	return WireSent{s.ID, s.TaskID, s.TaskKey, linkedID(s.TaskKey, taskIDs), s.Channel, s.ChannelName, s.Text,
		s.ThreadTS, s.TS, s.Permalink, s.Status, api.MsOrNull(s.FireAt), s.Error, api.Ms(s.CreatedAt)}
}

// BuildItemContext is buildItemContext: the text the AI reasons over — a head line, then the whole
// stored conversation. numbered prefixes `[n] ` (the action-items one-shot names WHICH message
// asks); selfID marks the user's own lines "(you)".
func BuildItemContext(it *Activity, numbered bool, selfID string) string {
	var head string
	if it.Kind == "dm" {
		head = "Direct message with " + firstOf(it.AuthorName, it.Author, "someone")
	} else if it.ChannelName != nil {
		head = "Channel: #" + *it.ChannelName
	} else {
		head = "Channel: " + it.Channel
	}
	msgs := ParseMessages(it.Messages)
	transcript := it.Text
	if len(msgs) > 0 {
		lines := make([]string, len(msgs))
		for i, m := range msgs {
			who := firstOf(m.AuthorName, m.Author, "?")
			if selfID != "" && m.Author != nil && *m.Author == selfID {
				who += " (you)"
			}
			var atts strings.Builder
			for _, a := range m.Attachments {
				atts.WriteString("\n  [attachment] " + a.Text)
			}
			n := ""
			if numbered {
				n = "[" + strconv.Itoa(i+1) + "] "
			}
			lines[i] = n + who + ": " + m.Text + atts.String()
		}
		transcript = strings.Join(lines, "\n")
	}
	return head + "\n\nConversation:\n" + transcript
}

// firstOf is `a ?? b ?? fb`.
func firstOf(a, b *string, fb string) string {
	if a != nil {
		return *a
	}
	if b != nil {
		return *b
	}
	return fb
}
