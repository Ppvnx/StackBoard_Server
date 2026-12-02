// Package notify is the notification hub — lib/notifications.ts, notify_once.mjs,
// notification_item.mjs, fcm.ts and push_delivery.mjs.
//
// Create is the single entry point for every notification. Its gates run in this order and no
// caller may bypass them: the category gate (a muted category writes nothing anywhere; `test`
// bypasses), the `once` gate (an UNREAD row starting with the condition's stable prefix swallows the
// repeat), the 30-second identical-event dedup (`test` bypasses). A real insert writes the hub row
// and — for a CARD-LESS one — the `other` action item it is filed as, in ONE transaction, before
// anything is emitted; then `notification.created` carries the authoritative unread count, the nag
// re-syncs and the push is scheduled behind its grace window.
//
// The other half of `once` is not optional: a condition that recovers must ClearOnce, or its
// still-unread row swallows the announcement of the next outage.
package notify

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/nag"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// Notification is one hub row. Timestamps are the row's unix SECONDS.
type Notification struct {
	ID                    int64
	TaskID                *int64
	RunID                 *int64
	ActionItemID          *int64
	Type                  string
	Title                 string
	CreatedAt             int64
	ReadAt                *int64
	OrchestratorProjectID *int64 // computed on read: the epic's own id when the task IS a project epic
}

// Opts is one createNotification call. Category is the notification type (`session_crashed`,
// `test`, …). TaskID/RunID/ActionItemID 0 = none.
type Opts struct {
	Category     string
	TaskID       int64
	RunID        int64
	ActionItemID int64 // the action item this row ANNOUNCES: it folds into that item
	Title        string
	// Once is the stable head of a title that reports an ONGOING CONDITION: while an unread row of
	// this category starting with it stands, a repeat is dropped (and that row returned).
	Once string
	// ClearOnce turns the call into the condition's OTHER edge: it creates nothing and marks read
	// the unread rows of Category starting with Once (clearOnce). Returns nil.
	ClearOnce bool
	// For a CARD-LESS row, what fixing it takes — the filed item's title (FixTitle, default the
	// notification's own title), what to do (Body) and a link (a /api/… call or a page; "" = none).
	FixTitle string
	Body     string
	Link     string
	// FixKey shares the filed item: a card-less row with a key folds into the PENDING item filed under
	// that key (source_ref "key:<FixKey>") rather than filing its own, and files it when there is none.
	// The item then closes only once every row folded into it is read (closeNotificationItems).
	FixKey string
	// DeliverNow skips the scheduled push: the caller delivers this row itself (the Test route).
	DeliverNow bool
}

// Service is the hub. Build one per process and Use it.
type Service struct {
	DB       *sql.DB
	Bus      *bus.Bus
	Settings func() settings.Settings
	Tasks    *tasks.Service // sessionTitleFor in the bus-listener titles; nil falls back to the bare title
	Nag      *nag.Service
	// OneshotStreak is lib/oneshot_log oneshotFailureStreak (mcp-oneshot). nil: the
	// oneshot_failing listener is not installed.
	OneshotStreak func() (failures int, reason *string, agentID string)

	push       fcm
	mergedMu   sync.Mutex
	mergedHere map[string]time.Time
}

var (
	defMu sync.RWMutex
	def   *Service
)

// Use makes s the process's hub, behind the package-level Create / ClearOnce every subsystem calls.
func Use(s *Service) {
	defMu.Lock()
	def = s
	defMu.Unlock()
}

// Default is the hub Use installed (nil before).
func Default() *Service {
	defMu.RLock()
	defer defMu.RUnlock()
	return def
}

// Create is createNotification on the process's hub; nil when no hub is installed or a gate
// silenced it (a muted category). A `once` or 30 s dedup hit returns the standing row.
func Create(ctx context.Context, o Opts) *Notification {
	if s := Default(); s != nil {
		return s.Create(ctx, o)
	}
	return nil
}

// ClearOnce is clearOnce for a condition named by its prefix alone: every unread row, of any
// category, whose title starts with prefix is marked read. Returns how many it closed.
func ClearOnce(ctx context.Context, prefix string) int {
	if s := Default(); s != nil {
		return s.ClearOnce(ctx, "", prefix)
	}
	return 0
}

func (s *Service) bus() *bus.Bus {
	if s.Bus != nil {
		return s.Bus
	}
	return bus.Default
}

