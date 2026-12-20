package pty

import (
	"database/sql"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
)

// The message queue (lib/message_queue.ts): the user's staged messages go one at a time — each its
// own turn — starting when the agent goes idle, after the queue.prompt_delay_sec grace (≥ 400 ms);
// a slash command goes straight in (the TUI queues one mid-turn itself). The head is popped BEFORE
// the write and put back on a failed one.

const flushSettle = 400 * time.Millisecond

// QueueStore is the task's staged messages (tasks' queue storage on task.queued_messages).
type QueueStore interface {
	QueuedMessages(taskID int64) []string
	RemoveQueuedMessage(taskID int64, index int)
	PrependQueuedMessages(taskID int64, msgs []string)
}

// Queue delivers staged messages into managed runs.
type Queue struct {
	m     *Manager
	store QueueStore
	// Working is agent-driver's working heartbeat (workingRunIds); nil reads every run as idle.
	Working func(runID int64) bool

	mu      sync.Mutex
	pending map[int64]*pendingFlush
	kickoff map[int64]string // run → the kickoff text it was sent
	once    sync.Once
}

type pendingFlush struct {
	timer  *time.Timer
	fireAt int64
}

// NewQueue returns the queue for m over store.
func NewQueue(m *Manager, store QueueStore, working func(runID int64) bool) *Queue {
	return &Queue{m: m, store: store, Working: working, pending: map[int64]*pendingFlush{}, kickoff: map[int64]string{}}
}

func (q *Queue) clearPending(taskID int64) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	p := q.pending[taskID]
	if p == nil {
		return false
	}
	p.timer.Stop()
	delete(q.pending, taskID)
	return true
}

func (q *Queue) emitFlushing(taskID int64, fireAt *int64) {
	q.m.d.Bus.Emit(bus.TaskQueueFlushing, bus.TaskQueueFlushingPayload{TaskID: taskID, FireAt: fireAt})
}

// PendingFlushAt is the epoch-ms the armed flush fires, or nil when none is counting down.
func (q *Queue) PendingFlushAt(taskID int64) *int64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	if p := q.pending[taskID]; p != nil {
		v := p.fireAt
		return &v
	}
	return nil
}

type runRow struct {
	pendingQuestion                         sql.NullString
	bgTaskAt, lastActivityAt                sql.NullInt64
	queuedCompactAt, compactedAt, clearedAt sql.NullInt64
	contextTokens                           sql.NullInt64
	ok                                      bool
}

func (q *Queue) run(runID int64) runRow {
	var r runRow
	err := q.m.d.DB.QueryRow(`SELECT pending_question, bg_task_at, last_activity_at, queued_compact_at, compacted_at,
       cleared_at, context_tokens FROM agent_run WHERE id = ?`, runID).Scan(&r.pendingQuestion, &r.bgTaskAt,
		&r.lastActivityAt, &r.queuedCompactAt, &r.compactedAt, &r.clearedAt, &r.contextTokens)
	r.ok = err == nil
	return r
}

// ParkedOnBgTask: the last turn ended holding a live background task — "working" by heartbeat, but
// parked at the prompt (the Stop stamped bg_task_at and last_activity_at together; 1 s slack).
func (q *Queue) ParkedOnBgTask(runID int64) bool {
	r := q.run(runID)
	return r.ok && r.bgTaskAt.Valid && r.lastActivityAt.Valid && r.lastActivityAt.Int64-r.bgTaskAt.Int64 <= 1
}

func (q *Queue) hasPendingQuestion(runID int64) bool {
	r := q.run(runID)
	return r.ok && r.pendingQuestion.Valid && r.pendingQuestion.String != ""
}

func (q *Queue) working(runID int64) bool { return q.Working != nil && q.Working(runID) }

func (q *Queue) headIsCommand(taskID int64) bool {
	msgs := q.store.QueuedMessages(taskID)
	return len(msgs) > 0 && strings.HasPrefix(msgs[0], "/")
}

func (q *Queue) locked(runID int64) bool { return q.m.GetBufferState(runID).InputLocked }

