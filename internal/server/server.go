// Package server assembles the host's HTTP handler.
//
// The port from TypeScript is a strangler: a route registered on the mux is served by Go; any other
// request — a path nobody ported, or a method a ported path does not have yet — is forwarded to the
// TypeScript host (Config.Upstream). Cutover is the day the conformance suite passes with no upstream.
package server

import (
	"context"
	"encoding/json"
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
	"time"

	soundassets "github.com/Ppvnx/StackBoard_Server/assets/sounds"
	"github.com/Ppvnx/StackBoard_Server/internal/actionitems"
	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/alerts"
	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/assets"
	"github.com/Ppvnx/StackBoard_Server/internal/auth"
	"github.com/Ppvnx/StackBoard_Server/internal/autocompact"
	"github.com/Ppvnx/StackBoard_Server/internal/autostart"
	"github.com/Ppvnx/StackBoard_Server/internal/boot"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/chat"
	"github.com/Ppvnx/StackBoard_Server/internal/claim"
	"github.com/Ppvnx/StackBoard_Server/internal/claudeplatform"
	"github.com/Ppvnx/StackBoard_Server/internal/colab"
	"github.com/Ppvnx/StackBoard_Server/internal/columns"
	"github.com/Ppvnx/StackBoard_Server/internal/connectslack"
	"github.com/Ppvnx/StackBoard_Server/internal/contract"
	"github.com/Ppvnx/StackBoard_Server/internal/costs"
	"github.com/Ppvnx/StackBoard_Server/internal/cron"
	"github.com/Ppvnx/StackBoard_Server/internal/customtabs"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/ext"
	"github.com/Ppvnx/StackBoard_Server/internal/ext/seams"
	"github.com/Ppvnx/StackBoard_Server/internal/extras"
	"github.com/Ppvnx/StackBoard_Server/internal/flows"
	"github.com/Ppvnx/StackBoard_Server/internal/flows/morningwarm"
	"github.com/Ppvnx/StackBoard_Server/internal/folders"
	"github.com/Ppvnx/StackBoard_Server/internal/forcedbreak"
	"github.com/Ppvnx/StackBoard_Server/internal/github"
	"github.com/Ppvnx/StackBoard_Server/internal/gmail"
	"github.com/Ppvnx/StackBoard_Server/internal/googleai"
	"github.com/Ppvnx/StackBoard_Server/internal/googleflow"
	"github.com/Ppvnx/StackBoard_Server/internal/grafana"
	"github.com/Ppvnx/StackBoard_Server/internal/handoff"
	"github.com/Ppvnx/StackBoard_Server/internal/harness/launch"
	"github.com/Ppvnx/StackBoard_Server/internal/hooks"
	"github.com/Ppvnx/StackBoard_Server/internal/i18n"
	"github.com/Ppvnx/StackBoard_Server/internal/jira"
	"github.com/Ppvnx/StackBoard_Server/internal/judge"
	"github.com/Ppvnx/StackBoard_Server/internal/langfuse"
	"github.com/Ppvnx/StackBoard_Server/internal/lanhttps"
	"github.com/Ppvnx/StackBoard_Server/internal/ledger"
	"github.com/Ppvnx/StackBoard_Server/internal/mcp"
	"github.com/Ppvnx/StackBoard_Server/internal/meet"
	"github.com/Ppvnx/StackBoard_Server/internal/mermaid"
	"github.com/Ppvnx/StackBoard_Server/internal/nag"
	"github.com/Ppvnx/StackBoard_Server/internal/notes"
	"github.com/Ppvnx/StackBoard_Server/internal/notify"
	"github.com/Ppvnx/StackBoard_Server/internal/oneshot"
	"github.com/Ppvnx/StackBoard_Server/internal/orchestrator"
	"github.com/Ppvnx/StackBoard_Server/internal/outbound"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/people"
	"github.com/Ppvnx/StackBoard_Server/internal/pract"
	"github.com/Ppvnx/StackBoard_Server/internal/prcomments"
	"github.com/Ppvnx/StackBoard_Server/internal/presets"
	"github.com/Ppvnx/StackBoard_Server/internal/priority"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/realtime"
	"github.com/Ppvnx/StackBoard_Server/internal/remote"
	"github.com/Ppvnx/StackBoard_Server/internal/repos"
	"github.com/Ppvnx/StackBoard_Server/internal/reviewfiles"
	"github.com/Ppvnx/StackBoard_Server/internal/reviewrequest"
	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/scheduled"
	"github.com/Ppvnx/StackBoard_Server/internal/screen"
	"github.com/Ppvnx/StackBoard_Server/internal/sessionmsg"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/slack"
	"github.com/Ppvnx/StackBoard_Server/internal/spawn"
	"github.com/Ppvnx/StackBoard_Server/internal/ssh"
	"github.com/Ppvnx/StackBoard_Server/internal/status"
	"github.com/Ppvnx/StackBoard_Server/internal/supervisor"
	"github.com/Ppvnx/StackBoard_Server/internal/taskctx"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
	"github.com/Ppvnx/StackBoard_Server/internal/terminal"
	"github.com/Ppvnx/StackBoard_Server/internal/terminal/host"
	"github.com/Ppvnx/StackBoard_Server/internal/toolbox"
	"github.com/Ppvnx/StackBoard_Server/internal/transitions"
	"github.com/Ppvnx/StackBoard_Server/internal/triage"
	"github.com/Ppvnx/StackBoard_Server/internal/usage"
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
	// Monitoring state lives in one process's memory with the crons that feed it (the status round +
	// mcp-health, the usage snapshot + usage-refresh, the cost-scan writer, the Forced Break clock), or
	// files notifications/settings the TS host owns while it is behind us.
	"GET /api/v2/status":           true,
	"GET /api/v2/status/usage":     true,
	"GET /api/v2/costs":            true,
	"GET /api/v2/alerts":           true,
	"POST /api/v2/grafana/connect": true,
	"GET /api/v2/forced-break":     true,
	"POST /api/v2/forced-break":    true,
	"POST /api/v2/files":           true,
	"DELETE /api/v2/files/{id}":    true,
	// Connect Slack writes settings.json and keeps its nonce in memory: the three move together.
	"GET /slack/start":      true,
	"GET /slack/connected":  true,
	"POST /slack/connected": true,
	// Passes the TS host's own crons also run (one summary pass, one sync at a time).
	"GET /api/v2/people":     true,
	"POST /api/v2/jira/sync": true,
	// settings.extensions has ONE writer (patchExtensions).
	"PATCH /api/v2/extensions/{id}":      true,
	"POST /api/v2/extensions/{id}/setup": true,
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
		// The Manager is gone (2026-12-16): the hook settings its pool wrote and its working directory
		// are nobody's now. os.Remove takes the directory only if it is empty.
		_ = os.Remove(filepath.Join(paths.Dir(), "manager-hooks-settings.json"))
		_ = os.Remove(filepath.Join(paths.Dir(), "manager-cwd"))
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
	items := &actionitems.Service{DB: sqlDB, Settings: store.Get, Notify: hub, Tasks: ts}

	// The extension registry: bundled manifests + installed extensions, each installed one in its own
	// node runner. ext.Use makes the package gates (Enabled, OwnedEnabled, APIWithdrawn, …) read it.
	wd, _ := os.Getwd()
	var usageSvc *usage.Service // the usage snapshot, built with the rest of Monitoring below
	refreshUsage := func() {
		if usageSvc != nil {
			go usageSvc.Refresh(context.Background(), false)
		}
	}
	extHost := ext.New(ext.Deps{Settings: store, Bus: bus.Default, BundledDir: filepath.Join(wd, "extensions"),
		Notify: seams.Notify, ClearNotify: seams.ClearNotify, OneShot: seams.OneShot, Jobs: seams.Cron{},
		ProposeActionItems: seams.Propose(items), RefreshUsage: refreshUsage,
		ToolsOff: func(ctx context.Context, run string) []string {
			var t *tasks.Task
			if id, err := strconv.ParseInt(run, 10, 64); err == nil {
				if r, _ := runStore.Get(id); r != nil {
					t, _ = ts.Get(ctx, r.TaskID)
				}
			}
			off, _ := ts.ToolsOffFor(ctx, t)
			return off
		}})
	ext.Use(extHost)

	// The Jira mirror (the ONE OnColumnChange every board move reaches Jira through) and Slack (the
	// paced client, the feed, the send queue). Their other halves are filled in as their owners are built.
	jiraSvc := &jira.Service{DB: sqlDB, Bus: bus.Default, Settings: store, Tasks: ts, Enabled: ext.Enabled}
	jira.Use(jiraSvc)
	slackSvc := slack.New(sqlDB, store.Get, bus.Default, ts, runStore, items)
	slackSvc.Deps.FlowState = &flows.State{DB: sqlDB}
	slackSvc.Deps.SetupPending = ext.SetupPending
	slackSvc.Deps.Jira = slackJira{jiraSvc}
	slack.Use(slackSvc)
	jiraSvc.SlackContext = func(ctx context.Context, key string) string { return linkedSlackContext(ctx, slackSvc, key) }

	cache := &autocompact.Cache{Bus: bus.Default}
	var liveRuns func() []int64 // set once the PTY host is mounted

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v2/healthz", api.Handle(func(*http.Request) (any, error) {
		return map[string]any{"ok": true, "server": "go"}, nil
	}))
	soundassets.Register(mux) // the client's nag sounds, GET /sounds/<id>.wav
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
	ad := agentDeps(store)
	ad.OwnedEnabled = ext.OwnedEnabled
	agents.Register(mux, ad)
	realtime.Register(mux, realtime.Config{Bus: bus.Default, Tasks: realtime.SQLTasks(sqlDB), NagState: nagSvc.State})
	auth.Register(mux, tokens)
	auth.RegisterSignIn(mux, auth.NewSignIns(tokens, bus.Default))
	supervisor.Register(mux, cfg.Port)

	// The core REST leaves.
	version.Register(mux, wd)
	customtabs.Register(mux, store)
	extras.Register(mux, sqlDB)
	toolbox.Register(mux, &toolbox.SetupTokens{})

	presets.Register(mux, &presets.Service{Store: store, Repos: rs, Ext: seams.Presets{H: extHost}})
	if standalone {
		if pruned, err := rs.PruneMissing(); err != nil {
			log.Printf("[repos] prune missing: %v", err)
		} else if len(pruned) > 0 {
			log.Printf("[repos] pruned %d repo(s) whose directory is gone", len(pruned))
		}
	}

	// The generated --settings files (hooks, statusline, reset env) and the pane harness: the hooks
	// family for chats and aux panes, plus agy's and pi's unmanaged launch parts.
	exe, _ := os.Executable()
	// The scripts sessions exec from disk (statusline, pi's extension, Langfuse's hook), out of the
	// binary, before anything can spawn — the boot re-attach included.
	if _, err := assets.Materialize(paths.HooksDir(paths.Root())); err != nil {
		log.Printf("[assets] %v", err)
	}
	hookWriter := &hooks.Writer{Dir: filepath.Dir(paths.DB()), Exe: exe, HooksDir: paths.HooksDir(paths.Root()), GOOS: runtime.GOOS,
		LangfuseEnv:   func() *settings.Obj { return langfuse.ClaudeEnv(store.Get()) },
		LangfuseGroup: func() *settings.Obj { return langfuse.HookGroup(store.Get()) }}
	lfSender := &langfuse.Sender{Settings: store.Get, TaskTags: langfuse.TaskTagsDB(sqlDB)}
	lfTurns := &langfuse.Turns{Sender: lfSender}
	lfEnv := func() map[string]string { return langfuse.EnvMap(store.Get()) }
	resolveMcp := mcpByID(store.Get) // toResolvedMcpServer by id: chats, panes, codex/agy/pi
	harness := launch.Unmanaged(&pty.Harness{HooksConfig: hookWriter.PaneHooksConfig, ResolveMcp: resolveMcp, Handoff: handoff.Handoff})
	sd := startDeps(ts, runStore)
	sd.SpawnSnapshot = spawn.Snapshot
	sd.ExtensionMcp = seams.McpServers(extHost)
	sd.LangfuseTags = lfSender.Tags
	sd.Harnesses = launch.Managed(launch.Deps{ResolveMcp: resolveMcp, LangfuseEnv: lfEnv})
	sd.HooksFile = func(l agents.EffectiveLauncher, s settings.Settings, taskID int64, role string) string {
		enabled := true
		if t, _ := ts.Get(context.Background(), taskID); t != nil {
			enabled = tasks.AutoCompactEnabledFor(t)
		}
		idle := autocompact.IdleCompactBlockReason(sqlDB, s, role, enabled) == ""
		return hookWriter.Session(s, hooks.BuildResetEnv(l), idle)
	}

	// The live-terminal subsystem: the PTY manager is constructed ONCE, here. Standalone, Go owns
	// session lifecycle — Mount runs db.ColdStartSweep once, then the boot re-attach. The orchestrator
	// keepers sync after that re-attach, so it waits for the orchestrator built below.
	var sink *hooks.Sink
	var orch *orchestrator.Orchestrator
	orchReady := make(chan struct{})
	h := host.Mount(mux, host.Deps{
		DB: sqlDB, Bus: bus.Default, Settings: store.Get, Standalone: standalone,
		Harness:       harness,
		TraceTurns:    lfTurns.TraceTurns,
		Start:         sd,
		Queue:         queueStore{ts},
		Working:       func(runID int64) bool { return slices.Contains(ts.WorkingRunIDs(), runID) },
		RunWorking:    func(runID int64, working bool) { ts.MarkRunWorking(context.Background(), runID, working) },
		ExtendWorking: ts.ExtendRunWorking,
		ClearTask:     func(taskID, runID int64) bool { return sink != nil && sink.ResetTask(taskID, runID) },
		ConversationCleared: func(taskID, runID int64) {
			if sink != nil {
				sink.ConversationCleared(taskID, runID)
			}
		},
		ParkStuck: func(taskID int64, detail string) {
			if sink != nil {
				sink.SurfaceStop(taskID, detail, "auto")
			}
		},
		Notify: func(n pty.Notification) {
			notify.Create(context.Background(), notify.Opts{Category: n.Type, TaskID: deref(n.TaskID), RunID: deref(n.RunID), Title: n.Title})
		},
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
	ledger.Register(mux, ledger.Deps{Local: h.Local, DaemonPID: h.Daemon.DaemonPID})

	// Auto Start: wake a task's session with a prompt.
	as := autostart.New(autostart.Deps{Tasks: ts, Runs: runStore,
		Sessions: h.Runs, Queue: h.Queue,
		Working: func(runID int64) bool { return slices.Contains(ts.WorkingRunIDs(), runID) },
		CascadeManaged: func(t *tasks.Task) bool {
			return orch != nil && orch.IsCascadeManagedCard(t.Orchestrator, t.JiraParentKey)
		},
		Notify: func(ctx context.Context, n pty.Notification) {
			notify.Create(ctx, notify.Opts{Category: n.Type, TaskID: deref(n.TaskID), RunID: deref(n.RunID), Title: n.Title})
		},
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
			if err == nil { // a session start moving the card (to in_progress) reaches Jira too
				go jira.OnColumnChange(taskID, column, "")
			}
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
		AdoptModel:   swapper.MaybeAdoptModelLauncher,
		Invalidate:   ts.InvalidateCache,
		NudgeRunMeta: cache.NudgeRunMeta,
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
		WakeScheduled:       as.WakeScheduled,
		JiraMe:              jiraSvc.JiraMe,
		FetchJiraIssue:      jiraSvc.FetchJiraIssue,
		OnTitleChange:       jiraSvc.OnTitleChange,
		OnParentChange:      jiraSvc.OnParentChange,
		OnColumnChange:      jira.OnColumnChange,
		ConfluenceTitle:     jiraSvc.ConfluenceTitle,
		CopyConfluence:      jiraSvc.CopyConfluencePage,
	}

	// One-shot model calls (the Judge, the groomer, every oneshot agent) and the agent MCP routes.
	oneshot.Init(oneshot.Deps{DB: sqlDB, Bus: bus.Default, Settings: store.Get, LangfuseEnv: lfEnv, Trace: lfSender.Oneshot})

	// The orchestrator: projects, the stage agents' /api/mcp/* tools and ONE serial dispatcher. Its
	// blocker hooks must be on ts.Hooks before tasks.Register (they gate /api/v2/cards/*).
	orch = orchestrator.New(orchestrator.Deps{DB: sqlDB, Bus: bus.Default, Settings: store, Tasks: ts, Repos: rs,
		Worktrees: wt, Runs: runStore, Sessions: h.Runs, Kickoff: h.Queue,
		FetchJiraIssue: jiraSvc.FetchJiraIssue, CreateJiraIssue: jiraSvc.CreateChildIssue, PostJiraComment: jiraSvc.PostMarkdownComment,
		SlackThreads: slackSvc.IRESlackThreads,
		GHToken:      github.TokenForOwner,
		PRBody: func(ctx context.Context, url string) string {
			out, _ := github.Run(ctx, github.Opts{Token: github.TokenForRemote(url), Timeout: 15 * time.Second},
				"pr", "view", url, "--json", "body", "-q", ".body")
			return out
		},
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
	jiraSvc.TaskContext = orch.BuildTaskContext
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
	mcp.RegisterRoutes(mux, mcp.RouteDeps{Tasks: ts, Runs: runStore, Slack: slackSvc.MCP()})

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
		StopRun:     func(runID int64) { h.Runs.Stop(runID, pty.StopOpts{Silent: true}) },
		Wake:        actionWake,
		ReactToAsks: slackSvc.ReactToAsks,
	}
	reviews.ResolveItems = func(url string) { items.ResolveReviewItemsForPr(context.Background(), url) }
	poller := &github.Poller{DB: sqlDB, Tasks: ts, Repos: rs, Settings: store.Get, Bus: bus.Default, Reviews: reviews,
		IsAutoStartBusy: as.IsAutoStartBusy, SweepReviewedItems: items.SweepReviewedPrItems}
	prq := &prcomments.Queue{DB: sqlDB, Settings: store.Get, Bus: bus.Default, Hooks: prcomments.Hooks{
		ParkReviewer: reviews.Park, SettleApproved: reviews.Settle, NoteMergedHere: hub.NoteMergedHere, TickPRs: poller.Tick}}
	prcomments.Register(mux, prq)
	gmailQ := &outbound.Gmail{DB: sqlDB, Settings: store.Get, Bus: bus.Default} // Send, FinishTask: internal/gmail's, set below
	// Session messages are delivered the way a scheduled send is: onto the recipient's queue, sent when idle.
	sessionMsgs := &sessionmsg.Service{DB: sqlDB, Bus: bus.Default, Tasks: ts, Runs: runStore,
		Context: taskctx.Deps{Tasks: ts, Runs: runStore, Buffers: h.Runs, Settings: store.Get}, Working: ts.WorkingRunIDs,
		Deliver: func(ctx context.Context, taskID int64, prompt string) bool {
			return as.Wake(ctx, autostart.WakeOpts{Rule: sessionmsg.Kind, TaskID: taskID, AutoRestartPty: true, Prompt: prompt,
				Reason: "a message from another session"})
		}}
	sessionmsg.Register(mux, sessionMsgs)
	outboundSvc := &outbound.Service{DB: sqlDB, Settings: store.Get, PRComments: prq, Gmail: gmailQ, Bus: bus.Default,
		Extensions: seams.Outbound{H: extHost},
		Cancel: outbound.Cancellers{Jira: jiraSvc.Cancel, Session: sessionMsgs.Cancel,
			Slack: func(id int64) bool { return slackSvc.Cancel(context.Background(), id) }}}
	outbound.Register(mux, outboundSvc, ts, runStore)
	jira.Register(mux, jiraSvc)
	jira.RegisterJobs(jiraSvc)
	peopleSvc := &people.Service{DB: sqlDB, Bus: bus.Default, Settings: store.Get, Enabled: ext.Enabled, Jira: jiraSvc,
		Slack: peopleSlack{slackSvc.Client}, GhLogins: github.LoginsSync}
	people.Register(mux, peopleSvc)
	people.RegisterJobs(peopleSvc)
	cronEng := &cron.Engine{DB: sqlDB, Settings: store.Get, JobEnabled: ext.JobEnabled, ExtensionsLoaded: extHost.Loaded}
	prSvc := &pract.Service{Tasks: ts, Runs: runStore, Repos: rs, Queue: prq, Settings: store.Get, ReviewThread: slackSvc.CIReviewThread,
		Hooks: pract.Hooks{SettleApproved: reviews.Settle, NoteMergedHere: hub.NoteMergedHere, LaunchReviewer: orch.LaunchReviewer}}
	reviewReq := &reviewrequest.Service{Tasks: ts, Slack: slackSvc,
		Ready: func(ctx context.Context, t *tasks.Task, url string) {
			_, _ = prSvc.Perform(ctx, t, "user", pract.Input{Action: "ready", URL: url})
			poller.Tick(ctx) // as the pr-act route does: the board drops the `draft` chip in the same click
		}}
	pract.Register(mux, pract.Routes{
		CCReview:  reviewReq.CCPosted,
		Service:   prSvc,
		Reviewers: &pract.Reviewers{DB: sqlDB, Repos: rs, Settings: store.Get, Teammates: slackSvc.Teammates},
		Refresh: func(ctx context.Context) {
			if standalone {
				cronEng.RunBuiltinsNow(ctx, []string{"builtin:pr-fetch", "builtin:ci-fetch"})
				return
			}
			poller.Refresh(ctx)
		},
		TickPRs:       poller.Tick,
		NoteComment:   poller.NoteComment,
		StartReview:   func(ctx context.Context, url string) (*tasks.Task, error) { return reviews.Start(ctx, url, "") },
		RecheckReview: func(ctx context.Context, url string) (int64, bool) { return reviews.Recheck(ctx, url, "") },
	})
	(&github.CI{DB: sqlDB, Tasks: ts, Settings: store.Get, AskLink: slackSvc.AskLink, ReviewThread: slackSvc.CIReviewThread}).Register(mux)
	slack.Register(mux, slackSvc)
	connectslack.Register(mux, connectslack.Deps{Settings: store, SetupPending: ext.SetupPending})
	reviewrequest.Register(mux, reviewReq)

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
	}
	flows.Use(flowEng)
	// CI failure, PR review and branch conflicts: queue rows the poller raises, which wake the card's
	// agent only when the user leaves that kind to it (github.Poller.wakes).
	poller.Wake = func(ctx context.Context, taskID int64, kind, prompt, reason string) bool {
		return as.Wake(ctx, autostart.WakeOpts{Rule: kind, TaskID: taskID, AutoRestartPty: true, Prompt: prompt, Reason: reason})
	}
	poller.Actionable = func(ctx context.Context, taskID int64, prURL, feedback string) bool {
		a := flowEng.Agent("pr_feedback_triage")
		if a == nil || !a.Enabled {
			return true
		}
		out, err := flowEng.RunOneshotAgent(ctx, *a, flows.Values{"pr_url": prURL, "feedback": feedback}, "", taskID)
		return err != nil || out["actionable"] != "false"
	}
	flows.RegisterAction("start_task", flowEng.StartTask(flows.Sessions{
		LiveRunIDForTask: h.Runs.LiveRunIDForTask, Start: h.Runs.Start,
		DeliverKickoffNow: func(taskID, runID int64) { h.Queue.DeliverKickoffNow(taskID, runID, true) },
	}))
	flowDeps := flows.RouteDeps{OwnedEnabled: ext.OwnedEnabled}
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
		Wake:                 actionWake,
		AcceptExtensionReply: seams.AcceptReply(extHost),
		RunOneShot: func(ctx context.Context, agentID, system, user string) (string, error) {
			return oneshot.Default().RunText(ctx, user, oneshot.Opts{AgentID: agentID, System: system})
		},
		PRMeta: func(ctx context.Context, url string) actionitems.PRMeta {
			mine, title, author := github.PRMeta(ctx, url)
			return actionitems.PRMeta{Mine: mine, Title: title, Author: author}
		},
		GhLogins:  func(context.Context) []string { return github.Logins() },
		PrVerdict: github.PRVerdict,
	}
	// (items.Deps was just overwritten whole: every field set below must come after it.)

	// Slack's session-side halves: the reply agent, Create task's wake, the feed's Refresh and triggers.
	items.Deps.StartSlackReply = slackSvc.StartReply
	items.Deps.SlackContext = slackSvc.ItemContext
	items.Deps.SlackLinkAgent = slackSvc.LinkAgent
	slackSvc.Deps.Wake = func(ctx context.Context, o slack.WakeOpts) {
		as.Wake(ctx, autostart.WakeOpts{Rule: o.Rule, TaskID: o.TaskID, AutoRestartPty: o.AutoRestartPty, Prompt: o.Prompt,
			Reason: o.Reason, InjectOnly: o.InjectOnly, Notify: o.Notify})
	}
	slackSvc.Deps.StartSession = func(taskID int64, o slack.SessionOpts) (int64, error) {
		return h.Runs.Start(taskID, pty.StartOpts{AutoTitle: o.AutoTitle, AppendSystemPrompt: o.AppendSystemPrompt,
			ExtraMcpIDs: o.ExtraMcpIDs, LauncherName: o.LauncherName, Role: o.Role})
	}
	slackSvc.Deps.DeliverKickoffNow = func(taskID, runID int64) { h.Queue.DeliverKickoffNow(taskID, runID, true) }
	slackSvc.Deps.RunBuiltinsNow = func(ctx context.Context, keys []string) []slack.BuiltinResult {
		var out []slack.BuiltinResult
		for _, r := range cronEng.RunBuiltinsNow(ctx, keys) {
			out = append(out, slack.BuiltinResult{Status: r.Status, Log: r.Log})
		}
		return out
	}
	slackSvc.Deps.RunFlowsForEvent = func(ctx context.Context, event string, values map[string]string) []slack.FlowResult {
		var out []slack.FlowResult
		for _, r := range flows.RunForEvent(ctx, event, values, 0) {
			out = append(out, slack.FlowResult{ID: r.ID, OK: r.OK})
		}
		return out
	}

	// google: the Email feed (+ the gmail_sent buffer's send), Colab, AI Studio, Flow, the Meet copilot.
	gmailSvc := &gmail.Service{DB: sqlDB, Store: store, Bus: bus.Default, Queue: gmailQ, Tasks: ts, Runs: runStore, Repos: rs,
		Items: items, Start: h.Runs.Start, DeliverKickoffNow: h.Queue.DeliverKickoffNow, SetupPending: ext.SetupPending,
		RunFlow: func(ctx context.Context, builtin string, v flows.Values) map[string]flows.Values {
			return flows.RunBuiltin(ctx, builtin, 0, v)
		},
		RunNow: func(ctx context.Context, key string) (string, string) {
			r := cronEng.RunBuiltinsNow(ctx, []string{key})
			if r[0].Status == nil {
				return "", r[0].Log
			}
			return *r[0].Status, r[0].Log
		}}
	gmailQ.Send, gmailQ.FinishTask = gmailSvc.Send, gmailSvc.FinishReply
	colabSvc := &colab.Service{Store: store, RefreshUsage: refreshUsage}
	gmailSvc.Colab = colabSvc.CompleteOAuth
	ts.Hooks.DriveName, ts.Hooks.CopyDrive = gmailSvc.DriveName, gmailSvc.CopyDrive
	gmail.Register(mux, gmailSvc)
	colab.Register(mux, colabSvc)
	aiStudioSvc := &googleai.Service{Store: store, RefreshUsage: refreshUsage}
	googleai.Register(mux, aiStudioSvc)
	reviewFiles := &reviewfiles.Store{DB: sqlDB, Items: items}
	reviewfiles.Register(mux, reviewFiles)
	flowSvc := &googleflow.Service{Settings: store.Get, Runs: runStore,
		ShareFile: func(path, note string, taskID *int64) error {
			_, err := reviewFiles.Share(context.Background(), reviewfiles.ShareInput{Path: path, Note: note, TaskID: taskID})
			return err
		}}
	googleflow.Register(mux, flowSvc)
	meetSvc := meet.New(meet.Deps{Settings: store.Get, Bus: bus.Default, Tasks: ts, Runs: runStore, Repos: rs,
		LiveRunIDForTask: h.Runs.LiveRunIDForTask, Start: h.Runs.Start,
		StopSilent:          func(runID int64) { h.Runs.Stop(runID, pty.StopOpts{Silent: true}) },
		DeliverKickoffNow:   h.Queue.DeliverKickoffNow,
		ReconcileQueueFlush: h.Queue.Reconcile,
		RunFlow:             func(ctx context.Context, builtin string, v flows.Values) { flows.RunBuiltin(ctx, builtin, 0, v) },
		GhLogins:            github.LoginsSync}) // registers the start_meeting_copilot flow action
	meet.Register(mux, meetSvc)
	items.Deps.MeetingForCopilot = meetSvc.MeetingForCopilot
	items.Deps.StartEmailReply = gmailSvc.StartReply
	items.Deps.GmailContext = gmailSvc.Context
	items.Deps.MeetTranscriptPath = meet.TranscriptPath
	actionitems.Routes(mux, items)

	// Monitoring: alerts + Grafana, costs, status, usage; Mermaid, LAN HTTPS, Forced Break.
	grafanaClient := &grafana.Client{Settings: store.Get, ProfileDir: grafana.ProfileDir(paths.DB()), SignIn: grafanaSignIn,
		SetConfig: func(patch map[string]any) error {
			b, err := json.Marshal(patch)
			if err != nil {
				return err
			}
			return extHost.SetConfig(context.Background(), "grafana", b)
		}}
	grafana.Register(mux, grafanaClient, ext.APIWithdrawn)
	alertsSvc := &alerts.Service{DB: sqlDB, Settings: store.Get, Grafana: grafanaClient, Items: items,
		ExtensionSources: func() []alerts.Source { return extensionAlertSources(extHost) }}
	alerts.Register(mux, alertsSvc)
	costSvc := &costs.Service{DB: sqlDB, Settings: store.Get}
	costs.Register(mux, costSvc)
	probe := func(id, label string, fn func(ctx context.Context, s settings.Settings) (bool, string, string)) status.Probe {
		return func(ctx context.Context) status.Check {
			ok, detail, hint := fn(ctx, store.Get())
			return status.Check{ID: id, Label: label, OK: ok, Detail: detail, Hint: hint}
		}
	}
	statusSvc := &status.Service{DB: sqlDB, Bus: bus.Default, Settings: store.Get, Probes: map[string]status.Probe{
		"langfuse": probe("langfuse", "Langfuse", langfuse.Probe),
		"grafana": probe("grafana", "Grafana", func(ctx context.Context, _ settings.Settings) (bool, string, string) {
			return grafanaClient.Probe(ctx)
		}),
		"claude-platform": probe("claude-platform", "Claude Platform", claudeplatform.Probe),
		"colab": func(ctx context.Context) status.Check {
			c := colabSvc.Probe(ctx)
			return status.Check{ID: c.ID, Label: c.Label, OK: c.OK, Detail: c.Detail, Hint: c.Hint}
		},
		"google-flow": func(ctx context.Context) status.Check {
			c := flowSvc.Probe(ctx)
			return status.Check{ID: c.ID, Label: c.Label, OK: c.OK, Detail: c.Detail, Hint: c.Hint}
		},
	}, ExtensionChecks: func() []status.ExtProbe { return extensionProbes(extHost) }}
	status.Register(mux, statusSvc)
	usageSvc = &usage.Service{DB: sqlDB, Bus: bus.Default, Settings: store.Get, RemoteHosts: func() []string { return sshHosts(rs) },
		Colab: func(ctx context.Context) *usage.Colab {
			if b := colabSvc.Balance(ctx); b != nil {
				return &usage.Colab{ComputeUnits: b.Units, FetchedAt: b.At}
			}
			return nil
		},
		GoogleFlow: func(ctx context.Context) *usage.Flow {
			if c := flowSvc.Credits(ctx); c != nil {
				return &usage.Flow{Credits: c.Credits, FetchedAt: c.At}
			}
			return nil
		},
		GeminiCredits: aiStudioSvc.Credits}
	usage.Register(mux, usageSvc)
	usageSvc.Install()
	mermaid.Register(mux, &mermaid.Renderer{})
	screen.Register(mux) // GET /api/v2/screen, what BBot ▸ Screen mirrors
	lanhttps.Register(mux, lanhttps.Default(), cfg.Port)
	forcedbreak.Register(mux, &forcedbreak.Clock{File: forcedbreak.File(paths.DB()), Settings: store.Get, InMeetCall: meetSvc.InCall,
		Enabled: func() bool { return !ext.APIWithdrawn("/api/v2/forced-break") }})
	if err := i18n.Register(mux, sqlDB, &i18n.Service{Settings: store.Get,
		Enabled: func() bool { return !ext.APIWithdrawn("/api/v2/i18n") }}); err != nil {
		return nil, err
	}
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
	// BBot Triage: BBot proposes over the queue's pending rows; the user — or, unsupervised, the host —
	// carries a proposal out by running its `stackboard` command lines.
	triageSvc := &triage.Service{DB: sqlDB, Bus: bus.Default, Queue: queue.List, Rules: queue.Rules,
		Run: triage.ExecSelf, Prompts: ts.PromptsSince,
		Describe: func(ctx context.Context, r priority.Row) string {
			return describeRow(ctx, r, taskctx.Deps{Tasks: ts, Runs: runStore, Buffers: h.Runs, Settings: store.Get}, outboundSvc)
		},
		Chat: func() (int64, int64, bool) {
			for _, c := range h.Chats.List() {
				if c.Agent != nil && *c.Agent == triage.Agent {
					return c.ID, c.StartedAt, true
				}
			}
			return 0, 0, false
		},
		Start:           func() error { _, err := h.Chats.Start(nil, chat.Opts{Agent: triage.Agent}); return err },
		Submit:          h.Chats.SubmitTo,
		NewConversation: h.Chats.NewConversation,
	}
	// An action item's kind is its row's signal (priority's itemRules), so a kind handed to BBot is
	// one `priority.auto_resolve` leaves alone.
	items.Triaged = func(ctx context.Context, kind string) bool { return triageSvc.Handed(ctx)["item_"+kind] }
	poller.Triaged = func(ctx context.Context, kind string) bool { return triageSvc.Handed(ctx)[kind] }
	triage.Routes(mux, triageSvc, items)
	boot.Add("bbot-triage", triageSvc.Install)
	// A BBot Chat's claim on a card: the card's rows are that chat's, told to it as they come.
	claims := &claim.Service{DB: sqlDB, Bus: bus.Default, Queue: queue.List,
		Chats: func() []claim.Chat {
			out := []claim.Chat{}
			for _, c := range h.Chats.List() {
				ch := claim.Chat{ID: c.ID, StartedAt: c.StartedAt}
				if c.Agent != nil {
					ch.Agent = *c.Agent
				}
				if c.ClaudeSessionID != nil {
					ch.Session = *c.ClaudeSessionID
				}
				if c.Continues != nil {
					ch.Continues = *c.Continues
				}
				out = append(out, ch)
			}
			return out
		},
		Resume: func(session string) error { return h.Chats.Resume(claim.Agent, session) },
		Submit: h.Chats.SubmitTo,
	}
	queue.Deps.Claimed = claims.Claimed
	claim.Routes(mux, claims)
	boot.Add("bbot-claims", claims.Install)
	warm := &morningwarm.Service{Settings: store.Get, Patch: flowDeps.Patch,
		Credentials: func(ctx context.Context) (string, string) {
			return usage.ReadKeychainOAuthToken(ctx), usage.ReadOrganizationUUID()
		}}
	morningwarm.Routes(mux, warm)

	// The agent hooks sink: every Claude Code event, AgentState and the MCP backstops.
	sink = hooks.New(hooks.Deps{DB: sqlDB, Bus: bus.Default, Settings: store.Get, Tasks: ts, Runs: runStore, Repos: rs,
		PTY: h.Runs, Queue: h.Queue, BgTasks: h.BgTasks, Subagents: h.Subagents, Cache: cache,
		LogPath: filepath.Join(filepath.Dir(paths.DB()), "logs", "hooks.jsonl"),
		Seams: hooks.Seams{
			OutboundDeny: func(cmd, cwd string) string {
				if reason := outbound.KillDenyReasonFor(cmd); reason != "" {
					return reason
				}
				return outbound.DirectPostDenyReason(cmd, seams.Guarded(extHost), cwd)
			},
			JiraMCPDeny:  func(tool string) string { return outbound.JiraMCPDenyReason(tool, seams.Guarded(extHost)) },
			InjectDeny:   outbound.InjectDenyReasonFor,
			ClaimedMoves: claims.Moves,
			PR:           PRActions(),
			Notify: func(n hooks.Notification) *hooks.NotificationRef {
				row := notify.Create(context.Background(), notify.Opts{Category: n.Type, TaskID: n.TaskID, RunID: n.RunID, Title: n.Title})
				if row == nil {
					return nil
				}
				return &hooks.NotificationRef{ID: row.ID, Type: row.Type, Title: row.Title}
			},
			OnColumnChange: jira.OnColumnChange, // sink.transition, SurfaceStop and the PTY's stuck-park
			ResolveNotifications: func(taskID int64, types []string) {
				if types == nil {
					hub.MarkTaskNotificationsRead(context.Background(), taskID)
					return
				}
				hub.ResolveTaskNotifications(context.Background(), taskID, types)
			},
			TurnEdge: func(t *tasks.Task) { queue.NoteTurnEdge(context.Background(), t.ColumnID, t.Orchestrator) },
			SessionStopFlow: func(ctx context.Context, f hooks.StopFlow) {
				st := flows.SessionStop{TaskID: f.TaskID, Cwd: f.Cwd, Launcher: f.Launcher, TranscriptPath: f.TranscriptPath,
					RemoteHost: f.RemoteHost, HasLiveBackgroundTask: f.HasLiveBackgroundTask}
				if f.ReadyNotif != nil {
					st.NotificationID, st.NotificationType, st.NotificationTitle = f.ReadyNotif.ID, f.ReadyNotif.Type, f.ReadyNotif.Title
				}
				if f.Log != nil {
					st.Log = func(e map[string]any) { f.Log(logPairs(e)...) }
				}
				flowEng.RunSessionStop(ctx, st)
			},
			IsMeetingCopilot:       meetSvc.IsCopilotTask,
			OnMeetingCopilotStop:   meetSvc.OnCopilotStop,
			TraceTurns:             lfTurns.TraceTurns,
			ForceUsageRefresh:      func() { go usageSvc.Refresh(context.Background(), true) },
			NoteTurnSucceeded:      orch.NoteTurnSucceeded,
			RecoverFromStopFailure: orch.RecoverFromStopFailure,
			AdvanceIdleWorker:      orch.AdvanceIdleWorker,
			LaunchReviewer:         orch.LaunchReviewer,
			ResetTask: func(taskID int64) {
				if views, err := h.Aux.ListForTask(taskID); err == nil {
					for _, v := range views {
						h.Aux.Remove(v.ID)
					}
				}
				hub.MarkTaskNotificationsRead(context.Background(), taskID)
			},
			ApplyPRLabel:    func(url, label string) { github.ApplyLabel(url, label) },
			RetargetChildPR: func(url, repo, branch, base string) { orchestrator.RetargetChildPR(url, repo, branch, base) },
		},
	})
	sink.Register(mux)
	ext.Register(mux, extHost)
	hooks.RegisterDescribe(mux, store.Get)
	registerFlowActions(actionDeps{Tasks: ts, AutoStart: as, SurfaceStop: sink.SurfaceStop,
		Context: taskctx.Deps{Tasks: ts, Runs: runStore, Buffers: h.Runs, Settings: store.Get}})

	// The builtin cron bodies. Rows for every known builtin are seeded whether or not a body is here.
	sweeper := &autocompact.Sweeper{Settings: store.Get, Tasks: ts, Runs: runStore, PTY: h.Runs, Queue: h.Queue, Cache: cache,
		Working: ts.WorkingRunIDs, AutoStartBusy: as.IsAutoStartBusy,
		Wake: func(o autocompact.WakeOpts) bool {
			return as.Wake(context.Background(), autostart.WakeOpts{Rule: o.Rule, TaskID: o.TaskID, AutoRestartPty: o.AutoRestartPTY,
				Prompt: o.Prompt, Reason: o.Reason, InjectOnly: o.InjectOnly, Notify: o.Notify})
		}}
	cron.Register("builtin:session-sweep", "*/30 * * * * *", func(ctx context.Context, logf func(string)) error {
		sweeper.Sessions(logf)
		err := items.SweepStuckBackgroundTaskItems(ctx, logf)
		reviewFiles.SweepGone(ctx, logf)
		return err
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
	cron.Register("builtin:slack-activity", "* * * * *", slackSvc.FetchActivity)
	cron.Register("builtin:slack-queue-sweep", "* * * * *", slackSvc.Sweep)
	cron.Register("builtin:gmail-fetch", "* * * * *", gmailSvc.Fetch)
	cron.Register("builtin:alerts-watch", "* * * * *", alertsSvc.Watch)
	cron.Register("builtin:cost-scan", "*/5 * * * *", costSvc.CronRun)
	cron.Register("builtin:usage-refresh", "*/10 * * * *", usageSvc.CronRun)
	cron.Register("builtin:mcp-health", "*/5 * * * *", statusSvc.McpHealth)
	cron.Register("builtin:computer-use", "*/5 * * * *", statusSvc.ComputerUse)
	cron.Register("builtin:keychain-health", "*/5 * * * *", (&usage.KeychainHealth{Settings: store.Get}).Run)

	// Boot subscribers, listeners before the loops that feed them; the cron loop last.
	boot.Add("built-in-transitions", (&transitions.Transitions{DB: sqlDB, Bus: bus.Default, Tasks: ts}).Install)
	boot.Add("notifications", hub.Install)
	boot.Add("flow-engine", flowEng.Install)
	boot.Add("orchestrator", orch.Install)
	boot.Add("waterfall-failover", func(context.Context) func() { return swapper.InstallWaterfallFailover() })
	boot.Add("gh-accounts", func(context.Context) func() { github.Warm(); return nil })
	boot.Add("concurrency-sampler", func(ctx context.Context) func() { _, _, _ = ts.RecordSample(ctx); return nil })
	boot.Add("meet", meetSvc.Install)
	boot.Add("keychain-guard", func(ctx context.Context) func() { go usage.KeychainGuard(ctx, store.Get()); return nil })
	boot.Add("bg-pid-sweep", func(ctx context.Context) func() { go sink.SweepBackgroundPids(ctx); return nil })
	boot.Add("cron", cronEng.Start)
	// Extensions load last and asynchronously; reads before the load still see the manifests.
	boot.Add("extensions", func(ctx context.Context) func() { go extHost.Load(ctx); return extHost.Close })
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
