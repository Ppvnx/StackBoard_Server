// Package pty is the managed-run PTY manager (lib/pty.ts PtyManager): every agent_run session lives
// on the PTY daemon under its run id, mirrored here — coalesced pty.data fan-out, re-attach after a
// host restart, the rename fences, the composer model, reply dedup, stuck/crash detection, the
// restart ladder and the retire-resume — plus the launch helpers every interactive spawn shares and
// the message queue.
package pty

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/daemon"
	"github.com/Ppvnx/StackBoard_Server/internal/git"
	"github.com/Ppvnx/StackBoard_Server/internal/ledger"
	"github.com/Ppvnx/StackBoard_Server/internal/platform"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

const (
	flushEvery          = 16 * time.Millisecond // pty.data coalescing window
	flushMax            = 64 * 1024             // ...or flush early at this many pending units
	defaultRows         = 24
	minRows             = 8
	renameEchoTimeout   = 45 * time.Second
	renameApplyTimeout  = 10 * time.Second
	firstStartFence     = 30 * time.Second
	codexBootBanner     = 15 * time.Second
	codexResizeReplay   = 3 * time.Second
	replyWindow         = 200 * time.Millisecond
	crashWindow         = 5 * time.Minute
	maxDeadBuffers      = 20
	restartSigkillAfter = 3 * time.Second
	restartGiveUpAfter  = 6 * time.Second
)

var (
	codexComposerReady = regexp.MustCompile(`(?i)Ask Codex to do anything`)
	codexNewThread     = regexp.MustCompile(`>_\s*OpenAI Codex \(v`)
	stuckAuth          = regexp.MustCompile(`(?i)please\s+run\s+/login`)
	authCosignal       = regexp.MustCompile(`(?i)invalid api key|oauth|api error`)
	stuckError         = regexp.MustCompile(`(?i)API Error:\s*\d{3}`)
	stuckBadRequest    = regexp.MustCompile(`(?i)API Error:\s*400`)
	replyClasses       = []struct {
		key string
		re  *regexp.Regexp
	}{
		{"cpr", regexp.MustCompile(`\x1b\[\??\d+(?:;\d+)*R`)},
		{"da", regexp.MustCompile(`\x1b\[[?>]\d+(?:;\d+)*c`)},
	}
	// WorkingColumns are the lanes where "the agent is working"; every other column is parked.
	WorkingColumns = []string{"in_progress", "in_testing"}
)

// RestorableColumns are the columns whose tasks are expected to have a live session.
var RestorableColumns = map[string]bool{"in_progress": true, "awaiting_feedback": true, "in_review": true,
	"awaiting_user_action": true, "blocked": true, "in_testing": true, "pending_done": true}

// Notification is a hub row this subsystem files (createNotification).
type Notification struct {
	TaskID *int64
	RunID  *int64
	Type   string
	Title  string
}

// Deps is what the manager needs from the rest of the host. DB, Bus, Daemon and Settings are
// required; every func is optional (nil skips that side effect).
type Deps struct {
	DB       *sql.DB
	Bus      *bus.Bus
	Daemon   *daemon.Client
	Settings func() settings.Settings

	// Relaunch is the caller's start(): restart and retire-resume spawn through it.
	Relaunch func(taskID int64, resumeTitle, autoTitle string) (int64, error)
	// Notify files a hub notification (core-data's createNotification).
	Notify func(Notification)
	// RunWorking / ExtendWorking are agent-driver's concurrency heartbeat (markRunWorking,
	// extendRunWorking); live output only EXTENDS an open heartbeat.
	RunWorking    func(runID int64, working bool)
	ExtendWorking func(runID int64)
	// SetIdleClosed is the crash breaker's park (tasks' setIdleClosed — visible, no auto-resume); nil
	// writes task.idle_closed directly.
	SetIdleClosed func(taskID int64, closed bool)
	// ParkStuck parks a stuck-but-alive session's card in awaiting_user_action (judge verdict
	// "auto", the move, the Jira column sync). Called only from a working column.
	ParkStuck func(taskID int64, detail string)
	// TaskName is the session's display name for notifications (sessionDisplayName); TitleFor is
	// the task's session title (sessionTitleFor) for a Codex /clear re-rename and a fresh restart.
	TaskName func(taskID int64) string
	TitleFor func(taskID int64) string
	// SettleRun settles what a run's end takes with it: its task's background tasks and subagents.
	SettleRun func(taskID int64)
	// ClearTask is /stackboard_clear (the hooks sink's ResetTask): true when the task took it and its
	// session is being replaced. nil: the command reaches the harness like any other text.
	ClearTask func(taskID, runID int64) bool
	// ConversationCleared is a /clear typed into an agy, cursor or opencode session, whose hooks never
	// report one in time (the hooks sink's ConversationCleared). Optional.
	ConversationCleared func(taskID, runID int64)

	// Start is start()'s seams (start.go); Harness the shared harness helpers (resume decisions,
	// Settings → MCP ids). Both optional.
	Start   StartDeps
	Harness *Harness
}

type chunk struct {
	data   string
	offset int64
}

type session struct {
	runID, taskID int64
	cwd           string
	remoteHost    string
	pty           *daemon.Remote
	reattach      []chunk // non-nil while a re-attach seed is in flight
	seeding       bool
	needsSeed     bool
	replay        daemon.Replay
	pending       string
	pendingOffset int64
	flushTimer    *time.Timer
	startedAt     time.Time
	lastResizeAt  time.Time
	cols, rows    int
	fullscreen    bool
	kind          string // claude | codex | agy | pi | cursor | opencode ("" = an older daemon's)
	replyLastSent map[string]time.Time
	emitMu        sync.Mutex // keeps pty.data emits in offset order
}

type lock struct {
	taskID int64
	reason string
}

type deadBuffer struct {
	data       string
	offset     int64
	cols, rows int
	fullscreen bool
}

// Manager is the managed-run PTY manager. One per process.
type Manager struct {
	d Deps

	mu                sync.Mutex
	sessions          map[int64]*session
	locked            map[int64]lock
	composers         map[int64]string
	restarts          map[int64]*restartCall
	firedStuck        map[int64]bool
	silentStops       map[int64]bool
	stopping          map[int64]bool
	crashes           map[int64]crash
	dead              map[int64]deadBuffer
	deadOrder         []int64
	pendingAutoRename map[int64]string
	pendingClearFence map[int64]bool
	exitWaiters       map[int64][]chan struct{}
}

