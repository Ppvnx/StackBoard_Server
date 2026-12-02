// Package autostart is Auto Start (lib/auto_start.ts, lib/auto_start_gate.ts): events that wake an
// agent and inject a prompt so the user does not have to. Wake is the shared path every rule takes
// (the PR poller's ci_failure / pr_review / branch_conflicts flows, the token-saving sweeps, scheduled
// messages, action items, flow triggers); RunManagerSession hands a notification to the Manager pool;
// Install subscribes the Manager kickoff ping; IsAutoStartBusy is the one cross-rule mutual exclusion.
package autostart

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/manager"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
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

// Deps is what Auto Start reaches. Tasks, Runs, Sessions and Pool are required; every func is
// optional (nil = that subsystem has nothing to say).
type Deps struct {
	Bus      *bus.Bus // nil = bus.Default
	Settings func() settings.Settings
	Tasks    *tasks.Service
	Runs     *runs.Store
	Sessions Sessions
	Queue    Queue // nil: a queued wake waits for the next run.idle flush
	Pool     *manager.Pool

	// Working is the concurrency heartbeat (workingRunIds().includes(runID)).
	Working func(runID int64) bool
	// CascadeManaged is lib/orchestrator isCascadeManagedCard.
	CascadeManaged func(t *tasks.Task) bool
	// Notify files a hub notification (lib/notifications createNotification).
	Notify func(ctx context.Context, n pty.Notification)
	// MarkRead / UnreadCount are lib/notifications markRead and unreadCount.
	MarkRead    func(notificationID int64)
	UnreadCount func() int64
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
	if d.Bus == nil {
		d.Bus = bus.Default
	}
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

// SessionOpts is runManagerSession's input: a pre-rendered prompt for one notification.
type SessionOpts struct {
	Prompt            string
	NotificationID    int64
	NotificationTitle string
	TaskID            *int64
}

// RunManagerSession is runManagerSession (the manager_notifications flow's session step): take the
// notification over — read, so it stops nagging, and resolved on every client — and dispatch it.
func (a *AutoStart) RunManagerSession(o SessionOpts) bool {
	if a.d.MarkRead != nil {
		a.d.MarkRead(o.NotificationID)
	}
	// Deferred past the in-flight notification.created fan-out (TS queueMicrotask), or a client
	// applies the authoritative count before its +1 and the badge reads one high.
	// ponytail: a goroutine, not a microtask — ordered after the caller's emit in practice (it first
	// runs a count query), not by construction.
	go func() {
		var unread int64
		if a.d.UnreadCount != nil {
			unread = a.d.UnreadCount()
		}
		a.d.Bus.Emit(bus.NotificationResolved, bus.NotificationResolvedPayload{IDs: []int64{o.NotificationID}, Unread: unread, Source: "manager"})
	}()
	a.d.Pool.Dispatch(manager.Pending{NotificationID: o.NotificationID, NotificationTitle: o.NotificationTitle,
		TaskID: o.TaskID, Prompt: o.Prompt})
	return true
}

// Install subscribes the Manager kickoff ping: when the pool feeds a notification to a Manager, an
// auto_start notification — gated on the manager_notifications flow's manager step `notification`
// toggle. Its signature is internal/boot's install func.
func (a *AutoStart) Install(context.Context) (stop func()) {
	return a.d.Bus.On(bus.ManagerAssigned, func(payload any) {
		p, ok := payload.(bus.ManagerAssignedPayload)
		if !ok {
			return
		}
		if a.notifyOnAssign() && a.d.Notify != nil {
			verb := "handling"
			if p.FreshSpawn {
				verb = "started"
			}
			a.d.Notify(context.Background(), pty.Notification{Type: "auto_start", Title: fmt.Sprintf("Manager %s: %s", verb, p.NotificationTitle)})
		}
		verb := "handling"
		if p.FreshSpawn {
			verb = "spawned for"
		}
		log.Printf("[auto-start] manager #%d → %s notification #%d", p.ManagerID, verb, p.NotificationID)
	})
}

func (a *AutoStart) notifyOnAssign() bool {
	if a.d.Settings == nil {
		return false
	}
	as, err := agents.ParseSettings(settings.Stringify(a.d.Settings().Doc(), ""))
	if err != nil {
		return false
	}
	for _, f := range agents.ResolveFlows(as) {
		if f.Builtin != "manager_notifications" {
			continue
		}
		for _, st := range f.Steps {
			if st.ID == "manager" {
				return st.Notification != nil && *st.Notification
			}
		}
		return false
	}
	return false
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
