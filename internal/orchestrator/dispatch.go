package orchestrator

import (
	"encoding/json"
	"fmt"
	"log"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// The zero-human cascade: dispatch → work → review → merge → verify → audit.

const (
	maxParallelWorkers = 3 // PROJECT-wide; ponytail: promote to a setting when one fleet needs tuning
	reviewCol          = "in_review"
	pendingCol         = "pending_done"
	// approvedPollerGrace: an approved card legitimately sits in review until the once-a-minute poller
	// observes the merge; Done stays behind that CONFIRMATION.
	approvedPollerGrace = 180
	// stageBootGrace: a run younger than this has not fired its first hook, so its heartbeat is absent.
	stageBootGrace = 60 * time.Second
	// restartHeartbeatGrace: the working heartbeat is in-memory, so a restart zeroes it for every
	// re-attached session at once; no run is judged stalled this soon after boot.
	restartHeartbeatGrace = 2 * time.Minute
	nudgeCleanupDelay     = 95 * time.Second
)

// NudgePrompt is the exact "continue" text a stalled session is nudged with.
const NudgePrompt = "This session looks stalled — your last turn may have aborted mid-way (e.g. an expired login, now fixed). Continue your task from where it left off. If you had already finished the work, finish properly now by calling your reporting/finishing tool."

// parked columns: a card a stage agent handed to the human. Never re-dispatched (it would redo the work
// and re-park in a loop), but not terminal — it still blocks dependents and the audit.
func parkedCol(c string) bool { return c == "awaiting_user_action" || c == "awaiting_feedback" }

// ── the serial dispatch queue ─────────────────────────────────────────────

// queue runs jobs ONE at a time, each under the event lock, in order: a merge burst cannot recurse
// into one provisioning storm (moveTask emits synchronously), and every handler only ENQUEUES.
type queue struct {
	mu      sync.Mutex
	jobs    []func()
	wake    chan struct{}
	once    sync.Once
	pending sync.WaitGroup
}

func (o *Orchestrator) enqueue(job func()) {
	o.q.once.Do(func() {
		o.q.wake = make(chan struct{}, 1)
		go o.drain()
	})
	o.q.mu.Lock()
	o.q.jobs = append(o.q.jobs, job)
	o.q.pending.Add(1)
	o.q.mu.Unlock()
	select {
	case o.q.wake <- struct{}{}:
	default:
	}
}

func (o *Orchestrator) drain() {
	for range o.q.wake {
		for {
			o.q.mu.Lock()
			if len(o.q.jobs) == 0 {
				o.q.mu.Unlock()
				break
			}
			job := o.q.jobs[0]
			o.q.jobs = o.q.jobs[1:]
			o.q.mu.Unlock()
			o.runLocked(job)
			o.q.pending.Done()
		}
	}
}

// runLocked runs fn under the event lock; a panic is logged, never fatal (a queued job failing must
// not take the cascade down).
func (o *Orchestrator) runLocked(fn func()) {
	defer o.lock()()
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[orch-dispatch] queued job failed: %v\n%s", r, debug.Stack())
		}
	}()
	fn()
}

// async runs fn on its own goroutine, its continuation under the event lock (TS: a promise's then).
func (o *Orchestrator) async(fn func()) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[orchestrator] async job failed: %v", r)
			}
		}()
		fn()
	}()
}

// ── project of a card ─────────────────────────────────────────────────────

type projRef struct {
	id       int64
	key      string
	building bool // the cascade owns the card right now (cascade active)
}

// projectOf is projectEpicOf: a card's parent project, nil when the task is no orchestrator child.
func (o *Orchestrator) projectOf(taskID int64) *projRef {
	card := o.task(taskID)
	if card == nil || card.JiraParentKey == nil || *card.JiraParentKey == "" {
		return nil
	}
	if _, c := Parse(card.Orchestrator); c == nil {
		return nil
	}
	epic := o.epicByKey(*card.JiraParentKey)
	if epic == nil {
		return nil
	}
	m, _ := Parse(epic.Orchestrator)
	if m == nil {
		return nil
	}
	return &projRef{epic.ID, epic.JiraKey, m.CascadeActive()}
}

func phaseOf(c *tasks.Task, first string) string {
	if _, cm := Parse(c.Orchestrator); cm != nil && cm.Phase != "" {
		return cm.Phase
	}
	return first
}

// ── dispatch ──────────────────────────────────────────────────────────────

// DispatchProject fans out ready workers (and kicks the audit once a phase's/the project's cards are
// all terminal). Idempotent; safe on every merge and column change.
func (o *Orchestrator) DispatchProject(epicID int64) {
	defer o.lock()()
	o.dispatchProject(epicID)
}

func (o *Orchestrator) dispatchProject(epicID int64) {
	epic, meta := o.project(epicID)
	if meta == nil || !meta.CascadeActive() {
		return
	}
	kids := o.childCards(epic.JiraKey)
	if len(kids) == 0 {
		return
	}
	allTerminal := func(cs []*tasks.Task) bool {
		for _, c := range cs {
			if !terminalCol(c.ColumnID) {
				return false
			}
		}
		return true
	}
	auditFree := func() bool { return (meta.Audit == nil || meta.Audit.Status != "running") && o.live(epicID) == 0 }
	if len(meta.Phases) > 0 {
		first := meta.Phases[0].ID
		for _, p := range meta.Phases {
			if p.Status != "active" {
				continue
			}
			var cards []*tasks.Task
			for _, c := range kids {
				if phaseOf(c, first) == p.ID {
					cards = append(cards, c)
				}
			}
			if len(cards) > 0 && allTerminal(cards) {
				if auditFree() {
					o.launchAuditor(epicID, p.ID)
				}
				return
			}
		}
		if allTerminal(kids) {
			return
		}
	} else if allTerminal(kids) {
		if auditFree() {
			o.launchAuditor(epicID, "")
		}
		return
	}
	depMap := o.dependencyMap()
	state := make([]CardState, 0, len(kids))
	for _, c := range kids {
		_, cm := Parse(c.Orchestrator)
		state = append(state, CardState{ID: c.ID, Terminal: terminalCol(c.ColumnID),
			Live:    o.live(c.ID) != 0 || o.pendingLaunch[c.ID],
			Waiting: c.ColumnID == reviewCol || c.ColumnID == pendingCol || parkedCol(c.ColumnID),
			Blocked: len(cm.Uncleared()) > 0, Phase: cm.Phase, Deps: depMap[c.ID]})
	}
	for _, id := range SelectReadyCards(state, maxParallelWorkers) {
		if cm := o.childMeta(id); cm != nil && cm.CardType == "human" {
			if card := o.task(id); card != nil && card.ColumnID != "awaiting_user_action" {
				o.move(id, "awaiting_user_action")
				o.record(epicID, id, "your_turn", cm.FeatureID+" is ready and waiting on YOU: "+card.Title+". Complete it, then drag the card to Done.", nil)
				o.notify(id, "auto_start", card.JiraKey+" ("+cm.FeatureID+") — your turn: "+card.Title)
			}
			continue
		}
		id := id
		o.pendingLaunch[id] = true
		o.enqueue(func() {
			defer delete(o.pendingLaunch, id)
			o.launchWorker(epicID, id, "", false, nil)
		})
	}
}