type crash struct {
	count  int
	lastAt time.Time
}

type restartCall struct {
	done  chan struct{}
	runID int64
	err   error
}

// New returns the manager and registers the daemon client's retire handler.
func New(d Deps) *Manager {
	if d.Bus == nil {
		d.Bus = bus.Default
	}
	m := &Manager{d: d, sessions: map[int64]*session{}, locked: map[int64]lock{}, composers: map[int64]string{},
		restarts: map[int64]*restartCall{}, firedStuck: map[int64]bool{}, silentStops: map[int64]bool{},
		stopping: map[int64]bool{}, crashes: map[int64]crash{}, dead: map[int64]deadBuffer{},
		pendingAutoRename: map[int64]string{}, pendingClearFence: map[int64]bool{}, exitWaiters: map[int64][]chan struct{}{}}
	if m.d.Relaunch == nil { // restart and retire-resume respawn through start()
		m.d.Relaunch = func(taskID int64, resume, auto string) (int64, error) {
			return m.Start(taskID, StartOpts{ResumeTitle: resume, AutoTitle: auto})
		}
	}
	if d.Daemon != nil {
		d.Daemon.OnRetired(m.ResumeRetired)
	}
	return m
}

func (m *Manager) settings() settings.Settings { return m.d.Settings() }

func (m *Manager) get(runID int64) *session {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sessions[runID]
}

// ── launch ────────────────────────────────────────────────────────────────

// Command is a session's spawn target.
type Command struct {
	File string
	Args []string
	Env  map[string]string
	// SpawnCwd is the LOCAL process cwd ("" = Cwd); a remote session's local ssh needs a real one.
	SpawnCwd string
}

// LaunchSpec is a managed session to start. The caller (tasks / agent-driver start()) resolves the
// task, workspaces, launcher, MCP servers and harness argv; the manager owns the run row's PTY.
type LaunchSpec struct {
	TaskID     int64
	Kind       string // claude | codex | agy | pi | cursor | opencode — decides the first-start rename
	Cwd        string // where the agent runs (a remote path for a remote session)
	RemoteHost string
	Fullscreen bool
	Rows       int    // spawn rows; 0 = 24 fullscreen, else terminal.scrollback_rows || 24
	AutoTitle  string // a FRESH session's title, /rename'd once the TUI is up ("" = none)
	Resuming   bool
	// CreateRun inserts the agent_run row (tasks' createRun); nil inserts a bare running row.
	CreateRun func() (int64, error)
	// Command builds the spawn once the run id exists (STACKBOARD_RUN_ID, per-run harness config).
	Command func(runID int64) (Command, error)
}

// Launch creates the run, spawns its PTY on the daemon and wires it. Returns the run id.
func (m *Manager) Launch(spec LaunchSpec) (int64, error) {
	var runID int64
	var err error
	if spec.CreateRun != nil {
		runID, err = spec.CreateRun()
	} else {
		var res sql.Result
		res, err = m.d.DB.Exec(`INSERT INTO agent_run (task_id, status) VALUES (?, 'running')`, spec.TaskID)
		if err == nil {
			runID, err = res.LastInsertId()
		}
	}
	if err != nil {
		return 0, err
	}
	cmd, err := spec.Command(runID)
	if err != nil {
		m.setRunStatus(runID, spec.TaskID, "failed", "spawn", 0)
		return 0, err
	}
	rows := spec.Rows
	if rows == 0 {
		rows = SpawnRows(m.settings(), spec.Fullscreen)
	}
	spawnCwd := cmd.SpawnCwd
	if spawnCwd == "" {
		spawnCwd = spec.Cwd
	}
	var host *string
	if spec.RemoteHost != "" {
		host = &spec.RemoteHost
	}
	fs := spec.Fullscreen
	s := &session{runID: runID, taskID: spec.TaskID, cwd: spec.Cwd, remoteHost: spec.RemoteHost, startedAt: time.Now(),
		cols: 120, rows: rows, fullscreen: spec.Fullscreen, kind: spec.Kind}
	m.mu.Lock()
	onData, onExit := m.handlers(s)
	s.pty = m.d.Daemon.Spawn(runID, daemon.SpawnSpec{File: cmd.File, Args: cmd.Args, Cwd: spawnCwd, Env: cmd.Env,
		Cols: 120, Rows: rows, Meta: daemon.Meta{TaskID: spec.TaskID, Cwd: spec.Cwd, RemoteHost: host, Fullscreen: &fs, Kind: spec.Kind}},
		onData, onExit)
	m.sessions[runID] = s
	m.mu.Unlock()
	m.d.Bus.Emit(bus.RunLifecycle, bus.RunLifecyclePayload{RunID: runID, TaskID: spec.TaskID, Status: "running"})

	// Auto-rename a fresh session once its TUI is up. Codex, agy and cursor anchor on their composer
	// painting (none fires a SessionStart at launch); Claude on the SessionStart hook, fenced from
	// spawn. pi is named by --name, opencode by its plugin (it has no /rename).
	if spec.AutoTitle != "" && !spec.Resuming {
		switch spec.Kind {
		case "codex", "agy", "cursor":
			m.renameOnComposer(runID, spec.Kind, spec.AutoTitle, 0)
		case "claude":
			m.mu.Lock()
			m.pendingAutoRename[runID] = spec.AutoTitle
			m.mu.Unlock()
			m.LockInput(runID, "Naming session…")
			time.AfterFunc(firstStartFence, func() {
				m.mu.Lock()
				_, still := m.pendingAutoRename[runID]
				delete(m.pendingAutoRename, runID)
				m.mu.Unlock()
				if still {
					m.UnlockInput(runID)
				}
			})
		}
	}
	return runID, nil
}

// handlers are a session's daemon callbacks (fresh start and re-attach alike). They take mu, so a
// frame racing the caller's setup waits for it.
func (m *Manager) handlers(s *session) (func(string, int64), func(daemon.Exit)) {
	return func(data string, off int64) {
		m.mu.Lock()
		if s.seeding {
			s.reattach = append(s.reattach, chunk{data, off})
			m.mu.Unlock()
			return
		}
		fresh, flushNow, ok := m.ingestLocked(s, chunk{data, off})
		m.mu.Unlock()
		if !ok {
			return
		}
		m.afterIngest(s, fresh, flushNow)
	}, func(e daemon.Exit) { m.onExit(s, e) }
}

