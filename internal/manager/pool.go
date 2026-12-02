// Package manager is the Manager pool (lib/manager.ts, lib/manager_preempt.ts, lib/manager_run_log.ts,
// lib/manager_runs.ts): ephemeral, worktree-less interactive `claude` sessions, each fed ONE
// notification, that triage the hub through the `stackboard` CLI.
//
// Every notification gets its own fresh Manager (never a /clear-reused one), up to the Manager agent's
// max_concurrent. At the cap the oldest IDLE Manager is retired for the fresh spawn; when all are busy
// the rest queue and drain as turns end. Busy/idle rides /api/manager-hooks (STACKBOARD_MANAGER_ID in
// the hook URL); a busy Manager whose heartbeat lapses is reclaimed lazily, on read — there is no
// sweeper. A turn handles its notification only if the Manager injected or answered (MarkActed);
// every other ending hands the notification back (MarkUnread). Preemption and /clear kill without
// resurfacing.
//
// The PTYs are in-process (daemon.Local) and die with the host: ids are a process-local counter from
// 1, and the boot sweep marks a previous lifecycle's manager_run rows killed.
package manager

import (
	"database/sql"
	"errors"
	"log"
	"math"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/daemon"
	"github.com/Ppvnx/StackBoard_Server/internal/ledger"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/terminal"
)

// The pool's timings (vars so tests can shrink them).
var (
	// SpawnSettle is how long a fresh TUI gets before the first paste.
	SpawnSettle = 4 * time.Second
	// EchoTimeout bounds the wait for the TUI to echo a pasted prompt before submitting blind.
	EchoTimeout = 45 * time.Second
	EchoPoll    = 250 * time.Millisecond
	// SubmitConfirm: no hook this long after the submitting Enter means it was swallowed — re-send once.
	SubmitConfirm = 15 * time.Second
)

const (
	defaultHeartbeat = 90 * time.Second
	echoWindow       = 16_000 // UTF-16 units of fresh output scanned for the echo
	voidCap          = 500
)

// ErrClaudeOnly: the pool's lifecycle rides Claude's hooks file; any other harness dies at parse time.
var ErrClaudeOnly = errors.New("the Manager pool is Claude-only — point the Manager agent at a Claude launcher in /agents")

var (
	digits   = regexp.MustCompile(`^\d+$`)
	pastedRe = regexp.MustCompile(`\[Pastedtext#\d+`)
)

// Deps is what the pool needs from the rest of the host. DB, Bus and Settings are required.
type Deps struct {
	DB       *sql.DB
	Bus      *bus.Bus // nil = bus.Default
	Settings func() settings.Settings
	// Harness: HooksConfig("manager", …) writes manager-hooks-settings.json (lib/hooks.ts
	// resolveManagerHooksConfigPath) and ResolveMcp turns the Manager agent's MCP picks into servers.
	// nil = launched without them.
	Harness *pty.Harness
	// MarkUnread hands a notification back to the user (lib/notifications markUnread).
	MarkUnread func(notificationID int64)
	// ClearManagerVerdict drops the verdict a preempted Manager stamped (lib/tasks clearManagerVerdict).
	ClearManagerVerdict func(taskID int64)
}

// Pending is a notification waiting for a Manager, its prompt already rendered.
type Pending struct {
	NotificationID    int64
	NotificationTitle string
	TaskID            *int64 // nil for a task-less notification
	Prompt            string
}

type session struct {
	id           int64
	launcherName string
	local        *daemon.Local
	// busy: handed a notification (or a typed follow-up) and its Stop has not come back.
	busy       bool
	lastHookAt time.Time
	// The notification and task this turn handles; nil when idle. Cleared on resurface so a later
	// prune or exit cannot resurface twice.
	notificationID *int64
	taskID         *int64
	// acted: injected or answered this turn — the only two actions that count as handling.
	acted           bool
	claudeSessionID *string
	transcriptPath  *string
	logID           int64 // manager_run row; 0 when the DB was unavailable at spawn
	retired         bool  // killed by the pool for a slot: its exit is "killed", not a crash
}