// parkCard parks a card on the human (a cap tripped): escalated + parkReason on the card, the card in
// awaiting_user_action, a `parked` ledger row and a notification.
func (o *Orchestrator) parkCard(cardID int64, title string) {
	o.updateChild(cardID, func(c *ChildMeta) { c.Escalated, c.ParkReason = true, &title })
	o.move(cardID, "awaiting_user_action")
	if p := o.projectOf(cardID); p != nil {
		o.record(p.id, cardID, "parked", title, nil)
	}
	o.notify(cardID, "auto_start", title)
}

// ── launches ──────────────────────────────────────────────────────────────

// launchWorker launches (or bounces back) a worker on one card. A gate bounce spawns FRESH with a reset
// respawn budget; any other relaunch over a prior session is a crash-recovery respawn that RESUMES the
// worker's own conversation and spends the budget (parking when spent). Provisioning failure PARKS with
// git's own diagnosis. extraMcp rides on top of the worker agent's set (the verify bounce's).
func (o *Orchestrator) launchWorker(epicID, cardID int64, note string, bounce bool, extraMcp []string) {
	card := o.task(cardID)
	cm := o.childMeta(cardID)
	if card == nil || cm == nil || cm.CardType == "human" {
		return
	}
	isRespawn := !bounce && card.ClaudeSessionID != nil && *card.ClaudeSessionID != ""
	if isRespawn {
		respawns := cm.Respawns + 1
		if respawns > RespawnMaxAttempts {
			o.parkCard(cardID, fmt.Sprintf("%s (%s) session died/stalled %d× without progress — needs you", card.JiraKey, cm.FeatureID, RespawnMaxAttempts))
			return
		}
		o.updateChild(cardID, func(c *ChildMeta) { c.Respawns = respawns })
	} else if bounce {
		o.updateChild(cardID, func(c *ChildMeta) { c.Respawns = 0 })
	}
	s := o.phaseSurfaces(epicID, cm.Phase)
	names := o.projectRepoContext(epicID).names
	if err := o.d.Worktrees.ProvisionCapturing(bg, cardID); err != nil {
		log.Printf("[orch-dispatch] provision failed for card %d: %v", cardID, err)
		o.parkCard(cardID, fmt.Sprintf("%s (%s) worktree provisioning failed — %s", card.JiraKey, cm.FeatureID, GitFailureReason(err)))
		return
	}
	var answers []string
	for _, b := range cm.Blockers {
		if b.Type == "decision" && b.ClearedAt != nil && (b.Answer != "" || b.Question != "") {
			q, a := b.Question, b.Answer
			if q == "" {
				q = b.Label
			}
			if a == "" {
				a = "(resolved — see label)"
			}
			answers = append(answers, "- Q: "+q+"\n  A: "+a)
		}
	}
	kickoff := o.workerKickoff(workerArgs{featureID: cm.FeatureID, title: card.Title, description: card.Description,
		verification: cm.Verification, prdPath: s.PRDPath, designPath: s.DesignPath, spec: s.Spec, repoNames: names,
		cardType: cm.CardType, delivers: cm.Delivers, blockerAnswers: strings.Join(answers, "\n"),
		baseBranch: o.kickoffBaseBranch(epicID)})
	if note != "" {
		kickoff += "\n\n---\n" + note
	}
	if cm.PRApproved || cm.SkipVerify {
		o.updateChild(cardID, func(c *ChildMeta) { c.PRApproved, c.SkipVerify = false, false })
	}
	if card.ColumnID != "in_progress" {
		o.move(cardID, "in_progress")
	}
	a := o.agent("worker")
	o.clearQueued(cardID)
	o.enqueueMessage(cardID, kickoff)
	opts := stageOpts(a, "worker")
	opts.AutoTitle, opts.OrchestratorTools = tasks.SessionTitleFor(card), true
	if isRespawn {
		opts.ResumeTitle = *card.ClaudeSessionID
	}
	if len(extraMcp) > 0 {
		for _, id := range extraMcp {
			if !slices.Contains(opts.ExtraMcpIDs, id) {
				opts.ExtraMcpIDs = append(opts.ExtraMcpIDs, id)
			}
		}
	}
	run, err := o.start(cardID, opts)
	if err != nil {
		log.Printf("[orch-dispatch] spawn failed for card %d: %v", cardID, err)
		return
	}
	o.deliverKickoff(cardID, run)
	summary := "Worker launched."
	if isRespawn {
		summary = "Worker respawned after a dead/stalled session (resumes its conversation)."
	} else if bounce {
		summary = "Worker relaunched to address gate feedback."
	}
	o.record(epicID, cardID, "worker_started", summary, map[string]any{"runId": run, "respawn": isRespawn, "bounce": bounce})
	log.Printf("[orch-dispatch] launched worker %s (%s) run=%d", card.JiraKey, cm.FeatureID, run)
}

// launchStageAgent spawns a reviewer/verifier on a card's own worktree. Duplicate guard: the newest
// running row (the runs table — the PTY map lags an async stop) already in this role and young or not
// stalled ⇒ skip. The old session stops WITHOUT the worktree sweep (it would kill the newborn agent),
// and the queue is purged before the kickoff (a stranded kickoff once steered a verifier into review).
func (o *Orchestrator) launchStageAgent(cardID int64, builtin, kickoff, suffix string) {
	card := o.task(cardID)
	if card == nil {
		return
	}
	if r := o.runningRun(cardID); r != nil && r.RoleOr() == builtin &&
		(o.now().Sub(time.Unix(r.StartedAt, 0)) < stageBootGrace || !o.stalledRun(r.ID)) {
		log.Printf("[orch-dispatch] %s %s already has a live %s (run=%d) — duplicate launch skipped", suffix, card.JiraKey, builtin, r.ID)
		return
	}
	if live := o.live(cardID); live != 0 {
		o.stop(live, pty.StopOpts{Silent: true, KeepWorktreeProcesses: true})
	}
	if err := o.d.Worktrees.ProvisionCapturing(bg, cardID); err != nil {
		log.Printf("[orch-dispatch] provision failed for %s %d: %v", suffix, cardID, err)
		return
	}
	a := o.agent(builtin)
	o.clearQueued(cardID)
	o.enqueueMessage(cardID, kickoff)
	opts := stageOpts(a, builtin)
	opts.AutoTitle, opts.OrchestratorTools = tasks.SessionTitleFor(card)+"-"+suffix, true
	run, err := o.start(cardID, opts)
	if err != nil {
		log.Printf("[orch-dispatch] spawn failed for %s %d: %v", suffix, cardID, err)
		return
	}
	o.deliverKickoff(cardID, run)
	log.Printf("[orch-dispatch] %s %s run=%d", suffix, card.JiraKey, run)
}