// ingestLocked applies one daemon frame to the mirror: the daemon owns the offsets, so bytes the
// mirror already covers are skipped (what matters right after a re-attach seed). mu held.
func (m *Manager) ingestLocked(s *session, c chunk) (fresh string, flushNow, ok bool) {
	data, off := c.data, c.offset
	n := int64(daemon.Len16(data))
	if off+n <= s.replay.Total {
		return "", false, false
	}
	if off < s.replay.Total {
		data = daemon.Drop16(data, int(s.replay.Total-off))
		off = s.replay.Total
	}
	s.replay.Append(data)
	if s.pending == "" {
		s.pendingOffset = off
	}
	s.pending += data
	if daemon.Len16(s.pending) >= flushMax {
		return data, true, true
	}
	if s.flushTimer == nil {
		s.flushTimer = time.AfterFunc(flushEvery, func() { m.flush(s) })
	}
	return data, false, true
}

func (m *Manager) afterIngest(s *session, fresh string, flushNow bool) {
	if m.d.ExtendWorking != nil {
		m.d.ExtendWorking(s.runID)
	}
	if flushNow {
		m.flush(s)
	}
	m.detectStuckError(s, fresh)
	m.detectCodexNewThread(s, fresh)
}

// flush emits the coalesced output as ONE pty.data event carrying its first unit's offset.
// Idempotent: nothing pending, nothing emitted.
func (m *Manager) flush(s *session) {
	s.emitMu.Lock()
	defer s.emitMu.Unlock()
	m.mu.Lock()
	if s.flushTimer != nil {
		s.flushTimer.Stop()
		s.flushTimer = nil
	}
	data, off := s.pending, s.pendingOffset
	s.pending = ""
	m.mu.Unlock()
	if data == "" {
		return
	}
	m.d.Bus.Emit(bus.PtyData, bus.PtyDataPayload{RunID: s.runID, Data: data, Offset: off})
}

func (m *Manager) onExit(s *session, e daemon.Exit) {
	m.flush(s) // final bytes before the lifecycle event
	runID, taskID := s.runID, s.taskID
	m.mu.Lock()
	silent := m.silentStops[runID]
	delete(m.silentStops, runID)
	delete(m.stopping, runID)
	m.mu.Unlock()
	// A terminating signal arrives as a signal OR as 128+n (137 SIGKILL, 143 SIGTERM).
	kill := e.Signal
	if kill == 0 {
		switch e.ExitCode {
		case 137:
			kill = 9
		case 143:
			kill = 15
		}
	}
	status := "failed"
	switch {
	case kill == 9 || kill == 15:
		status = "killed"
	case e.ExitCode == 0:
		status = "completed"
	}
	reason := fmt.Sprintf("exit:%d", e.ExitCode)
	if kill != 0 {
		reason = fmt.Sprintf("signal:%d", kill)
	}
	m.setRunStatus(runID, taskID, status, reason, time.Since(s.startedAt).Milliseconds())
	if m.d.RunWorking != nil {
		m.d.RunWorking(runID, false)
	}
	life := "exited"
	if status == "killed" {
		life = "killed"
	}
	m.d.Bus.Emit(bus.RunLifecycle, bus.RunLifecyclePayload{RunID: runID, TaskID: taskID, Status: life})
	m.notifyExit(runID)
	if status == "failed" && !silent { // keep the crash output replayable
		m.mu.Lock()
		m.dead[runID] = deadBuffer{s.replay.Read(), s.replay.Total, s.cols, s.rows, s.fullscreen}
		m.deadOrder = append(m.deadOrder, runID)
		if len(m.deadOrder) > maxDeadBuffers {
			delete(m.dead, m.deadOrder[0])
			m.deadOrder = m.deadOrder[1:]
		}
		m.mu.Unlock()
	}
	m.cleanup(s)
	switch {
	case status == "failed" && !silent:
		m.crashBreaker(runID, taskID, e.ExitCode)
	case status == "completed" || status == "killed":
		m.mu.Lock()
		delete(m.crashes, taskID) // a clean or deliberate exit ends a crash streak
		m.mu.Unlock()
	}
}

// crashBreaker counts consecutive crashes (5-min window); past crash_guard.max_restarts the task is
// parked via idle_closed — NOT auto_resume_suppressed, which would hide it from Sessions.
func (m *Manager) crashBreaker(runID, taskID int64, exitCode int) {
	maxRestarts := int(Num(m.settings(), "crash_guard", "max_restarts"))
	now := time.Now()
	m.mu.Lock()
	prev, had := m.crashes[taskID]
	count := 1
	if had && now.Sub(prev.lastAt) <= crashWindow {
		count = prev.count + 1
	}
	parked := count > maxRestarts
	if parked {
		delete(m.crashes, taskID)
	} else {
		m.crashes[taskID] = crash{count, now}
	}
	m.mu.Unlock()
	if parked {
		if m.d.SetIdleClosed != nil {
			m.d.SetIdleClosed(taskID, true)
		} else if _, err := m.d.DB.Exec(`UPDATE task SET idle_closed = 1 WHERE id = ?`, taskID); err != nil {
			log.Printf("[pty] park task %d: %v", taskID, err)
		}
		log.Printf("[pty] task %d crashed %d× (after %d restarts) — parking (idle_closed: still listed, no auto-resume) until manual restart", taskID, count, maxRestarts)
	}
	name := m.taskName(taskID)
	title := fmt.Sprintf("Session %s Crashed (exit:%d)", name, exitCode)
	if parked {
		title = fmt.Sprintf("Session %s stopped after %d restarts — restart to retry", name, maxRestarts)
	}
	m.notify(&taskID, &runID, "session_crashed", title)
}

func (m *Manager) taskName(taskID int64) string {
	if m.d.TaskName != nil {
		return m.d.TaskName(taskID)
	}
	var key sql.NullString
	_ = m.d.DB.QueryRow(`SELECT jira_key FROM task WHERE id = ?`, taskID).Scan(&key)
	if key.Valid {
		return key.String
	}
	return fmt.Sprintf("#%d", taskID)
}

func (m *Manager) notify(taskID, runID *int64, typ, title string) {
	if m.d.Notify != nil {
		m.d.Notify(Notification{TaskID: taskID, RunID: runID, Type: typ, Title: title})
	}
}

