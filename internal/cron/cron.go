// Package cron is the cron engine behind the Cron page — lib/cron.ts + lib/cron_expr.ts and the
// /api/v2/cron-jobs routes. Poll-driven: one self-rescheduling loop (started 5 s after boot) kicks
// every enabled, due, not-running job fire-and-forget and sleeps 1 s while any enabled job is
// sub-minute, else 15 s. Two kinds of job: `builtin` (code-defined; owners Register their run func)
// and `command` (`/bin/sh -c`, 5-minute timeout). Every run is a cron_run row, pruned to
// settings.cron.keep_runs at each start; a job never overlaps itself.
//
// Builtins are REGISTERED by their owning packages (this removes the TS import cycle): Register
// supplies the run func and schedule; the display name, and the initial enabled state for the few
// seeded off, come from the table below, keyed by the builtin id. A row is seeded for every known
// builtin — registered yet or not — so the job list is the TypeScript host's; an unregistered one
// simply does nothing when due, exactly as TS skips a key it has no code for.
package cron

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// Func is a builtin job body. log appends a line to the run's log; a returned error fails the run.
type Func func(ctx context.Context, log func(string)) error

type builtin struct {
	key, name, schedule string
	enabled             func(settings.Settings) bool // initial enabled state, first insert only
	run                 Func
}

// known is every TypeScript builtin, in lib/cron.ts order: its display name, its initial schedule
// (used until the owner registers) and, where it is not plainly on, its initial enabled state.
var known = []builtin{
	{key: "builtin:pr-fetch", name: "GitHub PR fetch", schedule: "* * * * *"},
	{key: "builtin:ci-fetch", name: "GitHub CI fetch", schedule: "* * * * *"},
	{key: "builtin:session-sweep", name: "Session sweep", schedule: "*/30 * * * * *"},
	{key: "builtin:auto-compact", name: "Auto-compact", schedule: "*/30 * * * * *",
		enabled: func(s settings.Settings) bool { return s.Lookup("token_saving", "auto_compact", "enabled") == true }},
	{key: "builtin:bg-task-check", name: "Auto-nudge background tasks", schedule: "*/30 * * * * *",
		enabled: func(s settings.Settings) bool { return s.Lookup("token_saving", "bg_task_check", "enabled") == true }},
	{key: "builtin:concurrency-sample", name: "Stats aggregator", schedule: "* * * * *"},
	{key: "builtin:worktree-gc", name: "Worktree GC", schedule: "17 * * * *"},
	{key: "builtin:prompt-log-gc", name: "Prompt log GC", schedule: "23 4 * * *"},
	{key: "builtin:scheduled-sweep", name: "Scheduled messages", schedule: "* * * * *"},
	{key: "builtin:slack-queue-sweep", name: "Slack send queue", schedule: "* * * * *"},
	{key: "builtin:pr-comment-queue-sweep", name: "PR review comment queue", schedule: "* * * * *"},
	{key: "builtin:gmail-queue-sweep", name: "Email send queue", schedule: "* * * * *"},
	{key: "builtin:jira-update-queue-sweep", name: "Jira update queue", schedule: "* * * * *"},
	{key: "builtin:alerts-watch", name: "Alerts watch", schedule: "* * * * *"},
	{key: "builtin:jira-sync", name: "Jira sync", schedule: "*/5 * * * *"},
	{key: "builtin:groom", name: "Groomer", schedule: "*/5 * * * *"},
	{key: "builtin:people-summary", name: "People summaries", schedule: "0 */3 * * *"},
	{key: "builtin:cost-scan", name: "Cost scan", schedule: "*/5 * * * *"},
	{key: "builtin:usage-refresh", name: "Usage refresh", schedule: "*/10 * * * *"},
	{key: "builtin:slack-activity", name: "Slack activity fetch", schedule: "* * * * *"},
	{key: "builtin:gmail-fetch", name: "Gmail fetch", schedule: "* * * * *"},
	{key: "builtin:flow-schedules", name: "Flow schedules", schedule: "* * * * *"},
	{key: "builtin:keychain-health", name: "Keychain auth health", schedule: "*/5 * * * *",
		enabled: func(settings.Settings) bool { return runtime.GOOS == "darwin" }},
	{key: "builtin:mcp-health", name: "StackBoard MCP health", schedule: "*/5 * * * *"},
	{key: "builtin:computer-use", name: "BBot computer use access", schedule: "*/5 * * * *",
		enabled: func(settings.Settings) bool { return runtime.GOOS == "darwin" }},
}

var (
	regMu    sync.Mutex
	registry = map[string]builtin{} // key → registered run func (+ name/schedule for keys not in known)
	extra    []string               // registration order of keys not in known (ext:*, new builtins)
)