// adoptUntrackedPR asks GitHub whether a card's branch already has an open PR the recording hook
// missed, and records it. Blocking (gh): call it OFF the event lock. False on any gh failure.
func (o *Orchestrator) adoptUntrackedPR(cardID int64) bool {
	card := o.task(cardID)
	if card == nil {
		return false
	}
	adopted := false
	for _, ws := range card.Workspaces {
		if ws.BranchName == nil || *ws.BranchName == "" {
			continue
		}
		r := o.repo(ws.RepoID)
		if r == nil || r.SSHHost != nil {
			continue
		}
		out, err := run(r.Path, o.ghEnv(ownerOf(r.RemoteURL)), 15*time.Second, "gh", "pr", "list", "--head", *ws.BranchName, "--state", "open", "--json", "url")
		if err != nil {
			continue
		}
		var prs []struct {
			URL string `json:"url"`
		}
		if json.Unmarshal([]byte(out), &prs) != nil {
			continue
		}
		for _, pr := range prs {
			if pr.URL == "" {
				continue
			}
			if ok, _ := o.d.Tasks.RecordTaskPR(bg, cardID, pr.URL); ok {
				adopted = true
			}
		}
	}
	if adopted {
		log.Printf("[orch-dispatch] %s: adopted untracked open PR(s) from GitHub", card.JiraKey)
	}
	return adopted
}

// LaunchReviewer launches the independent PR reviewer — the merge gate. Deferred until a PR is
// recorded (the in_review move fires on the create INTENT); a missed recording is adopted from GitHub.
func (o *Orchestrator) LaunchReviewer(cardID int64) {
	defer o.lock()()
	o.launchReviewer(cardID)
}

func (o *Orchestrator) launchReviewer(cardID int64) {
	p := o.projectOf(cardID)
	cm := o.childMeta(cardID)
	card := o.task(cardID)
	if p == nil || !p.building || cm == nil || card == nil {
		return
	}
	if len(o.taskPRs(cardID)) == 0 {
		log.Printf("[orch-dispatch] %s is in review with no recorded PR yet — reviewer deferred", card.JiraKey)
		o.async(func() {
			if o.adoptUntrackedPR(cardID) {
				o.runLocked(func() { o.launchReviewer(cardID) })
			}
		})
		return
	}
	o.launchStageAgent(cardID, "pr_reviewer", o.prReviewKickoff(cm.FeatureID, card.Title, cm.Verification,
		o.phaseSurfaces(p.id, cm.Phase).DesignPath, cm.CardTypeOr(), o.kickoffBaseBranch(p.id)), "review")
}

// AdvanceIdleWorker is the bounce → re-review edge (Stop hook): the card's own live WORKER went idle on
// in_progress, nothing queued, its PR open ⇒ move to in_review (the column handler launches the
// reviewer). Without it a bounced worker wedges forever.
func (o *Orchestrator) AdvanceIdleWorker(taskID, runID int64) {
	defer o.lock()()
	o.advanceIdleWorker(taskID, runID)
}

func (o *Orchestrator) advanceIdleWorker(taskID, runID int64) {
	p := o.projectOf(taskID)
	if p == nil || !p.building {
		return
	}
	card := o.task(taskID)
	if card == nil || card.ColumnID != "in_progress" {
		return
	}
	if cm := o.childMeta(taskID); cm != nil && cm.CardType == "action" {
		return
	}
	r := o.runningRun(taskID)
	if r == nil || r.ID != runID || r.RoleOr() != "worker" {
		return
	}
	if len(o.queued(taskID)) > 0 {
		return
	}
	if open, _ := o.d.Tasks.HasOpenTrackedPR(bg, taskID); !open {
		o.async(func() {
			if o.adoptUntrackedPR(taskID) {
				o.runLocked(func() { o.advanceIdleWorker(taskID, runID) })
			}
		})
		return
	}
	log.Printf("[orch-dispatch] %s worker idle with its PR open — advancing to review", card.JiraKey)
	o.move(taskID, reviewCol)
}

// ── gate reports ──────────────────────────────────────────────────────────

func runIDOf(id *int64) int64 {
	if id == nil {
		return 0
	}
	return *id
}

// FinishPrReview is report_pr_review. Approved ⇒ prApproved+prApprovedAt (Done stays behind the
// poller's merge confirmation); reason "blocked" ⇒ approved and parked for the human merge; reason
// "conflict" ⇒ a fresh worker WITHOUT spending a review attempt; otherwise a capped defect bounce.
func (o *Orchestrator) FinishPrReview(cardID int64, approved bool, summary string, runID *int64, skip bool, reason, confidence string) string {
	defer o.lock()()
	o.stop(runIDOf(runID), pty.StopOpts{Silent: true, KeepWorktreeProcesses: true})
	card := o.task(cardID)
	cm := o.childMeta(cardID)
	if card == nil || cm == nil {
		return "not a child card"
	}
	fid := cm.FeatureID
	if p := o.projectOf(cardID); p != nil {
		attempt := cm.ReviewAttempts
		if !approved && reason == "" {
			attempt++
		}
		data := map[string]any{"approved": approved, "attempt": attempt}
		if reason != "" {
			data["reason"] = reason
		}
		if confidence != "" {
			data["confidence"] = confidence
		}
		if skip {
			data["skipVerification"] = true
		}
		if prs := o.taskPRs(cardID); len(prs) > 0 {
			data["prUrl"] = prs[len(prs)-1].URL
		}
		o.record(p.id, cardID, "review_verdict", summary, data)
	}
	if approved {
		now := o.nowSec()
		o.updateChild(cardID, func(c *ChildMeta) { c.PRApproved, c.PRApprovedAt, c.SkipVerify, c.Respawns = true, now, skip, 0 })
		if skip {
			return fid + " approved — the merge will advance the card straight to Done (verification waived)."
		}
		return fid + " approved — the merge will advance the card to verification."
	}
	if reason == "blocked" {
		o.updateChild(cardID, func(c *ChildMeta) { c.PRApproved, c.SkipVerify, c.Respawns = true, skip, 0 })
		o.parkCard(cardID, card.JiraKey+" ("+fid+") PR approved but can't merge — needs your approval: "+clip(summary, 200))
		return fid + " is good but merge is blocked on a required approval; parked in Waiting on you — it verifies automatically once you merge."
	}
	conflict := reason == "conflict"
	attempts := cm.ReviewAttempts
	if !conflict {
		attempts++
		o.updateChild(cardID, func(c *ChildMeta) { c.ReviewAttempts = attempts })
		if attempts >= PRReviewMaxAttempts {
			o.parkCard(cardID, fmt.Sprintf("%s (%s) PR rejected %d× — needs you: %s", card.JiraKey, fid, attempts, clip(summary, 200)))
			return fmt.Sprintf("%s rejected %d×; escalated to the user (card parked in Waiting on you).", fid, attempts)
		}
	}
	p := o.projectOf(cardID)
	o.move(cardID, "in_progress")
	if p != nil {
		note := "An independent code reviewer reviewed your PR and requested changes (see its PR comments too):\n\n" + summary +
			"\n\nAddress exactly this and push to the SAME branch/PR — it will be re-reviewed."
		if conflict {
			note = "The PR reviewer could not cleanly resolve your branch's merge conflicts with the default branch (a sibling card merged first):\n\n" +
				summary + "\n\nRebase your branch onto the default branch tip, resolve the conflicts preserving BOTH changes' intent, re-run the acceptance check, and push to the SAME branch/PR — it will be re-reviewed."
		}
		o.launchWorker(p.id, cardID, note, true, nil)
	}
	if conflict {
		return fid + " needs a conflict rebase (no review attempt consumed); bounced back to the worker."
	}
	return fmt.Sprintf("%s changes requested (attempt %d); bounced back to the worker.", fid, attempts)
}