// Pool is the Manager pool. One per process.
type Pool struct {
	d Deps

	mu       sync.Mutex
	sessions map[int64]*session
	queue    []Pending
	nextID   int64
	lastBusy int64   // last busy count broadcast; -1 forces the first emit
	voided   []int64 // preempted Manager ids, oldest first (lib/manager_preempt)
}

// New returns an empty pool.
func New(d Deps) *Pool {
	if d.Bus == nil {
		d.Bus = bus.Default
	}
	return &Pool{d: d, sessions: map[int64]*session{}, nextID: 1, lastBusy: -1}
}

// effects are side effects decided under the pool lock and run after it is released: a bus listener
// (or MarkUnread's) may call straight back into the pool.
type effects []func()

func (fx *effects) add(f func()) { *fx = append(*fx, f) }

func (fx effects) run() {
	for _, f := range fx {
		f()
	}
}

// locked runs fn under the pool lock, then its effects.
func (p *Pool) locked(fn func(fx *effects)) {
	var fx effects
	p.mu.Lock()
	fn(&fx)
	p.mu.Unlock()
	fx.run()
}

func managerAgent(s settings.Settings) (*agents.Settings, *agents.Agent) {
	as, err := agents.ParseSettings(settings.Stringify(s.Doc(), ""))
	if err != nil {
		as = &agents.Settings{}
	}
	for _, a := range agents.ResolveAgents(as) {
		if a.Builtin == "manager" {
			return as, &a
		}
	}
	return as, nil
}

// MaxConcurrent is the Manager agent's max_concurrent (≥ 1, default 1).
func (p *Pool) MaxConcurrent() int {
	if _, a := managerAgent(p.d.Settings()); a != nil && a.MaxConcurrent >= 1 {
		return a.MaxConcurrent
	}
	return 1
}

func (p *Pool) heartbeat() time.Duration {
	if s := pty.Num(p.d.Settings(), "concurrency", "working_heartbeat_sec"); s > 0 {
		return time.Duration(math.Floor(s*1000)) * time.Millisecond
	}
	return defaultHeartbeat
}

// sorted is the live sessions in id (= spawn) order — a JS Map's iteration order.
func (p *Pool) sorted() []*session {
	out := make([]*session, 0, len(p.sessions))
	for _, s := range p.sessions {
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b *session) int { return int(a.id - b.id) })
	return out
}

func (p *Pool) get(id int64) *session {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sessions[id]
}

// pruneStuckLocked frees a busy session whose heartbeat lapsed (a missed Stop: delivery is
// best-effort) and hands its notification back.
func (p *Pool) pruneStuckLocked(fx *effects) {
	window := p.heartbeat()
	now := time.Now()
	for _, s := range p.sorted() {
		if s.busy && now.Sub(s.lastHookAt) >= window {
			s.busy = false
			log.Printf("[manager] #%d heartbeat expired while busy — reclaiming", s.id)
			p.resurfaceLocked(s, fx)
		}
	}
}

// resurfaceLocked ends a session's binding: an unacted notification goes back to the user, and the
// task's live "Manager" badge is recomputed.
func (p *Pool) resurfaceLocked(s *session, fx *effects) {
	nid, tid := s.notificationID, s.taskID
	s.notificationID, s.taskID = nil, nil
	if nid != nil && !s.acted && p.d.MarkUnread != nil {
		n := *nid
		fx.add(func() { p.d.MarkUnread(n) })
	}
	p.emitTaskActiveLocked(tid, fx)
}

func (p *Pool) taskHasBusyLocked(taskID int64) bool {
	for _, s := range p.sessions {
		if s.busy && s.taskID != nil && *s.taskID == taskID {
			return true
		}
	}
	return false
}

func (p *Pool) emitTaskActiveLocked(taskID *int64, fx *effects) {
	if taskID == nil {
		return
	}
	payload := bus.ManagerTaskActivePayload{TaskID: *taskID, Active: p.taskHasBusyLocked(*taskID)}
	fx.add(func() { p.d.Bus.Emit(bus.ManagerTaskActive, payload) })
}

