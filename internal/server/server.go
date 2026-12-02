// Package server assembles the host's HTTP handler.
//
// The port from TypeScript is a strangler: a route registered on the mux is served by Go; any other
// request — a path nobody ported, or a method a ported path does not have yet — is forwarded to the
// TypeScript host (Config.Upstream). Cutover is the day the conformance suite passes with no upstream.
package server

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/auth"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/columns"
	"github.com/Ppvnx/StackBoard_Server/internal/contract"
	"github.com/Ppvnx/StackBoard_Server/internal/customtabs"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/extras"
	"github.com/Ppvnx/StackBoard_Server/internal/folders"
	"github.com/Ppvnx/StackBoard_Server/internal/ledger"
	"github.com/Ppvnx/StackBoard_Server/internal/notes"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/presets"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/realtime"
	"github.com/Ppvnx/StackBoard_Server/internal/repos"
	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/supervisor"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
	"github.com/Ppvnx/StackBoard_Server/internal/terminal/host"
	"github.com/Ppvnx/StackBoard_Server/internal/toolbox"
	"github.com/Ppvnx/StackBoard_Server/internal/version"
	"github.com/Ppvnx/StackBoard_Server/internal/worktrees"
)

type Config struct {
	// Upstream is the TypeScript host's base URL. Empty: standalone — nothing is forwarded, unported
	// routes 404 and Go owns every route it has, writes included.
	Upstream string
	// Port is the public port (it names the restart pipe on Windows).
	Port string
}

// upstreamOwned are routes Go has but leaves to the TypeScript host while one is behind it:
//   - settings.json writes — TS's in-process writers (builtin:jira-sync, …) and the PATCH side effects
//     (nudgeRunMeta, syncNag) have no Go owner yet, and two writers lose writes (one-writer rule);
//   - both event streams — every emitter still lives in TS — and sign-in requests, which clients
//     learn of only through GET /api/v2/events.
//
// Standalone (no upstream) Go serves them all. Keys are patterns exactly as registered.
var upstreamOwned = map[string]bool{
	"PATCH /api/v2/settings":                true,
	"POST /api/v2/setup/presets/{id}/apply": true,
	"POST /api/v2/setup/presets/{id}/repos": true,
	"POST /api/v2/agents":                   true,
	"PATCH /api/v2/agents/{id}":             true,
	"DELETE /api/v2/agents/{id}":            true,
	"POST /api/v2/launchers":                true,
	"PATCH /api/v2/launchers/{name}":        true,
	"DELETE /api/v2/launchers/{name}":       true,
	"GET /api/events/stream":                true,
	"GET /api/v2/events":                    true,
	"GET /api/v2/auth/requests":             true,
	"POST /api/v2/auth/requests":            true,
	"GET /api/v2/auth/requests/{id}":        true,
	"POST /api/v2/auth/requests/{id}":       true,
}

// selfChecked are the routes whose handler parses its body exactly as the TS host's zod schema does
// (issue paths, order and messages, trimming, stripping), each golden-tested against zod: the contract
// leaves their bodies to them and checks only their responses. A port that does not hand-port its
// body schema stays off this list and gets the contract's validation.
var selfChecked = []string{
	"PATCH /api/v2/settings",
	"POST /api/v2/setup/presets/{id}/repos",
	"POST /api/v2/agents",
	"PATCH /api/v2/agents/{id}",
	"POST /api/v2/launchers",
	"PATCH /api/v2/launchers/{name}",
	"POST /api/v2/auth/tokens",
	"POST /api/v2/auth/requests",
	"POST /api/v2/auth/requests/{id}",
	"POST /api/v2/host/restart",
}

