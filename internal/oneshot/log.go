package oneshot

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
)

// The one-shot run log (lib/oneshot_log.ts): one oneshot_run row per call a one-shot agent makes,
// whichever runner made it. A cache hit is logged too: the agent still answered. Bounded by a row cap,
// pruned lazily on insert and on read; a quiet board has nothing to prune and a busy one is what the cap
// is for.

const (
	maxRunRows = 2000
	// maxText: a free-text answer (RunText) is clipped before it is stored — the row is a record of the
	// call, not a transcript.
	maxText = 2000
	// FailThreshold is ONESHOT_FAIL_THRESHOLD (lib/oneshot_health.mjs): consecutive failed calls before
	// the fleet is called down out loud. Two is a flake (each backend already retried internally); three
	// in a row, usually across different agents, is the gateway and not the prompt.
	FailThreshold = 3
)

// Usage is what a call billed, as the backend reported it. Nil when the backend did not say.
type Usage struct {
	Input      int64 `json:"input"`
	CacheWrite int64 `json:"cache_write"`
	CacheRead  int64 `json:"cache_read"`
	Output     int64 `json:"output"`
}

// entry is recordOneshotRun's argument. Exactly one of Outputs (declared outputs), Text (a free-text
// answer) or Reason (a failure) describes the outcome.
type entry struct {
	AgentID         string
	FlowID          string // "" = none
	TaskID          int64  // 0 = none
	StartedAt       int64  // unix SECONDS, like the table
	DurationMs      int64
	Cached          bool
	Launcher, Model string // "" = null
	Usage           *Usage
	OK              bool
	Outputs         map[string]string
	Text            *string
	Reason          string
	System, User    string // the prompts — for the trace only, never stored
	Raw             string // the model's raw answer — for the trace only
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullID(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

func prune(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `DELETE FROM oneshot_run WHERE id <= (SELECT MAX(id) FROM oneshot_run) - ?`, maxRunRows)
	return err
}

// record writes the row, prunes, and emits oneshot_run.created. A log, never the verdict: a write
// failure is swallowed and the caller carries on without the row.
func (r *Runner) record(e entry) {
	if !e.Cached && r.Trace != nil {
		r.Trace(traceOf(e))
	}
	if r.DB == nil {
		return
	}
	ctx := context.Background()
	var outputs any
	switch {
	case !e.OK:
	case e.Text != nil:
		b, _ := marshal(map[string]string{"text": head16(*e.Text, maxText)})
		outputs = string(b)
	default:
		if e.Outputs == nil {
			e.Outputs = map[string]string{}
		}
		b, _ := marshal(e.Outputs)
		outputs = string(b)
	}
	var reason any
	if !e.OK {
		reason = e.Reason
	}
	var in, cw, cr, out any
	if u := e.Usage; u != nil {
		in, cw, cr, out = u.Input, u.CacheWrite, u.CacheRead, u.Output
	}
	res, err := r.DB.ExecContext(ctx, `INSERT INTO oneshot_run
	   (agent_id, flow_id, task_id, started_at, duration_ms, ok, cached, reason, outputs, launcher, model,
	    input_tokens, cache_write_tokens, cache_read_tokens, output_tokens)
	 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.AgentID, nullStr(e.FlowID), nullID(e.TaskID), e.StartedAt, e.DurationMs, b01(e.OK), b01(e.Cached),
		reason, outputs, nullStr(e.Launcher), nullStr(e.Model), in, cw, cr, out)
	if err != nil {
		log.Printf("[oneshot] log %s: %v", e.AgentID, err)
		return
	}
	_ = prune(ctx, r.DB)
	id, _ := res.LastInsertId()
	if r.Bus != nil {
		var taskID *int64
		if e.TaskID != 0 {
			t := e.TaskID
			taskID = &t
		}
		r.Bus.Emit(bus.OneshotRunCreated, bus.OneshotRunCreatedPayload{ID: id, AgentID: e.AgentID, TaskID: taskID})
	}
}

func b01(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Run is one oneshot_run row as GET /api/v2/oneshot-runs serves it (seconds → ms, 0/1 → bool, outputs
// parsed). The token columns are not on the wire.
type Run struct {
	ID         int64           `json:"id"`
	AgentID    string          `json:"agent_id"`
	FlowID     *string         `json:"flow_id"`
	TaskID     *int64          `json:"task_id"`
	StartedAt  int64           `json:"started_at"`
	DurationMs int64           `json:"duration_ms"`
	OK         bool            `json:"ok"`
	Cached     bool            `json:"cached"`
	Reason     *string         `json:"reason"`
	Outputs    json.RawMessage `json:"outputs"`
	Launcher   *string         `json:"launcher"`
	Model      *string         `json:"model"`
}

// ListOpts filters List. Zero values mean "no filter"; Limit is clamped to 1..500, default 200.
type ListOpts struct {
	AgentID *string
	TaskID  *int64
	Limit   int
}

// List is listOneshotRuns: newest first, pruning on read so the list is bounded even when no call has
// fired lately.
func List(ctx context.Context, db *sql.DB, o ListOpts) ([]Run, error) {
	if err := prune(ctx, db); err != nil {
		return nil, err
	}
	q := `SELECT id, agent_id, flow_id, task_id, started_at, duration_ms, ok, cached, reason, outputs, launcher, model
	      FROM oneshot_run WHERE 1=1`
	var args []any
	if o.AgentID != nil {
		q += ` AND agent_id = ?`
		args = append(args, *o.AgentID)
	}
	if o.TaskID != nil {
		q += ` AND task_id = ?`
		args = append(args, *o.TaskID)
	}
	limit := o.Limit
	if limit == 0 {
		limit = 200
	}
	limit = max(1, min(500, limit))
	rows, err := db.QueryContext(ctx, q+` ORDER BY id DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Run{}
	for rows.Next() {
		var r Run
		var ok, cached int
		var outputs sql.NullString
		if err := rows.Scan(&r.ID, &r.AgentID, &r.FlowID, &r.TaskID, &r.StartedAt, &r.DurationMs, &ok, &cached,
			&r.Reason, &outputs, &r.Launcher, &r.Model); err != nil {
			return nil, err
		}
		r.StartedAt *= 1000
		r.OK, r.Cached = ok == 1, cached == 1
		r.Outputs = json.RawMessage("null")
		if outputs.Valid {
			r.Outputs = json.RawMessage(outputs.String)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Streak is the failing tail of the log.
type Streak struct {
	Failures int64
	Since    *int64  // unix seconds of the first failure in the tail
	Reason   *string // what the newest call said
	AgentID  *string
}

// FailureStreak is oneshotFailureStreak: how many calls in a row have failed, since when, and what the
// newest one said; Failures == 0 when the last call answered.
//
// Every one-shot consumer fails SAFE and retries on its next pass, which is exactly why a TOTAL outage
// is invisible — they all dial one gateway. This is the shared evidence that it is down (the `oneshot`
// status probe and the oneshot_failing notification read it), so there is one definition of "the agents
// are not answering". A cache hit counts as an answer; a success pruned off the end of the table reads
// as "every row failed", which at 2000 rows it has.
func FailureStreak(ctx context.Context, db *sql.DB) (Streak, error) {
	var lastOK sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT MAX(id) FROM oneshot_run WHERE ok = 1`).Scan(&lastOK); err != nil {
		return Streak{}, err
	}
	var s Streak
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*), MIN(started_at) FROM oneshot_run WHERE id > ?`,
		lastOK.Int64).Scan(&s.Failures, &s.Since); err != nil {
		return Streak{}, err
	}
	if s.Failures == 0 {
		return Streak{}, nil
	}
	var agent string
	if err := db.QueryRowContext(ctx, `SELECT reason, agent_id FROM oneshot_run ORDER BY id DESC LIMIT 1`).
		Scan(&s.Reason, &agent); err != nil {
		return Streak{}, err
	}
	s.AgentID = &agent
	return s, nil
}

// TraceEntry is one non-cached call, for the Langfuse sender (lib/oneshot_log.ts traceOneshot): one
// generation per call, named for the agent, grouped per task.
type TraceEntry struct {
	AgentID, FlowID string
	TaskID          int64
	StartedAt       int64 // unix seconds
	DurationMs      int64
	Launcher, Model string
	Usage           *Usage
	OK              bool
	Reason          string
	System, User    string
	Output          string // the text, else the model's raw answer ("" when it never answered)
}

func traceOf(e entry) TraceEntry {
	t := TraceEntry{AgentID: e.AgentID, FlowID: e.FlowID, TaskID: e.TaskID, StartedAt: e.StartedAt,
		DurationMs: e.DurationMs, Launcher: e.Launcher, Model: e.Model, Usage: e.Usage, OK: e.OK, Reason: e.Reason,
		System: e.System, User: e.User, Output: e.Raw}
	if e.Text != nil {
		t.Output = *e.Text
	}
	return t
}

// HealthOnce is the `once` key of the standing oneshot_failing notification: one UNREAD row for as long
// as the gateway stays down (a prefix — the moving count in the title is why).
const HealthOnce = "Agent LLM calls failing"

// WatchHealth is lib/notifications.ts's oneshot_run.created subscriber: past FailThreshold failures in
// a row, raise (createNotification{type: oneshot_failing, once: HealthOnce, title}); on a call that got
// through (no failures), clear (clearOnce("oneshot_failing", HealthOnce)) — mandatory, or the row that
// outlived one outage swallows the next.
func WatchHealth(b *bus.Bus, db *sql.DB, raise func(title string), clear func()) (off func()) {
	return b.On(bus.OneshotRunCreated, func(any) {
		go func() { // the bus delivers inline; a listener never blocks on the DB
			st, err := FailureStreak(context.Background(), db)
			if err != nil {
				return
			}
			if st.Failures < FailThreshold {
				if st.Failures == 0 {
					clear()
				}
				return
			}
			reason := "no reason recorded"
			if st.Reason != nil {
				reason = *st.Reason
			}
			raise(fmt.Sprintf("%s — %d in a row (%s: %s)", HealthOnce, st.Failures, *st.AgentID, head16(reason, 120)))
		}()
	})
}