// setRunStatus is lib/runs.ts setRunStatus for the transitions this manager makes, plus the settle
// a run's end implies (its background tasks and subagents go with it; no Stop follows an exit).
func (m *Manager) setRunStatus(runID, taskID int64, status, reason string, durationMs int64) {
	var ended any
	if status != "running" && status != "paused" {
		ended = time.Now().Unix()
	}
	var dur any
	if durationMs > 0 {
		dur = durationMs
	}
	if _, err := m.d.DB.Exec(`UPDATE agent_run SET status = ?, ended_at = COALESCE(?, ended_at),
       exit_reason = COALESCE(?, exit_reason), duration_ms = COALESCE(?, duration_ms) WHERE id = ?`,
		status, ended, reason, dur, runID); err != nil {
		log.Printf("[pty] run %d status: %v", runID, err)
	}
	if ended != nil && m.d.SettleRun != nil {
		m.d.SettleRun(taskID)
	}
}

func (m *Manager) cleanup(s *session) {
	m.flush(s)
	m.mu.Lock()
	delete(m.firedStuck, s.runID)
	delete(m.composers, s.runID)
	delete(m.pendingAutoRename, s.runID)
	delete(m.pendingClearFence, s.runID)
	if m.sessions[s.runID] == s {
		delete(m.sessions, s.runID)
	}
	m.mu.Unlock()
	s.pty.Dispose()
	m.UnlockInput(s.runID) // a PTY dying mid-rename must not leave the mirrors disabled
}

// notifyExit wakes OnceExited and restart waiters.
func (m *Manager) notifyExit(runID int64) {
	m.mu.Lock()
	ws := m.exitWaiters[runID]
	delete(m.exitWaiters, runID)
	m.mu.Unlock()
	for _, w := range ws {
		close(w)
	}
}

func (m *Manager) exitChan(runID int64) chan struct{} {
	ch := make(chan struct{})
	m.mu.Lock()
	m.exitWaiters[runID] = append(m.exitWaiters[runID], ch)
	m.mu.Unlock()
	return ch
}

// ── re-attach ─────────────────────────────────────────────────────────────

// ReattachAll adopts the managed sessions the daemon kept alive across a host restart: no spawn, no
// --resume. Skips aux keys (negative), sessions without meta and ones already held. Idempotent.
func (m *Manager) ReattachAll() int {
	n := 0
	for _, info := range m.d.Daemon.List() {
		runID := info.Key
		if runID < 0 || m.get(runID) != nil {
			continue
		}
		meta := info.ParsedMeta()
		if meta == nil {
			continue
		}
		s := &session{runID: runID, taskID: meta.TaskID, cwd: meta.Cwd, startedAt: time.Now(), cols: info.Cols,
			rows: info.Rows, seeding: true, kind: meta.Kind}
		if meta.RemoteHost != nil {
			s.remoteHost = *meta.RemoteHost
		}
		if meta.Fullscreen != nil {
			s.fullscreen = *meta.Fullscreen
		}
		m.mu.Lock()
		if m.sessions[runID] != nil {
			m.mu.Unlock()
			continue
		}
		onData, onExit := m.handlers(s) // frames park until seeded
		s.pty = m.d.Daemon.Attach(runID, info.Pid, onData, onExit)
		m.sessions[runID] = s
		m.mu.Unlock()
		// The cold-start sweep marked it killed; the daemon just proved it alive.
		if _, err := m.d.DB.Exec(`UPDATE agent_run SET status = 'running', ended_at = NULL, exit_reason = NULL WHERE id = ?`, runID); err != nil {
			log.Printf("[pty.reattach] revive run %d: %v", runID, err)
		}
		data, total, _, err := m.d.Daemon.Buffer(runID)
		m.mu.Lock()
		if err != nil {
			s.needsSeed = true
			log.Printf("[pty.reattach] buffer fetch failed for run %d: %v", runID, err)
		} else {
			s.replay.Seed(data, total)
		}
		s.seeding = false
		parked := s.reattach
		s.reattach = nil
		var after []struct {
			fresh string
			now   bool
		}
		for _, c := range parked {
			if fresh, now, ok := m.ingestLocked(s, c); ok {
				after = append(after, struct {
					fresh string
					now   bool
				}{fresh, now})
			}
		}
		m.mu.Unlock()
		for _, a := range after {
			m.afterIngest(s, a.fresh, a.now)
		}
		m.d.Bus.Emit(bus.RunLifecycle, bus.RunLifecyclePayload{RunID: runID, TaskID: s.taskID, Status: "running"})
		n++
		log.Printf("[pty.reattach] re-attached run %d (task %d, pid %d)", runID, s.taskID, info.Pid)
	}
	if n > 0 {
		log.Printf("[pty.reattach] re-attached %d live session(s)", n)
	}
	return n
}

// EnsureSeeded retries a re-attach seed that failed, before a client reads the mirror — only while
// the mirror is untouched (overwriting live output would rewind a client's dedup).
func (m *Manager) EnsureSeeded(runID int64) {
	m.mu.Lock()
	s := m.sessions[runID]
	if s == nil || !s.needsSeed {
		m.mu.Unlock()
		return
	}
	s.needsSeed = false
	if s.replay.Total != 0 {
		m.mu.Unlock()
		return
	}
	m.mu.Unlock()
	data, total, _, err := m.d.Daemon.Buffer(runID)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		s.needsSeed = true
		log.Printf("[pty.ensureSeeded] buffer fetch failed for run %d: %v", runID, err)
		return
	}
	if s.replay.Total == 0 {
		s.replay.Seed(data, total)
	}
}

// ── input ─────────────────────────────────────────────────────────────────

// Write forwards keystrokes; fromUser ones also feed the composer model. False when not live.
func (m *Manager) Write(runID int64, data string, fromUser bool) bool {
	s := m.get(runID)
	if s == nil {
		return false
	}
	submitted := ""
	if fromUser {
		submitted = m.updateComposer(runID, s.taskID, data)
		if m.takeClear(s, submitted) {
			return true // never reaches the TUI: the session is being replaced
		}
	}
	if out := m.dedupReplies(s, data); out != "" {
		s.pty.Write(out)
	}
	m.renameAfterClear(s, submitted)
	return true
}

