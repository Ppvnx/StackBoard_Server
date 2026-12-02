// Package transitions is the board's built-in, non-configurable transition (lib/built_in_transitions.ts):
// on pr.merged, a task whose every owned PR reached a terminal state (MERGED or CLOSED) with at least
// one merged moves to pending_done. It is listed on the States tab as `prs_resolved`
// (internal/tasks/insight.go) and installed FIRST at boot, as the TypeScript restore does.
package transitions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// Transitions holds what the pr.merged rule reads and writes.
type Transitions struct {
	DB    *sql.DB
	Bus   *bus.Bus
	Tasks *tasks.Service
}

// Install subscribes the rule to the bus; boot.Add it ("built-in-transitions", before every other
// subscriber). Returns the unsubscribe.
func (t *Transitions) Install(context.Context) (stop func()) {
	return t.Bus.On(bus.PRMerged, func(p any) {
		if ev, ok := p.(bus.PRMergedPayload); ok {
			t.OnPRMerged(context.Background(), ev.TaskID, ev.URL)
		}
	})
}

// held are the columns the rule never moves a task out of: a task the user already finished (or
// threw away), one already pending, and one nobody has started.
var held = map[string]bool{"done": true, "obsolete": true, "pending_done": true, "backlog": true}

// OnPRMerged is the pr.merged handler. The poller fires it once per PR, so on a multi-PR task the
// last merge to land is the one that moves it.
func (t *Transitions) OnPRMerged(ctx context.Context, taskID int64, url string) {
	task, err := t.Tasks.Get(ctx, taskID)
	if err != nil || task == nil || held[task.ColumnID] {
		return
	}
	ready, merged, closed, err := t.prsReadyForDone(ctx, taskID)
	if err != nil {
		log.Printf("[transitions] task %d: %v", taskID, err)
		return
	}
	if !ready {
		log.Printf("[transitions] task %d pr merged (%s) — waiting on other PRs", taskID, url)
		return
	}
	moved, err := t.Tasks.Move(ctx, taskID, "pending_done")
	if err != nil || !moved {
		return
	}
	// The task page's "Auto:" badge, like every other deterministic auto-transition: without it the
	// lane flips silently.
	reason := "all PRs merged"
	if closed > 0 {
		reason = fmt.Sprintf("all PRs resolved (%d merged, %d closed)", merged, closed)
	}
	if err := t.Tasks.RecordVerdict(ctx, taskID, "pending_done", reason, "auto"); err != nil {
		log.Printf("[transitions] task %d verdict: %v", taskID, err)
	}
	log.Printf("[transitions] task %d → pending_done (%s, latest merge: %s)", taskID, reason, url)
}

// prsReadyForDone reads the poller's latest snapshot of every PR the task owns: ready iff each is
// MERGED or CLOSED and at least one merged. A PR closed unmerged never re-fires pr.merged, so it must
// not hold the lane; a PR never snapshotted or still open is an unknown outcome, so it does.
func (t *Transitions) prsReadyForDone(ctx context.Context, taskID int64) (ready bool, merged, closed int, err error) {
	prs, err := t.Tasks.TaskPRs(ctx, taskID)
	if err != nil || len(prs) == 0 {
		return false, 0, 0, err
	}
	for _, pr := range prs {
		var state, mergedAt sql.NullString
		err := t.DB.QueryRowContext(ctx, `SELECT state, merged_at FROM pr_snapshot WHERE url = ?`, pr.URL).Scan(&state, &mergedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return false, merged, closed, nil // never snapshotted
		}
		if err != nil {
			return false, merged, closed, err
		}
		switch {
		case state.String == "MERGED" || mergedAt.String != "":
			merged++
		case state.String == "CLOSED":
			closed++
		default:
			return false, merged, closed, nil // still open
		}
	}
	return merged > 0, merged, closed, nil
}