// canSendNow: live, not stopping, not fenced, not mid-turn (unless parked on a background task or
// the head is a slash command), no pending question, nothing typed-but-unsent.
func (q *Queue) canSendNow(taskID, runID int64) bool {
	return q.m.Alive(runID) && !q.m.IsStopping(runID) && !q.locked(runID) &&
		(!q.working(runID) || q.ParkedOnBgTask(runID) || q.headIsCommand(taskID)) &&
		!q.hasPendingQuestion(runID) && !q.m.HasPendingInput(runID)
}

// canSendKickoffNow is canSendNow minus the working heartbeat (a booting TUI keeps it warm).
func (q *Queue) canSendKickoffNow(runID int64) bool {
	return q.m.Alive(runID) && !q.locked(runID) && !q.hasPendingQuestion(runID) && !q.m.HasPendingInput(runID)
}

func (q *Queue) writeHead(taskID, runID int64) {
	if !q.m.Alive(runID) || q.m.IsStopping(runID) || q.locked(runID) || q.hasPendingQuestion(runID) || q.m.HasPendingInput(runID) {
		return
	}
	msgs := q.store.QueuedMessages(taskID)
	if len(msgs) == 0 {
		return
	}
	head := msgs[0]
	q.store.RemoveQueuedMessage(taskID, 0)
	if !q.m.WriteAndSubmit(runID, head) {
		q.store.PrependQueuedMessages(taskID, []string{head})
		return
	}
	if q.m.settings().IsAutoCompactPrompt(head) {
		_, _ = q.m.d.DB.Exec(`UPDATE agent_run SET queued_compact_at = NULL WHERE id = ?`, runID)
	}
	log.Printf("[message-queue] sent 1 of %d queued message(s) to task %d runId=%d", len(msgs), taskID, runID)
}

// deliverWhen polls (500 ms, ≤ 90 s) until gate holds, then sends the head — no grace countdown.
func (q *Queue) deliverWhen(taskID, runID int64, gate func() bool, before func()) {
	deadline := time.Now().Add(90 * time.Second)
	var tick func()
	tick = func() {
		if len(q.store.QueuedMessages(taskID)) == 0 || !q.m.Alive(runID) || time.Now().After(deadline) {
			return
		}
		if gate() {
			q.clearPending(taskID)
			q.emitFlushing(taskID, nil)
			if before != nil {
				before()
			}
			q.writeHead(taskID, runID)
			return
		}
		time.AfterFunc(500*time.Millisecond, tick)
	}
	time.AfterFunc(flushSettle, tick)
}

// Flush is "Send now": bypass the grace, but wait out a mid-turn agent rather than refuse.
func (q *Queue) Flush(taskID, runID int64) {
	q.clearPending(taskID)
	q.emitFlushing(taskID, nil)
	q.deliverWhen(taskID, runID, func() bool { return q.canSendNow(taskID, runID) }, nil)
}

// DeliverKickoffNow sends a just-enqueued kickoff once the session is past its rename fence. Unless
// markKickoff is false, the run's next UserPromptSubmit is marked as the
// programmatic kickoff so the hooks skip the → in_progress move.
func (q *Queue) DeliverKickoffNow(taskID, runID int64, markKickoff bool) {
	q.deliverWhen(taskID, runID, func() bool { return q.canSendKickoffNow(runID) }, func() {
		if msgs := q.store.QueuedMessages(taskID); markKickoff && len(msgs) > 0 {
			q.mu.Lock()
			q.kickoff[runID] = msgs[0]
			q.mu.Unlock()
		}
	})
}

// ConsumeKickoffPrompt: true when this run's UserPromptSubmit is the kickoff it was sent. The marker
// goes with the run's next prompt either way: a kickoff whose write failed, or a harness that sent no
// UserPromptSubmit for it, must not swallow the user's first real prompt as "programmatic".
func (q *Queue) ConsumeKickoffPrompt(runID int64, prompt string) bool {
	q.mu.Lock()
	kick, had := q.kickoff[runID]
	delete(q.kickoff, runID)
	q.mu.Unlock()
	// Whitespace aside (a TUI may reflow a paste), and a long enough prefix either way (one may cut it).
	got, want := strings.Join(strings.Fields(prompt), " "), strings.Join(strings.Fields(kick), " ")
	if !had || got == "" || want == "" {
		return false
	}
	return got == want || min(len(got), len(want)) >= 40 && (strings.HasPrefix(want, got) || strings.HasPrefix(got, want))
}