type notifView struct {
	Away          bool `json:"away"`
	Notifications struct {
		Categories        map[string]bool   `json:"categories"`
		CategorySounds    map[string]string `json:"category_sounds"`
		NotificationSound string            `json:"notification_sound"`
		MacEnabled        bool              `json:"mac_enabled"`
		NagEnabled        bool              `json:"nag_enabled"`
		NagQuietSeconds   float64           `json:"nag_quiet_seconds"`
		PushDelaySeconds  float64           `json:"push_delay_seconds"`
		FcmServiceAccount string            `json:"fcm_service_account"`
	} `json:"notifications"`
}

func (s *Service) view() notifView {
	var v notifView
	if s.Settings != nil {
		_ = s.Settings().Decode(&v)
	}
	return v
}

// AlreadySaid is notify_once.mjs alreadySaid: is an ongoing condition already said and still
// unread? A plain prefix match over unread rows — never SQL LIKE, whose `_` and `%` are wildcards.
func AlreadySaid(rows []*Notification, prefix string) bool {
	if prefix == "" {
		return false
	}
	for _, r := range rows {
		if r != nil && r.ReadAt == nil && strings.HasPrefix(r.Title, prefix) {
			return true
		}
	}
	return false
}

// Item is the action item a card-less notification is filed as (notification_item.mjs).
type Item struct {
	Kind, Title, Detail, Source, SourceRef string
	SourceLink                             *string
}

// NotificationItem is notification_item.mjs: nil for a row about a card, one already announcing an
// item, or a `test`; else an `other` item named by the fix (or the title).
func NotificationItem(typ string, taskID, actionItemID int64, notificationID int64, title, fixTitle, fixDetail, fixLink string) *Item {
	if taskID != 0 || actionItemID != 0 || typ == "test" {
		return nil
	}
	t := title
	if fixTitle != "" {
		t = fixTitle
	}
	it := &Item{Kind: "other", Title: jsTrim(t), Detail: jsTrim(fixDetail), Source: "notification",
		SourceRef: fmt.Sprint(notificationID)}
	if fixLink != "" {
		it.SourceLink = &fixLink
	}
	return it
}

// jsTrim is String.prototype.trim (JS whitespace, which strings.TrimSpace's Unicode set covers).
func jsTrim(s string) string { return strings.TrimSpace(s) }

func nz(n int64) *int64 {
	if n == 0 {
		return nil
	}
	return &n
}

const cols = `id, task_id, run_id, action_item_id, type, title, created_at, read_at`

func scan(sc interface{ Scan(...any) error }) (*Notification, error) {
	var n Notification
	if err := sc.Scan(&n.ID, &n.TaskID, &n.RunID, &n.ActionItemID, &n.Type, &n.Title, &n.CreatedAt, &n.ReadAt); err != nil {
		return nil, err
	}
	return &n, nil
}

