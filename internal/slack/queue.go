package slack

import (
	"context"
	"database/sql"
	"log"
	"math"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/Ppvnx/StackBoard_Server/internal/actionitems"
	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/suffix"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// Jira is the slice of lib/jira this package calls (the jira key's internal/jira). nil = Jira
// unconfigured: createIssue fails, the link comments are skipped.
type Jira interface {
	// CreateIssue is createIssue (self-assigned, added to the active sprint); answers the new key.
	CreateIssue(ctx context.Context, summary, description, parentKey, slackPermalink string) (string, error)
	// CommentSlackLink / RemoveSlackLinkComment keep the ticket's "Also linked to <thread>" comment in
	// step with a link / unlink. Best-effort at every call site.
	CommentSlackLink(ctx context.Context, key, permalink string) error
	RemoveSlackLinkComment(ctx context.Context, key, permalink string) error
}

// Deps are the other subsystems' halves, each optional (nil behaves as the TS host does with that
// subsystem silent).
type Deps struct {
	Jira Jira
	// SetupPending is extensions' setupPending(id): the slack extension is parked on a first-run step
	// (its Connect Slack routes stay reachable while it is).
	SetupPending func(id string) bool
	// Wake is auto_start wake (rule slack_conversation) for "Create task" with auto_start.
	Wake func(ctx context.Context, o WakeOpts)
	// StartSession starts a reply agent's session (ptyManager.start, role slack_reply) and answers the
	// run id; DeliverKickoffNow flushes its staged kickoff.
	StartSession      func(taskID int64, o SessionOpts) (int64, error)
	DeliverKickoffNow func(taskID, runID int64)
	// RunBuiltinsNow is the cron engine's runBuiltinsNow (the feed Refresh runs THROUGH it).
	RunBuiltinsNow func(ctx context.Context, keys []string) []BuiltinResult
	// RunFlowsForEvent is runFlowsForEvent("slack.message", …): the ids of the flows whose conditions
	// admitted the message, and whether each completed.
	RunFlowsForEvent func(ctx context.Context, event string, values map[string]string) []FlowResult
	// FlowState is lib/flow_state (the `slack:<channel>` cursors): *flows.State.
	FlowState FlowState
	// ProposeFromActivity is action items' proposeFromSlackActivity(touched, inserted, log). nil: no
	// proposals (the feed still works).
	ProposeFromActivity func(ctx context.Context, touched, inserted []int64, logf func(string))
}

// WakeOpts is auto_start's wake request.
type WakeOpts struct {
	Rule           string
	TaskID         int64
	AutoRestartPty bool
	Prompt, Reason string
	InjectOnly     bool
	Notify         bool
}

// SessionOpts are a reply agent's spawn knobs.
type SessionOpts struct {
	AutoTitle, AppendSystemPrompt, LauncherName, Role string
	ExtraMcpIDs                                       []string
}

// BuiltinResult is one cron runBuiltinsNow answer (Status nil = unknown key).
type BuiltinResult struct {
	Status *string
	Log    string
}

// FlowResult is one flow a slack.message was offered to.
type FlowResult struct {
	ID string
	OK bool
}

// FlowState is lib/flow_state; Get answers "" for a key never set (a stored cursor is never "").
type FlowState interface {
	Get(ctx context.Context, key string) string
	Set(ctx context.Context, key, value string)
}

// Service is the Slack subsystem: the client, the two tables and everything built on them.
type Service struct {
	Client   *Client
	Store    *Store
	DB       *sql.DB
	Settings func() settings.Settings
	Bus      *bus.Bus
	Tasks    *tasks.Service
	Runs     *runs.Store
	Items    *actionitems.Service
	Deps     Deps

	// lastPassAt (unix ms) and dmSeen are the feed pass's in-memory watermarks: empty after a boot,
	// which makes the next pass the full walk.
	lastPassAt atomic.Int64
	dmSeen     syncMap
}

// New builds the service over one database; the client is shared by everything that talks to Slack.
func New(db *sql.DB, get func() settings.Settings, b *bus.Bus, ts *tasks.Service, rs *runs.Store, items *actionitems.Service) *Service {
	return &Service{Client: &Client{Settings: get, DB: db}, Store: &Store{db}, DB: db, Settings: get, Bus: b,
		Tasks: ts, Runs: rs, Items: items}
}

var std atomic.Pointer[Service]

// Use makes s the process's Slack service (the package-level Enqueue calls it).
func Use(s *Service) { std.Store(s) }

// Default is the process's service (nil before Use).
func Default() *Service { return std.Load() }

func (s *Service) bus() *bus.Bus {
	if s.Bus != nil {
		return s.Bus
	}
	return bus.Default
}

func (s *Service) settings() settings.Settings {
	if s.Settings == nil {
		return settings.Settings{}
	}
	return s.Settings()
}

// Available is extensionEnabled("slack") || setupPending("slack").
func (s *Service) Available() bool {
	return s.settings().ExtensionEnabled("slack") || (s.Deps.SetupPending != nil && s.Deps.SetupPending("slack"))
}

func (s *Service) agent(match func(agents.Agent) bool) *agents.Agent {
	as, err := agents.ParseSettings(settings.Stringify(s.settings().Doc(), ""))
	if err != nil {
		return nil
	}
	for _, a := range agents.ResolveAgents(as) {
		if match(a) {
			return &a
		}
	}
	return nil
}

func (s *Service) taskIDs(ctx context.Context) map[string]int64 {
	if s.Tasks == nil {
		return map[string]int64{}
	}
	m, err := s.Tasks.TaskIDsByJiraKey(ctx)
	if err != nil || m == nil {
		return map[string]int64{}
	}
	return m
}

// ── the send queue (lib/slack_queue.ts) ───────────────────────────────────

// emitQueueChanged is emitSlackQueueChanged: every queue state change carries the live pending count
// (the nav badge and an open Send page ride it).
func (s *Service) emitQueueChanged(ctx context.Context) {
	s.bus().Emit(bus.SlackQueueChanged, bus.Pending{Pending: s.Store.PendingCount(ctx)})
}

// Send is one automated message to queue.
type Send struct {
	TaskID      *int64
	TaskKey     *string
	Channel     string
	ChannelName *string
	Text        string
	ThreadTS    *string
}

// FireAt is when a row queued now leaves on its own: nil under `hold` (approval-only — no countdown,
// the sweep skips it), else now + max(0, round(delay×60)) — a non-finite delay is 10 minutes, a legit
// 0 is kept.
func FireAt(v View, nowSecs int64) *int64 {
	if v.SendOnTimeout == "hold" {
		return nil
	}
	delay := 10.0
	if v.SendDelayMinutes != nil && !math.IsNaN(*v.SendDelayMinutes) && !math.IsInf(*v.SendDelayMinutes, 0) {
		delay = *v.SendDelayMinutes
	}
	at := nowSecs + int64(max(0, jsRound(delay*60)))
	return &at
}

func jsRound(f float64) float64 { return math.Floor(f + 0.5) }

// Enqueue is enqueueSlackSend: the message parks as a `pending` slack_sent row behind the review
// buffer — it never posts from here. fireAt is epoch SECONDS (nil = approval-only).
func (s *Service) Enqueue(ctx context.Context, in Send) (id int64, fireAt *int64, err error) {
	fireAt = FireAt(s.Client.View(), now())
	res, err := s.DB.ExecContext(ctx, `INSERT INTO slack_sent
         (task_id, task_key, channel, channel_name, text, thread_ts, status, fire_at)
       VALUES (?, ?, ?, ?, ?, ?, 'pending', ?)`, in.TaskID, in.TaskKey, in.Channel, in.ChannelName, in.Text, in.ThreadTS, fireAt)
	if err != nil {
		return 0, nil, err
	}
	id, _ = res.LastInsertId()
	s.emitQueueChanged(ctx)
	return id, fireAt, nil
}

// Enqueue is the package-level door to the process's queue (Use).
func Enqueue(ctx context.Context, in Send) (int64, *int64, error) {
	if s := Default(); s != nil {
		return s.Enqueue(ctx, in)
	}
	return 0, nil, errNotReady
}

func itoa(n int) string { return strconv.Itoa(n) }

type notReady struct{}

func (notReady) Error() string { return "slack: the send queue is not running" }

var errNotReady error = notReady{}

// RecordSent is recordSent: one already-sent message for the Send view (immediate posts, manual
// replies, review asks). Best-effort — logging never breaks the send.
func (s *Service) RecordSent(ctx context.Context, r Record) {
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO slack_sent
           (task_id, task_key, channel, channel_name, text, thread_ts, ts, permalink)
         VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, r.TaskID, r.TaskKey, r.Channel, r.ChannelName, r.Text, r.ThreadTS, r.TS, r.Permalink); err != nil {
		log.Printf("[slack] sent log: %v", err)
		return
	}
	s.emitQueueChanged(ctx)
}

