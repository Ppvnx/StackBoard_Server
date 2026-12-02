package spawn

import (
	"context"
	"encoding/json"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// IsOrchestratorChild is parseOrchestrator(raw)?.kind === "child": a card whose columns the
// orchestrator's dispatch owns.
func IsOrchestratorChild(raw *string) bool {
	if raw == nil || *raw == "" {
		return false
	}
	var o struct {
		Kind any `json:"kind"`
	}
	return json.Unmarshal([]byte(*raw), &o) == nil && o.Kind == "child"
}

// Fallback ceilings so a swap never wedges when the expected signal does not arrive.
const (
	waitTurn    = 10 * time.Minute // the current turn to finish before compacting
	waitCompact = 10 * time.Minute // /compact's summarization to finish
)

// Swapper is lib/launcher_swap.ts.
type Swapper struct {
	Bus      *bus.Bus
	PTY      *pty.Manager
	Tasks    *tasks.Service
	Runs     *runs.Store
	Settings func() settings.Settings
	Working  func() []int64 // workingRunIds
}

func (w *Swapper) agentSettings() *agents.Settings {
	as, err := agents.ParseSettings(settings.Stringify(w.Settings().Doc(), ""))
	if err != nil {
		return nil
	}
	return as
}

// nextRunEvent subscribes NOW (so the caller can arm it before triggering the action it waits on)
// and returns a wait that ends on the run's next `events`, or after timeout.
func (w *Swapper) nextRunEvent(events []string, runID int64, timeout time.Duration) func() {
	done := make(chan struct{}, 1)
	var offs []func()
	for _, e := range events {
		offs = append(offs, w.Bus.On(e, func(p any) {
			if r, ok := p.(bus.RunRef); ok && r.RunID == runID {
				select {
				case done <- struct{}{}:
				default:
				}
			}
		}))
	}
	return func() {
		select {
		case <-done:
		case <-time.After(timeout):
		}
		for _, off := range offs {
			off()
		}
	}
}

// CompactAndRestart is compact-then-swap (runs.Deps.CompactAndRestart): wait for the turn to end
// (run.idle), inject /compact and wait for it to finish (run.compacted, run.idle as a hedge), then
// restart — which resumes on the launcher already recorded. Input stays fenced on every mirrored
// terminal for the whole window; the restart's teardown releases it.
func (w *Swapper) CompactAndRestart(runID int64) {
	if !w.PTY.Alive(runID) {
		return
	}
	w.PTY.LockInput(runID, "Compacting & swapping launcher…")
	defer func() {
		if !w.PTY.Alive(runID) {
			w.PTY.UnlockInput(runID)
			return
		}
		if _, err := w.PTY.Restart(runID, ""); err != nil {
			w.PTY.UnlockInput(runID)
		}
	}()
	if w.Working != nil && slices.Contains(w.Working(), runID) {
		w.nextRunEvent([]string{bus.RunIdle}, runID, waitTurn)()
	}
	if !w.PTY.Alive(runID) {
		return
	}
	compacted := w.nextRunEvent([]string{bus.RunCompacted, bus.RunIdle}, runID, waitCompact)
	w.PTY.Write(runID, "/compact\r", false)
	compacted()
}

// ModelTierMatches: a reported model (haystack = lowercased "modelId modelName") matches a launcher's
// stored model by the whole id or its last path segment. An empty launcher model never matches.
func ModelTierMatches(hay, launcherModel string) bool {
	m := strings.ToLower(launcherModel)
	if m == "" {
		return false
	}
	tok := m[strings.LastIndex(m, "/")+1:]
	if tok == "" {
		tok = m
	}
	return strings.Contains(hay, m) || strings.Contains(hay, tok)
}

// launcherPin is the launcher a task effectively runs under: its own pin, or default_launcher (an
// unpinned task is the common case, and the default is routinely the waterfall alias).
func launcherPin(pin *string, as *agents.Settings) string {
	if pin != nil {
		return *pin
	}
	return as.DefaultLauncher
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// MaybeAdoptModelLauncher is maybeAdoptModelLauncher (runs.Deps.AdoptModel, the statusline's
// /api/runs/model): the user switched model with the TUI's /model on a FRESH session (nothing typed
// since spawn or /clear) — adopt the interactive launcher on the same provider that matches it and
// Stop-and-Switch onto it. No-op for an orchestrator session, a waterfall pin, or a model that
// already matches (which is also what stops the restart looping).
func (w *Swapper) MaybeAdoptModelLauncher(runID int64, modelID, modelName string) {
	r, _ := w.Runs.Get(runID)
	if r == nil || r.Status != "running" || runs.IsTransientRole(r.RoleOr()) {
		return
	}
	ctx := context.Background()
	t, _ := w.Tasks.Get(ctx, r.TaskID)
	if t == nil || t.LastUserPrompt != nil && *t.LastUserPrompt != "" || IsOrchestratorChild(t.Orchestrator) {
		return
	}
	as := w.agentSettings()
	if as == nil || as.WaterfallMember(launcherPin(t.LauncherName, as)) != nil {
		return
	}
	current, err := as.ResolveInteractiveLauncher(deref(t.LauncherName))
	if err != nil {
		return // no harness is on — nothing to adopt onto
	}
	hay := strings.ToLower(modelID + " " + modelName)
	for _, l := range as.Launchers {
		if l.Provider != current.Provider || !as.IsInteractiveLauncher(l) || !ModelTierMatches(hay, deref(l.Model)) {
			continue
		}
		if l.Name == current.Name {
			return
		}
		name := l.Name
		if err := w.Tasks.SetLauncher(ctx, r.TaskID, &name); err != nil {
			log.Printf("[launcher-swap] adopt %s for task %d: %v", name, r.TaskID, err)
			return
		}
		go func() { _, _ = w.PTY.Restart(runID, "") }()
		return
	}
}

// AnnounceWaterfallMoves re-announces (task.changed) every live task pinned to a WATERFALL, so the
// client raises — or drops — its launcher-swap overlay. Writes nothing; restarting stays the
// user's click.
func (w *Swapper) AnnounceWaterfallMoves() {
	as := w.agentSettings()
	if as == nil {
		return
	}
	ctx := context.Background()
	for _, runID := range w.PTY.LiveRunIDs() {
		r, _ := w.Runs.Get(runID)
		if r == nil || r.Status != "running" || runs.IsTransientRole(r.RoleOr()) {
			continue
		}
		t, _ := w.Tasks.Get(ctx, r.TaskID)
		if t == nil || as.WaterfallMember(launcherPin(t.LauncherName, as)) == nil {
			continue
		}
		// Both ways: a waterfall resolving BACK onto the running launcher must clear the overlay it
		// raised, or the client sits on a stale launcher_resolved until some unrelated edit.
		// ponytail: announces every waterfall run per usage.changed; diff against the last resolution if that gets noisy.
		w.Bus.Emit(bus.TaskChanged, bus.TaskRef{TaskID: r.TaskID})
	}
}

// InstallWaterfallFailover subscribes AnnounceWaterfallMoves to usage.changed (a boot subscriber,
// installed once). Returns the unsubscribe.
func (w *Swapper) InstallWaterfallFailover() func() {
	return w.Bus.On(bus.UsageChanged, func(any) {
		defer func() {
			if err := recover(); err != nil {
				log.Printf("[waterfall] failover announce failed: %v", err)
			}
		}()
		w.AnnounceWaterfallMoves()
	})
}