// Register is the builtin's run func, from the package that owns it. schedule is the seed for a
// key the table does not know (an extension's `ext:<id>:<job>`); a known key keeps its TS seed. A
// second Register of a key replaces the func.
func Register(key, schedule string, fn Func) { RegisterNamed(key, "", schedule, fn) }

// RegisterNamed is Register with a display name, for a key the table does not know.
func RegisterNamed(key, name, schedule string, fn Func) {
	regMu.Lock()
	defer regMu.Unlock()
	if _, ok := registry[key]; !ok && knownIndex(key) < 0 {
		extra = append(extra, key)
	}
	if name == "" {
		name = key
		if i := knownIndex(key); i >= 0 {
			name = known[i].name
		}
	}
	registry[key] = builtin{key: key, name: name, schedule: schedule, run: fn}
}

// Unregister withdraws a key (an extension switched off); its row is pruned on the next seed.
func Unregister(key string) {
	regMu.Lock()
	defer regMu.Unlock()
	delete(registry, key)
	for i, k := range extra {
		if k == key {
			extra = append(extra[:i:i], extra[i+1:]...)
			break
		}
	}
}

func knownIndex(key string) int {
	for i, b := range known {
		if b.key == key {
			return i
		}
	}
	return -1
}

// Job is one cron_job row, summary columns only (never the dead last_log / prev_* blobs).
type Job struct {
	ID            int64
	Key           string
	Kind          string // builtin | command
	Name          string
	Schedule      string
	Command       *string
	Enabled       bool
	CreatedAt     int64
	LastStatus    *string
	LastStartedAt *int64
	LastEndedAt   *int64
	LastExitCode  *int64
}

// Run is one cron_run row.
type Run struct {
	ID        int64
	Status    *string
	StartedAt int64
	EndedAt   *int64
	ExitCode  *int64
	Log       *string
}

// Engine is the one scheduler. Build one per process.
type Engine struct {
	DB       *sql.DB
	Settings func() settings.Settings
	// JobEnabled is lib/extensions jobEnabled: false drops a builtin a DISABLED extension owns. nil
	// keeps every job.
	JobEnabled func(key string) bool
	// ExtensionsLoaded is extensionsLoaded(): until true, `ext:` rows are spared by the prune (or
	// every boot would wipe their history). nil = never loaded.
	ExtensionsLoaded func() bool

	mu      sync.Mutex
	running map[string]bool
	seeded  string
	start   sync.Once
}

const (
	maxLogBytes    = 64 * 1024
	commandTimeout = 5 * time.Minute
	floorDelay     = time.Second
	idleDelay      = 15 * time.Second
)

func (e *Engine) settings() settings.Settings {
	if e.Settings != nil {
		return e.Settings()
	}
	return settings.Settings{}
}

func (e *Engine) keepRuns() int {
	if n, ok := e.settings().Lookup("cron", "keep_runs").(float64); ok && n > 0 {
		return int(n)
	}
	return 20
}

func (e *Engine) loaded() bool { return e.ExtensionsLoaded != nil && e.ExtensionsLoaded() }

// all is allBuiltins: every known builtin (minus the ones a disabled extension owns) with its
// registered func, then every other registered key.
func (e *Engine) all() []builtin {
	regMu.Lock()
	defer regMu.Unlock()
	keep := func(k string) bool { return e.JobEnabled == nil || e.JobEnabled(k) }
	var out []builtin
	for _, b := range known {
		if !keep(b.key) {
			continue
		}
		if r, ok := registry[b.key]; ok {
			b.run = r.run
		}
		out = append(out, b)
	}
	for _, k := range extra {
		if b, ok := registry[k]; ok && keep(k) {
			out = append(out, b)
		}
	}
	return out
}

func (e *Engine) builtin(key string) *builtin {
	for _, b := range e.all() {
		if b.key == key {
			return &b
		}
	}
	return nil
}

