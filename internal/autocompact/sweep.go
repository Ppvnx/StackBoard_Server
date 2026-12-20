package autocompact

import (
	"context"
	"fmt"
	"log"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// ── prompt-cache expiry (lib/cache_expiry.ts) ─────────────────────────────────

// Cache is the server-authoritative cache-expiry edge state: the last expiry state pushed per live
// run, so the sweep nudges only on a crossing. Purely a de-dup guard — the truth is recomputed from
// last_activity_at on every read, so an empty map after a restart self-heals on the next sweep.
type Cache struct {
	Bus *bus.Bus

	mu      sync.Mutex
	expired map[int64]bool
}

// IsCacheExpired: it has been >= ttl since the last API turn. A run with no turn yet has no warm
// cache to lose.
func IsCacheExpired(lastActivityAt *int64, ttlSec float64) bool {
	if lastActivityAt == nil || *lastActivityAt == 0 || !(ttlSec > 0) {
		return false
	}
	return float64(time.Now().UnixMilli())/1000-float64(*lastActivityAt) >= ttlSec
}

// NudgeRunMeta pushes run.meta_changed: viewers refetch the run's cache-expiry flag and context.
func (c *Cache) NudgeRunMeta(runID, taskID int64) {
	c.Bus.Emit(bus.RunMetaChanged, bus.RunRef{RunID: runID, TaskID: taskID})
}

// MarkActive: a real API turn just happened, so the cache is warm again — nudge only on the
// expired → active edge (cheap enough for every hook).
func (c *Cache) MarkActive(runID, taskID int64) {
	c.mu.Lock()
	was := c.expired[runID]
	if c.expired == nil {
		c.expired = map[int64]bool{}
	}
	c.expired[runID] = false
	c.mu.Unlock()
	if was {
		c.NudgeRunMeta(runID, taskID)
	}
}

// prune drops the edge state of runs no longer live.
func (c *Cache) prune(live []int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id := range c.expired {
		if !slices.Contains(live, id) {
			delete(c.expired, id)
		}
	}
}

// step recomputes one run's expiry and nudges iff it crossed the boundary since the last pass.
func (c *Cache) step(runID, taskID int64, lastActivityAt *int64, ttl float64) bool {
	exp := IsCacheExpired(lastActivityAt, ttl)
	c.mu.Lock()
	prev, known := c.expired[runID]
	if c.expired == nil {
		c.expired = map[int64]bool{}
	}
	c.expired[runID] = exp
	c.mu.Unlock()
	if !known || prev != exp {
		c.NudgeRunMeta(runID, taskID)
		return true
	}
	return false
}

// ── the sweeps ───────────────────────────────────────────────────────────────

// WakeOpts is lib/auto_start wake()'s input, as the two inject rules call it.
type WakeOpts struct {
	Rule, Prompt, Reason string
	TaskID               int64
	InjectOnly, Notify   bool
	AutoRestartPTY       bool
}

// Sweeper runs the three session cron jobs: builtin:session-sweep (Sessions), builtin:auto-compact
// (AutoCompact) and builtin:bg-task-check (BgTaskCheck). COMPACT and BG-CHECK are mutually exclusive
// per run (bg_task_at), both skip a run auto-close would SIGTERM this idle window (willClose), and
// both share the persisted token_saving_acted_at dedup.
type Sweeper struct {
	Settings func() settings.Settings
	Tasks    *tasks.Service
	Runs     *runs.Store
	PTY      *pty.Manager
	Queue    *pty.Queue // nil: no queue to re-arm, nothing parked
	Cache    *Cache
	// Working is workingRunIds.
	Working func() []int64
	// Wake is lib/auto_start wake() (agent-driver's autostart); true when the prompt was delivered or
	// staged. nil: the inject rules act on nothing.
	Wake func(WakeOpts) bool
	// AutoStartBusy is isAutoStartBusy: another wake has this task. nil: never.
	AutoStartBusy func(taskID int64) bool
}

type closeWindow struct {
	threshold float64
	enabled   bool
}

func (w *Sweeper) closeWindow(s settings.Settings) closeWindow {
	m := pty.Num(s, "auto_close", "idle_minutes")
	th := -1.0
	if m >= 0 {
		th = m * 60
	}
	return closeWindow{th, !math.IsInf(th, 0) && th > 0}
}

// fence is makeFenceCheck: a mid-turn (working) or input-locked run is never injected into or closed.
// The working set (which prunes stale heartbeats) is read once, on first use.
func (w *Sweeper) fence() func(runID int64) bool {
	var working []int64
	loaded := false
	return func(runID int64) bool {
		if !loaded {
			loaded = true
			if w.Working != nil {
				working = w.Working()
			}
		}
		return slices.Contains(working, runID) || w.PTY.GetBufferState(runID).InputLocked
	}
}

func parked(t *tasks.Task) bool {
	return t != nil && t.ColumnID != "in_progress" && t.ColumnID != "in_testing"
}

func (w *Sweeper) task(id int64) *tasks.Task {
	t, _ := w.Tasks.Get(context.Background(), id)
	return t
}

type candidate struct {
	run            *runs.Run
	task           *tasks.Task
	lastActivityAt int64
	idleSec        float64
	parked         bool
	willClose      bool
}

// candidate is injectCandidate: nil when the run cannot be acted on this cycle — no warm turn, an
// orchestrator stage session, an unsent injected draft pending, or already acted at this turn.
func (w *Sweeper) candidate(runID int64, now float64, cw closeWindow) *candidate {
	r, _ := w.Runs.Get(runID)
	if r == nil || r.LastActivityAt == nil || *r.LastActivityAt == 0 {
		return nil
	}
	if r.Role != nil || runs.HasPendingInjectedInput(*r) {
		return nil
	}
	if r.TokenSavingActedAt != nil && *r.TokenSavingActedAt == *r.LastActivityAt {
		return nil
	}
	c := &candidate{run: r, lastActivityAt: *r.LastActivityAt, idleSec: now - float64(*r.LastActivityAt)}
	c.task = w.task(r.TaskID)
	c.parked = parked(c.task)
	spawnAge := now - float64(r.StartedAt)
	c.willClose = cw.enabled && c.parked && c.idleSec >= cw.threshold && spawnAge >= cw.threshold && !w.PTY.HasViewer(runID)
	return c
}

func nowSec() float64 { return float64(time.Now().UnixMilli()) / 1000 }

// Sessions is sweepSessions: the cache-expiry edge for EVERY live run, the stranded-queue re-arm, and
// auto-close of idle, parked, off-screen sessions (auto_close.idle_minutes, -1 = off).
func (w *Sweeper) Sessions(logf func(string)) {
	s := w.Settings()
	ttl := pty.Num(s, "terminal", "prompt_cache_ttl_sec")
	cw := w.closeWindow(s)
	live := w.PTY.LiveRunIDs()
	w.Cache.prune(live)
	fenced := w.fence()
	now := nowSec()
	edges, closed := 0, 0
	for _, runID := range live {
		r, _ := w.Runs.Get(runID)
		if r == nil {
			continue
		}
		if w.Cache.step(runID, r.TaskID, r.LastActivityAt, ttl) {
			edges++
		}
		if w.Queue != nil {
			w.Queue.RearmStranded(r.TaskID)
		}
		if !cw.enabled || r.LastActivityAt == nil || *r.LastActivityAt == 0 || runs.HasPendingInjectedInput(*r) {
			continue
		}
		idle := now - float64(*r.LastActivityAt)
		t := w.task(r.TaskID)
		spawnAge := now - float64(r.StartedAt)
		if parked(t) && idle >= cw.threshold && spawnAge >= cw.threshold && !w.PTY.HasViewer(runID) && !fenced(runID) {
			ok := w.PTY.Stop(runID, pty.StopOpts{Silent: true})
			if ok { // still listed, but never auto-resumed on view; cleared on the next spawn
				_ = w.Tasks.SetIdleClosed(context.Background(), r.TaskID, true)
			}
			closed++
			col := ""
			if t != nil {
				col = t.ColumnID
			}
			logOr(logf, fmt.Sprintf("close #%d (task %d, column %s, idle %dm) ok=%v", runID, r.TaskID, col, int(math.Round(idle/60)), ok))
		}
	}
	logOr(logf, fmt.Sprintf("swept %d live session(s): %d closed, %d cache-edge(s)", len(live), closed, edges))
}

func logOr(logf func(string), msg string) {
	if logf != nil {
		logf(msg)
	}
}

func launcherKind(as *agents.Settings, t *tasks.Task) string {
	if as == nil {
		return "claude"
	}
	name := ""
	if t.LastLaunchedWith != nil {
		name = *t.LastLaunchedWith
	} else if t.LauncherName != nil {
		name = *t.LauncherName
	}
	return agents.LauncherKind(as.ResolveLauncher(name).Type)
}

// AutoCompact is sweepAutoCompact: `/compact` into an idle, PARKED session whose idle is inside
// [idle_minutes, idle_minutes_max], with no live background task, a transcript not already shrunk or
// wiped, and a context KNOWN to be at/above context_threshold. A Claude session on a 1h cache compacts
// itself (its own idle compaction), so it is left to Claude unless its last request wrote 5m.
func (w *Sweeper) AutoCompact(logf func(string)) {
	s := w.Settings()
	num := func(k string) float64 { return pty.Num(s, "token_saving", "auto_compact", k) }
	low, high := num("idle_minutes")*60, num("idle_minutes_max")*60
	threshold := num("context_threshold")
	injectOnly := pty.Bool(s, "token_saving", "auto_compact", "inject_only")
	notify := pty.Bool(s, "token_saving", "auto_compact", "notification")
	as, _ := agents.ParseSettings(settings.Stringify(s.Doc(), ""))
	cw := w.closeWindow(s)
	fenced := w.fence()
	now := nowSec()
	live := w.PTY.LiveRunIDs()
	compacted := 0
	for _, runID := range live {
		c := w.candidate(runID, now, cw)
		if c == nil || c.willClose {
			continue
		}
		r, t := c.run, c.task
		if t != nil && launcherKind(as, t) == "claude" && (r.CacheTTL == nil || *r.CacheTTL != "5m") {
			continue
		}
		if t != nil && !tasks.AutoCompactEnabledFor(t) {
			continue
		}
		if r.BgTaskAt != nil { // a live background task routes to bg-check
			continue
		}
		if !(c.parked && low > 0 && c.idleSec >= low && c.idleSec <= high && r.CompactedAt == nil && r.ClearedAt == nil &&
			r.ContextTokens != nil && float64(*r.ContextTokens) >= threshold) {
			continue
		}
		if fenced(runID) || (w.AutoStartBusy != nil && w.AutoStartBusy(r.TaskID)) {
			continue
		}
		if w.Wake != nil {
			kind := "claude"
			if t != nil {
				kind = launcherKind(as, t)
			}
			opts := WakeOpts{Rule: "auto_compact", TaskID: r.TaskID, Prompt: s.AutoCompactPromptFor(kind),
				Reason: "compacting idle session", InjectOnly: injectOnly, Notify: notify}
			go func() {
				// Queued (not inject_only) and staged: tag the run so the queue can drop THIS /compact if
				// its premise lapses before it auto-sends.
				if w.Wake(opts) && !opts.InjectOnly {
					_ = w.Runs.MarkQueuedCompact(runID)
				}
			}()
		}
		_ = w.Runs.SetTokenSavingActed(runID, c.lastActivityAt)
		_ = w.Runs.MarkAutoCompactPending(runID) // the PostCompact ping stays silent for the sweep's own
		compacted++
		ctx := int64(0)
		if r.ContextTokens != nil {
			ctx = *r.ContextTokens
		}
		logOr(logf, fmt.Sprintf("compact #%d (task %d, idle %dm, ctx %dk)", runID, r.TaskID, int(math.Round(c.idleSec/60)), int(math.Round(float64(ctx)/1000))))
	}
	logOr(logf, fmt.Sprintf("auto-compact swept %d live session(s): %d compacted", len(live), compacted))
}

// BgTaskCheck is sweepBgTaskCheck: nudge a session that ended its turn still holding a live background
// task (compacting it could drop the context needed to read the output), while idle is inside
// [idle_minutes, idle_minutes_max]. A run parked on its bg task reads "working" by design, so only an
// input lock fences it.
func (w *Sweeper) BgTaskCheck(logf func(string)) {
	s := w.Settings()
	num := func(k string) float64 { return pty.Num(s, "token_saving", "bg_task_check", k) }
	low, high := num("idle_minutes")*60, num("idle_minutes_max")*60
	msg := tasks.JSTrim(pty.Str(s, "token_saving", "bg_task_check", "message"))
	if msg == "" {
		msg = "check the background task"
	}
	injectOnly := pty.Bool(s, "token_saving", "bg_task_check", "inject_only")
	notify := pty.Bool(s, "token_saving", "bg_task_check", "notification")
	cw := w.closeWindow(s)
	fenced := w.fence()
	now := nowSec()
	live := w.PTY.LiveRunIDs()
	nudged := 0
	for _, runID := range live {
		c := w.candidate(runID, now, cw)
		if c == nil || c.willClose || c.run.BgTaskAt == nil {
			continue
		}
		if !(low > 0 && c.idleSec >= low && c.idleSec <= high) {
			continue
		}
		blocked := fenced(runID)
		if w.Queue != nil && w.Queue.ParkedOnBgTask(runID) {
			blocked = w.PTY.GetBufferState(runID).InputLocked
		}
		if blocked || (w.AutoStartBusy != nil && w.AutoStartBusy(c.run.TaskID)) {
			continue
		}
		if w.Wake != nil {
			opts := WakeOpts{Rule: "bg_task_check", TaskID: c.run.TaskID, Prompt: msg, Reason: "checking background task",
				InjectOnly: injectOnly, Notify: notify}
			go func() {
				if !w.Wake(opts) {
					log.Printf("[auto-check-bg] wake did not deliver for runId=%d", runID)
				}
			}()
		}
		_ = w.Runs.SetTokenSavingActed(runID, c.lastActivityAt)
		nudged++
		logOr(logf, fmt.Sprintf("nudge #%d (task %d, idle %dm)", runID, c.run.TaskID, int(math.Round(c.idleSec/60))))
	}
	logOr(logf, fmt.Sprintf("auto-nudge swept %d live session(s): %d nudged", len(live), nudged))
}