var (
	bracketedPaste = regexp.MustCompile("(?s)\x1b\\[200~(.*?)\x1b\\[201~")
	pasteMarker    = regexp.MustCompile("\x1b\\[20[01]~")
	altEnter       = regexp.MustCompile("\x1b[\r\n]")
	csiSeq         = regexp.MustCompile("\x1b\\[[0-?]*[ -/]*[@-~]")
	ss3Seq         = regexp.MustCompile("(?s)\x1bO.")
	escSeq         = regexp.MustCompile("(?s)\x1b.")
)

// stackboardClear is the command as typed, and as Claude's TUI submits the plugin the hooks dir ships
// (`/stackboard:stackboard_clear`, assets/hooks/stackboard).
var stackboardClear = regexp.MustCompile(`^/(stackboard:)?stackboard_clear$`)

// IsStackboardClear: text is /stackboard_clear.
func IsStackboardClear(text string) bool { return stackboardClear.MatchString(strings.TrimSpace(text)) }

// takeClear runs /stackboard_clear when submitted is it. Caught here, at the input every harness's
// session takes (keystrokes, the composer, the queue), it needs no harness to know the command.
func (m *Manager) takeClear(s *session, submitted string) bool {
	return m.d.ClearTask != nil && IsStackboardClear(submitted) && m.d.ClearTask(s.taskID, s.runID)
}

// updateComposer re-derives the composer line from the user's raw keystrokes and emits
// run.composer_changed when has-text flips. It returns the last line an Enter in data submitted.
func (m *Manager) updateComposer(runID, taskID int64, data string) (submitted string) {
	m.mu.Lock()
	prev := m.composers[runID]
	m.mu.Unlock()
	next, submitted := Composer(prev, data)
	if next == prev {
		return submitted
	}
	m.mu.Lock()
	m.composers[runID] = next
	_, live := m.sessions[runID]
	m.mu.Unlock()
	before, after := strings.TrimSpace(prev) != "", strings.TrimSpace(next) != ""
	if before != after && live {
		m.d.Bus.Emit(bus.RunComposerChanged, bus.RunComposerChangedPayload{RunID: runID, TaskID: taskID, HasText: after})
	}
	return submitted
}

// Composer is the composer line after the user's raw keystrokes data land on prev, and the last
// line an Enter in data submitted.
func Composer(prev, data string) (next, submitted string) {
	seq := bracketedPaste.ReplaceAllStringFunc(data, func(p string) string {
		inner := p[len("\x1b[200~") : len(p)-len("\x1b[201~")]
		return strings.NewReplacer("\r", "\x00", "\n", "\x00").Replace(inner)
	})
	seq = pasteMarker.ReplaceAllString(seq, "")
	seq = altEnter.ReplaceAllString(seq, "\x00")
	seq = csiSeq.ReplaceAllString(seq, "")
	seq = ss3Seq.ReplaceAllString(seq, "")
	seq = escSeq.ReplaceAllString(seq, "")
	line := []rune(prev)
	for _, ch := range seq {
		switch {
		case ch == 0:
			line = append(line, '\n')
		case ch == '\r' || ch == '\n':
			submitted = string(line)
			line = line[:0]
		case ch == 0x7f || ch == 0x08:
			if len(line) > 0 {
				line = line[:len(line)-1]
			}
		case ch == 0x15 || ch == 0x03:
			line = line[:0]
		case ch >= 0x20:
			line = append(line, ch)
		}
	}
	return string(line), submitted
}

// HasPendingInput: the user has text typed but not sent.
func (m *Manager) HasPendingInput(runID int64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return strings.TrimSpace(m.composers[runID]) != ""
}

// dedupReplies forwards the first CPR and DA reply per 200 ms and strips repeats: N mirrors each
// answer the TUI's terminal queries.
func (m *Manager) dedupReplies(s *session, data string) string {
	if !strings.Contains(data, "\x1b") {
		return data
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if s.replyLastSent == nil {
		s.replyLastSent = map[string]time.Time{}
	}
	now := time.Now()
	out := data
	for _, c := range replyClasses {
		if !c.re.MatchString(out) {
			continue
		}
		if now.Sub(s.replyLastSent[c.key]) < replyWindow {
			out = c.re.ReplaceAllString(out, "")
		} else {
			s.replyLastSent[c.key] = now
		}
	}
	return out
}

// LockInput fences user input and broadcasts it (the internal /rename writes go raw, unaffected).
func (m *Manager) LockInput(runID int64, reason string) {
	m.mu.Lock()
	s := m.sessions[runID]
	if s == nil {
		m.mu.Unlock()
		return
	}
	m.locked[runID] = lock{s.taskID, reason}
	m.mu.Unlock()
	m.d.Bus.Emit(bus.RunInputLocked, bus.RunInputLockedPayload{RunID: runID, TaskID: s.taskID, Locked: true, Reason: reason})
}

// UnlockInput releases a fence; no-op when not fenced.
func (m *Manager) UnlockInput(runID int64) {
	m.mu.Lock()
	held, ok := m.locked[runID]
	delete(m.locked, runID)
	m.mu.Unlock()
	if ok {
		m.d.Bus.Emit(bus.RunInputLocked, bus.RunInputLockedPayload{RunID: runID, TaskID: held.taskID, Locked: false, Reason: ""})
	}
}

// TakePendingAutoRename consumes the first-start rename start() deferred to SessionStart.
func (m *Manager) TakePendingAutoRename(runID int64) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.pendingAutoRename[runID]
	if !ok {
		return ""
	}
	delete(m.pendingAutoRename, runID)
	return t
}

// FenceForClearReinject fences the instant a /clear tears the session down (SessionEnd:clear); the
// matching SessionStart:clear's RenameAfterSettle claims it. Self-heals after 30 s.
func (m *Manager) FenceForClearReinject(runID int64) {
	if m.get(runID) == nil {
		return
	}
	m.LockInput(runID, "Renaming session…")
	m.mu.Lock()
	m.pendingClearFence[runID] = true
	m.mu.Unlock()
	time.AfterFunc(firstStartFence, func() {
		m.mu.Lock()
		held := m.pendingClearFence[runID]
		delete(m.pendingClearFence, runID)
		m.mu.Unlock()
		if held {
			m.UnlockInput(runID)
		}
	})
}