// syncBusyLocked broadcasts the busy count, only when it changed.
func (p *Pool) syncBusyLocked(fx *effects) {
	var busy int64
	for _, s := range p.sessions {
		if s.busy {
			busy++
		}
	}
	if busy == p.lastBusy {
		return
	}
	p.lastBusy = busy
	fx.add(func() { p.d.Bus.Emit(bus.ManagerPoolChanged, bus.ManagerPoolChangedPayload{Busy: busy}) })
}

func (p *Pool) oldestIdleLocked() *session {
	var oldest *session
	for _, s := range p.sorted() {
		if !s.busy && (oldest == nil || s.lastHookAt.Before(oldest.lastHookAt)) {
			oldest = s
		}
	}
	return oldest
}

// Dispatch hands a notification to the pool: a fresh Manager (retiring the oldest idle one at the
// cap), else the queue. Every dispatch ends with a drain pass, so it also puts a raised cap to work.
func (p *Pool) Dispatch(item Pending) {
	p.locked(func(fx *effects) {
		p.queue = append(p.queue, item)
		p.drainLocked(fx)
	})
}

// drainLocked places as many queued notifications as there is capacity for.
func (p *Pool) drainLocked(fx *effects) {
	p.pruneStuckLocked(fx)
	limit := p.MaxConcurrent()
	for len(p.queue) > 0 {
		if len(p.sessions) >= limit {
			idle := p.oldestIdleLocked()
			if idle == nil {
				break // every Manager busy at the cap: it stays queued
			}
			p.retireLocked(idle)
		}
		item := p.queue[0]
		p.queue = p.queue[1:]
		if !p.spawnAndFeedLocked(item, fx) {
			// Back at the head; a later idle/exit re-drains. TS retried the failing spawn in the
			// same loop, forever — a spawn that always fails would hang the host.
			p.queue = append([]Pending{item}, p.queue...)
			break
		}
	}
	p.syncBusyLocked(fx)
}

// spawnAndFeedLocked spawns a fresh Manager, marks it busy at once (so no concurrent drain can
// double-assign it) and feeds it item once its TUI settles.
func (p *Pool) spawnAndFeedLocked(item Pending, fx *effects) bool {
	s, err := p.spawnLocked()
	if err != nil {
		log.Printf("[manager] failed to spawn session: %v", err)
		return false
	}
	nid := item.NotificationID
	s.busy, s.lastHookAt, s.notificationID, s.taskID, s.acted = true, time.Now(), &nid, cloneID(item.TaskID), false
	markAssigned(p.d.DB, s.logID, item.TaskID, nid)
	p.emitTaskActiveLocked(s.taskID, fx) // light the badge before the TUI even settles
	id := s.id
	time.AfterFunc(SpawnSettle, func() {
		if p.get(id) == nil {
			return // died during startup
		}
		p.paste(id, item.Prompt)
		p.d.Bus.Emit(bus.ManagerAssigned, bus.ManagerAssignedPayload{ManagerID: id, NotificationID: nid,
			NotificationTitle: item.NotificationTitle, FreshSpawn: true})
	})
	return true
}

func cloneID(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// retireLocked drops an idle Manager from the pool and kills it. The entry goes now, so this drain
// pass sees the freed slot; the exit then reports it killed.
func (p *Pool) retireLocked(s *session) {
	delete(p.sessions, s.id)
	s.retired = true
	_ = s.local.Kill(syscall.SIGTERM)
}

// managerCwd ensures the pool's cwd, falling back to the host's own.
func managerCwd() string {
	dir := Cwd()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		wd, _ := os.Getwd()
		return wd
	}
	return dir
}

