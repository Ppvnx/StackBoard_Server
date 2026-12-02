package autostart

import (
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/runs"
)

// ClaimTTL bridges a wake to the session showing up as working (~1–3 s): long enough to cover that
// flip, well under the sweeps' cadence (minutes). A claim is not a throttle; a fire that never starts
// a turn just expires.
const ClaimTTL = 15 * time.Second

// markClaim stamps a task as just auto-started, pruning expired claims while here.
func (a *AutoStart) markClaim(taskID int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	for id, at := range a.claims {
		if now.Sub(at) >= ClaimTTL {
			delete(a.claims, id)
		}
	}
	a.claims[taskID] = now
}

func (a *AutoStart) claimed(taskID int64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	at, ok := a.claims[taskID]
	if !ok {
		return false
	}
	if time.Since(at) >= ClaimTTL {
		delete(a.claims, taskID)
		return false
	}
	return true
}

// IsAutoStartBusy is the one cross-rule mutual exclusion every reactive rule (the poller's CI / PR
// review / merge-blocked, the token-saving sweeps) checks before it fires. A task is busy when a
// Manager is handling its notification (its own PTY may be idle while the Manager decides), another
// wake just claimed it, its live session is mid-turn, or the session holds an unsent inject_only
// draft a second inject would clobber. No live PTY: only the Manager dimension applies.
func (a *AutoStart) IsAutoStartBusy(taskID int64) bool {
	if a.d.Pool != nil && a.d.Pool.IsHandlingTask(taskID) {
		return true
	}
	if a.claimed(taskID) {
		return true
	}
	runID := a.d.Sessions.LiveRunIDForTask(taskID)
	if runID == 0 {
		return false
	}
	// Parked on a live background task is NOT mid-turn: that Stop holds the run "working" on purpose
	// and a Workflow's agents keep refreshing it, so without this the bg-task nudge (and every rule)
	// read a session waiting at its prompt as busy for the workflow's whole life. Wake already sends
	// in this state.
	if a.working(runID) && (a.d.Queue == nil || !a.d.Queue.ParkedOnBgTask(runID)) {
		return true
	}
	run, err := a.d.Runs.Get(runID)
	return err == nil && run != nil && runs.HasPendingInjectedInput(*run)
}