var (
	// composerReady is each typed-rename harness's idle composer: a /rename typed before it paints is lost.
	composerReady = map[string]*regexp.Regexp{
		"codex":  codexComposerReady,
		"agy":    regexp.MustCompile(`\? for shortcuts|(Auto|Plan) mode:|bypass permissions on`), // default | auto | plan | bypass mode's footer
		"cursor": regexp.MustCompile(`(?i)Plan, search, build anything`),
	}
	// newConversation is a submitted /clear (agy, cursor) or its aliases (/new, cursor's /new-chat).
	newConversation = regexp.MustCompile(`^/(clear|new|new-?chat)$`)
	// renameApplied is a harness's own rename confirmation: Codex "Session renamed to X", agy
	// "Conversation renamed to: X", cursor "Renamed chat to X" (whitespace collapsed).
	renameApplied = regexp.MustCompile(`(?i)renamed(chat)?to:?`)
)

// renameOnComposer anchors a rename on kind's composer painting after since; a composer that never
// appears releases the fence rather than locking the terminal for good.
func (m *Manager) renameOnComposer(runID int64, kind, title string, since int64) {
	m.LockInput(runID, "Naming session…")
	go func() {
		ok := m.waitForBuffer(runID, since, func(fresh string) bool {
			return composerReady[kind].MatchString(StripAnsiForScan(fresh))
		}, firstStartFence)
		if !ok {
			log.Printf("[pty] %s composer never appeared run=%d; skipping auto-rename", kind, runID)
			m.UnlockInput(runID)
			return
		}
		m.RenameAfterSettle(runID, title, 250*time.Millisecond)
	}()
}

// renameAfterClear restores the name a /clear drops on agy and cursor, which report no clear of their
// own (Claude's comes through its hook, Codex's off its banner; pi's plugin re-names its own): once
// the new conversation's composer paints, /rename it — and reports the clear, so the card parks idle
// like a Claude one (Deps.ConversationCleared). opencode's /new (/clear) only reaches its plugin with
// the NEXT prompt (the TUI creates the session on submit), too late to park the card: it is reported
// here too, and the plugin names the new session itself.
// ponytail: only a /clear typed or sent whole — one picked off the slash menu by prefix is missed.
func (m *Manager) renameAfterClear(s *session, submitted string) {
	if (s.kind != "agy" && s.kind != "cursor" && s.kind != "opencode") || !newConversation.MatchString(strings.TrimSpace(submitted)) {
		return
	}
	if m.d.ConversationCleared != nil {
		go m.d.ConversationCleared(s.taskID, s.runID) // takes the task lock: off the keystroke path
	}
	if m.d.TitleFor != nil && s.kind != "opencode" {
		m.renameOnComposer(s.runID, s.kind, m.d.TitleFor(s.taskID), m.total(s))
	}
}

// RenameAfterSettle types `/rename <title>` after a settle, fenced for the whole window.
func (m *Manager) RenameAfterSettle(runID int64, title string, delay time.Duration) {
	if m.get(runID) == nil {
		return
	}
	m.mu.Lock()
	delete(m.pendingClearFence, runID) // claim a SessionEnd:clear fence: this owns the unlock now
	m.mu.Unlock()
	m.LockInput(runID, "Renaming session…")
	go m.runRenameSequence(runID, title, delay)
}

// runRenameSequence gates every step on terminal EVIDENCE: the Enter only after the title echoes
// (else ^U and skip — unnamed beats corrupted), the unlock after OSC 0 carries the title or Codex
// says "Session renamed to". Always unlocks.
func (m *Manager) runRenameSequence(runID int64, title string, delay time.Duration) {
	time.Sleep(delay)
	s := m.get(runID)
	if s == nil {
		m.UnlockInput(runID)
		return
	}
	wroteAt := m.total(s)
	s.pty.Write("/rename " + title) // raw: bypasses the fence
	flat := collapseWS(title)
	echoed := m.waitForBuffer(runID, wroteAt, func(fresh string) bool {
		return strings.Contains(collapseWS(StripAnsiForScan(fresh)), flat)
	}, renameEchoTimeout)
	if s = m.get(runID); s == nil {
		m.UnlockInput(runID)
		return
	}
	if !echoed {
		s.pty.Write("\x15")
		log.Printf("[pty] rename echo timed out run=%d; composer cleared, rename skipped", runID)
		m.UnlockInput(runID)
		return
	}
	submittedAt := m.total(s)
	s.pty.Write("\r")
	osc := regexp.MustCompile(`\]0;[^\x07\x1b]*` + regexp.QuoteMeta(title))
	confirmed := regexp.MustCompile(renameApplied.String() + regexp.QuoteMeta(flat))
	applied := m.waitForBuffer(runID, submittedAt, func(fresh string) bool {
		return osc.MatchString(fresh) || confirmed.MatchString(collapseWS(StripAnsiForScan(fresh)))
	}, renameApplyTimeout)
	if !applied {
		log.Printf("[pty] rename apply unconfirmed run=%d; releasing fence anyway", runID)
	}
	m.UnlockInput(runID)
}

var wsRun = regexp.MustCompile(`\s+`)

func collapseWS(s string) string { return wsRun.ReplaceAllString(s, "") }

func (m *Manager) total(s *session) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return s.replay.Total
}

// WriteAndSubmit writes PasteWrap(text) and sends Enter only once the buffer echoes the text (its
// whitespace-collapsed head/tail, or a "[Pasted text #N" placeholder) — blind after 45 s.
func (m *Manager) WriteAndSubmit(runID int64, text string) bool {
	s := m.get(runID)
	if s == nil {
		return false
	}
	if m.takeClear(s, text) {
		return true
	}
	wroteAt := m.total(s)
	if !m.Write(runID, PasteWrap(text), false) {
		return false
	}
	echo := EchoOf(text)
	go func() {
		echoed := m.waitForBuffer(runID, wroteAt, echo, renameEchoTimeout)
		if !echoed {
			log.Printf("[pty] message echo timed out run=%d; submitting blind", runID)
		}
		m.Write(runID, "\r", false)
		m.renameAfterClear(s, text)
	}()
	return true
}

var pastedPlaceholder = regexp.MustCompile(`\[Pastedtext#\d+`)