// New returns the host's handler: the token gate in front of everything, then the ported routes
// (validated against the wire contract), then the strangler proxy. Every on-disk location comes from
// internal/paths, so the STACKBOARD_* overrides isolate it.
func New(cfg Config) (http.Handler, error) {
	var fwd http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.WriteError(w, api.NotFound(r.URL.Path))
	})
	if cfg.Upstream != "" {
		u, err := url.Parse(cfg.Upstream)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return nil, fmt.Errorf("upstream %q is not an absolute URL", cfg.Upstream)
		}
		p := httputil.NewSingleHostReverseProxy(u)
		p.FlushInterval = -1 // SSE (/api/events/stream, GET /api/v2/events) must stream, never buffer
		fwd = p              // WebSocket upgrades (the terminals) pass through ReverseProxy as-is
	}

	sqlDB, err := db.Open(paths.DB())
	if err != nil {
		return nil, fmt.Errorf("db: %w", err)
	}
	store, err := settings.Open(paths.Settings(), settings.Options{Hooks: agentHooks()})
	if err != nil {
		return nil, err
	}
	if cfg.Upstream == "" { // pruneLegacySettingsFromDisk is a write: only the one settings writer runs it
		if err := store.PruneLegacy(); err != nil {
			log.Printf("[settings] prune legacy: %v", err)
		}
	}
	tokens := auth.NewTokens(paths.AuthTokens())

	standalone := cfg.Upstream == ""
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v2/healthz", api.Handle(func(*http.Request) (any, error) {
		return map[string]any{"ok": true, "server": "go"}, nil
	}))
	settings.Register(mux, store, settings.RouteOptions{})
	columns.Register(mux)
	agents.Register(mux, agentDeps(store))
	realtime.Register(mux, realtime.Config{Bus: bus.Default, Tasks: realtime.SQLTasks(sqlDB)})
	auth.Register(mux, tokens)
	auth.RegisterSignIn(mux, auth.NewSignIns(tokens, bus.Default))
	supervisor.Register(mux, cfg.Port)

	// The core REST leaves.
	wd, _ := os.Getwd()
	version.Register(mux, wd)
	customtabs.Register(mux, store)
	extras.Register(mux, sqlDB)
	toolbox.Register(mux, &toolbox.SetupTokens{})

	// The task model, the repo registry, the workspaces and the run store. Sessions and the hooks
	// that need the PTY host are filled in once it is mounted (nothing reads them before New returns).
	ts := &tasks.Service{DB: sqlDB, Bus: bus.Default, Settings: store}
	rs := &repos.Store{DB: sqlDB, Invalidate: ts.InvalidateCache}
	wt := &worktrees.Service{DB: sqlDB, Repos: rs, Settings: store, Invalidate: ts.InvalidateCache}
	ts.Worktrees = wt
	runStore := &runs.Store{DB: sqlDB}
	presets.Register(mux, &presets.Service{Store: store, Repos: rs})
	if standalone {
		if pruned, err := rs.PruneMissing(); err != nil {
			log.Printf("[repos] prune missing: %v", err)
		} else if len(pruned) > 0 {
			log.Printf("[repos] pruned %d repo(s) whose directory is gone", len(pruned))
		}
	}

	// The live-terminal subsystem: the PTY manager is constructed ONCE, here. Standalone, Go owns
	// session lifecycle — Mount runs db.ColdStartSweep once, then the boot re-attach.
	h := host.Mount(mux, host.Deps{
		DB: sqlDB, Bus: bus.Default, Settings: store.Get, Standalone: standalone,
		Start: startDeps(ts, runStore),
		Queue: queueStore{ts},
		SetIdleClosed: func(taskID int64, closed bool) {
			_ = ts.SetIdleClosed(context.Background(), taskID, closed)
		},
		TaskName: func(taskID int64) string {
			if t, err := ts.Get(context.Background(), taskID); err == nil {
				return ts.SessionDisplayName(t)
			}
			return ""
		},
		TitleFor: func(taskID int64) string {
			if t, err := ts.Get(context.Background(), taskID); err == nil {
				return tasks.SessionTitleFor(t)
			}
			return ""
		},
	})
	runStore.OnEnded = func(taskID int64) {
		h.BgTasks.Reconcile(taskID, nil, "")
		h.Subagents.Settle(taskID)
	}
	ledger.Register(mux, ledger.Deps{Local: h.Local, DaemonPID: h.Daemon.DaemonPID})

	runSvc := runs.New(runs.Deps{
		Runs: runStore, Worktrees: wt, Sessions: runSessions{h.Runs},
		MoveTask: func(taskID int64, column string) error {
			_, err := ts.Move(context.Background(), taskID, column)
			return err
		},
		Kickoff: func(taskID, runID int64, prompt string) {
			if _, err := ts.Enqueue(context.Background(), taskID, prompt); err != nil {
				log.Printf("[runs] kickoff for task %d: %v", taskID, err)
				return
			}
			h.Queue.DeliverKickoffNow(taskID, runID, true)
		},
		RenderText: func(data string, cols, rows int) (string, error) { return pty.RenderText(data, cols, rows), nil },
		Invalidate: ts.InvalidateCache,
	})
	ts.Sessions = taskSessions{h.Runs}
	ts.Hooks = tasks.Hooks{
		StartSession:        runSvc.StartSession,
		PendingFlushAt:      h.Queue.PendingFlushAt,
		ReconcileQueueFlush: h.Queue.Reconcile,
		FlushQueue:          h.Queue.Flush,
		DeliverKickoffNow:   func(taskID, runID int64) { h.Queue.DeliverKickoffNow(taskID, runID, true) },
		MarkInjectedPending: func(runID int64) { _ = runStore.MarkInjectedPending(runID) },
	}

	tasks.Register(mux, ts)
	folders.Register(mux, &folders.Store{DB: sqlDB, Bus: bus.Default, Tasks: ts})
	notes.Register(mux, &notes.Store{DB: sqlDB})
	repos.Register(mux, rs, nil) // nil: gh's own login (ghTokenForOwner is github-outbound's)
	worktrees.Register(mux, wt)
	worktrees.RegisterTaskGit(mux, wt, nil)
	runs.Register(mux, runSvc)

	served := contract.Handler(mux, selfChecked...)
	return auth.Gate(tokens, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h, pattern := mux.Handler(r)
		if pattern != "" && !(cfg.Upstream != "" && upstreamOwned[pattern]) {
			served.ServeHTTP(w, r)
			return
		}
		if cfg.Upstream == "" {
			if allow := methodNotAllowed(h, r); allow != "" {
				// A path Go serves, in a method it does not: Next's 405 (no body), plus the Allow it omits.
				w.Header().Set("Allow", allow)
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
		}
		fwd.ServeHTTP(w, r)
	})), nil
}

// methodNotAllowed is the Allow list when the mux matched r's path but no pattern takes its method,
// else "". h is what mux.Handler returned with no pattern: the mux's own 404 or 405 writer, which has
// no side effect, so running it into a recorder is how the two are told apart.
func methodNotAllowed(h http.Handler, r *http.Request) string {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusMethodNotAllowed {
		return ""
	}
	return rec.Header().Get("Allow")
}