// liveVerifierRun: the card's newest running row IS a verifier (runs table, not the lagging PTY map).
func (o *Orchestrator) liveVerifierRun(taskID int64) bool {
	r := o.runningRun(taskID)
	return r != nil && r.RoleOr() == "verifier"
}

// verifierBusy: verification is serialized per project — a sibling pending_done card holds the slot.
func (o *Orchestrator) verifierBusy(epicKey string, except int64) bool {
	for _, c := range o.childCards(epicKey) {
		if c.ID != except && c.ColumnID == pendingCol && o.liveVerifierRun(c.ID) {
			return true
		}
	}
	return false
}

// launchNextQueuedVerifier hands the serialized slot to the oldest waiting pending_done card.
func (o *Orchestrator) launchNextQueuedVerifier(epicKey string) {
	for _, c := range o.children(epicKey) {
		_, m := Parse(c.Orchestrator)
		if m == nil || c.ColumnID != pendingCol {
			continue
		}
		if o.liveVerifierRun(c.ID) {
			return
		}
		if m.VerifyAttempts >= VerifyMaxAttempts {
			continue
		}
		if live := o.live(c.ID); live != 0 && !o.stalledRun(live) {
			continue
		}
		o.launchVerifier(c.ID)
		return
	}
}

// launchVerifier launches the independent post-merge verifier (serialized per project). A reviewer's
// waiver sends the card straight to Done — the merge is confirmed by the time it is pending_done.
func (o *Orchestrator) launchVerifier(cardID int64) {
	p := o.projectOf(cardID)
	cm := o.childMeta(cardID)
	card := o.task(cardID)
	if p == nil || !p.building || cm == nil || card == nil {
		return
	}
	if cm.SkipVerify {
		log.Printf("[orch-dispatch] %s (%s) verification waived by reviewer — card Done", card.JiraKey, cm.FeatureID)
		o.move(cardID, "done")
		o.launchNextQueuedVerifier(p.key)
		return
	}
	if o.verifierBusy(p.key, cardID) {
		log.Printf("[orch-dispatch] verify queued for %s — a sibling is verifying", card.JiraKey)
		return
	}
	s := o.phaseSurfaces(p.id, cm.Phase)
	prd := s.PRDPath
	if prd == "" {
		prd = o.ensurePRDPath(p.id)
	}
	o.launchStageAgent(cardID, "verifier", o.verifyKickoff(cm.FeatureID, card.Title, cm.Verification, prd,
		s.DesignPath, cm.CardTypeOr(), o.kickoffBaseBranch(p.id)), "verify")
}

// FinishVerification is report_verification. Pass ⇒ Done (cascading dependents), or the taste gate for
// an asset card that asked for one; fail ⇒ a capped fix-forward bounce carrying the Verifier's MCP set.
// Either way the serialized slot passes to the next queued card.
func (o *Orchestrator) FinishVerification(cardID int64, passed bool, summary string, runID *int64, evidence []string, confidence string) string {
	defer o.lock()()
	o.stop(runIDOf(runID), pty.StopOpts{Silent: true, KeepWorktreeProcesses: !passed})
	card := o.task(cardID)
	cm := o.childMeta(cardID)
	if card == nil || cm == nil {
		return "not a child card"
	}
	fid := cm.FeatureID
	p := o.projectOf(cardID)
	if p != nil {
		attempt := cm.VerifyAttempts
		if !passed {
			attempt++
		}
		data := map[string]any{"passed": passed, "attempt": attempt}
		if confidence != "" {
			data["confidence"] = confidence
		}
		if len(evidence) > 0 {
			data["evidencePaths"] = evidence
		}
		o.record(p.id, cardID, "verify_verdict", summary, data)
	}
	var msg string
	switch {
	case passed && cm.TasteGate:
		reason := "Taste gate: the artifact passed verification — experience it yourself (see the card's acceptance/demo) and drag to Done to accept, or back to In Progress to redo."
		o.updateChild(cardID, func(c *ChildMeta) { c.Respawns, c.ParkReason = 0, &reason })
		o.move(cardID, "awaiting_user_action")
		if p != nil {
			o.record(p.id, cardID, "taste_gate", fid+" passed verification — awaiting your taste approval.", nil)
		}
		o.notify(cardID, "auto_start", card.JiraKey+" ("+fid+") taste gate — experience the artifact and drag to Done if you like it")
		msg = fid + " verified — parked at the taste gate for the user's approval."
	case passed:
		log.Printf("[orch-dispatch] %s (%s) verified post-merge — card Done", card.JiraKey, fid)
		o.move(cardID, "done")
		msg = fid + " verified — card advanced to Done; dependents dispatch automatically."
	default:
		attempts := cm.VerifyAttempts + 1
		o.updateChild(cardID, func(c *ChildMeta) { c.VerifyAttempts = attempts })
		if attempts >= VerifyMaxAttempts {
			o.parkCard(cardID, fmt.Sprintf("%s (%s) failed verification %d× — needs you: %s", card.JiraKey, fid, attempts, clip(summary, 200)))
			msg = fmt.Sprintf("%s failed %d×; escalated to the user (card parked in Waiting on you).", fid, attempts)
		} else {
			o.move(cardID, "in_progress")
			if p != nil {
				o.launchWorker(p.id, cardID, "A verifier RAN your acceptance check against the MERGED default branch and it did NOT pass:\n\n"+summary+
					"\n\nYour previous PR is already merged — fix forward: address exactly this, re-run the check yourself, and open a NEW PR with the fix. You have been granted the verifier's tool set for this session (e.g. browser tools) — use it to REPRODUCE the failure the same way the verifier saw it before fixing.",
					true, agents.AgentMcpIDs(o.agent("verifier")))
			}
			msg = fmt.Sprintf("%s failed verification (attempt %d); bounced back to the worker.", fid, attempts)
		}
	}
	if p != nil {
		o.launchNextQueuedVerifier(p.key)
	}
	return msg
}

