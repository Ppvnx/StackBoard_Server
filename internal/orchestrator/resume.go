package orchestrator

import (
	"context"
	"errors"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// Stage sessions on the epic, stage-aware Resume (nudge first, hard recheck later), the 5-minute
// monitor and the parallel phase start.

const (
	monitorInterval   = 5 * time.Minute
	strandedRenotify  = 6 * time.Hour
	recheckAfterExtra = 60 * time.Second
)

// recordRecovery: what a recovery pass repaired lands on the LEDGER as `recovered`, never as a
// notification (pinging for work the system already did made a healthy build look needy).
func (o *Orchestrator) recordRecovery(projectID int64, source string, actions []string) {
	log.Printf("[orchestrator] %s: %s", source, strings.Join(actions, " · "))
	o.record(projectID, 0, "recovered", source+" — "+strings.Join(actions, " · "), nil)
}

// startDiscovery is startDiscoverySession: spawn (or, mid-interview only, resume) the interview. A
// refine (a PRD already on disk) is always FRESH; the kickoff is enqueued even on a resume (a resume
// that falls back to fresh would otherwise park empty forever).
func (o *Orchestrator) startDiscovery(projectID int64) (int64, error) {
	t, meta := o.project(projectID)
	if meta == nil {
		return 0, errors.New("not a project")
	}
	if err := o.d.Worktrees.ProvisionCapturing(bg, projectID); err != nil {
		return 0, err
	}
	a := o.agent("discovery")
	prd, _ := o.readPRD(projectID, false)
	refine := jsTrim(prd) != ""
	baseTitle := tasks.SessionTitleFor(t)
	resume := ""
	if !refine && t.ClaudeSessionID != nil && *t.ClaudeSessionID == baseTitle {
		resume = baseTitle
	}
	rc := o.projectRepoContext(projectID)
	prdPath := orDefaultPRD(o.ensurePRDPath(projectID))
	phase := ActivePhase(meta)
	missionPath := meta.MissionPath
	if missionPath == "" && meta.PRDPath != "" {
		missionPath = MissionRelPath(meta.PRDPath)
	}
	var pc *phaseCtx
	if !refine && phase != nil && meta.MissionPath != "" {
		pc = &phaseCtx{missionPath: meta.MissionPath, phase: *phase}
		for _, p := range meta.Phases {
			if p.Status == "done" {
				pc.delivered = append(pc.delivered, p)
			}
		}
	}
	var refinePhases []Phase
	if refine && len(meta.Phases) > 0 && missionPath != "" {
		refinePhases = meta.Phases
	}
	o.clearQueued(projectID)
	o.enqueueMessage(projectID, o.discoveryKickoff(t.Title, meta.Goal, rc, prdPath, refine, pc, refinePhases, missionPath))
	if t.ColumnID != "in_progress" {
		o.move(projectID, "in_progress")
	}
	opts := stageOpts(a, "discovery")
	if resume != "" {
		opts.ResumeTitle = resume
	} else {
		opts.AutoTitle = baseTitle
	}
	run, err := o.start(projectID, opts)
	if err != nil {
		return 0, err
	}
	o.deliverKickoff(projectID, run)
	return run, nil
}

// startDesigner is startDesignerSession: a FRESH `-design` session; a design already on disk makes it
// a refinement pass.
func (o *Orchestrator) startDesigner(projectID int64) (int64, error) {
	t, meta := o.project(projectID)
	if meta == nil {
		return 0, errors.New("not a project")
	}
	if err := o.d.Worktrees.ProvisionCapturing(bg, projectID); err != nil {
		return 0, err
	}
	a := o.agent("designer")
	prdPath := orDefaultPRD(o.ensurePRDPath(projectID))
	target := meta.DesignPath
	if target == "" {
		target = ProjectDesignPath(meta)
	}
	design, _ := o.readDesign(projectID)
	o.clearQueued(projectID)
	o.enqueueMessage(projectID, o.designKickoff(prdPath, target, o.projectRepoContext(projectID), jsTrim(design) != "",
		o.missionDocPaths(projectID), o.kickoffBaseBranch(projectID)))
	if t.ColumnID != "in_progress" {
		o.move(projectID, "in_progress")
	}
	opts := stageOpts(a, "designer")
	opts.AutoTitle = tasks.SessionTitleFor(t) + "-design"
	run, err := o.start(projectID, opts)
	if err != nil {
		return 0, err
	}
	o.deliverKickoff(projectID, run)
	return run, nil
}

// startPlanner is startPlannerSession — a REPLAN: the active phase's cards are cleared first (sessions
// stopped, tasks deleted; merged work and open PRs survive), the stage rolls back to planning unless a
// sibling phase is mid-build, then a FRESH `-plan` session.
func (o *Orchestrator) startPlanner(projectID int64) (int64, error) {
	t, meta := o.project(projectID)
	if meta == nil {
		return 0, errors.New("not a project")
	}
	phaseID := ""
	if p := ActivePhase(meta); p != nil {
		phaseID = p.ID
	}
	first := ""
	if len(meta.Phases) > 0 {
		first = meta.Phases[0].ID
	}
	stale := 0
	for _, c := range o.childCards(t.JiraKey) {
		if phaseID != "" && phaseOf(c, first) != phaseID {
			continue
		}
		if run := o.live(c.ID); run != 0 {
			o.stop(run, pty.StopOpts{Silent: true})
		}
		_, _ = o.d.Tasks.Delete(bg, c.ID)
		stale++
	}
	if stale > 0 {
		log.Printf("[orchestrator] replan: cleared %d stale child card(s) of %s", stale, t.JiraKey)
	}
	if IsBuildPhase(meta.Status) && !o.otherPhaseBuilding(projectID, phaseID) {
		o.updateProject(projectID, func(m *ProjectMeta) { m.Status = "planning" })
	}
	if err := o.d.Worktrees.ProvisionCapturing(bg, projectID); err != nil {
		return 0, err
	}
	a := o.agent("planner")
	prdPath := orDefaultPRD(o.ensurePRDPath(projectID))
	o.enqueueMessage(projectID, o.planKickoff(prdPath, o.projectRepoContext(projectID).names, meta.DesignPath, phaseID))
	if t.ColumnID != "in_progress" {
		o.move(projectID, "in_progress")
	}
	opts := stageOpts(a, "planner")
	opts.AutoTitle = tasks.SessionTitleFor(t) + "-plan"
	run, err := o.start(projectID, opts)
	if err != nil {
		return 0, err
	}
	o.deliverKickoff(projectID, run)
	return run, nil
}

// resumeProject surveys one project and relaunches whatever its stage says should run; nothing for a
// healthy, done or stopped project. With nudgeFirst a stalled-but-LIVE session is nudged in place.
// Discovery/planning/design stay conservative (an automatic planner relaunch is a destructive REPLAN).
func (o *Orchestrator) resumeProject(projectID int64, nudgeFirst bool) []string {
	actions := []string{}
	t, meta := o.project(projectID)
	if meta == nil || meta.Status == "done" || meta.Stopped {
		return actions
	}
	epicLive := o.live(projectID)
	nudgeEpic := func(label string) bool {
		if !nudgeFirst || epicLive == 0 || !o.stalledRun(epicLive) {
			return false
		}
		o.nudgeStalledRun(projectID, epicLive)
		actions = append(actions, "nudged the stalled "+label+" session to continue — the recheck relaunches it if it stays idle")
		return true
	}
	deadOrStalled := func() bool { return epicLive == 0 || o.stalledRun(epicLive) }
	stopEpic := func() {
		if epicLive != 0 {
			o.stop(epicLive, pty.StopOpts{Silent: true, KeepWorktreeProcesses: true})
		}
	}
	switch meta.Status {
	case "discovery":
		// The phase gate (previous phase delivered, next not started) is the user's button.
		if len(meta.Phases) > 0 && epicLive == 0 &&
			!slices.ContainsFunc(meta.Phases, func(p Phase) bool { return p.Status == "active" }) &&
			slices.ContainsFunc(meta.Phases, func(p Phase) bool { return p.Status == "queued" }) {
			return actions
		}
		if nudgeEpic("Discovery") {
			return actions
		}
		if deadOrStalled() && len(t.Workspaces) > 0 {
			stopEpic()
			if _, err := o.startDiscovery(projectID); err != nil {
				log.Printf("[orchestrator] discovery relaunch for %s: %v", t.JiraKey, err)
			}
			actions = append(actions, "relaunched the Discovery interview")
		}
		return actions
	case "planning":
		if meta.Review != nil && meta.Review.Status == "running" {
			if nudgeEpic("PRD review round " + itoa(meta.Review.Round)) {
				return actions
			}
			if deadOrStalled() {
				round, max := meta.Review.Round, meta.Review.MaxRounds
				relaunch := func() {
					if _, err := o.startReviewRound(projectID, round, max); err != nil {
						log.Printf("[orchestrator] review round relaunch for %s: %v", t.JiraKey, err)
					}
				}
				if epicLive != 0 {
					stopEpic()
					o.onceExited(epicLive, relaunch)
				} else {
					relaunch()
				}
				actions = append(actions, "relaunched PRD review round "+itoa(meta.Review.Round))
			}
			return actions
		}
		// A live Designer is the user's interactive stage — never the sweep's to kill.
		if epicLive != 0 {
			if r := o.runningRun(projectID); r != nil && r.RoleOr() == "designer" {
				nudgeEpic("UI Designer")
				return actions
			}
		}
		if nudgeEpic("Planner") {
			return actions
		}
		if len(o.childCards(t.JiraKey)) > 0 && deadOrStalled() {
			stopEpic()
			if _, err := o.startPlanner(projectID); err != nil {
				log.Printf("[orchestrator] planner relaunch for %s: %v", t.JiraKey, err)
			}
			actions = append(actions, "relaunched the Planner (replans from scratch)")
		}
		return actions
	}
	if meta.Audit != nil && meta.Audit.Status == "running" && deadOrStalled() {
		if !nudgeEpic("delivery-audit") {
			stopEpic()
			refunded := *meta.Audit
			refunded.Round, refunded.Status = max(0, refunded.Round-1), "idle"
			o.updateProject(projectID, func(m *ProjectMeta) { m.Audit = &refunded })
			actions = append(actions, "reset a wedged delivery audit — it relaunches once the old session exits")
		}
	}
	return append(actions, o.sweepBuildingProject(projectID, nudgeFirst)...)
}

// onceExited runs cb under the event lock once runID's PTY has exited.
func (o *Orchestrator) onceExited(runID int64, cb func()) {
	if o.d.Sessions == nil {
		cb()
		return
	}
	o.d.Sessions.OnceExited(runID, func() { o.runLocked(cb) }, 0)
}

// resumeWithRecheck is the Resume button's two passes: now with nudgeFirst, and one hard re-survey
// past the heartbeat shadow (heartbeat + 60 s) whose repairs land on the ledger. Deduped per project.
func (o *Orchestrator) resumeWithRecheck(projectID int64) []string {
	actions := o.resumeProject(projectID, true)
	if o.pendingRechecks[projectID] {
		return actions
	}
	o.pendingRechecks[projectID] = true
	time.AfterFunc(o.workingHeartbeat()+recheckAfterExtra, func() {
		o.runLocked(func() {
			delete(o.pendingRechecks, projectID)
			if late := o.resumeProject(projectID, false); len(late) > 0 {
				o.recordRecovery(projectID, "Resume recheck", late)
			}
		})
	})
	return actions
}

// strandedReasons: why a cascade-active project cannot move without the user — empty while anything is
// live or the cascade still has its own work.
func (o *Orchestrator) strandedReasons(projectID int64, key string) []string {
	if o.live(projectID) != 0 {
		return nil
	}
	var reasons []string
	for _, c := range o.childCards(key) {
		if terminalCol(c.ColumnID) {
			continue
		}
		if o.live(c.ID) != 0 {
			return nil
		}
		_, cm := Parse(c.Orchestrator)
		open := cm.Uncleared()
		switch {
		case len(open) > 0 && open[0].Type == "decision":
			reasons = append(reasons, c.JiraKey+" needs your decision: "+open[0].Label)
		case parkedCol(c.ColumnID):
			why := c.Title
			if cm.ParkReason != nil {
				why = *cm.ParkReason
			}
			reasons = append(reasons, c.JiraKey+" is parked on you: "+why)
		default:
			return nil
		}
	}
	return reasons
}

// monitorPass is one tick of installOrchestratorMonitor: keeper upkeep for EVERY project (outside the
// cascade gate — it covers pre- and post-build), then for cascade-active ones the blocker sweep (async)
// and the two-pass Resume. Real repairs land as `recovered`; a stranded project re-notifies at most
// every 6 h.
func (o *Orchestrator) monitorPass() {
	var active []*tasks.Task
	func() {
		defer o.lock()()
		all, err := o.d.Tasks.List(bg)
		if err != nil {
			return
		}
		for _, t := range all {
			m, _ := Parse(t.Orchestrator)
			if m == nil {
				continue
			}
			o.syncKeeper(t.ID)
			if m.CascadeActive() {
				active = append(active, t)
			}
		}
	}()
	for _, t := range active {
		id := t.ID
		o.async(func() { o.sweepCardBlockers(id) })
		func() {
			defer o.lock()()
			notable := []string{}
			for _, a := range o.resumeWithRecheck(id) {
				if !strings.Contains(a, "nudged") {
					notable = append(notable, a)
				}
			}
			if len(notable) > 0 {
				o.recordRecovery(id, "monitor", notable)
				delete(o.strandedNotifiedAt, id)
				return
			}
			stranded := o.strandedReasons(id, t.JiraKey)
			if len(stranded) == 0 {
				delete(o.strandedNotifiedAt, id)
				return
			}
			if last, ok := o.strandedNotifiedAt[id]; ok && o.now().Sub(last) < strandedRenotify {
				return
			}
			o.strandedNotifiedAt[id] = o.now()
			o.notify(id, "auto_start", clip(t.JiraKey+": stalled on you — "+strings.Join(stranded, " · "), 300))
		}()
	}
}

// startReadyPhase starts the next READY roadmap phase at finalize_plan — the only moment a parallel
// start is possible. A merely-STOPPING epic session (the planner the caller just stopped) is free.
func (o *Orchestrator) startReadyPhase(projectID int64) (string, error) {
	if live := o.live(projectID); live != 0 && !(o.d.Sessions != nil && o.d.Sessions.IsStopping(live)) {
		return "", nil
	}
	next := o.startNextPhase(projectID, "")
	if next == nil {
		return "", nil
	}
	if next.PRDPath != "" && o.hasDoc(projectID, next.PRDPath) {
		if !o.otherPhaseBuilding(projectID, next.ID) {
			o.updateProject(projectID, func(m *ProjectMeta) { m.Status = "planning" })
		}
		_, err := o.startPlanner(projectID)
		return next.ID, err
	}
	_, err := o.startDiscovery(projectID)
	return next.ID, err
}

// ── install ───────────────────────────────────────────────────────────────

// Install subscribes the dispatch listeners (pr.merged, task.column_changed — each handler only
// ENQUEUES onto the serial queue) and starts the 5-minute monitor. Register it with internal/boot;
// a second call is a no-op. The returned stop unsubscribes and stops the monitor.
func (o *Orchestrator) Install(ctx context.Context) (stop func()) {
	o.installMu.Lock()
	defer o.installMu.Unlock()
	if o.installed {
		return func() {}
	}
	o.installed = true
	offMerged := o.d.Bus.On(bus.PRMerged, func(p any) {
		if pl, ok := p.(bus.PRMergedPayload); ok {
			o.enqueue(func() { o.onCleared(pl.TaskID) })
		}
	})
	offCol := o.d.Bus.On(bus.TaskColumnChanged, func(p any) {
		if pl, ok := p.(bus.TaskColumnChangedPayload); ok {
			o.enqueue(func() { o.onColumnChanged(pl.TaskID, pl.Column, pl.From) })
		}
	})
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(monitorInterval)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				o.monitorPass()
			case <-done:
				return
			case <-ctx.Done():
				return
			}
		}
	}()
	return func() {
		offMerged()
		offCol()
		close(done)
	}
}

// AfterReattach is host.Deps.AfterReattach: once the boot re-attach has adopted the surviving
// sessions, sync every project's keeper (before it, a live keeper would read dead and get a twin).
func (o *Orchestrator) AfterReattach() {
	defer o.lock()()
	all, err := o.d.Tasks.List(bg)
	if err != nil {
		return
	}
	for _, t := range all {
		if m, _ := Parse(t.Orchestrator); m != nil {
			o.syncKeeper(t.ID)
		}
	}
}
