// Package host assembles the live-terminal subsystem — the daemon client, the managed-run manager,
// the message queue, the shells, chats and aux panes, the background-task and subagent stores — and
// mounts every route it owns: /api/v2/{terminals,chats,aux-sessions}, the run terminal routes, the
// task background-tasks/subagents reads, the terminal WebSocket, /api/aux-hooks and
// /api/internal/restore. The server wires it with one Mount call.
package host

import (
	"context"
	"database/sql"
	"log"
	"net/http"

	"github.com/Ppvnx/StackBoard_Server/internal/auxsession"
	"github.com/Ppvnx/StackBoard_Server/internal/bgtasks"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/chat"
	"github.com/Ppvnx/StackBoard_Server/internal/daemon"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/hooks"
	"github.com/Ppvnx/StackBoard_Server/internal/ledger"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/platform"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/subagents"
	"github.com/Ppvnx/StackBoard_Server/internal/terminal"
)

// Deps is what the subsystem needs from the rest of the host. DB and Settings are required.
type Deps struct {
	DB       *sql.DB
	Bus      *bus.Bus // nil = bus.Default
	Settings func() settings.Settings

	// Standalone: Go owns session lifecycle — run the cold-start sweep once and re-attach the
	// daemon's sessions at boot. Never with a TypeScript upstream: it would mark every live session
	// killed under the host that owns them.
	Standalone bool

	// Optional seams into subsystems ported elsewhere (nil skips them; see pty.Deps, pty.StartDeps
	// and pty.Harness).
	Harness             *pty.Harness
	Start               pty.StartDeps // start()'s seams: createRun, MCP servers, hooks file, harness builders…
	SetIdleClosed       func(taskID int64, closed bool)
	Queue               pty.QueueStore                                                   // tasks' queue storage; nil leaves the message queue out
	Working             func(runID int64) bool                                           // agent-driver's working heartbeat
	Relaunch            func(taskID int64, resumeTitle, autoTitle string) (int64, error) // nil = Runs.Start
	Notify              func(pty.Notification)
	RunWorking          func(runID int64, working bool)
	ExtendWorking       func(runID int64)
	ParkStuck           func(taskID int64, detail string)
	ClearTask           func(taskID, runID int64) bool // /stackboard_clear (pty.Deps.ClearTask)
	ConversationCleared func(taskID, runID int64)      // an agy/cursor/opencode /clear (pty.Deps.ConversationCleared)
	TaskName            func(taskID int64) string
	TitleFor            func(taskID int64) string
	TraceTurns          func(hooks.Trace) // a pi or Codex pane's Langfuse send (auxsession.Deps.TraceTurns)
	// AfterReattach runs once the managed runs are re-attached (the orchestrator keepers).
	AfterReattach func()
}

// Host is the mounted subsystem.
type Host struct {
	Daemon    *daemon.Client
	Runs      *pty.Manager
	Queue     *pty.Queue
	Shells    *terminal.Manager
	Chats     *chat.Manager
	Aux       *auxsession.Manager
	BgTasks   *bgtasks.Store
	Subagents *subagents.Store
}

// Mount builds the subsystem and registers its routes on mux.
func Mount(mux *http.ServeMux, d Deps) *Host {
	b := d.Bus
	if b == nil {
		b = bus.Default
	}
	platform.ScrubProcessEnv() // nesting markers must never reach a spawn env
	h := &Host{Daemon: daemon.NewClient(paths.PtySock())}
	h.BgTasks = &bgtasks.Store{DB: d.DB, Bus: b}
	h.Subagents = &subagents.Store{DB: d.DB, Bus: b}
	h.Runs = pty.New(pty.Deps{DB: d.DB, Bus: b, Daemon: h.Daemon, Settings: d.Settings, Relaunch: d.Relaunch,
		Notify: d.Notify, RunWorking: d.RunWorking, ExtendWorking: d.ExtendWorking, ParkStuck: d.ParkStuck, ClearTask: d.ClearTask,
		ConversationCleared: d.ConversationCleared,
		TaskName:            d.TaskName, TitleFor: d.TitleFor, SetIdleClosed: d.SetIdleClosed, Start: d.Start, Harness: d.Harness,
		SettleRun: func(taskID int64) {
			h.BgTasks.Reconcile(taskID, nil, "")
			h.Subagents.Settle(taskID)
		}})
	if d.Queue != nil {
		h.Queue = pty.NewQueue(h.Runs, d.Queue, d.Working)
		h.Queue.Install()
	}
	h.Shells = terminal.New(d.DB)
	h.Chats = chat.New(chat.Deps{DB: d.DB, Bus: b, Settings: d.Settings, Harness: d.Harness, Daemon: h.Daemon})
	h.Aux = auxsession.New(auxsession.Deps{DB: d.DB, Bus: b, Settings: d.Settings, Daemon: h.Daemon, Harness: d.Harness,
		TraceTurns: d.TraceTurns})

	h.Shells.Register(mux)
	h.Chats.Register(mux)
	h.Aux.Register(mux)
	h.Aux.RegisterHooks(mux, h.Chats)
	h.BgTasks.Register(mux)
	h.Subagents.Register(mux)
	sources := map[string]terminal.Source{"runs": h.Runs.Source(), "aux-sessions": h.Aux, "chats": h.Chats, "terminals": h.Shells}
	terminal.RegisterWS(mux, sources)
	h.Runs.RegisterRestore(mux, h.afterReattach(d.AfterReattach), h.reattachAux, h.Chats.ReattachAll)

	if d.Standalone {
		if err := db.ColdStartSweep(context.Background(), d.DB); err != nil {
			log.Printf("[pty] cold-start sweep: %v", err)
		}
		h.Chats.HoldForReattach()                                                            // a chat started before its predecessor is re-attached would be a second one
		h.Runs.Restore(h.afterReattach(d.AfterReattach), h.reattachAux, h.Chats.ReattachAll) // the boot re-attach
	}
	return h
}

func (h *Host) reattachAux() { h.Aux.ReattachAll() }

func (h *Host) afterReattach(extra func()) func() {
	return func() {
		if h.Queue != nil {
			h.Queue.RearmAll()
		}
		if extra != nil {
			extra()
		}
	}
}

// Local is the PTYs this host names itself (chats — on the daemon — and shells), for the Activity Monitor
// (ledger.Deps.Local; ledger.Deps.DaemonPID is h.Daemon.DaemonPID).
func (h *Host) Local() []ledger.LocalSession {
	return append(h.Chats.Activity(), h.Shells.Activity()...)
}