// spawnLocked spawns one Manager PTY and registers it.
func (p *Pool) spawnLocked() (*session, error) {
	s := p.d.Settings()
	as, agent := managerAgent(s)
	name := ""
	if agent != nil {
		name = agent.LauncherName
	}
	launcher, err := as.ResolveInteractiveLauncher(name)
	if err != nil {
		return nil, err
	}
	kind := agents.LauncherKind(launcher.Type)
	if kind != "claude" {
		return nil, ErrClaudeOnly
	}
	id := p.nextID
	p.nextID++
	exports := pty.LauncherEnv(launcher, s)
	exports.Set("STACKBOARD_MANAGER_ID", strconv.FormatInt(id, 10))
	args := pty.RemoteControlArgs("claude", s, exports)
	h := p.d.Harness
	if h != nil && h.HooksConfig != nil {
		args = append(args, "--settings", h.HooksConfig("manager", launcher, s))
	}
	// Its own cwd (its own memory namespace), so grant the host's tree explicitly.
	wd, _ := os.Getwd()
	args = append(args, "--add-dir", wd)
	if agent != nil {
		var resolve func(string) (pty.McpServer, bool)
		if h != nil {
			resolve = h.ResolveMcp
		}
		args = append(args, pty.BuildSessionRestraintArgs(*agent, s, kind, resolve)...)
	}
	env := pty.SessionEnv(launcher, exports)
	// The Manager always auto-sends its injects: an ambient value would hold them unsent.
	env["STACKBOARD_INJECT_ONLY"] = ""
	file, argv := pty.BuildLaunch(launcher.Cmd, args, exports)
	sess := &session{id: id, launcherName: launcher.Name, lastHookAt: time.Now()}
	local, err := daemon.StartLocal(file, argv, managerCwd(), env, 120, 32, func(e daemon.Exit) { p.onExit(sess, e) })
	if err != nil {
		return nil, err
	}
	sess.local = local
	sess.logID = recordSpawn(p.d.DB, launcher.Name)
	p.sessions[id] = sess
	return sess, nil
}

// onExit: the PTY is gone. Close its run row (the transcript stays — the row names it), hand back
// an unacted notification, and let the freed slot take the queue.
func (p *Pool) onExit(s *session, e daemon.Exit) {
	p.locked(func(fx *effects) {
		if p.sessions[s.id] == s {
			delete(p.sessions, s.id)
		}
		status := "failed"
		switch {
		case s.retired:
			status = "killed"
		case e.ExitCode == 0: // a signal death reads 0, as node-pty reports it
			status = "completed"
		}
		closeRun(p.d.DB, s.logID, status)
		p.resurfaceLocked(s, fx)
		p.drainLocked(fx)
	})
}

// paste writes the prompt raw, then submits with a SEPARATE Enter gated on the TUI echoing it: a
// timer-fired Enter into a TUI that has not consumed the paste lands as a literal newline and leaves
// the kickoff unsent. A blind Enter on timeout; one re-sent Enter if no hook follows it.
func (p *Pool) paste(id int64, prompt string) {
	s := p.get(id)
	if s == nil {
		return
	}
	_, wroteAt := s.local.State()
	s.local.Write(prompt)
	flat := dropJSSpace(prompt)
	head, tail := daemon.Head16(flat, 60), daemon.Tail16(flat, 60)
	go func() {
		echoed := p.waitForEcho(id, wroteAt, func(seen string) bool {
			// A large paste collapses to "[Pasted text #N +M lines]": the placeholder IS the echo.
			return strings.Contains(seen, head) || strings.Contains(seen, tail) || pastedRe.MatchString(seen)
		})
		s := p.get(id)
		if s == nil {
			return
		}
		if !echoed {
			log.Printf("[manager] #%d paste echo timed out; submitting blind", id)
		}
		submittedAt := time.Now()
		s.local.Write("\r")
		time.AfterFunc(SubmitConfirm, func() {
			p.mu.Lock()
			live := p.sessions[id]
			stuck := live != nil && live.busy && live.lastHookAt.Before(submittedAt)
			p.mu.Unlock()
			if stuck {
				log.Printf("[manager] #%d kickoff never started a turn — re-submitting", id)
				live.local.Write("\r")
			}
		})
	}()
}