// sendQueued is sendQueuedRow: claim the row (pending → sent) BEFORE posting, so an approve racing
// the sweep cannot double-send; badge it on the way OUT (never at queue time) — `{me}` the plain-text
// `@handle` this token posts as, asked of Slack only when the badge names it; a slack_reply task's
// message stays bare. Success rewrites the stored text to what Slack has; failure flips to `failed`.
func (s *Service) sendQueued(ctx context.Context, row *Sent) bool {
	res, err := s.DB.ExecContext(ctx, `UPDATE slack_sent SET status = 'sent' WHERE id = ? AND status = 'pending'`, row.ID)
	if err != nil {
		return false
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false // someone else already sent or cancelled it
	}
	text := row.Text
	if !s.IsReplyTask(ctx, row.TaskID) {
		badge := s.Client.View().AgentPostSuffix
		me := ""
		if strings.Contains(badge, "{me}") {
			if h := s.Client.SelfHandle(ctx); h != "" {
				me = "@" + h
			}
		}
		text = suffix.With(row.Text, badge, me)
	}
	r := s.Client.PostMessage(ctx, row.Channel, text, deref(row.ThreadTS), false)
	if r.OK {
		_, _ = s.DB.ExecContext(ctx, `UPDATE slack_sent SET ts = ?, permalink = ?, channel = ?, text = ? WHERE id = ?`,
			r.TS, r.Permalink, r.Channel, text, row.ID)
		s.FinishReplyTask(ctx, row.TaskID)
	} else {
		msg := r.Error
		if msg == "" {
			msg = "send failed"
		}
		_, _ = s.DB.ExecContext(ctx, `UPDATE slack_sent SET status = 'failed', error = ? WHERE id = ?`, msg, row.ID)
	}
	s.emitQueueChanged(ctx)
	return r.OK
}