func (s *Service) query(ctx context.Context, q string, args ...any) ([]*Notification, error) {
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Notification
	for rows.Next() {
		n, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// withProjectID attaches the computed orchestrator project id: the epic's own id when the row's task
// IS a project epic (its `orchestrator` blob says kind "project"), else nil.
func (s *Service) withProjectID(ctx context.Context, n *Notification) *Notification {
	if n == nil || n.TaskID == nil {
		return n
	}
	var raw sql.NullString
	if err := s.DB.QueryRowContext(ctx, `SELECT orchestrator FROM task WHERE id = ?`, *n.TaskID).Scan(&raw); err != nil || !raw.Valid {
		return n
	}
	var meta struct {
		Kind string `json:"kind"`
	}
	if json.Unmarshal([]byte(raw.String), &meta) == nil && meta.Kind == "project" {
		id := *n.TaskID
		n.OrchestratorProjectID = &id
	}
	return n
}

// Create is createNotification. See the package note for the gate order.
func (s *Service) Create(ctx context.Context, o Opts) *Notification {
	if o.ClearOnce {
		s.ClearOnce(ctx, o.Category, o.Once)
		return nil
	}
	v := s.view()
	if o.Category != "test" {
		if on, ok := v.Notifications.Categories[o.Category]; ok && !on {
			return nil
		}
	}
	if o.Once != "" {
		unread, err := s.query(ctx, `SELECT `+cols+` FROM notification WHERE type = ? AND read_at IS NULL ORDER BY id DESC`, o.Category)
		if err == nil {
			for _, r := range unread {
				if AlreadySaid([]*Notification{r}, o.Once) {
					return s.withProjectID(ctx, r)
				}
			}
		}
	}
	if o.Category != "test" {
		rows, err := s.query(ctx, `SELECT `+cols+` FROM notification
           WHERE type = ? AND IFNULL(task_id, -1) = IFNULL(?, -1)
             AND IFNULL(run_id, -1) = IFNULL(?, -1)
             AND title = ? AND created_at > unixepoch() - 30
           ORDER BY id DESC LIMIT 1`, o.Category, nz(o.TaskID), nz(o.RunID), o.Title)
		if err == nil && len(rows) > 0 {
			return s.withProjectID(ctx, rows[0])
		}
	}

	var id int64
	filed := false
	err := db.WithTx(ctx, s.DB, func(q db.Querier) error {
		keyRef := ""
		if o.FixKey != "" && o.TaskID == 0 && o.ActionItemID == 0 {
			keyRef = "key:" + o.FixKey
			var shared int64
			if q.QueryRowContext(ctx, `SELECT id FROM action_item WHERE status = 'pending' AND source = 'notification'
               AND source_ref = ? ORDER BY id DESC LIMIT 1`, keyRef).Scan(&shared) == nil {
				o.ActionItemID = shared
			}
		}
		if err := q.QueryRowContext(ctx, `INSERT INTO notification (task_id, run_id, type, title, action_item_id)
           VALUES (?, ?, ?, ?, ?) RETURNING id`, nz(o.TaskID), nz(o.RunID), o.Category, o.Title, nz(o.ActionItemID)).Scan(&id); err != nil {
			return err
		}
		item := NotificationItem(o.Category, o.TaskID, o.ActionItemID, id, o.Title, o.FixTitle, o.Body, o.Link)
		if item == nil {
			return nil
		}
		if keyRef != "" {
			item.SourceRef = keyRef
		}
		var itemID int64
		if err := q.QueryRowContext(ctx, `INSERT INTO action_item (kind, title, detail, source, source_ref, source_link)
           VALUES (?, ?, ?, ?, ?, ?) RETURNING id`, item.Kind, item.Title, item.Detail, item.Source, item.SourceRef, item.SourceLink).Scan(&itemID); err != nil {
			return err
		}
		if _, err := q.ExecContext(ctx, `UPDATE notification SET action_item_id = ? WHERE id = ?`, itemID, id); err != nil {
			return err
		}
		filed = true
		return nil
	})
	if err != nil {
		log.Printf("[notifications] create %s: %v", o.Category, err)
		return nil
	}
	if filed {
		s.EmitActionItemsChanged(ctx)
	}
	rows, err := s.query(ctx, `SELECT `+cols+` FROM notification WHERE id = ?`, id)
	if err != nil || len(rows) == 0 {
		return nil
	}
	row := s.withProjectID(ctx, rows[0])
	sound := v.Notifications.NotificationSound
	if cs := v.Notifications.CategorySounds[row.Type]; cs != "" && cs != "default" {
		sound = coerceNotificationSound(cs)
	}
	s.bus().Emit(bus.NotificationCreated, bus.NotificationCreatedPayload{
		ID: row.ID, TaskID: row.TaskID, RunID: row.RunID, Type: row.Type, Title: row.Title,
		CreatedAt: row.CreatedAt, ReadAt: row.ReadAt, OrchestratorProjectID: row.OrchestratorProjectID,
		ActionItemID: row.ActionItemID, Unread: s.UnreadCount(ctx),
		Toast: v.Notifications.MacEnabled, ToastSilent: v.Away, ToastSound: sound,
	})
	s.syncNag()
	if !o.DeliverNow {
		s.schedulePush(row, v.Notifications.PushDelaySeconds)
	}
	return row
}

// coerceNotificationSound is lib/sounds coerceNotificationSound: system, silent or a bundled id.
func coerceNotificationSound(id string) string {
	switch id {
	case "system", "silent", "chime", "ping", "pulse", "alert":
		return id
	}
	return "system"
}

func (s *Service) syncNag() {
	if s.Nag != nil {
		s.Nag.Sync()
	}
}

// ClearOnce is clearOnce(type, prefix): the condition `once` was holding a row open for is OVER, so
// mark it read — read, not deleted: the hub is a history. typ "" matches every type.
func (s *Service) ClearOnce(ctx context.Context, typ, prefix string) int {
	if prefix == "" {
		return 0
	}
	q, args := `SELECT `+cols+` FROM notification WHERE read_at IS NULL`, []any{}
	if typ != "" {
		q, args = q+` AND type = ?`, append(args, typ)
	}
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return 0
	}
	n := 0
	for _, r := range rows {
		if strings.HasPrefix(r.Title, prefix) {
			s.MarkRead(ctx, r.ID)
			n++
		}
	}
	return n
}

// List is listNotifications: newest first, limited, optionally one task's.
func (s *Service) List(ctx context.Context, limit int, taskID int64) ([]*Notification, error) {
	var rows []*Notification
	var err error
	if taskID == 0 {
		rows, err = s.query(ctx, `SELECT `+cols+` FROM notification ORDER BY id DESC LIMIT ?`, limit)
	} else {
		rows, err = s.query(ctx, `SELECT `+cols+` FROM notification WHERE task_id = ? ORDER BY id DESC LIMIT ?`, taskID, limit)
	}
	for _, r := range rows {
		s.withProjectID(ctx, r)
	}
	return rows, err
}

func (s *Service) count(ctx context.Context, q string, args ...any) int64 {
	var n int64
	_ = s.DB.QueryRowContext(ctx, q, args...).Scan(&n)
	return n
}

// UnreadCount is the WHOLE hub's unread count.
func (s *Service) UnreadCount(ctx context.Context) int64 {
	return s.count(ctx, `SELECT COUNT(*) FROM notification WHERE read_at IS NULL`)
}

// PendingActionItemCount is what action_item.changed carries.
func (s *Service) PendingActionItemCount(ctx context.Context) int64 {
	return s.count(ctx, `SELECT COUNT(*) FROM action_item WHERE status = 'pending'`)
}

// announceQuietWindow emits notification.silenced after a read when the nag would otherwise be
// active and rows are still unread — reading the LAST one just stops the nag.
func (s *Service) announceQuietWindow(ctx context.Context) {
	v := s.view()
	n := v.Notifications
	if v.Away || !n.NagEnabled || n.NagQuietSeconds <= 0 || s.UnreadCount(ctx) == 0 {
		return
	}
	s.bus().Emit(bus.NotificationSilenced, bus.NotificationSilencedPayload{Seconds: n.NagQuietSeconds})
}

func (s *Service) exec(ctx context.Context, q string, args ...any) int64 {
	res, err := s.DB.ExecContext(ctx, q, args...)
	if err != nil {
		log.Printf("[notifications] %v", err)
		return 0
	}
	n, _ := res.RowsAffected()
	return n
}

// MarkRead reads one row; a re-click on a read row is a no-op, not news.
func (s *Service) MarkRead(ctx context.Context, id int64) {
	changed := s.exec(ctx, `UPDATE notification SET read_at = unixepoch() WHERE id = ? AND read_at IS NULL`, id)
	if changed > 0 {
		s.bus().Emit(bus.NotificationRead, bus.NotificationReadPayload{IDs: []int64{id}, Unread: s.UnreadCount(ctx)})
		s.closeNotificationItems(ctx)
	}
	s.syncNag()
	if changed > 0 {
		s.announceQuietWindow(ctx)
	}
}

// MarkUnread hands a row a Manager took over back to the user. notification.resurfaced, never
// notification.created (that drives the Manager dispatch and would loop it back onto the row).
func (s *Service) MarkUnread(ctx context.Context, id int64) {
	if s.exec(ctx, `UPDATE notification SET read_at = NULL WHERE id = ?`, id) == 0 {
		return
	}
	// Unread again ⇒ its item is open again: the two live and die together.
	if s.exec(ctx, `UPDATE action_item SET status = 'pending', resolved_at = NULL
         WHERE source = 'notification' AND status IN ('done', 'dismissed')
           AND id = (SELECT action_item_id FROM notification WHERE id = ?)`, id) > 0 {
		s.EmitActionItemsChanged(ctx)
	}
	s.bus().Emit(bus.NotificationResurfaced, bus.NotificationResurfacedPayload{ID: id, Unread: s.UnreadCount(ctx)})
	s.syncNag()
}

func (s *Service) ids(ctx context.Context, q string, args ...any) []int64 {
	rows, err := s.DB.QueryContext(ctx, q, args...)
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

func inList(ids []int64) (string, []any) {
	ph := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		ph[i], args[i] = "?", id
	}
	return strings.Join(ph, ","), args
}

// MarkAllRead reads the whole hub.
func (s *Service) MarkAllRead(ctx context.Context) {
	ids := s.ids(ctx, `SELECT id FROM notification WHERE read_at IS NULL`)
	s.exec(ctx, `UPDATE notification SET read_at = unixepoch() WHERE read_at IS NULL`)
	if len(ids) > 0 {
		s.bus().Emit(bus.NotificationRead, bus.NotificationReadPayload{IDs: ids, Unread: s.UnreadCount(ctx)})
		s.closeNotificationItems(ctx)
	}
	s.syncNag()
}

// resolve reads ids and announces them as notification.resolved.
func (s *Service) resolve(ctx context.Context, ids []int64) {
	if len(ids) == 0 {
		return
	}
	ph, args := inList(ids)
	s.exec(ctx, `UPDATE notification SET read_at = unixepoch() WHERE id IN (`+ph+`)`, args...)
	s.bus().Emit(bus.NotificationResolved, bus.NotificationResolvedPayload{IDs: ids, Unread: s.UnreadCount(ctx)})
	s.syncNag()
	s.announceQuietWindow(ctx)
}

// ResolveTaskNotifications is resolveTaskNotifications: once the agent re-engages, its "waiting on
// you" rows (of these types) are no longer actionable.
func (s *Service) ResolveTaskNotifications(ctx context.Context, taskID int64, types []string) {
	if len(types) == 0 {
		return
	}
	tph := make([]string, len(types))
	args := []any{taskID}
	for i, t := range types {
		tph[i] = "?"
		args = append(args, t)
	}
	s.resolve(ctx, s.ids(ctx, `SELECT id FROM notification WHERE task_id = ? AND read_at IS NULL AND type IN (`+strings.Join(tph, ",")+`)`, args...))
}

// MarkTaskNotificationsRead reads every unread row of a task (the Sessions-grid bell, a card
// reaching Done).
func (s *Service) MarkTaskNotificationsRead(ctx context.Context, taskID int64) {
	s.resolve(ctx, s.ids(ctx, `SELECT id FROM notification WHERE task_id = ? AND read_at IS NULL`, taskID))
}

// closeNotificationItems closes every item a card-less notification was filed as once nothing
// unread links to it — reading the notification ANYWHERE resolves its item.
func (s *Service) closeNotificationItems(ctx context.Context) {
	if s.exec(ctx, `UPDATE action_item SET status = 'done', resolved_at = unixepoch()
         WHERE status = 'pending' AND source = 'notification'
           AND NOT EXISTS (SELECT 1 FROM notification n
                            WHERE n.action_item_id = action_item.id AND n.read_at IS NULL)`) > 0 {
		s.EmitActionItemsChanged(ctx)
	}
}

// EmitActionItemsChanged is emitActionItemsChanged — every action-item status change routes through
// here: the announcements of answered items are read first, then action_item.changed.
func (s *Service) EmitActionItemsChanged(ctx context.Context) {
	s.ReadNotificationsForResolvedItems(ctx)
	s.bus().Emit(bus.ActionItemChanged, bus.Pending{Pending: s.PendingActionItemCount(ctx)})
}

// ReadNotificationsForResolvedItems reads every announcement whose action item is no longer pending.
func (s *Service) ReadNotificationsForResolvedItems(ctx context.Context) {
	s.resolve(ctx, s.ids(ctx, `SELECT n.id FROM notification n
         JOIN action_item i ON i.id = n.action_item_id
        WHERE n.read_at IS NULL AND i.status != 'pending'`))
}

// ── the bus listeners (installNotifications) ─────────────────────────────

const mergedHereTTL = time.Hour

// NoteMergedHere remembers that this host performed a merge, so the poller's pr.merged a tick later
// does not ping the user about a merge they just ordered. ponytail: in memory, dropped on restart.
func (s *Service) NoteMergedHere(url string) {
	s.mergedMu.Lock()
	defer s.mergedMu.Unlock()
	if s.mergedHere == nil {
		s.mergedHere = map[string]time.Time{}
	}
	for u, at := range s.mergedHere {
		if time.Since(at) > mergedHereTTL {
			delete(s.mergedHere, u)
		}
	}
	s.mergedHere[url] = time.Now()
}

func (s *Service) takeMergedHere(url string) bool {
	s.mergedMu.Lock()
	defer s.mergedMu.Unlock()
	if _, ok := s.mergedHere[url]; ok {
		delete(s.mergedHere, url)
		return true
	}
	return false
}

var prURLRe = regexp.MustCompile(`(?i)github\.com/([^/]+)/([^/]+)/pull/(\d+)`)

// shortenPrURL is `owner/repo#N`, "" when it is not a PR url.
func shortenPrURL(url string) string {
	if m := prURLRe.FindStringSubmatch(url); m != nil {
		return m[1] + "/" + m[2] + "#" + m[3]
	}
	return ""
}

func (s *Service) task(ctx context.Context, id int64) *tasks.Task {
	if s.Tasks == nil {
		return nil
	}
	t, err := s.Tasks.Get(ctx, id)
	if err != nil {
		return nil
	}
	return t
}

func isOrchestratorChild(raw *string) bool {
	if raw == nil {
		return false
	}
	var meta struct {
		Kind string `json:"kind"`
	}
	return json.Unmarshal([]byte(*raw), &meta) == nil && meta.Kind == "child"
}

// Install wires the notification writers onto the bus (installNotifications). Returns the
// unsubscribe; boot.Add it.
func (s *Service) Install(context.Context) (stop func()) {
	ctx := context.Background()
	b := s.bus()
	offs := []func(){
		b.On(bus.PRMerged, func(p any) {
			ev, ok := p.(bus.PRMergedPayload)
			if !ok {
				return
			}
			t := s.task(ctx, ev.TaskID)
			if t == nil || isOrchestratorChild(t.Orchestrator) || s.takeMergedHere(ev.URL) {
				return
			}
			title := ""
			if ev.Title != nil {
				title = *ev.Title
			}
			if title == "" {
				title = tasks.SessionTitleFor(t)
			}
			s.Create(ctx, Opts{Category: "pr_merged", TaskID: ev.TaskID, Title: "PR Merged: " + title})
		}),
		b.On(bus.TaskColumnChanged, func(p any) {
			if ev, ok := p.(bus.TaskColumnChangedPayload); ok && (ev.Column == "done" || ev.Column == "obsolete") {
				s.MarkTaskNotificationsRead(ctx, ev.TaskID)
			}
		}),
		b.On(bus.CIFailedOnPR, func(p any) {
			ev, ok := p.(bus.CIFailedOnPRPayload)
			if !ok {
				return
			}
			t := s.task(ctx, ev.TaskID)
			if t == nil {
				return
			}
			where := ""
			if ev.PRURL != nil {
				where = shortenPrURL(*ev.PRURL)
			}
			if where == "" && ev.PRTitle != nil {
				where = *ev.PRTitle
			}
			if where == "" {
				where = tasks.SessionTitleFor(t)
			}
			title := "CI Failed On " + where
			if ev.WorkflowName != nil && *ev.WorkflowName != "" {
				title = "CI " + *ev.WorkflowName + " Failed On " + where
			}
			s.Create(ctx, Opts{Category: "ci_failed", TaskID: ev.TaskID, Title: title})
		}),
	}
	if s.OneshotStreak != nil {
		const head = "Agent LLM calls failing"
		offs = append(offs, b.On(bus.OneshotRunCreated, func(any) {
			failures, reason, agentID := s.OneshotStreak()
			if failures < OneshotFailThreshold {
				if failures == 0 {
					s.ClearOnce(ctx, "oneshot_failing", head)
				}
				return
			}
			why := "no reason recorded"
			if reason != nil {
				why = *reason
			}
			s.Create(ctx, Opts{Category: "oneshot_failing", Once: head,
				Title: fmt.Sprintf("%s — %d in a row (%s: %s)", head, failures, agentID, sliceUTF16(why, 120))})
		}))
	}
	log.Printf("[notifications] event subscribers installed")
	return func() {
		for _, off := range offs {
			off()
		}
	}
}

// OneshotFailThreshold is lib/oneshot_health.mjs ONESHOT_FAIL_THRESHOLD.
const OneshotFailThreshold = 3

// sliceUTF16 is JS s.slice(0, n): n UTF-16 code units.
func sliceUTF16(s string, n int) string {
	units := 0
	for i, r := range s {
		w := 1
		if r >= 0x10000 {
			w = 2
		}
		if units+w > n {
			return s[:i]
		}
		units += w
	}
	return s
}
