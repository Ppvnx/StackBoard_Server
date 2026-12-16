// Package autostart is Auto Start (lib/auto_start.ts, lib/auto_start_gate.ts): events that wake an
// agent and inject a prompt so the user does not have to. Wake is the shared path every rule takes
// (the PR poller's ci_failure / pr_review / branch_conflicts flows, the token-saving sweeps, scheduled
// messages, action items, flow triggers); IsAutoStartBusy is the one cross-rule mutual exclusion.
package autostart

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// Sessions is the slice of the PTY manager a wake drives (*pty.Manager).
type Sessions interface {
	LiveRunIDForTask(taskID int64) int64 // 0 = none
	Start(taskID int64, o pty.StartOpts) (int64, error)
	HasPendingInput(runID int64) bool
	Write(runID int64, data string, fromUser bool) bool
}

// Queue is the per-session message queue (*pty.Queue).
type Queue interface {
	ParkedOnBgTask(runID int64) bool
	Flush(taskID, runID int64)
}

// The PTY manager and its message queue are what the host wires in.
var (
	_ Sessions = (*pty.Manager)(nil)
	_ Queue    = (*pty.Queue)(nil)
)

// Deps is what Auto Start reaches. Tasks, Runs and Sessions are required; every func is
// optional (nil = that subsystem has nothing to say).
type Deps struct {
	Tasks    *tasks.Service
	Runs     *runs.Store
	Sessions Sessions
	Queue    Queue // nil: a queued wake waits for the next run.idle flush

	// Working is the concurrency heartbeat (workingRunIds().includes(runID)).
	Working func(runID int64) bool
	// CascadeManaged is lib/orchestrator isCascadeManagedCard.
	CascadeManaged func(t *tasks.Task) bool
	// Notify files a hub notification (lib/notifications createNotification).
	Notify func(ctx context.Context, n pty.Notification)
}

// Settle is how long a freshly spawned PTY's TUI gets before a wake pastes into it.
var Settle = 4 * time.Second

// AutoStart is the subsystem. One per process.
type AutoStart struct {
	d Deps

	mu     sync.Mutex
	claims map[int64]time.Time // taskID → when a wake last fired on it
}

// New returns the subsystem.
func New(d Deps) *AutoStart {
	return &AutoStart{d: d, claims: map[int64]time.Time{}}
}

// RenderTemplate substitutes each {key} with its value: a sequential replaceAll in the pairs' order
// (so a value holding {other} can be filled by a later key), unknown placeholders left verbatim so a
// typo shows up in the prompt. Pairs, not a map: Go maps are unordered.
func RenderTemplate(template string, values [][2]string) string {
	out := template
	for _, kv := range values {
		out = strings.ReplaceAll(out, "{"+kv[0]+"}", kv[1])
	}
	return out
}

// The wake rules (the injected_prompt source each records).
const (
	RuleCIFailure         = "ci_failure"
	RulePRReview          = "pr_review"
	RuleBranchConflicts   = "branch_conflicts"
	RuleBgTaskCheck       = "bg_task_check"
	RuleAutoCompact       = "auto_compact"
	RuleScheduled         = "scheduled"
	RuleSlackConversation = "slack_conversation"
	RuleActionItem        = "action_item"
	RuleTrigger           = "trigger"
)

// WakeOpts is one wake.
type WakeOpts struct {
	Rule   string
	TaskID int64
	// AutoRestartPty: with no live PTY, spawn one (resuming the task's conversation) instead of skipping.
	AutoRestartPty bool
	Prompt         string
	// Reason is the trigger phrase in the notification title (`Started <session>: <reason>`).
	Reason string
	// InjectOnly pastes the prompt into the composer unsent; otherwise it is queued and flushed when
	// the session is idle.
	InjectOnly bool
	// Notify fires an auto_start notification on success.
	Notify bool
}