// EchoOf tests output written after text for text having reached the composer: its
// whitespace-collapsed head or tail, or a "[Pasted text #N" placeholder. Enter is sent only once it
// matches — in the same read as the text, Claude Code takes it as a newline and submits nothing.
func EchoOf(text string) func(fresh string) bool {
	flat := collapseWS(text)
	head, tail := daemon.Head16(flat, 60), daemon.Tail16(flat, 60)
	shortHead, shortTail := daemon.Head16(flat, 16), daemon.Tail16(flat, 16)
	return func(fresh string) bool {
		seen := collapseWS(StripAnsiForScan(fresh))
		return strings.Contains(seen, head) || strings.Contains(seen, tail) ||
			(daemon.Len16(shortHead) >= 8 && strings.Contains(seen, shortHead)) ||
			(daemon.Len16(shortTail) >= 8 && strings.Contains(seen, shortTail)) || pastedPlaceholder.MatchString(seen)
	}
}

// waitForBuffer polls (250 ms) until test matches output appended AFTER since; false on timeout or
// the session's death.
func (m *Manager) waitForBuffer(runID, since int64, test func(string) bool, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		m.mu.Lock()
		s := m.sessions[runID]
		var fresh string
		var n int64
		if s != nil {
			n = min(s.replay.Total-since, 16_000)
			if n > 0 {
				fresh = s.replay.Last(int(n))
			}
		}
		m.mu.Unlock()
		if s == nil {
			return false
		}
		if n > 0 && test(fresh) {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// ── geometry ──────────────────────────────────────────────────────────────

// Resize sizes the PTY (≥ 20 x 8); false when not live.
func (m *Manager) Resize(runID int64, cols, rows int) bool {
	m.mu.Lock()
	s := m.sessions[runID]
	if s == nil {
		m.mu.Unlock()
		return false
	}
	c, r := max(20, cols), max(minRows, rows)
	s.cols, s.rows, s.lastResizeAt = c, r, time.Now()
	m.mu.Unlock()
	s.pty.Resize(c, r)
	return true
}

// Rerender nudges the TUI one column narrower and back (two SIGWINCHs): a resize swallowed during
// startup leaves the transcript wrapped at the spawn width, and re-sending the same size is no
// SIGWINCH. No-op at ≤ 20 cols.
func (m *Manager) Rerender(runID int64) bool {
	m.mu.Lock()
	s := m.sessions[runID]
	if s == nil {
		m.mu.Unlock()
		return false
	}
	c, r := s.cols, s.rows
	m.mu.Unlock()
	if c <= 20 {
		return false
	}
	m.Resize(runID, c-1, r)
	m.Resize(runID, c, r)
	return true
}

// HasViewer is always false: the size lease that answered it died with the web UI.
func (m *Manager) HasViewer(int64) bool { return false }

// ── lifecycle ─────────────────────────────────────────────────────────────

// StopOpts tune a Stop.
type StopOpts struct {
	Hard bool // SIGKILL instead of SIGTERM
	// Silent suppresses the crash notification for a deliberate kill (a SIGTERM shows as exit 143).
	Silent bool
	// KeepWorktreeProcesses skips the worktree sweep — a successor spawned into the same worktree
	// would be killed by the delayed sweep.
	KeepWorktreeProcesses bool
}

// Stop kills a session; false when not live. Between here and the exit IsStopping is true.
func (m *Manager) Stop(runID int64, o StopOpts) bool {
	s := m.get(runID)
	if s == nil {
		return false
	}
	sig := "SIGTERM"
	if o.Hard {
		sig = "SIGKILL"
	}
	s.pty.Kill(sig)
	if !o.KeepWorktreeProcesses {
		git.KillWorktreeProcesses(s.cwd, s.remoteHost)
	}
	m.mu.Lock()
	if o.Silent {
		m.silentStops[runID] = true
	}
	m.stopping[runID] = true
	m.mu.Unlock()
	return true
}

// Kill is Stop with the defaults.
func (m *Manager) Kill(runID int64) bool { return m.Stop(runID, StopOpts{}) }

// Alive: this process holds a PTY for the run.
func (m *Manager) Alive(runID int64) bool { return m.get(runID) != nil }

// IsStopping: between Stop and the exit — still live, but nothing may be typed into it.
func (m *Manager) IsStopping(runID int64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stopping[runID]
}

// OnceExited runs cb once the run's PTY has exited (at once when it is gone), or after timeout.
func (m *Manager) OnceExited(runID int64, cb func(), timeout time.Duration) {
	if !m.Alive(runID) {
		cb()
		return
	}
	if timeout == 0 {
		timeout = 8 * time.Second
	}
	ch := m.exitChan(runID)
	go func() {
		select {
		case <-ch:
		case <-time.After(timeout):
		}
		cb()
	}()
}

// Restart stops a live PTY (SIGTERM → SIGKILL at 3 s → evict at 6 s) and respawns the task, resuming
// its session (or fresh under freshTitle). Concurrent calls for one run share the first. (0, nil)
// when the run has no live PTY.
func (m *Manager) Restart(runID int64, freshTitle string) (int64, error) {
	m.mu.Lock()
	if c := m.restarts[runID]; c != nil {
		m.mu.Unlock()
		<-c.done
		return c.runID, c.err
	}
	c := &restartCall{done: make(chan struct{})}
	m.restarts[runID] = c
	m.mu.Unlock()
	c.runID, c.err = m.doRestart(runID, freshTitle)
	m.mu.Lock()
	delete(m.restarts, runID)
	m.mu.Unlock()
	close(c.done)
	return c.runID, c.err
}

func (m *Manager) doRestart(runID int64, freshTitle string) (int64, error) {
	s := m.get(runID)
	if s == nil {
		return 0, nil
	}
	pid := s.pty.Pid()
	log.Printf("[pty.restart] runId=%d taskId=%d pid=%d — restarting", runID, s.taskID, pid)
	if !ledger.PidAlive(pid) {
		m.cleanup(s)
	} else {
		m.mu.Lock()
		m.silentStops[runID] = true
		m.mu.Unlock()
		exited := m.exitChan(runID)
		s.pty.Kill("SIGTERM")
		killer := time.AfterFunc(restartSigkillAfter, func() {
			log.Printf("[pty.restart] pid=%d did not exit within 3s — SIGKILL", pid)
			s.pty.Kill("SIGKILL")
			_ = platform.KillPid(pid) // node-pty's kill can no-op once the leader detached
		})
		select {
		case <-exited:
		case <-time.After(restartGiveUpAfter):
			log.Printf("[pty.restart] pid=%d stuck after 6s — force-evicting", pid)
			m.cleanup(s)
		}
		killer.Stop()
	}
	if m.d.Relaunch == nil {
		return 0, errors.New("restart: no launcher wired")
	}
	resume, auto := "", freshTitle
	if freshTitle == "" {
		var csid sql.NullString
		_ = m.d.DB.QueryRow(`SELECT claude_session_id FROM task WHERE id = ?`, s.taskID).Scan(&csid)
		resume = csid.String
		if resume == "" && m.d.TitleFor != nil {
			auto = m.d.TitleFor(s.taskID)
		}
	}
	id, err := m.d.Relaunch(s.taskID, resume, auto)
	if err == nil {
		log.Printf("[pty.restart] respawned taskId=%d as runId=%d", s.taskID, id)
	}
	return id, err
}

// ── reads ─────────────────────────────────────────────────────────────────

// LiveRunIDs is every run this process holds a PTY for.
func (m *Manager) LiveRunIDs() []int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]int64, 0, len(m.sessions))
	for id := range m.sessions {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

// LiveRunIDForTask is the first (lowest) live run of a task; 0 when none.
func (m *Manager) LiveRunIDForTask(taskID int64) int64 {
	for _, id := range m.LiveRunIDs() {
		if s := m.get(id); s != nil && s.taskID == taskID {
			return id
		}
	}
	return 0
}

// LiveTaskIDs is the distinct tasks with a live PTY.
func (m *Manager) LiveTaskIDs() []int64 {
	seen := map[int64]bool{}
	var out []int64
	for _, id := range m.LiveRunIDs() {
		if s := m.get(id); s != nil && !seen[s.taskID] {
			seen[s.taskID] = true
			out = append(out, s.taskID)
		}
	}
	return out
}

// BufferState is the replay and its END offset (covering [offset-len(data), offset)) plus geometry,
// the fence and the terminal settings. Never nil: a crashed run serves its dead buffer, an unknown
// one an empty 120x24.
type BufferState struct {
	Data              string  `json:"data"`
	Offset            int64   `json:"offset"`
	Running           bool    `json:"running"`
	InputLocked       bool    `json:"inputLocked"`
	LockReason        string  `json:"lockReason"`
	Cols              int     `json:"cols"`
	Rows              int     `json:"rows"`
	BottomPaddingRows float64 `json:"bottomPaddingRows"`
	ScrollSensitivity float64 `json:"scrollSensitivity"`
	Fullscreen        bool    `json:"fullscreen"`
}

// GetBufferState is that state for one run.
func (m *Manager) GetBufferState(runID int64) BufferState {
	st := m.settings()
	b := BufferState{Cols: 120, Rows: defaultRows, BottomPaddingRows: Num(st, "terminal", "bottom_padding_rows"),
		ScrollSensitivity: Num(st, "terminal", "scroll_sensitivity")}
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sessions[runID]
	if s == nil {
		if d, ok := m.dead[runID]; ok {
			b.Data, b.Offset, b.Cols, b.Rows, b.Fullscreen = d.data, d.offset, d.cols, d.rows, d.fullscreen
		}
		return b
	}
	l, locked := m.locked[runID]
	b.Data, b.Offset, b.Running = s.replay.Read(), s.replay.Total, true
	b.InputLocked, b.LockReason = locked, l.reason
	b.Cols, b.Rows, b.Fullscreen = s.cols, s.rows, s.fullscreen
	return b
}

// Cwd is the run's working directory ("" when not live); RemoteHost its ssh host.
func (m *Manager) Cwd(runID int64) string {
	if s := m.get(runID); s != nil {
		return s.cwd
	}
	return ""
}

func (m *Manager) RemoteHost(runID int64) string {
	if s := m.get(runID); s != nil {
		return s.remoteHost
	}
	return ""
}

// ── detectors ─────────────────────────────────────────────────────────────

// detectStuckError scans the 4000-unit ANSI-stripped tail for a fatal-but-alive banner (dead auth,
// an API error): no Stop hook and no exit fire, so this is the only chance to ping. Once per run;
// parks the card from a working column.
func (m *Manager) detectStuckError(s *session, fresh string) {
	if !strings.Contains(fresh, "login") && !strings.Contains(fresh, "API Error") {
		return
	}
	m.mu.Lock()
	if m.firedStuck[s.runID] {
		m.mu.Unlock()
		return
	}
	tail := StripAnsiForScan(s.replay.Last(4000))
	auth := stuckAuth.MatchString(tail) && authCosignal.MatchString(tail)
	apiErr := !auth && stuckError.MatchString(tail)
	if !auth && !apiErr {
		m.mu.Unlock()
		return
	}
	m.firedStuck[s.runID] = true
	m.mu.Unlock()
	detail := "API error, re-prompt to continue"
	switch {
	case auth:
		detail = "API auth failed, run /login"
	case stuckBadRequest.MatchString(tail):
		detail = "API error 400 (likely context too long), needs attention"
	}
	taskID, runID := s.taskID, s.runID
	m.notify(&taskID, &runID, "session_crashed", fmt.Sprintf("Session %s Stopped — %s", m.taskName(taskID), detail))
	var col string
	_ = m.d.DB.QueryRow(`SELECT column_id FROM task WHERE id = ?`, taskID).Scan(&col)
	if (col == "in_progress" || col == "in_testing") && m.d.ParkStuck != nil {
		m.d.ParkStuck(taskID, detail)
	}
}

// detectCodexNewThread restores the name after a Codex /clear, off the banner the new thread paints
// — ignored within 15 s of start, 3 s of a resize (SIGWINCH replays scrollback) and while fenced.
func (m *Manager) detectCodexNewThread(s *session, fresh string) {
	if !strings.Contains(fresh, "OpenAI Codex") || !codexNewThread.MatchString(StripAnsiForScan(fresh)) {
		return
	}
	m.mu.Lock()
	recent := time.Since(s.startedAt) < codexBootBanner || time.Since(s.lastResizeAt) < codexResizeReplay
	_, locked := m.locked[s.runID]
	m.mu.Unlock()
	if recent || locked || m.d.TitleFor == nil {
		return
	}
	m.renameOnComposer(s.runID, "codex", m.d.TitleFor(s.taskID), 0)
}