// waitForEcho polls the replay until test matches output appended after since (ANSI-stripped,
// whitespace-collapsed). False on timeout or death.
func (p *Pool) waitForEcho(id, since int64, test func(seen string) bool) bool {
	deadline := time.Now().Add(EchoTimeout)
	for {
		s := p.get(id)
		if s == nil {
			return false
		}
		data, total := s.local.State()
		if fresh := min(total-since, echoWindow); fresh > 0 &&
			test(dropJSSpace(pty.StripAnsiForScan(daemon.Tail16(data, int(fresh))))) {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(EchoPoll)
	}
}

// dropJSSpace is s.replace(/\s+/g, "").
func dropJSSpace(s string) string {
	return strings.Map(func(r rune) rune {
		if api.JSSpace(r) {
			return -1
		}
		return r
	}, s)
}

// ── hook callbacks (/api/manager-hooks) ──────────────────────────────────────

// MarkHook: a mid-turn hook refreshed the heartbeat.
func (p *Pool) MarkHook(id int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if s := p.sessions[id]; s != nil {
		s.lastHookAt = time.Now()
	}
}

// MarkRun stamps the Claude session id and transcript path a hook reported; empty leaves them.
func (p *Pool) MarkRun(id int64, sessionID, transcriptPath string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.sessions[id]
	if s == nil {
		return
	}
	if sessionID != "" {
		s.claudeSessionID = &sessionID
		markSession(p.d.DB, s.logID, sessionID)
	}
	if transcriptPath != "" {
		s.transcriptPath = &transcriptPath
	}
}

// SessionID is a live Manager's Claude session id (runMeta), nil when gone or not yet reported.
func (p *Pool) SessionID(id int64) *string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if s := p.sessions[id]; s != nil {
		return s.claudeSessionID
	}
	return nil
}

// MarkBusy: a prompt was submitted. For the pool's own paste it only refreshes the heartbeat; a
// follow-up typed into an idle Manager flips it busy, so the pool won't retire one being driven.
func (p *Pool) MarkBusy(id int64) {
	p.locked(func(fx *effects) {
		s := p.sessions[id]
		if s == nil {
			return
		}
		s.lastHookAt = time.Now()
		if !s.busy {
			s.busy = true
			p.syncBusyLocked(fx)
		}
	})
}

// MarkActed: the Manager injected or answered (the x-stackboard-manager header on the queue and
// feedback routes) — its notification stays resolved.
func (p *Pool) MarkActed(id int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if s := p.sessions[id]; s != nil {
		s.acted = true
	}
}

// MarkIdle: the turn ended (Stop, no live background task). Free it, hand back an unacted
// notification, pull the next queued one.
func (p *Pool) MarkIdle(id int64) {
	p.locked(func(fx *effects) {
		s := p.sessions[id]
		if s == nil {
			return
		}
		s.busy, s.lastHookAt = false, time.Now()
		p.resurfaceLocked(s, fx)
		p.drainLocked(fx)
	})
}

// IsHandlingTask: a live Manager is on this task's notification — the per-task Auto Start rules
// stand down. Prunes first, so an expired Manager cannot block a task forever.
func (p *Pool) IsHandlingTask(taskID int64) bool {
	var on bool
	p.locked(func(fx *effects) {
		p.pruneStuckLocked(fx)
		on = p.taskHasBusyLocked(taskID)
	})
	return on
}

// HasBusyManagerForTask is the side-effect-free read (no prune, no emit) for badge seeding.
func (p *Pool) HasBusyManagerForTask(taskID int64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.taskHasBusyLocked(taskID)
}

type killed struct {
	id        int64
	sessionID *string
}

// killTaskLocked drops the task's queued notifications and kills its Managers — busy, unacted ones
// (preempt) or every one bound to it (/clear) — clearing each binding first so the exit resurfaces
// nothing.
func (p *Pool) killTaskLocked(taskID int64, all bool, fx *effects) []killed {
	p.queue = slices.DeleteFunc(p.queue, func(q Pending) bool { return q.TaskID != nil && *q.TaskID == taskID })
	var out []killed
	for _, s := range p.sorted() {
		if s.taskID == nil || *s.taskID != taskID || (!all && (!s.busy || s.acted)) {
			continue
		}
		s.notificationID, s.taskID = nil, nil
		_ = s.local.Kill(syscall.SIGTERM)
		out = append(out, killed{s.id, s.claudeSessionID})
	}
	if len(out) > 0 {
		p.emitTaskActiveLocked(&taskID, fx)
	}
	return out
}