// Approve is approveSlackSend: send a pending row now. False when it is not pending.
func (s *Service) Approve(ctx context.Context, id int64) bool {
	row := s.Store.GetSent(ctx, id)
	if row == nil || row.Status != "pending" {
		return false
	}
	return s.sendQueued(ctx, row)
}

// Cancel is cancelSlackSend: a pending row never sends (it is kept, `cancelled`).
func (s *Service) Cancel(ctx context.Context, id int64) bool {
	n, err := s.Store.exec(ctx, `UPDATE slack_sent SET status = 'cancelled' WHERE id = ? AND status = 'pending'`, id)
	if err != nil || n == 0 {
		return false
	}
	s.emitQueueChanged(ctx)
	return true
}

// Sweep is sweepSlackQueue (builtin:slack-queue-sweep): under `hold` nothing leaves without an
// approval — the early return also parks rows queued with a fire_at before the setting flipped.
// Otherwise every due row is sent (`post`) or cancelled (`reject`).
func (s *Service) Sweep(ctx context.Context, logf func(string)) error {
	if s.Client.View().SendOnTimeout == "hold" {
		logf("holding for approval")
		return nil
	}
	due, err := s.Store.sents(ctx, `WHERE status = 'pending' AND fire_at <= ? ORDER BY fire_at ASC, id ASC`, now())
	if err != nil {
		return err
	}
	if len(due) == 0 {
		logf("nothing due")
		return nil
	}
	if s.Client.View().SendOnTimeout == "reject" {
		n := 0
		for _, r := range due {
			if s.Cancel(ctx, r.ID) {
				n++
			}
		}
		logf("rejected " + itoa(n))
		return nil
	}
	sent, failed := 0, 0
	for _, r := range due {
		if s.sendQueued(ctx, r) {
			sent++
		} else {
			failed++
		}
	}
	logf("sent " + itoa(sent) + ", failed " + itoa(failed))
	return nil
}