// FinishActionResult is report_action_result (ACTION cards — no PR): the effect is done, so the card
// goes to pending_done and the verifier confirms the OBSERVABLE external state.
func (o *Orchestrator) FinishActionResult(cardID int64, summary string, runID *int64) string {
	defer o.lock()()
	card := o.task(cardID)
	cm := o.childMeta(cardID)
	p := o.projectOf(cardID)
	if card == nil || cm == nil || p == nil {
		return "not a cascade card"
	}
	if cm.CardType != "action" {
		return "report_action_result is only for action cards — finish via your normal PR flow"
	}
	o.stop(runIDOf(runID), pty.StopOpts{Silent: true, KeepWorktreeProcesses: true})
	o.updateChild(cardID, func(c *ChildMeta) { c.Respawns = 0 })
	if summary == "" {
		summary = "Action reported complete."
	}
	o.record(p.id, cardID, "action_done", summary, nil)
	o.move(cardID, pendingCol)
	return cm.FeatureID + " action recorded — an independent verifier now confirms the external state."
}

// BlockerInput is a report_blocked / filed blocker.
type BlockerInput struct {
	Type, Label, PRURL, Probe, Question string
}

// ReportBlocked is report_blocked: the card records a typed blocker and parks in Backlog (not
// dispatchable while uncleared); a decision notifies. runID (the calling worker) is stopped; nil for a
// client filing one (FileCardBlocker).
func (o *Orchestrator) ReportBlocked(cardID int64, b BlockerInput, runID *int64) string {
	defer o.lock()()
	return o.finishReportBlocked(cardID, b, runID)
}

func (o *Orchestrator) finishReportBlocked(cardID int64, b BlockerInput, runID *int64) string {
	card := o.task(cardID)
	cm := o.childMeta(cardID)
	p := o.projectOf(cardID)
	if card == nil || cm == nil || p == nil {
		return "not a cascade card"
	}
	o.stop(runIDOf(runID), pty.StopOpts{Silent: true, KeepWorktreeProcesses: true})
	entry := Blocker{Type: b.Type, Label: b.Label, PRURL: b.PRURL, Probe: b.Probe, Question: b.Question, CreatedAt: o.nowSec()}
	o.updateChild(cardID, func(c *ChildMeta) { c.Blockers, c.Respawns = append(c.Blockers, entry), 0 })
	o.move(cardID, "backlog")
	data := map[string]any{"type": b.Type, "label": b.Label}
	if b.PRURL != "" {
		data["prUrl"] = b.PRURL
	}
	if b.Probe != "" {
		data["probe"] = b.Probe
	}
	if b.Question != "" {
		data["question"] = b.Question
	}
	o.record(p.id, cardID, "blocked", cm.FeatureID+" blocked ("+b.Type+"): "+b.Label, data)
	if b.Type == "decision" {
		q := b.Question
		if q == "" {
			q = b.Label
		}
		o.notify(cardID, "auto_start", card.JiraKey+" ("+cm.FeatureID+") needs your decision: "+clip(q, 200))
		return cm.FeatureID + " recorded as blocked on your decision — it resumes with the answer once you reply in the Decision Inbox."
	}
	return cm.FeatureID + " recorded as blocked — the monitor watches for it to clear and the card resumes automatically."
}

// ClearBlocker is clearCardBlocker: false when the card/project is gone or the blocker is missing or
// already cleared. Once nothing holds the card it re-enters dispatch.
func (o *Orchestrator) ClearBlocker(cardID int64, index int, answer string) bool {
	defer o.lock()()
	cm := o.childMeta(cardID)
	p := o.projectOf(cardID)
	if cm == nil || p == nil || index < 0 || index >= len(cm.Blockers) || cm.Blockers[index].ClearedAt != nil {
		return false
	}
	b := cm.Blockers[index]
	now := o.nowSec()
	ans := jsTrim(answer)
	cm.Blockers[index].ClearedAt = &now
	if ans != "" {
		cm.Blockers[index].Answer = ans
	}
	o.writeChild(cardID, cm)
	summary := cm.FeatureID + " unblocked: " + b.Label
	if ans != "" {
		summary += " — answered: " + clip(ans, 300)
	}
	o.record(p.id, cardID, "unblocked", summary, nil)
	if len(cm.Uncleared()) == 0 {
		o.dispatchProject(p.id)
	}
	return true
}

// sweepCardBlockers polls every uncleared pollable blocker of one cascade-active project: external_pr
// via `gh pr view` (MERGED clears), external_condition via its probe in the card's worktree (exit 0
// clears; local repos only). Decisions never auto-clear. The polling runs OFF the lock.
func (o *Orchestrator) sweepCardBlockers(epicID int64) []string {
	type probe struct {
		card  *tasks.Task
		fid   string
		index int
		b     Blocker
		dir   string
	}
	var probes []probe
	func() {
		defer o.lock()()
		epic, meta := o.project(epicID)
		if meta == nil || !meta.CascadeActive() {
			return
		}
		for _, c := range o.children(epic.JiraKey) {
			_, cm := Parse(c.Orchestrator)
			if cm == nil {
				continue
			}
			for i, b := range cm.Blockers {
				if b.ClearedAt != nil {
					continue
				}
				pr := probe{card: c, fid: cm.FeatureID, index: i, b: b}
				if b.Type == "external_condition" && b.Probe != "" {
					if ctx := o.resolveTaskRepo(c.ID); ctx != nil && ctx.Host == "" {
						pr.dir = ctx.Dir
					}
				}
				probes = append(probes, pr)
			}
		}
	}()
	cleared := map[int]bool{}
	for i, p := range probes {
		switch {
		case p.b.Type == "external_pr" && p.b.PRURL != "":
			if out, err := run("", nil, 15*time.Second, "gh", "pr", "view", p.b.PRURL, "--json", "state,mergedAt"); err == nil {
				var pr struct {
					State    string  `json:"state"`
					MergedAt *string `json:"mergedAt"`
				}
				if json.Unmarshal([]byte(out), &pr) == nil {
					cleared[i] = pr.State == "MERGED" || (pr.MergedAt != nil && *pr.MergedAt != "")
				}
			}
		case p.dir != "":
			_, err := run(p.dir, nil, 30*time.Second, "bash", "-lc", p.b.Probe)
			cleared[i] = err == nil
		}
	}
	var actions []string
	defer o.lock()()
	touched := map[int64]bool{}
	for i, p := range probes {
		cm := o.childMeta(p.card.ID)
		if cm == nil || p.index >= len(cm.Blockers) || cm.Blockers[p.index].ClearedAt != nil {
			continue
		}
		now := o.nowSec()
		cm.Blockers[p.index].LastChecked = &now
		if cleared[i] {
			cm.Blockers[p.index].ClearedAt = &now
			actions = append(actions, p.card.JiraKey+": blocker cleared — "+p.b.Label)
			o.record(epicID, p.card.ID, "unblocked", p.fid+" unblocked: "+p.b.Label, nil)
		}
		o.writeChild(p.card.ID, cm)
		touched[p.card.ID] = true
	}
	for id := range touched {
		if cm := o.childMeta(id); cm != nil && len(cm.Uncleared()) == 0 {
			o.dispatchProject(epicID)
		}
	}
	return actions
}