// ensureBuiltins seeds a row per builtin (schedule/enabled on FIRST insert only — the Cron page's
// edits are never clobbered; the name follows code) and prunes builtin rows no longer known,
// sparing `ext:` rows until extensions have loaded. Memoised on the key set.
func (e *Engine) ensureBuiltins(ctx context.Context) {
	all := e.all()
	keys := make([]string, len(all))
	for i, b := range all {
		keys[i] = b.key
	}
	sig := "-"
	if e.loaded() {
		sig = "L"
	}
	sig += "|" + strings.Join(keys, "\n")
	e.mu.Lock()
	same := sig == e.seeded
	e.mu.Unlock()
	if same {
		return
	}
	s := e.settings()
	err := db.WithTx(ctx, e.DB, func(q db.Querier) error {
		for _, b := range all {
			enabled := 1
			if b.enabled != nil && !b.enabled(s) {
				enabled = 0
			}
			if _, err := q.ExecContext(ctx, `INSERT INTO cron_job (key, kind, name, schedule, command, enabled)
         VALUES (?, 'builtin', ?, ?, NULL, ?)
         ON CONFLICT(key) DO UPDATE SET name = excluded.name`, b.key, b.name, b.schedule, enabled); err != nil {
				return err
			}
		}
		ph := strings.TrimSuffix(strings.Repeat("?,", len(keys)), ",")
		args := make([]any, len(keys))
		for i, k := range keys {
			args[i] = k
		}
		where := `kind = 'builtin'`
		if len(keys) > 0 {
			where += ` AND key NOT IN (` + ph + `)`
		}
		if !e.loaded() {
			where += ` AND key NOT LIKE 'ext:%'`
		}
		_, err := q.ExecContext(ctx, `DELETE FROM cron_job WHERE `+where, args...)
		return err
	})
	if err != nil {
		log.Printf("[cron] seeding builtins: %v", err)
		return
	}
	e.mu.Lock()
	e.seeded = sig
	e.mu.Unlock()
}

const jobCols = `id, key, kind, name, schedule, command, enabled, created_at,
   last_status, last_started_at, last_ended_at, last_exit_code`

func scanJob(sc interface{ Scan(...any) error }) (*Job, error) {
	var j Job
	var enabled int64
	if err := sc.Scan(&j.ID, &j.Key, &j.Kind, &j.Name, &j.Schedule, &j.Command, &enabled, &j.CreatedAt,
		&j.LastStatus, &j.LastStartedAt, &j.LastEndedAt, &j.LastExitCode); err != nil {
		return nil, err
	}
	j.Enabled = enabled == 1
	if j.Kind != "builtin" {
		j.Kind = "command"
	}
	return &j, nil
}