// pruneStaleQueuedCompact drops an auto /compact the sweep queued once it is no longer warranted
// (the task is back in a working column, the transcript already shrank, or context fell).
func (q *Queue) pruneStaleQueuedCompact(taskID, runID int64) {
	r := q.run(runID)
	if !r.ok || !r.queuedCompactAt.Valid {
		return
	}
	s := q.m.settings()
	var col string
	parked := q.m.d.DB.QueryRow(`SELECT column_id FROM task WHERE id = ?`, taskID).Scan(&col) == nil &&
		col != "in_progress" && col != "in_testing"
	warranted := parked && !r.compactedAt.Valid && !r.clearedAt.Valid && r.contextTokens.Valid &&
		float64(r.contextTokens.Int64) >= Num(s, "token_saving", "auto_compact", "context_threshold")
	if warranted {
		return
	}
	if i := slices.IndexFunc(q.store.QueuedMessages(taskID), s.IsAutoCompactPrompt); i >= 0 {
		q.store.RemoveQueuedMessage(taskID, i)
		log.Printf("[message-queue] dropped stale auto /compact for task %d runId=%d (no longer warranted)", taskID, runID)
	}
	_, _ = q.m.d.DB.Exec(`UPDATE agent_run SET queued_compact_at = NULL WHERE id = ?`, runID)
}

// Reconcile (re)arms the delayed flush when the session can take a message and the queue has one —
// restarting the countdown — and cancels it otherwise.
func (q *Queue) Reconcile(taskID int64) {
	runID := q.m.LiveRunIDForTask(taskID)
	if runID != 0 {
		q.pruneStaleQueuedCompact(taskID, runID)
	}
	if runID == 0 || !q.canSendNow(taskID, runID) || len(q.store.QueuedMessages(taskID)) == 0 {
		if q.clearPending(taskID) {
			q.emitFlushing(taskID, nil)
		}
		return
	}
	q.clearPending(taskID)
	delay := max(flushSettle, time.Duration(Num(q.m.settings(), "queue", "prompt_delay_sec")*float64(time.Second)))
	fireAt := time.Now().Add(delay).UnixMilli()
	p := &pendingFlush{fireAt: fireAt}
	p.timer = time.AfterFunc(delay, func() {
		q.mu.Lock()
		mine := q.pending[taskID] == p
		if mine {
			delete(q.pending, taskID)
		}
		q.mu.Unlock()
		if !mine {
			return
		}
		q.emitFlushing(taskID, nil)
		if q.canSendNow(taskID, runID) { // re-checked at fire time
			q.writeHead(taskID, runID)
		}
	})
	q.mu.Lock()
	q.pending[taskID] = p
	q.mu.Unlock()
	q.emitFlushing(taskID, &fireAt)
}

// RearmStranded is the sweep's level-triggered safety net: reconcile unless a countdown is running.
func (q *Queue) RearmStranded(taskID int64) {
	if q.PendingFlushAt(taskID) != nil {
		return
	}
	q.Reconcile(taskID)
}

// Install subscribes the queue to run.idle, run.composer_changed and the unlock of run.input_locked.
// Idempotent. The listeners hand off to a goroutine: the bus delivers synchronously.
func (q *Queue) Install() {
	q.once.Do(func() {
		b := q.m.d.Bus
		b.On(bus.RunIdle, func(p any) {
			if r, ok := p.(bus.RunRef); ok {
				go q.Reconcile(r.TaskID)
			}
		})
		b.On(bus.RunComposerChanged, func(p any) {
			if r, ok := p.(bus.RunComposerChangedPayload); ok {
				go q.Reconcile(r.TaskID)
			}
		})
		b.On(bus.RunInputLocked, func(p any) {
			if r, ok := p.(bus.RunInputLockedPayload); ok && !r.Locked {
				go q.Reconcile(r.TaskID)
			}
		})
	})
}

// RearmAll is the boot path's rearm of every task holding a staged message.
func (q *Queue) RearmAll() {
	rows, err := q.m.d.DB.Query(`SELECT id FROM task WHERE queued_messages IS NOT NULL AND queued_messages != ''`)
	if err != nil {
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		q.RearmStranded(id)
	}
}