// ── the delivery audit ────────────────────────────────────────────────────

// launchAuditor runs the delivery audit on the epic once every (phase's) card is terminal. Rounds count
// per phase and cap at AuditMaxRounds — "exhausted" notifies ONCE; a launch that never produced a
// verdict gives its round back.
func (o *Orchestrator) launchAuditor(epicID int64, phaseID string) {
	epic, meta := o.project(epicID)
	if meta == nil {
		return
	}
	if meta.Status != "review" {
		o.updateProject(epicID, func(m *ProjectMeta) { m.Status = "review" })
	}
	var round int64 = 1
	if meta.Audit != nil && meta.Audit.Phase == phaseID {
		round = meta.Audit.Round + 1
	}
	if round > AuditMaxRounds {
		if meta.Audit == nil || meta.Audit.Status != "exhausted" {
			o.notify(epicID, "auto_start", fmt.Sprintf("%s: delivery audit hit its %d-round limit — needs review", epic.JiraKey, AuditMaxRounds))
			r := int64(AuditMaxRounds)
			if meta.Audit != nil {
				r = meta.Audit.Round
			}
			o.updateProject(epicID, func(m *ProjectMeta) {
				m.Audit = &AuditState{Round: r, MaxRounds: AuditMaxRounds, Status: "exhausted", Phase: phaseID}
			})
		}
		return
	}
	o.updateProject(epicID, func(m *ProjectMeta) {
		m.Audit = &AuditState{Round: round, MaxRounds: AuditMaxRounds, Status: "running", Phase: phaseID}
	})
	resetIdle := func() {
		o.updateProject(epicID, func(m *ProjectMeta) {
			m.Audit = &AuditState{Round: round - 1, MaxRounds: AuditMaxRounds, Status: "idle", Phase: phaseID}
		})
	}
	if err := o.d.Worktrees.ProvisionCapturing(bg, epicID); err != nil {
		log.Printf("[orch-dispatch] provision failed for audit %d: %v", epicID, err)
		resetIdle()
		return
	}
	a := o.agent("auditor")
	s := o.phaseSurfaces(epicID, phaseID)
	prd := s.PRDPath
	if prd == "" {
		prd = orDefaultPRD(o.ensurePRDPath(epicID))
	}
	o.enqueueMessage(epicID, o.auditKickoff(prd, o.projectRepoContext(epicID).names, round, AuditMaxRounds,
		s.DesignPath, s.Contract, o.kickoffBaseBranch(epicID)))
	opts := stageOpts(a, "auditor")
	opts.AutoTitle = tasks.SessionTitleFor(epic) + "-audit"
	run, err := o.start(epicID, opts)
	if err != nil {
		log.Printf("[orch-dispatch] spawn failed for audit %d: %v", epicID, err)
		resetIdle()
		return
	}
	o.deliverKickoff(epicID, run)
	log.Printf("[orch-dispatch] audit round %d for %s run=%d", round, epic.JiraKey, run)
}

// FinishAudit is finish_audit. Delivered with every scope card terminal ⇒ the phase completes (siblings
// keep building), or the project is done: epic → Done, the ONE feature→default PR opened (never merged —
// that review is the human gate). Otherwise back to building to dispatch the gap cards.
func (o *Orchestrator) FinishAudit(epicID int64, delivered bool, report string, runID *int64) string {
	defer o.lock()()
	o.stop(runIDOf(runID), pty.StopOpts{Silent: true})
	epic, meta := o.project(epicID)
	if meta == nil {
		return "not a project"
	}
	audit := AuditState{Round: 1, MaxRounds: AuditMaxRounds, Status: "idle"}
	if meta.Audit != nil {
		audit = *meta.Audit
	}
	kids := o.childCards(epic.JiraKey)
	phased := len(meta.Phases) > 0
	scopePhase := ""
	scope := kids
	if phased {
		scopePhase = audit.Phase
		if scopePhase == "" {
			scopePhase = meta.Phases[0].ID
		}
		scope = nil
		for _, c := range kids {
			if phaseOf(c, meta.Phases[0].ID) == scopePhase {
				scope = append(scope, c)
			}
		}
	}
	allDone := len(scope) > 0
	for _, c := range scope {
		if !terminalCol(c.ColumnID) {
			allDone = false
		}
	}
	if report == "" {
		report = "Gaps found — no report provided."
		if delivered {
			report = "Audit passed — no report provided."
		}
	}
	var phaseVal any
	if scopePhase != "" {
		phaseVal = scopePhase
	}
	o.record(epicID, 0, "audit_verdict", report, map[string]any{"delivered": delivered, "round": audit.Round,
		"phase": phaseVal, "projectDone": delivered && allDone && !phased})
	if delivered && allDone {
		idle := audit
		idle.Status = "idle"
		o.updateProject(epicID, func(m *ProjectMeta) { m.Audit = &idle })
		if phased {
			if pd := o.completeActivePhase(epicID, scopePhase); pd != nil && pd.Remaining > 0 {
				if _, after := o.project(epicID); after != nil && slices.ContainsFunc(after.Phases, func(p Phase) bool { return p.Status == "active" }) {
					o.updateProject(epicID, func(m *ProjectMeta) { m.Status = "building" })
					o.dispatchProject(epicID)
				}
				tail := "the next phase unlocks when its dependencies deliver"
				if pd.Next != nil {
					tail = "review the report, then start " + pd.Next.ID
				}
				o.notify(epicID, "auto_start", epic.JiraKey+": phase "+pd.Done.ID+" delivered ✓ — "+tail)
				msg := "Audit passed — phase " + pd.Done.ID + " delivered."
				if pd.Next != nil {
					msg += " " + pd.Next.ID + " is ready to start."
				}
				return msg
			}
		}
		o.updateProject(epicID, func(m *ProjectMeta) { m.Status = "done" })
		if epic.ColumnID != "done" {
			o.move(epicID, "done")
		}
		pr := o.openProjectIntegrationPR(epicID)
		if pr != "" {
			o.notify(epicID, "auto_start", epic.JiraKey+": PRD fully delivered ✓ — review and merge "+pr)
			return "Audit passed — project delivered. The feature PR is open for review: " + pr
		}
		o.notify(epicID, "auto_start", epic.JiraKey+": PRD fully delivered ✓ — project done")
		return "Audit passed — project delivered and marked Done."
	}
	idle := audit
	idle.Status = "idle"
	o.updateProject(epicID, func(m *ProjectMeta) { m.Status, m.Audit = "building", &idle })
	o.dispatchProject(epicID)
	return "Gap cards filed — dispatching workers on them; a fresh audit runs when they finish."
}

