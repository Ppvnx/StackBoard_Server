package pty

import (
	"net/http"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/terminal"
)

// ── the `runs` WebSocket family (terminal.Source) ─────────────────────────

// State is the seed for a run: never nil (an unknown or dead run seeds running:false).
func (m *Manager) State(id int64) *terminal.State {
	b := m.GetBufferState(id)
	return &terminal.State{Data: b.Data, Offset: b.Offset, Running: b.Running, Cols: b.Cols, Rows: b.Rows,
		Fullscreen: b.Fullscreen, ScrollSensitivity: b.ScrollSensitivity, InputLocked: b.InputLocked, LockReason: b.LockReason}
}

// Ensure retries a failed re-attach seed before the seed is read.
func (m *Manager) Ensure(id int64) { m.EnsureSeeded(id) }

// Subscribe follows the run's coalesced pty.data (carrying daemon offsets, which may overlap the
// seed) and its exit (run.lifecycle with a non-running status).
func (m *Manager) Subscribe(id int64, onChunk func(terminal.Chunk), onExit func(string)) func() {
	offData := m.d.Bus.On(bus.PtyData, func(p any) {
		if c, ok := p.(bus.PtyDataPayload); ok && c.RunID == id {
			onChunk(terminal.Chunk{Data: c.Data, Offset: c.Offset})
		}
	})
	offLife := m.d.Bus.On(bus.RunLifecycle, func(p any) {
		if c, ok := p.(bus.RunLifecyclePayload); ok && c.RunID == id && c.Status != "running" {
			onExit(c.Status)
		}
	})
	return func() { offData(); offLife() }
}

// SubscribeLock follows the run's input fence.
func (m *Manager) SubscribeLock(id int64, onLock func(bool, string)) func() {
	return m.d.Bus.On(bus.RunInputLocked, func(p any) {
		if c, ok := p.(bus.RunInputLockedPayload); ok && c.RunID == id {
			onLock(c.Locked, c.Reason)
		}
	})
}

// Source adapts the manager to terminal.Source (Write there is the user's keystrokes).
func (m *Manager) Source() terminal.Source { return runSource{m} }

type runSource struct{ *Manager }

func (s runSource) Write(id int64, data string)     { s.Manager.Write(id, data, true) }
func (s runSource) Resize(id int64, cols, rows int) { s.Manager.Resize(id, cols, rows) }

// The run terminal routes themselves (legacy /api/runs/{id}/{buffer,feedback} and
// /api/v2/runs/{id}/{buffer,feedback,resize,stop,restart,uploads}) are internal/runs' (workspaces-git),
// over this manager through its Sessions adapter: Alive, IsStopping, Cwd, RemoteHost,
// LiveRunIDForTask, LiveRunIDs, Stop, Restart, Write, WriteAndSubmit, Resize, EnsureSeeded +
// GetBufferState, and RenderText for ?format=text.

// OK is the {ok:true} answer.
var OK = terminal.OK

// RegisterRestore mounts POST /api/internal/restore: the boot path, which the test harness also
// calls to make the host adopt a daemon session it seeded. Idempotent; the re-attach is
// fire-and-forget (the caller polls the buffer), so it answers at once. steps are the other
// families' re-attaches (aux panes), run beside the managed runs'.
func (m *Manager) RegisterRestore(mux *http.ServeMux, after func(), steps ...func()) {
	mux.HandleFunc("POST /api/internal/restore", func(w http.ResponseWriter, r *http.Request) {
		m.Restore(after, steps...)
		api.WriteJSON(w, http.StatusOK, OK)
	})
}

// Restore re-attaches the managed runs (then runs after — the queue rearm and keepers) and every
// step, in the background.
func (m *Manager) Restore(after func(), steps ...func()) {
	go func() {
		m.ReattachAll()
		if after != nil {
			after()
		}
	}()
	for _, s := range steps {
		go s()
	}
}