// ── terminal plumbing ────────────────────────────────────────────────────────

// Write types data raw; false when not live.
func (p *Pool) Write(id int64, data string) bool {
	s := p.get(id)
	if s == nil {
		return false
	}
	s.local.Write(data)
	return true
}

// ResizeTo clamps to 20x8; false when not live.
func (p *Pool) ResizeTo(id int64, cols, rows int) bool {
	s := p.get(id)
	if s == nil {
		return false
	}
	s.local.Resize(max(20, cols), max(8, rows))
	return true
}

// Stop SIGTERMs one Manager.
func (p *Pool) Stop(id int64) bool {
	s := p.get(id)
	return s != nil && s.local.Kill(syscall.SIGTERM) == nil
}

// StopAll SIGTERMs every live Manager and drops the queue.
func (p *Pool) StopAll() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, s := range p.sorted() {
		if s.local.Kill(syscall.SIGTERM) == nil {
			n++
		}
	}
	p.queue = nil
	return n
}

// Activity is the live Manager PTYs for the Activity Monitor (no prune: a poll reclaims nothing).
func (p *Pool) Activity() []ledger.LocalSession {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := []ledger.LocalSession{}
	for _, s := range p.sorted() {
		out = append(out, ledger.LocalSession{PID: s.local.Pid(), Label: "Manager " + strconv.FormatInt(s.id, 10),
			TaskID: cloneID(s.taskID), StartedAt: s.local.StartedAt.UnixMilli()})
	}
	return out
}

// Member is one live Manager on the wire (managerSessionSchema).
type Member struct {
	ID              int64   `json:"id"`
	LauncherName    string  `json:"launcher_name"`
	StartedAt       int64   `json:"started_at"`
	Busy            bool    `json:"busy"`
	ClaudeSessionID *string `json:"claude_session_id"`
	TaskID          *int64  `json:"task_id"`
}

// Status is managerPoolSchema.
type Status struct {
	Items         []Member `json:"items"`
	MaxConcurrent int      `json:"max_concurrent"`
	Queued        int      `json:"queued"`
}

// PoolStatus prunes stuck-busy Managers as it reads (and re-broadcasts the badge if that freed one).
func (p *Pool) PoolStatus() Status {
	var st Status
	p.locked(func(fx *effects) {
		p.pruneStuckLocked(fx)
		p.syncBusyLocked(fx)
		st = Status{Items: []Member{}, MaxConcurrent: p.MaxConcurrent(), Queued: len(p.queue)}
		for _, s := range p.sorted() {
			st.Items = append(st.Items, Member{s.id, s.launcherName, s.local.StartedAt.UnixMilli(), s.busy,
				s.claudeSessionID, cloneID(s.taskID)})
		}
	})
	return st
}

// ── terminal.Source (the WebSocket "manager" family) ─────────────────────────

func (p *Pool) State(id int64) *terminal.State {
	s := p.get(id)
	if s == nil {
		return nil
	}
	data, off := s.local.State()
	return &terminal.State{Data: data, Offset: off, Running: true}
}

func (p *Pool) Subscribe(id int64, onChunk func(terminal.Chunk), onExit func(string)) func() {
	s := p.get(id)
	if s == nil {
		return func() {}
	}
	return s.local.Subscribe(func(d string, off int64) { onChunk(terminal.Chunk{Data: d, Offset: off}) }, func() { onExit("stopped") })
}

func (p *Pool) Resize(id int64, cols, rows int) { p.ResizeTo(id, cols, rows) }

// Source is the pool as the terminal WebSocket's "manager" family (its Write is the user's keys).
func (p *Pool) Source() terminal.Source { return source{p} }

type source struct{ *Pool }

func (s source) Write(id int64, data string) { s.Pool.Write(id, data) }