// openProjectIntegrationPR opens the single feature → default PR (or finds the open one). It NEVER
// merges it. "" when the project has no feature branch or gh fails (best-effort: the audit passed).
func (o *Orchestrator) openProjectIntegrationPR(epicID int64) string {
	branch := o.featureBranch(epicID)
	epic := o.task(epicID)
	if branch == "" || epic == nil {
		return ""
	}
	ws := primaryWS(epic)
	if ws == nil {
		return ""
	}
	r := o.repo(ws.RepoID)
	if r == nil {
		return ""
	}
	existing, err := run(r.Path, nil, 20*time.Second, "gh", "pr", "list", "--head", branch, "--base", r.DefaultBase,
		"--state", "open", "--json", "url", "--jq", ".[0].url")
	if err == nil && strings.TrimSpace(existing) != "" {
		return strings.TrimSpace(existing)
	}
	if err == nil {
		body := "Delivers " + epic.JiraKey + " — every card in this project, merged onto `" + branch + "` and " +
			"reviewed there.\n\nThe delivery audit passed; see the project's delivery report for the " +
			"contract item-by-item.\n\nOpened automatically by the orchestrator. Merging is yours."
		var out string
		if out, err = run(r.Path, nil, 30*time.Second, "gh", "pr", "create", "--base", r.DefaultBase, "--head", branch,
			"--title", epic.JiraKey+": "+epic.Title, "--body", body); err == nil {
			lines := strings.Split(strings.TrimSpace(out), "\n")
			return lines[len(lines)-1]
		}
	}
	log.Printf("[orchestrator] could not open the feature PR for %s (%s): %v", epic.JiraKey, branch, err)
	return ""
}

// ── stall detection and recovery ──────────────────────────────────────────

// stalledRun: a live session doing NOTHING — not in the working set, the process up past the restart
// grace, the run past its boot grace, no background job running, no question pending.
func (o *Orchestrator) stalledRun(runID int64) bool {
	if slices.Contains(o.d.Tasks.WorkingRunIDs(), runID) {
		return false
	}
	if o.now().Sub(o.started) < restartHeartbeatGrace {
		return false
	}
	r := o.getRun(runID)
	if r != nil && o.now().Sub(time.Unix(r.StartedAt, 0)) < stageBootGrace {
		return false
	}
	if r != nil && r.BgTaskAt != nil {
		return false
	}
	return r == nil || r.PendingQuestion == nil || *r.PendingQuestion == ""
}

// nudgeStalledRun wakes a stalled-but-live session in place with the exact NudgePrompt (or the queue's
// stranded head), delivered as a kickoff so the column does not move; dropped if still undelivered past
// the 90 s window, so a later fresh session never receives it.
func (o *Orchestrator) nudgeStalledRun(taskID, runID int64) {
	if len(o.queued(taskID)) == 0 {
		o.enqueueMessage(taskID, NudgePrompt)
	}
	o.deliverKickoff(taskID, runID)
	time.AfterFunc(nudgeCleanupDelay, func() {
		o.runLocked(func() {
			if i := slices.Index(o.queued(taskID), NudgePrompt); i >= 0 {
				_, _ = o.d.Tasks.RemoveQueued(bg, taskID, i)
			}
		})
	})
}

// NoteTurnSucceeded: a clean Stop broke the API-error streak (Stop hook).
func (o *Orchestrator) NoteTurnSucceeded(runID int64) {
	defer o.lock()()
	delete(o.stopFailureCounts, runID)
}

// RecoverFromStopFailure (StopFailure hook): only orchestrator sessions self-recover — nudge to retry,
// or escalate on an unrecoverable error / a spent budget (park a card; notify for an epic stage).
func (o *Orchestrator) RecoverFromStopFailure(taskID, runID int64, errClass string) {
	defer o.lock()()
	t := o.task(taskID)
	if t == nil {
		return
	}
	_, cm := Parse(t.Orchestrator)
	isChild := cm != nil
	r := o.getRun(runID)
	if !isChild && (r == nil || r.Role == nil) {
		return
	}
	if parkedCol(t.ColumnID) || terminalCol(t.ColumnID) {
		return
	}
	count := o.stopFailureCounts[runID] + 1
	o.stopFailureCounts[runID] = count
	if StopFailureAction(errClass, count) == "escalate" {
		delete(o.stopFailureCounts, runID)
		why := fmt.Sprintf("kept hitting API errors (\"%s\") after %d auto-retries", errClass, StopFailureMaxNudges)
		if stopFailureUnrecoverable[errClass] {
			why = "API error \"" + errClass + "\" — the login/plan needs attention (a retry can't fix it)"
		}
		if isChild {
			o.parkCard(taskID, t.JiraKey+" "+why+" — needs you")
		} else {
			o.notify(taskID, "session_crashed", clip(t.JiraKey+": stage session "+why, 300))
		}
		return
	}
	log.Printf("[orch-dispatch] %s StopFailure (%s) — nudging to retry (%d/%d)", t.JiraKey, errClass, count, StopFailureMaxNudges)
	o.nudgeStalledRun(taskID, runID)
}

func (o *Orchestrator) prStates(taskID int64) (urls int, merged, allClosed bool) {
	prs := o.taskPRs(taskID)
	allClosed = len(prs) > 0
	for _, pr := range prs {
		var state, mergedAt *string
		err := o.d.DB.QueryRow(`SELECT state, merged_at FROM pr_snapshot WHERE url = ?`, pr.URL).Scan(&state, &mergedAt)
		if err != nil {
			allClosed = false
			continue
		}
		isMerged := (state != nil && *state == "MERGED") || (mergedAt != nil && *mergedAt != "")
		if isMerged {
			merged = true
			allClosed = false
		} else if state == nil || *state != "CLOSED" {
			allClosed = false
		}
	}
	return len(prs), merged, allClosed
}

