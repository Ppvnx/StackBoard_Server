// Package server assembles the host's HTTP handler.
//
// The port from TypeScript is a strangler: a route registered on the mux is served by Go; any other
// request — a path nobody ported, or a method a ported path does not have yet — is forwarded to the
// TypeScript host (Config.Upstream). Cutover is the day the conformance suite passes with no upstream.
package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"

	"github.com/Ppvnx/StackBoard_Server/internal/actionitems"
	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/auth"
	"github.com/Ppvnx/StackBoard_Server/internal/autocompact"
	"github.com/Ppvnx/StackBoard_Server/internal/autostart"
	"github.com/Ppvnx/StackBoard_Server/internal/boot"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/columns"
	"github.com/Ppvnx/StackBoard_Server/internal/contract"
	"github.com/Ppvnx/StackBoard_Server/internal/cron"
	"github.com/Ppvnx/StackBoard_Server/internal/customtabs"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/extras"
	"github.com/Ppvnx/StackBoard_Server/internal/flows"
	"github.com/Ppvnx/StackBoard_Server/internal/flows/morningwarm"
	"github.com/Ppvnx/StackBoard_Server/internal/folders"
	"github.com/Ppvnx/StackBoard_Server/internal/github"
	"github.com/Ppvnx/StackBoard_Server/internal/harness/launch"
	"github.com/Ppvnx/StackBoard_Server/internal/hooks"
	"github.com/Ppvnx/StackBoard_Server/internal/judge"
	"github.com/Ppvnx/StackBoard_Server/internal/ledger"
	"github.com/Ppvnx/StackBoard_Server/internal/manager"
	"github.com/Ppvnx/StackBoard_Server/internal/managerctx"
	"github.com/Ppvnx/StackBoard_Server/internal/mcp"
	"github.com/Ppvnx/StackBoard_Server/internal/nag"
	"github.com/Ppvnx/StackBoard_Server/internal/notes"
	"github.com/Ppvnx/StackBoard_Server/internal/notify"
	"github.com/Ppvnx/StackBoard_Server/internal/oneshot"
	"github.com/Ppvnx/StackBoard_Server/internal/orchestrator"
	"github.com/Ppvnx/StackBoard_Server/internal/outbound"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/pract"
	"github.com/Ppvnx/StackBoard_Server/internal/prcomments"
	"github.com/Ppvnx/StackBoard_Server/internal/presets"
	"github.com/Ppvnx/StackBoard_Server/internal/priority"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/realtime"
	"github.com/Ppvnx/StackBoard_Server/internal/remote"
	"github.com/Ppvnx/StackBoard_Server/internal/repos"
	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/scheduled"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/spawn"
	"github.com/Ppvnx/StackBoard_Server/internal/ssh"
	"github.com/Ppvnx/StackBoard_Server/internal/supervisor"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
	"github.com/Ppvnx/StackBoard_Server/internal/terminal"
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
	// Addr is the listen address (serve's --addr): where every session's hooks and MCP calls reach
	// this host (HOOK_BASE_URL). "" = ":" + Port.
	Addr string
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
	// The session hook sinks: the TS host owns sessions while it is behind us.
	"POST /api/agent-hooks/{event}": true,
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
//
// Standalone, the boot-time subscribers (internal/boot: notification listeners, Auto Start, the flow
// engine, orchestrator dispatch and its monitor, the waterfall failover, the gh warm-up and — last —
// the ONE cron scheduler) are installed once, after the PTY host has started its re-attach. With a
// TypeScript host behind us they are not: that host owns sessions, schedules and dispatch.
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
	ctx := context.Background()
	// HOOK_BASE_URL: every spawn (the boot re-attach's included) reaches this host at its listen address.
	addr := cfg.Addr
	if addr == "" {
		addr = ":" + cfg.Port
	}
	ApplyHookBase(addr)

	// The task model, the repo registry, the workspaces and the run store. Sessions and the hooks
	// that need the PTY host are filled in once it is mounted (nothing reads them before New returns).
	ts := &tasks.Service{DB: sqlDB, Bus: bus.Default, Settings: store}
	rs := &repos.Store{DB: sqlDB, Invalidate: ts.InvalidateCache}
	wt := &worktrees.Service{DB: sqlDB, Repos: rs, Settings: store, Invalidate: ts.InvalidateCache}
	ts.Worktrees = wt
	runStore := &runs.Store{DB: sqlDB}

	// The notification hub and the nag loop: every subsystem below files through notify.Create.
	nagSvc := &nag.Service{DB: sqlDB, Bus: bus.Default, Settings: store.Get}
	hub := &notify.Service{DB: sqlDB, Bus: bus.Default, Settings: store.Get, Tasks: ts, Nag: nagSvc,
		OneshotStreak: func() (int, *string, string) {
			st, err := oneshot.FailureStreak(context.Background(), sqlDB)
			if err != nil || st.AgentID == nil {
				return int(st.Failures), st.Reason, ""
			}
			return int(st.Failures), st.Reason, *st.AgentID
		}}
	notify.Use(hub)
	cache := &autocompact.Cache{Bus: bus.Default}
	var liveRuns func() []int64 // set once the PTY host is mounted

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v2/healthz", api.Handle(func(*http.Request) (any, error) {
		return map[string]any{"ok": true, "server": "go"}, nil
	}))
	settings.Register(mux, store, settings.RouteOptions{OnPatched: func(prev settings.Settings, next, body *settings.Obj) {
		nagSvc.SettingsPatched(prev, next, body)
		if liveRuns == nil || !spawn.Changed(prev.Doc(), next) {
			return
		}
		for _, id := range liveRuns() { // nudgeRunMeta: the run's restart badge is recomputed client-side
			if r, _ := runStore.Get(id); r != nil {
				cache.NudgeRunMeta(id, r.TaskID)
			}
		}
	}})
	columns.Register(mux)
	agents.Register(mux, agentDeps(store))
	realtime.Register(mux, realtime.Config{Bus: bus.Default, Tasks: realtime.SQLTasks(sqlDB), NagState: nagSvc.State})
	auth.Register(mux, tokens)
	auth.RegisterSignIn(mux, auth.NewSignIns(tokens, bus.Default))
	supervisor.Register(mux, cfg.Port)

	// The core REST leaves.
	wd, _ := os.Getwd()
	version.Register(mux, wd)
	customtabs.Register(mux, store)
	extras.Register(mux, sqlDB)
	toolbox.Register(mux, &toolbox.SetupTokens{})

	presets.Register(mux, &presets.Service{Store: store, Repos: rs})
	if standalone {
		if pruned, err := rs.PruneMissing(); err != nil {
			log.Printf("[repos] prune missing: %v", err)
		} else if len(pruned) > 0 {
			log.Printf("[repos] pruned %d repo(s) whose directory is gone", len(pruned))
		}
	}

	// The generated --settings files (hooks, statusline, reset env) and the pane harness: the hooks
	// family for chats, aux panes and the Manager pool, plus agy's and pi's unmanaged launch parts.
	exe, _ := os.Executable()
	hookWriter := &hooks.Writer{Dir: filepath.Dir(paths.DB()), Exe: exe, HooksDir: paths.HooksDir(paths.Root()), GOOS: runtime.GOOS}
	harness := launch.Unmanaged(&pty.Harness{HooksConfig: hookWriter.PaneHooksConfig})
	sd := startDeps(ts, runStore)
	sd.SpawnSnapshot = spawn.Snapshot
	sd.HooksFile = func(l agents.EffectiveLauncher, s settings.Settings, taskID int64, role string) string {
		enabled := true
		if t, _ := ts.Get(context.Background(), taskID); t != nil {
			enabled = tasks.AutoCompactEnabledFor(t)
		}
		idle := autocompact.IdleCompactBlockReason(sqlDB, s, role, enabled) == ""
		return hookWriter.Session(s, hooks.BuildResetEnv(l), idle)
	}

	// The Manager pool: in-process PTYs, served on the terminal WebSocket as the "manager" family.
	pool := manager.New(manager.Deps{DB: sqlDB, Bus: bus.Default, Settings: store.Get, Harness: harness,
		MarkUnread:          func(id int64) { hub.MarkUnread(context.Background(), id) },
		ClearManagerVerdict: func(taskID int64) { _ = ts.ClearManagerVerdict(context.Background(), taskID) }})

	// The live-terminal subsystem: the PTY manager is constructed ONCE, here. Standalone, Go owns
	// session lifecycle — Mount runs db.ColdStartSweep once, then the boot re-attach. The orchestrator
	// keepers sync after that re-attach, so it waits for the orchestrator built below.
	var sink *hooks.Sink
	var orch *orchestrator.Orchestrator
	orchReady := make(chan struct{})
	h := host.Mount(mux, host.Deps{
		DB: sqlDB, Bus: bus.Default, Settings: store.Get, Standalone: standalone,
		Harness:       harness,
		Start:         sd,
		Queue:         queueStore{ts},
		Working:       func(runID int64) bool { return slices.Contains(ts.WorkingRunIDs(), runID) },
		RunWorking:    func(runID int64, working bool) { ts.MarkRunWorking(context.Background(), runID, working) },
		ExtendWorking: ts.ExtendRunWorking,
		ParkStuck: func(taskID int64, detail string) {
			if sink != nil {
				sink.SurfaceStop(taskID, detail, "auto")
			}
		},
		Notify: func(n pty.Notification) {
			notify.Create(context.Background(), notify.Opts{Category: n.Type, TaskID: deref(n.TaskID), RunID: deref(n.RunID), Title: n.Title})
		},
		ManagerPool:   pool.Source(),
		AfterReattach: func() { <-orchReady; orch.AfterReattach() },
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
	liveRuns = h.Runs.LiveRunIDs
	runStore.OnEnded = func(taskID int64) {
		h.BgTasks.Reconcile(taskID, nil, "")
		h.Subagents.Settle(taskID)
	}
	ledger.Register(mux, ledger.Deps{Local: func() []ledger.LocalSession { return append(h.Local(), pool.Activity()...) },
		DaemonPID: h.Daemon.DaemonPID})

	// Auto Start: wake a task's session with a prompt; the Manager pool's dispatch.
	as := autostart.New(autostart.Deps{Bus: bus.Default, Settings: store.Get, Tasks: ts, Runs: runStore,
		Sessions: h.Runs, Queue: h.Queue, Pool: pool,
		Working: func(runID int64) bool { return slices.Contains(ts.WorkingRunIDs(), runID) },
		CascadeManaged: func(t *tasks.Task) bool {
			return orch != nil && orch.IsCascadeManagedCard(t.Orchestrator, t.JiraParentKey)
		},
		Notify: func(ctx context.Context, n pty.Notification) {
			notify.Create(ctx, notify.Opts{Category: n.Type, TaskID: deref(n.TaskID), RunID: deref(n.RunID), Title: n.Title})
		},
		MarkRead:    func(id int64) { hub.MarkRead(context.Background(), id) },
		UnreadCount: func() int64 { return hub.UnreadCount(context.Background()) },
	})
	actionWake := func(ctx context.Context, taskID int64, prompt, reason string) error {
		as.Wake(ctx, autostart.WakeOpts{Rule: "action_item", TaskID: taskID, AutoRestartPty: true, Prompt: prompt, Reason: reason})
		return nil
	}

	swapper := &spawn.Swapper{Bus: bus.Default, PTY: h.Runs, Tasks: ts, Runs: runStore, Settings: store.Get, Working: ts.WorkingRunIDs}
	pushDropped := func(host, cwd string, files []remote.File) ([]string, error) {
		return remote.PushDroppedFiles(host, cwd, files)
	}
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
		RestartFor:        func(snap *string) []string { return spawn.RestartFor(snap, store.Get()) },
		CompactAndRestart: swapper.CompactAndRestart,
		RenderText:        func(data string, cols, rows int) (string, error) { return pty.RenderText(data, cols, rows), nil },
		PushDroppedFiles: func(host, cwd string, files []runs.DroppedFile) ([]string, error) {
			fs := make([]remote.File, len(files))
			for i, f := range files {
				fs[i] = remote.File(f)
			}
			return pushDropped(host, cwd, fs)
		},
		ManagerVoided: pool.IsVoidedRequest,
		ManagerActed:  pool.MarkActed,
		AdoptModel:    swapper.MaybeAdoptModelLauncher,
		Invalidate:    ts.InvalidateCache,
		NudgeRunMeta:  cache.NudgeRunMeta,
	})
	terminal.PushDroppedFiles = func(host, cwd string, files []terminal.DroppedFile) ([]string, error) {
		fs := make([]remote.File, len(files))
		for i, f := range files {
			fs[i] = remote.File(f)
		}
		return pushDropped(host, cwd, fs)
	}
	ts.Sessions = taskSessions{h.Runs}
	ts.Hooks = tasks.Hooks{
		StartSession:        runSvc.StartSession,
		PendingFlushAt:      h.Queue.PendingFlushAt,
		ReconcileQueueFlush: h.Queue.Reconcile,
		FlushQueue:          h.Queue.Flush,
		DeliverKickoffNow:   func(taskID, runID int64) { h.Queue.DeliverKickoffNow(taskID, runID, true) },
		MarkInjectedPending: func(runID int64) { _ = runStore.MarkInjectedPending(runID) },
		ManagerVoided:       pool.IsVoidedRequest,
		ManagerActed:        pool.MarkActed,
		ManagerSessionID:    pool.SessionID,
		PreemptManagers:     pool.PreemptForUserAction,
		WakeScheduled:       as.WakeScheduled,
	}

	// One-shot model calls (the Judge, the groomer, every oneshot agent) and the agent MCP routes.
	oneshot.Init(oneshot.Deps{DB: sqlDB, Bus: bus.Default, Settings: store.Get})

	// The orchestrator: projects, the stage agents' /api/mcp/* tools and ONE serial dispatcher. Its
	// blocker hooks must be on ts.Hooks before tasks.Register (they gate /api/v2/cards/*).
	orch = orchestrator.New(orchestrator.Deps{DB: sqlDB, Bus: bus.Default, Settings: store, Tasks: ts, Repos: rs,
		Worktrees: wt, Runs: runStore, Sessions: h.Runs, Kickoff: h.Queue, FetchJiraIssue: ts.Hooks.FetchJiraIssue,
		GHToken: github.TokenForOwner,
		Notify: func(n orchestrator.Notification) {
			notify.Create(context.Background(), notify.Opts{Category: n.Type, TaskID: n.TaskID, Title: n.Title})
		},
		OneShot: func(ctx context.Context, q orchestrator.OneShotRequest) (string, error) {
			return oneshot.Default().RunText(ctx, q.User, oneshot.Opts{AgentID: q.AgentID, TaskID: q.TaskID, System: q.System,
				MaxTokens: q.MaxTokens, Timeout: q.Timeout, Launcher: q.Launcher})
		},
		RunText: func(runID int64) string {
			h.Runs.EnsureSeeded(runID)
			st := h.Runs.GetBufferState(runID)
			return pty.RenderText(st.Data, st.Cols, st.Rows)
		},
	})
	close(orchReady)
	if standalone { // the TS host's dispatcher owns projects while it is behind us
		orch.TaskHooks(&ts.Hooks)
		orchestrator.Register(mux, orch)
	}

	tasks.Register(mux, ts)
	folders.Register(mux, &folders.Store{DB: sqlDB, Bus: bus.Default, Tasks: ts})
	notes.Register(mux, &notes.Store{DB: sqlDB})
	repos.Register(mux, rs, github.TokenForOwner)
	worktrees.Register(mux, wt)
	worktrees.RegisterTaskGit(mux, wt, github.TokenForOwner)
	runs.Register(mux, runSvc)
	ssh.Register(mux)
	judge.ReadRemoteTail = ssh.ReadRemoteFileTail
	oneshot.Register(mux, sqlDB)
	mcp.RegisterRoutes(mux, mcp.RouteDeps{Tasks: ts, Runs: runStore}) // Slack: slack-jira-people's, not ported
	if standalone {
		pool.Register(mux) // /api/v2/manager*, /api/v2/manager-runs*, POST /api/manager-hooks/{event}
	}

	// The notification hub's routes, the nag loop.
	notify.Register(mux, hub)
	nag.Register(mux, nagSvc)

	// github-outbound: the PR door, the review buffers, the poller and the read-only reviewer.
	reviews := &github.ReviewTasks{DB: sqlDB, Tasks: ts, Runs: runStore, Repos: rs, Settings: store.Get,
		StartSession: func(taskID int64, o github.SessionOpts) (int64, error) {
			return h.Runs.Start(taskID, pty.StartOpts{AutoTitle: o.AutoTitle, AppendSystemPrompt: o.AppendSystemPrompt,
				ExtraMcpIDs: o.ExtraMcpIDs, LauncherName: o.LauncherName, Role: "pr_review"})
		},
		DeliverKickoffNow: func(taskID, runID int64) { h.Queue.DeliverKickoffNow(taskID, runID, true) },
		LiveRun: func(taskID int64) (int64, bool) {
			id := h.Runs.LiveRunIDForTask(taskID)
			return id, id != 0
		},
		StopRun: func(runID int64) { h.Runs.Stop(runID, pty.StopOpts{Silent: true}) },
		Wake:    actionWake,
	}
	items := &actionitems.Service{DB: sqlDB, Settings: store.Get, Notify: hub, Tasks: ts}
	reviews.ResolveItems = func(url string) { items.ResolveReviewItemsForPr(context.Background(), url) }
	poller := &github.Poller{DB: sqlDB, Tasks: ts, Repos: rs, Settings: store.Get, Bus: bus.Default, Reviews: reviews,
		IsAutoStartBusy: as.IsAutoStartBusy, SweepReviewedItems: items.SweepReviewedPrItems}
	prq := &prcomments.Queue{DB: sqlDB, Settings: store.Get, Bus: bus.Default, Hooks: prcomments.Hooks{
		ParkReviewer: reviews.Park, SettleApproved: reviews.Settle, NoteMergedHere: hub.NoteMergedHere, TickPRs: poller.Tick}}
	prcomments.Register(mux, prq)
	gmailQ := &outbound.Gmail{DB: sqlDB, Settings: store.Get, Bus: bus.Default} // Send: the google key's
	outboundSvc := &outbound.Service{DB: sqlDB, Settings: store.Get, PRComments: prq, Gmail: gmailQ, Bus: bus.Default}
	outbound.Register(mux, outboundSvc, ts, runStore)
	cronEng := &cron.Engine{DB: sqlDB, Settings: store.Get}
	pract.Register(mux, pract.Routes{
		Service: &pract.Service{Tasks: ts, Runs: runStore, Repos: rs, Queue: prq, Settings: store.Get,
			Hooks: pract.Hooks{SettleApproved: reviews.Settle, NoteMergedHere: hub.NoteMergedHere, LaunchReviewer: orch.LaunchReviewer}},
		Reviewers: &pract.Reviewers{DB: sqlDB, Repos: rs, Settings: store.Get},
		Refresh: func(ctx context.Context) {
			if standalone {
				cronEng.RunBuiltinsNow(ctx, []string{"builtin:pr-fetch", "builtin:ci-fetch"})
				return
			}
			poller.Refresh(ctx)
		},
		TickPRs:       poller.Tick,
		StartReview:   func(ctx context.Context, url string) (*tasks.Task, error) { return reviews.Start(ctx, url, "") },
		RecheckReview: func(ctx context.Context, url string) (int64, bool) { return reviews.Recheck(ctx, url, "") },
	})
	(&github.CI{DB: sqlDB, Tasks: ts, Settings: store.Get}).Register(mux)

	// Cron, scheduled messages and the flow engine.
	cron.RegisterMerged(ts, wt)
	cron.Routes(mux, cronEng)
	scheduled.Register(mux, ts)
	flowEng := &flows.Engine{Settings: store.Get, Bus: bus.Default, Tasks: ts, State: &flows.State{DB: sqlDB},
		RunOneshotAgent: func(ctx context.Context, a agents.Agent, in flows.Values, flowID string, taskID int64) (flows.Values, error) {
			o := oneshot.Default().RunAgent(ctx, a, sortedPairs(in), oneshot.AgentOpts{TaskID: taskID, FlowID: flowID})
			if !o.OK {
				return nil, errors.New(o.Reason)
			}
			return o.Outputs, nil
		},
		RunManagerSession: func(prompt string, notificationID int64, title string, taskID int64) bool {
			o := autostart.SessionOpts{Prompt: prompt, NotificationID: notificationID, NotificationTitle: title}
			if taskID != 0 {
				o.TaskID = &taskID
			}
			return as.RunManagerSession(o)
		},
		MarkPrLastReviewHandled: poller.MarkLastReviewHandled,
	}
	flows.Use(flowEng)
	flows.RegisterAction("start_task", flowEng.StartTask(flows.Sessions{
		LiveRunIDForTask: h.Runs.LiveRunIDForTask, Start: h.Runs.Start,
		DeliverKickoffNow: func(taskID, runID int64) { h.Queue.DeliverKickoffNow(taskID, runID, true) },
	}))
	flowDeps := flows.RouteDeps{}
	if standalone {
		flowDeps.Patch = agentDeps(store).Patch
	}
	flows.Routes(mux, flowEng, flowDeps)

	// Action items, the priority queue, Morning Warm.
	items.Deps = actionitems.Deps{
		OpenPrReviewTask: func(ctx context.Context, url string) *int64 {
			if id, ok := reviews.OpenTask(ctx, url); ok {
				return &id
			}
			return nil
		},
		RecheckPrReview: func(ctx context.Context, url, c string) *int64 {
			if id, ok := reviews.Recheck(ctx, url, c); ok {
				return &id
			}
			return nil
		},
		StartPrReview: func(ctx context.Context, url, c string) (int64, error) {
			t, err := reviews.Start(ctx, url, c)
			if err != nil {
				return 0, err
			}
			return t.ID, nil
		},
		Wake: actionWake,
		RunOneShot: func(ctx context.Context, agentID, system, user string) (string, error) {
			return oneshot.Default().RunText(ctx, user, oneshot.Opts{AgentID: agentID, System: system})
		},
		GhLogins: func(context.Context) []string { return github.LoginsSync() },
	}
	actionitems.Routes(mux, items)
	queue := &priority.Service{DB: sqlDB, Bus: bus.Default, Settings: store.Get, Tasks: ts, ActionItems: items,
		Deps: priority.Deps{
			LiveRunIDs:      h.Runs.LiveRunIDs,
			PendingOutbound: func(context.Context) []priority.OutboundRow { return pendingOutbound(outboundSvc) },
			GhLogins:        github.LoginsSync,
			SelfReviewedAt:  func(r, c, at *string, login string) *int64 { return selfReviewedAt(store.Get, r, c, at, login) },
			RunGroomer: func(ctx context.Context, candidates string, count int) string {
				steps := flows.RunBuiltin(ctx, "groom", 0, flows.Values{"candidates": candidates, "count": strconv.Itoa(count)})
				return steps["rank"]["text"]
			},
		}}
	priority.Routes(mux, queue)
	warm := &morningwarm.Service{Settings: store.Get, Patch: flowDeps.Patch}
	morningwarm.Routes(mux, warm)

	// The agent hooks sink: every Claude Code event, AgentState and the MCP backstops.
	sink = hooks.New(hooks.Deps{DB: sqlDB, Bus: bus.Default, Settings: store.Get, Tasks: ts, Runs: runStore, Repos: rs,
		PTY: h.Runs, Queue: h.Queue, BgTasks: h.BgTasks, Subagents: h.Subagents, Cache: cache,
		LogPath: filepath.Join(filepath.Dir(paths.DB()), "logs", "hooks.jsonl"),
		Seams: hooks.Seams{
			OutboundDeny: func(cmd string) string { return outbound.DirectPostDenyReason(cmd, nil) }, // nil: every guard on
			PR:           PRActions(),
			Notify: func(n hooks.Notification) *hooks.NotificationRef {
				row := notify.Create(context.Background(), notify.Opts{Category: n.Type, TaskID: n.TaskID, RunID: n.RunID, Title: n.Title})
				if row == nil {
					return nil
				}
				return &hooks.NotificationRef{ID: row.ID, Type: row.Type, Title: row.Title}
			},
			ResolveNotifications: func(taskID int64, types []string) {
				hub.ResolveTaskNotifications(context.Background(), taskID, types)
			},
			TurnEdge: func(t *tasks.Task) { queue.NoteTurnEdge(context.Background(), t.ColumnID, t.Orchestrator) },
			SessionStopFlow: func(ctx context.Context, f hooks.StopFlow) {
				st := flows.SessionStop{TaskID: f.TaskID, Cwd: f.Cwd, Launcher: f.Launcher, TranscriptPath: f.TranscriptPath,
					RemoteHost: f.RemoteHost, ManagerWantsStop: f.ManagerWantsStop, HasLiveBackgroundTask: f.HasLiveBackgroundTask}
				if f.ReadyNotif != nil {
					st.NotificationID, st.NotificationType, st.NotificationTitle = f.ReadyNotif.ID, f.ReadyNotif.Type, f.ReadyNotif.Title
				}
				if f.Log != nil {
					st.Log = func(e map[string]any) { f.Log(logPairs(e)...) }
				}
				flowEng.RunSessionStop(ctx, st)
			},
			NoteTurnSucceeded:          orch.NoteTurnSucceeded,
			RecoverFromStopFailure:     orch.RecoverFromStopFailure,
			AdvanceIdleWorker:          orch.AdvanceIdleWorker,
			LaunchReviewer:             orch.LaunchReviewer,
			PreemptManagers:            pool.PreemptForUserAction,
			KillManagersForClearedTask: pool.KillForClearedTask,
			ApplyPRLabel:               func(url, label string) { github.ApplyLabel(url, label) },
			RetargetChildPR:            func(url, repo, branch, base string) { orchestrator.RetargetChildPR(url, repo, branch, base) },
		},
	})
	sink.Register(mux)
	hooks.RegisterDescribe(mux, store.Get)
	registerFlowActions(actionDeps{Tasks: ts, AutoStart: as, SurfaceStop: sink.SurfaceStop,
		Context: managerctx.Deps{Tasks: ts, Runs: runStore, Buffers: h.Runs, Settings: store.Get}})

	// The builtin cron bodies. Rows for every known builtin are seeded whether or not a body is here.
	sweeper := &autocompact.Sweeper{Settings: store.Get, Tasks: ts, Runs: runStore, PTY: h.Runs, Queue: h.Queue, Cache: cache,
		Working: ts.WorkingRunIDs, AutoStartBusy: as.IsAutoStartBusy,
		Wake: func(o autocompact.WakeOpts) bool {
			return as.Wake(context.Background(), autostart.WakeOpts{Rule: o.Rule, TaskID: o.TaskID, AutoRestartPty: o.AutoRestartPTY,
				Prompt: o.Prompt, Reason: o.Reason, InjectOnly: o.InjectOnly, Notify: o.Notify})
		}}
	cron.Register("builtin:session-sweep", "*/30 * * * * *", func(ctx context.Context, logf func(string)) error {
		sweeper.Sessions(logf)
		return items.SweepStuckBackgroundTaskItems(ctx, logf) // sweepGoneReviewFiles: google-monitoring's, not ported
	})
	cron.Register("builtin:auto-compact", "*/30 * * * * *", func(_ context.Context, logf func(string)) error {
		sweeper.AutoCompact(logf)
		return nil
	})
	cron.Register("builtin:bg-task-check", "*/30 * * * * *", func(_ context.Context, logf func(string)) error {
		sweeper.BgTaskCheck(logf)
		return nil
	})
	cron.Register("builtin:pr-fetch", "* * * * *", poller.TickPRs)
	cron.Register("builtin:ci-fetch", "* * * * *", poller.TickRuns)
	cron.Register("builtin:pr-comment-queue-sweep", "* * * * *", prq.Sweep)
	cron.Register("builtin:gmail-queue-sweep", "* * * * *", gmailQ.Sweep)
	cron.Register("builtin:flow-schedules", "* * * * *", flowEng.SweepScheduled)
	cron.Register("builtin:groom", "*/5 * * * *", queue.Groom)

	// Boot subscribers, listeners before the loops that feed them; the cron loop last.
	boot.Add("notifications", hub.Install)
	boot.Add("auto-start", as.Install)
	boot.Add("flow-engine", flowEng.Install)
	boot.Add("orchestrator", orch.Install)
	boot.Add("waterfall-failover", func(context.Context) func() { return swapper.InstallWaterfallFailover() })
	boot.Add("gh-accounts", func(context.Context) func() { github.Warm(); return nil })
	boot.Add("concurrency-sampler", func(ctx context.Context) func() { _, _, _ = ts.RecordSample(ctx); return nil })
	boot.Add("cron", cronEng.Start)
	if standalone {
		boot.RunAll(ctx)
	}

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
