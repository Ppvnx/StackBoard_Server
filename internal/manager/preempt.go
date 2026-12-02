package manager

import (
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// Preemption (lib/manager_preempt.ts). When the user acts on a task before the Manager handling it
// has acted, the user wins: the Manager is killed mid-triage, the decisions and verdict it logged are
// voided, and any of its requests still in flight are refused. SIGTERM does not cancel a CLI request
// that already left the PTY, so the killed id is recorded and every route that applies a
// Manager-issued mutation checks IsVoidedRequest first. Ids are monotonic and never reused, so a void
// is permanent; the cap is a backstop (the window is one in-flight round trip).

func (p *Pool) voidLocked(id int64) {
	if slices.Contains(p.voided, id) {
		return
	}
	p.voided = append(p.voided, id)
	if len(p.voided) > voidCap {
		p.voided = p.voided[len(p.voided)-voidCap:]
	}
}

// IsVoidedRequest: r carries the x-stackboard-manager id of a Manager the user already preempted.
func (p *Pool) IsVoidedRequest(r *http.Request) bool {
	h := r.Header.Get("x-stackboard-manager")
	if !digits.MatchString(h) {
		return false
	}
	id, err := strconv.ParseInt(h, 10, 64)
	if err != nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Contains(p.voided, id)
}

func (p *Pool) killAndVoid(taskID int64, all bool) []killed {
	var k []killed
	p.locked(func(fx *effects) {
		k = p.killTaskLocked(taskID, all, fx)
		for _, x := range k {
			p.voidLocked(x.id)
		}
	})
	return k
}

func ids(k []killed) string {
	s := make([]string, len(k))
	for i, x := range k {
		s[i] = strconv.FormatInt(x.id, 10)
	}
	return strings.Join(s, ", ")
}

// PreemptForUserAction is preemptManagersForUserAction: the user replied, answered or dragged the
// card. Kill every busy, unacted Manager on the task, void its in-flight requests, and drop ONLY
// those Managers' own decisions (an earlier, finished Manager's stay) plus the Manager verdict.
func (p *Pool) PreemptForUserAction(taskID int64) {
	k := p.killAndVoid(taskID, false)
	if len(k) == 0 {
		return
	}
	var sessions []string
	for _, x := range k {
		if x.sessionID != nil && *x.sessionID != "" {
			sessions = append(sessions, *x.sessionID)
		}
	}
	voidDecisionsForSessions(p.d.DB, p.d.Bus, sessions)
	if p.d.ClearManagerVerdict != nil {
		p.d.ClearManagerVerdict(taskID)
	}
	log.Printf("[manager] user acted on task %d first — killed manager(s) %s, voided their decisions + in-flight requests", taskID, ids(k))
}

// KillForClearedTask is killManagersForClearedTask: the task's conversation was /clear'ed, so every
// Manager still on it is moot, acted or not. The caller clears the whole decision log.
func (p *Pool) KillForClearedTask(taskID int64) {
	k := p.killAndVoid(taskID, true)
	if len(k) == 0 {
		return
	}
	log.Printf("[manager] task %d cleared — killed live manager(s) %s, voided their in-flight requests", taskID, ids(k))
}