// sweepBuildingProject surveys one cascade-active project: re-dispatch, then relaunch the stage agent of
// any in-flight card whose session died before reporting — nudging a stalled-but-live one in place on
// the nudgeFirst pass. Parked cards are left alone; stage relaunches share the card's respawn budget.
func (o *Orchestrator) sweepBuildingProject(epicID int64, nudgeFirst bool) []string {
	actions := []string{}
	epic, meta := o.project(epicID)
	if meta == nil || !meta.CascadeActive() {
		return actions
	}
	o.dispatchProject(epicID)
	for _, c := range o.children(epic.JiraKey) {
		_, cm := Parse(c.Orchestrator)
		if cm == nil || parkedCol(c.ColumnID) {
			continue
		}
		c := c
		live := o.live(c.ID)
		stoppedStalled := false
		if live != 0 {
			squatter := c.ColumnID == pendingCol && !o.liveVerifierRun(c.ID) && o.stalledRun(live)
			if !squatter {
				if !o.stalledRun(live) {
					continue
				}
				if nudgeFirst {
					actions = append(actions, c.JiraKey+": nudged its stalled session to continue — the recheck relaunches it if it stays idle")
					o.nudgeStalledRun(c.ID, live)
					continue
				}
				o.stop(live, pty.StopOpts{Silent: true, KeepWorktreeProcesses: true})
				stoppedStalled = true
			}
		}
		switch {
		case c.ColumnID == reviewCol && cm.PRApproved:
			if float64(o.nowSec()-cm.PRApprovedAt) < approvedPollerGrace {
				continue
			}
			log.Printf("[orch-dispatch] %s approved but stuck in review — advancing to verification", c.JiraKey)
			actions = append(actions, c.JiraKey+": approved but stuck in review — advanced to verification")
			o.move(c.ID, pendingCol)
		case c.ColumnID == reviewCol && cm.ReviewAttempts < PRReviewMaxAttempts:
			n, _, closed := o.prStates(c.ID)
			switch {
			case n == 0:
				actions = append(actions, c.JiraKey+": in review with no recorded PR — adopting it from GitHub, or bouncing a worker to open it")
				o.async(func() {
					adopted := o.adoptUntrackedPR(c.ID)
					o.runLocked(func() {
						if adopted {
							o.launchReviewer(c.ID)
							return
						}
						o.move(c.ID, "in_progress")
						o.launchWorker(epicID, c.ID, "Your previous session ended before the PR was actually created (`gh pr create` didn't complete). Verify the branch is pushed and open the PR.", false, nil)
					})
				})
			case closed:
				actions = append(actions, c.JiraKey+": PR closed without merge — bounced to a worker to reopen it")
				o.move(c.ID, "in_progress")
				o.launchWorker(epicID, c.ID, "This card's PR was CLOSED without being merged. Inspect why (`gh pr view --comments`), then either reopen it (`gh pr reopen`) or open a fresh PR from this branch, and continue the card from there.", false, nil)
			default:
				if respawns := cm.Respawns + 1; respawns > RespawnMaxAttempts {
					actions = append(actions, c.JiraKey+": PR reviewer died repeatedly — parked for you")
					o.parkCard(c.ID, fmt.Sprintf("%s (%s) PR reviewer died %d× without reporting — needs you", c.JiraKey, cm.FeatureID, RespawnMaxAttempts))
				} else {
					o.updateChild(c.ID, func(m *ChildMeta) { m.Respawns = respawns })
					actions = append(actions, c.JiraKey+": relaunched the PR reviewer")
					o.launchReviewer(c.ID)
				}
			}
		case c.ColumnID == pendingCol && cm.VerifyAttempts < VerifyMaxAttempts:
			if o.verifierBusy(epic.JiraKey, c.ID) {
				continue
			}
			if respawns := cm.Respawns + 1; respawns > RespawnMaxAttempts {
				actions = append(actions, c.JiraKey+": verifier died repeatedly — parked for you")
				o.parkCard(c.ID, fmt.Sprintf("%s (%s) verifier died %d× without reporting — needs you", c.JiraKey, cm.FeatureID, RespawnMaxAttempts))
			} else {
				o.updateChild(c.ID, func(m *ChildMeta) { m.Respawns = respawns })
				actions = append(actions, c.JiraKey+": relaunched the verifier")
				o.launchVerifier(c.ID)
			}
		case stoppedStalled && !terminalCol(c.ColumnID):
			actions = append(actions, c.JiraKey+": stalled worker — advancing to review if its PR is already open, else restarting it")
			relaunch := func() {
				o.launchWorker(epicID, c.ID, "Your previous session stalled (went idle without completing the card). Check the branch's existing state, continue the work, and finish by opening the PR.", false, nil)
			}
			if c.ColumnID != "in_progress" {
				// A DRIFTED column is not evidence a worker is owed: a landed card belongs in verification.
				if _, merged, _ := o.prStates(c.ID); merged {
					o.move(c.ID, pendingCol)
				} else {
					relaunch()
				}
			} else if open, _ := o.d.Tasks.HasOpenTrackedPR(bg, c.ID); open {
				o.move(c.ID, reviewCol)
			} else {
				o.async(func() {
					adopted := o.adoptUntrackedPR(c.ID)
					o.runLocked(func() {
						if adopted {
							o.move(c.ID, reviewCol)
						} else {
							relaunch()
						}
					})
				})
			}
		}
	}
	return actions
}

// ── bus subscriptions ─────────────────────────────────────────────────────

// handBackToCascade: the human's drag OUT of a parked column resets every loop counter and the
// escalation, wherever the card was dropped.
func (o *Orchestrator) handBackToCascade(taskID int64, summary string) {
	o.updateChild(taskID, func(c *ChildMeta) {
		c.Escalated, c.ParkReason, c.Respawns, c.ReviewAttempts, c.VerifyAttempts = false, nil, 0, 0, 0
	})
	if p := o.projectOf(taskID); p != nil {
		o.record(p.id, taskID, "resumed", summary, nil)
	}
}

// isUnparkOf: a human pulling a card the cascade parked (escalated) OUT of a parked column — gated on
// `from`, so cascade-internal moves can never loosen the caps mid-loop.
func (o *Orchestrator) isUnparkOf(from *string, taskID int64) bool {
	if from == nil || !parkedCol(*from) {
		return false
	}
	cm := o.childMeta(taskID)
	return cm != nil && cm.Escalated
}

// onCleared: a terminal move or a merge. A card parked on a human-approved merge (prApproved) un-parks
// straight to verification; otherwise the project re-dispatches.
func (o *Orchestrator) onCleared(taskID int64) {
	p := o.projectOf(taskID)
	if p == nil {
		return
	}
	if c := o.task(taskID); c != nil && parkedCol(c.ColumnID) {
		if cm := o.childMeta(taskID); cm != nil && cm.PRApproved {
			o.updateChild(taskID, func(m *ChildMeta) { m.Escalated, m.ParkReason = false, nil })
			o.record(p.id, taskID, "resumed", "Blocked merge landed — un-parked straight to verification.", nil)
			o.move(taskID, pendingCol)
			return
		}
	}
	o.dispatchProject(p.id)
}

// onColumnChanged routes a card's column move to its stage.
func (o *Orchestrator) onColumnChanged(taskID int64, column string, from *string) {
	switch {
	case terminalCol(column):
		o.onCleared(taskID)
	case column == reviewCol && o.childMeta(taskID) != nil:
		if o.isUnparkOf(from, taskID) {
			o.handBackToCascade(taskID, "Handed back to the cascade at PR review — retry budgets reset.")
		}
		o.launchReviewer(taskID)
	case column == pendingCol && o.childMeta(taskID) != nil:
		if o.isUnparkOf(from, taskID) {
			o.handBackToCascade(taskID, "Handed back to the cascade at verification — retry budgets reset.")
		}
		o.launchVerifier(taskID)
	case column == "in_progress":
		m := o.childMeta(taskID)
		switch {
		case m == nil:
		case m.Escalated:
			o.handBackToCascade(taskID, "Handed back to the cascade — retry budgets reset.")
			if p := o.projectOf(taskID); p != nil {
				o.dispatchProject(p.id)
			}
		case from != nil && parkedCol(*from):
			// An agent-initiated park (no escalated flag): route by pipeline position.
			if m.PRApproved {
				o.move(taskID, pendingCol)
			} else if p := o.projectOf(taskID); p != nil {
				o.dispatchProject(p.id)
			}
		}
	}
}