// Wake is wake(): resolve (or spawn) the task's session, then paste the prompt unsent or queue it;
// on success claim the task, record the injected prompt and — when asked — notify. A skipped or
// failed attempt notifies nothing: that notification would be a lie.
func (a *AutoStart) Wake(ctx context.Context, o WakeOpts) bool {
	task, err := a.d.Tasks.Get(ctx, o.TaskID)
	if err != nil || task == nil {
		return false
	}
	// The dispatch cascade owns a Building project's child cards end to end (its reviewer handles CI
	// and conflicts); a PR-driven wake would resume the worker under the stage session it spawns next.
	switch o.Rule {
	case RuleCIFailure, RulePRReview, RuleBranchConflicts:
		if a.d.CascadeManaged != nil && a.d.CascadeManaged(task) {
			log.Printf("[auto-start] %s for task %d: cascade-managed card — standing down", o.Rule, o.TaskID)
			return false
		}
	}

	runID := a.d.Sessions.LiveRunIDForTask(o.TaskID)
	if runID == 0 {
		if !o.AutoRestartPty {
			log.Printf("[auto-start] %s for task %d: no live PTY and auto_restart_pty=false; skipping", o.Rule, o.TaskID)
			return false
		}
		opts := pty.StartOpts{}
		if task.ClaudeSessionID != nil && *task.ClaudeSessionID != "" {
			opts.ResumeTitle = *task.ClaudeSessionID
		} else {
			opts.AutoTitle = tasks.SessionTitleFor(task)
		}
		id, err := a.d.Sessions.Start(o.TaskID, opts)
		if err != nil {
			log.Printf("[auto-start] %s: failed to spawn PTY for task %d: %v", o.Rule, o.TaskID, err)
			return false
		}
		runID = id
		time.Sleep(Settle) // the TUI settles before the paste
	}
	if runID == 0 {
		return false
	}

	var ok bool
	if o.InjectOnly {
		// Never paste over a draft the user is typing: it would concatenate onto it. A sweep rule
		// retries next pass; an event rule just skips this fire.
		if a.d.Sessions.HasPendingInput(runID) {
			log.Printf("[auto-start] %s → task %d runId=%d (skipped: user has unsent composer text)", o.Rule, o.TaskID, runID)
			return false
		}
		ok = a.d.Sessions.Write(runID, o.Prompt, false)
		if ok {
			// Unsent in the composer: the idle sweeps must not reap this PTY or paste over it.
			_ = a.d.Runs.MarkInjectedPending(runID)
		}
	} else {
		// The user's own per-session queue: batches with what they queued, never interleaves into a
		// mid-turn agent. Parked on a background task counts as sendable — that nudge only fires then.
		if _, err := a.d.Tasks.Enqueue(ctx, o.TaskID, o.Prompt); err != nil {
			log.Printf("[auto-start] %s: enqueue for task %d: %v", o.Rule, o.TaskID, err)
		}
		if a.d.Queue != nil && (!a.working(runID) || a.d.Queue.ParkedOnBgTask(runID)) {
			a.d.Queue.Flush(o.TaskID, runID)
		}
		ok = true
	}
	if ok {
		a.markClaim(o.TaskID) // at most one auto-start per task until this turn has run and stopped
		_ = a.d.Tasks.RecordInjectedPrompt(ctx, o.TaskID, o.Rule, &o.Prompt)
		if o.Notify && a.d.Notify != nil {
			tid, rid := o.TaskID, runID
			a.d.Notify(ctx, pty.Notification{TaskID: &tid, RunID: &rid, Type: "auto_start",
				Title: fmt.Sprintf("Started %s: %s", a.d.Tasks.SessionDisplayName(task), o.Reason)})
		}
	}
	outcome := "write failed"
	switch {
	case ok && o.InjectOnly:
		outcome = "injected (not submitted)"
	case ok:
		outcome = "queued"
	}
	log.Printf("[auto-start] %s → task %d runId=%d (%s)", o.Rule, o.TaskID, runID, outcome)
	return ok
}

func (a *AutoStart) working(runID int64) bool { return a.d.Working != nil && a.d.Working(runID) }

// WakeScheduled is tasks.Hooks.WakeScheduled: the scheduled-message sweep's delivery.
func (a *AutoStart) WakeScheduled(ctx context.Context, taskID int64, prompt, reason string) (bool, error) {
	return a.Wake(ctx, WakeOpts{Rule: RuleScheduled, TaskID: taskID, AutoRestartPty: true, Prompt: prompt,
		Reason: reason, Notify: true}), nil
}