// List is listCronJobs (seeding first): builtins first, then by id.
func (e *Engine) List(ctx context.Context) ([]*Job, error) {
	e.ensureBuiltins(ctx)
	rows, err := e.DB.QueryContext(ctx, `SELECT `+jobCols+` FROM cron_job ORDER BY kind ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// Get is getCronJob; nil when absent.
func (e *Engine) Get(ctx context.Context, id int64) (*Job, error) {
	j, err := scanJob(e.DB.QueryRowContext(ctx, `SELECT `+jobCols+` FROM cron_job WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return j, err
}

// Runs is getCronRuns: the newest limit runs.
func (e *Engine) Runs(ctx context.Context, jobID int64, limit int) ([]Run, error) {
	rows, err := e.DB.QueryContext(ctx, `SELECT id, status, started_at, ended_at, exit_code, log
       FROM cron_run WHERE job_id = ? ORDER BY id DESC LIMIT ?`, jobID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Run{}
	for rows.Next() {
		var r Run
		if err := rows.Scan(&r.ID, &r.Status, &r.StartedAt, &r.EndedAt, &r.ExitCode, &r.Log); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func uuid() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// CreateCommand is createCommandJob: key custom:<uuid>, enabled.
func (e *Engine) CreateCommand(ctx context.Context, name, schedule, command string) (*Job, error) {
	var id int64
	if err := e.DB.QueryRowContext(ctx, `INSERT INTO cron_job (key, kind, name, schedule, command, enabled)
       VALUES (?, 'command', ?, ?, ?, 1) RETURNING id`, "custom:"+uuid(), name, schedule, command).Scan(&id); err != nil {
		return nil, err
	}
	return e.Get(ctx, id)
}

// Patch is updateCronJob's fields; nil leaves one alone. Name/command apply to command jobs only.
type Patch struct {
	Schedule, Name, Command *string
	Enabled                 *bool
}

// Update is updateCronJob; nil when the job is gone.
func (e *Engine) Update(ctx context.Context, id int64, p Patch) (*Job, error) {
	j, err := e.Get(ctx, id)
	if err != nil || j == nil {
		return nil, err
	}
	var sets []string
	var args []any
	if p.Schedule != nil {
		sets, args = append(sets, "schedule = ?"), append(args, *p.Schedule)
	}
	if p.Enabled != nil {
		v := 0
		if *p.Enabled {
			v = 1
		}
		sets, args = append(sets, "enabled = ?"), append(args, v)
	}
	if j.Kind == "command" {
		if p.Name != nil {
			sets, args = append(sets, "name = ?"), append(args, *p.Name)
		}
		if p.Command != nil {
			sets, args = append(sets, "command = ?"), append(args, *p.Command)
		}
	}
	if len(sets) == 0 {
		return j, nil
	}
	if _, err := e.DB.ExecContext(ctx, `UPDATE cron_job SET `+strings.Join(sets, ", ")+` WHERE id = ?`, append(args, id)...); err != nil {
		return nil, err
	}
	return e.Get(ctx, id)
}

// Delete is deleteCronJob: builtins cannot be deleted (false).
func (e *Engine) Delete(ctx context.Context, id int64) (bool, error) {
	j, err := e.Get(ctx, id)
	if err != nil || j == nil || j.Kind == "builtin" {
		return false, err
	}
	_, err = e.DB.ExecContext(ctx, `DELETE FROM cron_job WHERE id = ?`, id)
	return err == nil, err
}

func (e *Engine) isRunning(key string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.running[key]
}

// claim marks key running; false when it already was (no overlap — scheduled tick, Run now and
// RunBuiltinsNow all go through here).
func (e *Engine) claim(key string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.running == nil {
		e.running = map[string]bool{}
	}
	if e.running[key] {
		return false
	}
	e.running[key] = true
	return true
}

func (e *Engine) release(key string) {
	e.mu.Lock()
	delete(e.running, key)
	e.mu.Unlock()
}

// runJob is runJob: record a run, execute, persist the (tail-capped, 500 ms-throttled) log and the
// outcome. A builtin with no registered func, or a command job with no command, does nothing.
func (e *Engine) runJob(ctx context.Context, j *Job) {
	var b *builtin
	if j.Kind == "builtin" {
		if b = e.builtin(j.Key); b == nil || b.run == nil {
			return
		}
	} else if j.Command == nil || *j.Command == "" {
		return
	}
	if !e.claim(j.Key) {
		return
	}
	defer e.release(j.Key)

	var runID int64
	keep := e.keepRuns()
	if err := db.WithTx(ctx, e.DB, func(q db.Querier) error {
		if err := q.QueryRowContext(ctx, `INSERT INTO cron_run (job_id, status, started_at, log)
         VALUES (?, 'running', unixepoch(), '') RETURNING id`, j.ID).Scan(&runID); err != nil {
			return err
		}
		if _, err := q.ExecContext(ctx, `UPDATE cron_job SET last_status = 'running', last_started_at = unixepoch(),
           last_ended_at = NULL, last_exit_code = NULL WHERE id = ?`, j.ID); err != nil {
			return err
		}
		_, err := q.ExecContext(ctx, `DELETE FROM cron_run WHERE job_id = ? AND id NOT IN (
           SELECT id FROM cron_run WHERE job_id = ? ORDER BY id DESC LIMIT ?)`, j.ID, j.ID, keep)
		return err
	}); err != nil {
		log.Printf("[cron] %s: opening its run: %v", j.Key, err)
		return
	}

	var mu sync.Mutex
	var buf strings.Builder
	var lastWrite time.Time
	tail := func() string {
		s := buf.String()
		if len(s) > maxLogBytes {
			s = s[len(s)-maxLogBytes:]
		}
		return s
	}
	persist := func(force bool) {
		if !force && time.Since(lastWrite) < 500*time.Millisecond {
			return
		}
		lastWrite = time.Now()
		_, _ = e.DB.ExecContext(context.Background(), `UPDATE cron_run SET log = ? WHERE id = ?`, tail(), runID)
	}
	logf := func(msg string) {
		mu.Lock()
		defer mu.Unlock()
		buf.WriteString(msg)
		if !strings.HasSuffix(msg, "\n") {
			buf.WriteByte('\n')
		}
		persist(false)
	}

	status := "success"
	var exit *int64
	func() {
		defer func() {
			if r := recover(); r != nil {
				status, exit = "failed", nil
				logf(fmt.Sprintf("[cron] error: %v", r))
			}
		}()
		if b != nil {
			if err := b.run(ctx, logf); err != nil {
				status = "failed"
				logf("[cron] error: " + err.Error())
				return
			}
			zero := int64(0)
			exit = &zero
			return
		}
		code := runCommand(ctx, *j.Command, logf)
		exit = &code
		if code != 0 {
			status = "failed"
		}
	}()
	mu.Lock()
	if buf.Len() == 0 {
		buf.WriteString("(no output)\n")
	}
	text := tail()
	mu.Unlock()
	_ = db.WithTx(context.Background(), e.DB, func(q db.Querier) error {
		if _, err := q.ExecContext(ctx, `UPDATE cron_run SET log = ?, status = ?, ended_at = unixepoch(), exit_code = ? WHERE id = ?`,
			text, status, exit, runID); err != nil {
			return err
		}
		_, err := q.ExecContext(ctx, `UPDATE cron_job SET last_status = ?, last_ended_at = unixepoch(), last_exit_code = ? WHERE id = ?`,
			status, exit, j.ID)
		return err
	})
}

// runCommand is `/bin/sh -c command`: cwd the server's, env inherited, stdin closed, stdout+stderr
// into the log; 5-minute timeout ⇒ SIGKILL. Spawn error ⇒ 127; killed by a signal ⇒ 137.
func runCommand(ctx context.Context, command string, logf func(string)) int64 {
	cmd := exec.Command("/bin/sh", "-c", command)
	cmd.Env = os.Environ()
	w := writerFunc(func(p []byte) (int, error) { logf(string(p)); return len(p), nil })
	cmd.Stdout, cmd.Stderr = w, w
	if err := cmd.Start(); err != nil {
		logf("[cron] spawn error: " + err.Error())
		return 127
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	timer := time.NewTimer(commandTimeout)
	defer timer.Stop()
	var err error
	select {
	case err = <-done:
	case <-timer.C:
		logf(fmt.Sprintf("\n[cron] timed out after %ds — killed", int(commandTimeout/time.Second)))
		_ = cmd.Process.Kill()
		err = <-done
	}
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 137
		}
		if c := ee.ExitCode(); c >= 0 {
			return int64(c)
		}
		return 137
	}
	return 1
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// RunNow is runJobNow: fire-and-forget, bypassing the schedule. False when
// the job is missing or already running.
func (e *Engine) RunNow(ctx context.Context, id int64) bool {
	j, err := e.Get(ctx, id)
	if err != nil || j == nil || e.isRunning(j.Key) {
		return false
	}
	go e.runJob(context.Background(), j)
	return true
}

// BuiltinResult is one runBuiltinsNow answer.
type BuiltinResult struct {
	Key    string
	Status *string
	Log    string
}

// RunBuiltinsNow is runBuiltinsNow — what the Slack / PRs "Refresh" buttons call: each key to
// completion through the engine (recorded, deduped against the tick). A job already running is
// left to finish; an unknown key answers a nil status.
func (e *Engine) RunBuiltinsNow(ctx context.Context, keys []string) []BuiltinResult {
	jobs, _ := e.List(ctx)
	out := make([]BuiltinResult, len(keys))
	var wg sync.WaitGroup
	for i, k := range keys {
		out[i].Key = k
		var job *Job
		for _, j := range jobs {
			if j.Key == k {
				job = j
			}
		}
		if job == nil {
			continue
		}
		wg.Add(1)
		go func(i int, j *Job) {
			defer wg.Done()
			e.runJob(ctx, j)
			if cur, _ := e.Get(ctx, j.ID); cur != nil {
				out[i].Status = cur.LastStatus
			}
			if runs, _ := e.Runs(ctx, j.ID, 1); len(runs) > 0 && runs[0].Log != nil {
				out[i].Log = *runs[0].Log
			}
		}(i, job)
	}
	wg.Wait()
	return out
}

// Sweep is sweepCron: kick every enabled due job and answer the delay until the next tick — the 1 s
// floor while any enabled job is sub-minute (sized whether or not it is running), else 15 s.
func (e *Engine) Sweep(ctx context.Context) time.Duration {
	jobs, err := e.List(ctx)
	if err != nil {
		log.Printf("[cron] sweep: %v", err)
		return idleDelay
	}
	now := time.Now().Unix()
	fast := false
	for _, j := range jobs {
		if !j.Enabled {
			continue
		}
		sub, err := FiresSubMinute(j.Schedule)
		if err != nil {
			continue // invalid schedule: rejected on write, skipped here
		}
		if sub {
			fast = true
		}
		if e.isRunning(j.Key) {
			continue
		}
		if due, _ := Due(j.Schedule, j.LastStartedAt, now); due {
			go e.runJob(context.Background(), j)
		}
	}
	if fast {
		return floorDelay
	}
	return idleDelay
}

// Start runs THE scheduler loop (once per process; a second Start is a no-op), first tick 5 s in.
// Its stop ends the loop. Hand it to boot.Add.
func (e *Engine) Start(ctx context.Context) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	started := false
	e.start.Do(func() {
		started = true
		go func() {
			delay := 5 * time.Second
			for {
				select {
				case <-ctx.Done():
					return
				case <-time.After(delay):
				}
				delay = e.Sweep(ctx)
			}
		}()
	})
	if !started {
		cancel()
		return nil
	}
	return cancel
}
