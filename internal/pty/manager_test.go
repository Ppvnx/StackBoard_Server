package pty

import (
	"database/sql"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/daemon"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

type rig struct {
	t      *testing.T
	db     *sql.DB
	bus    *bus.Bus
	client *daemon.Client
	store  *settings.Store

	mu     sync.Mutex
	events []string
	data   map[int64]*strings.Builder
}

func newRig(t *testing.T) *rig {
	dir := t.TempDir()
	sqlDB, err := db.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sqlDB.Close() })   // registered first: runs after the daemon's sessions are gone
	short, err := os.MkdirTemp("", "sbd") // a unix socket path must stay under ~104 bytes
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(short) })
	sock := filepath.Join(short, "d.sock")
	stop, err := daemon.ServeInProcess(sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stop(); time.Sleep(100 * time.Millisecond) })
	if _, err := sqlDB.Exec(`INSERT INTO task (id, title, jira_key, column_id) VALUES (1, 't', 'SB-1', 'in_progress')`); err != nil {
		t.Fatal(err)
	}
	store, err := settings.Open(filepath.Join(dir, "settings.json"), settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, db: sqlDB, bus: bus.New(), client: daemon.NewClient(sock), store: store, data: map[int64]*strings.Builder{}}
	r.bus.OnAny(func(name string, p any) {
		r.mu.Lock()
		defer r.mu.Unlock()
		switch v := p.(type) {
		case bus.PtyDataPayload:
			if r.data[v.RunID] == nil {
				r.data[v.RunID] = &strings.Builder{}
			}
			if int64(daemon.Len16(r.data[v.RunID].String())) != v.Offset {
				t.Errorf("pty.data offset %d, want contiguous %d", v.Offset, daemon.Len16(r.data[v.RunID].String()))
			}
			r.data[v.RunID].WriteString(v.Data)
		case bus.RunLifecyclePayload:
			r.events = append(r.events, name+":"+v.Status)
		case bus.RunInputLockedPayload:
			if v.Locked {
				r.events = append(r.events, "locked:"+v.Reason)
			} else {
				r.events = append(r.events, "unlocked")
			}
		}
	})
	return r
}

func (r *rig) manager(d Deps) *Manager {
	d.DB, d.Bus, d.Daemon, d.Settings = r.db, r.bus, r.client, r.store.Get
	return New(d)
}

func (r *rig) out(run int64) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if b := r.data[run]; b != nil {
		return b.String()
	}
	return ""
}

func (r *rig) has(ev string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range r.events {
		if e == ev {
			return true
		}
	}
	return false
}

func waitUntil(t *testing.T, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !fn() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func shSpec(script string) LaunchSpec {
	return LaunchSpec{TaskID: 1, Kind: "claude", Cwd: os.TempDir(), Command: func(int64) (Command, error) {
		return Command{File: "/bin/sh", Args: []string{"-c", script}, Env: map[string]string{"PATH": os.Getenv("PATH")}}, nil
	}}
}

func runStatus(t *testing.T, db *sql.DB, id int64) (status, reason string) {
	var r sql.NullString
	if err := db.QueryRow(`SELECT status, exit_reason FROM agent_run WHERE id = ?`, id).Scan(&status, &r); err != nil {
		t.Fatal(err)
	}
	return status, r.String
}

func TestManagerLifecycle(t *testing.T) {
	r := newRig(t)
	settled := make(chan int64, 4)
	m := r.manager(Deps{SettleRun: func(task int64) { settled <- task }})

	spec := shSpec("printf READY; exec cat")
	spec.AutoTitle = "sb-1-title"
	run, err := m.Launch(spec)
	if err != nil {
		t.Fatal(err)
	}
	if !m.Alive(run) || m.LiveRunIDForTask(1) != run {
		t.Fatal("a launched run is live")
	}
	waitUntil(t, "READY", func() bool { return strings.Contains(r.out(run), "READY") })
	if !r.has("run.lifecycle:running") || !r.has("locked:Naming session…") {
		t.Fatalf("events %v", r.events)
	}
	if st := m.GetBufferState(run); !st.InputLocked || st.LockReason != "Naming session…" || st.Cols != 120 {
		t.Fatalf("seed carries the first-start fence: %+v", st)
	}
	if m.TakePendingAutoRename(run) != "sb-1-title" || m.TakePendingAutoRename(run) != "" {
		t.Fatal("the deferred rename is taken once")
	}
	m.UnlockInput(run)

	// The echo-gated submit: cat echoes the text, then the Enter goes.
	if !m.WriteAndSubmit(run, "hello world") {
		t.Fatal("write")
	}
	waitUntil(t, "the submitted line", func() bool { return strings.Count(r.out(run), "hello world") >= 2 })

	if !m.Resize(run, 90, 3) || m.GetBufferState(run).Rows != minRows {
		t.Fatal("resize clamps rows to 8")
	}
	st := m.GetBufferState(run)
	if st.Offset != int64(daemon.Len16(st.Data)) {
		t.Fatalf("buffer covers [0, offset): %d vs %d", st.Offset, daemon.Len16(st.Data))
	}

	// A host restart: a fresh manager re-attaches the daemon's session with its offset intact.
	m2 := r.manager(Deps{})
	if n := m2.ReattachAll(); n != 1 || m2.ReattachAll() != 0 {
		t.Fatalf("re-attached %d, and a second pass must be a no-op", n)
	}
	if got := m2.GetBufferState(run); got.Offset != st.Offset || got.Data != st.Data {
		t.Fatalf("re-attach seed %d/%q, want %d", got.Offset, got.Data, st.Offset)
	}
	m2.Write(run, "after\n", true)
	waitUntil(t, "output through the re-attached handle", func() bool { return strings.Contains(m2.GetBufferState(run).Data, "after") })

	if !m2.Stop(run, StopOpts{Silent: true}) || !m2.IsStopping(run) {
		t.Fatal("stop")
	}
	waitUntil(t, "the exit", func() bool { return !m2.Alive(run) })
	if s, why := runStatus(t, r.db, run); s != "killed" || why != "signal:15" {
		t.Fatalf("run row %s %s", s, why)
	}
	if !r.has("run.lifecycle:killed") {
		t.Fatalf("events %v", r.events)
	}
}

func TestCrashKeepsDeadBufferAndNotifies(t *testing.T) {
	r := newRig(t)
	var mu sync.Mutex
	var notes []Notification
	m := r.manager(Deps{Notify: func(n Notification) { mu.Lock(); notes = append(notes, n); mu.Unlock() }})
	run, err := m.Launch(shSpec("printf 'boom output'; exit 3"))
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the crash", func() bool { return !m.Alive(run) })
	if s, why := runStatus(t, r.db, run); s != "failed" || why != "exit:3" {
		t.Fatalf("run row %s %s", s, why)
	}
	st := m.GetBufferState(run)
	if st.Running || !strings.Contains(st.Data, "boom output") {
		t.Fatalf("a crashed run replays its dead buffer: %+v", st)
	}
	waitUntil(t, "the crash notification", func() bool { mu.Lock(); defer mu.Unlock(); return len(notes) == 1 })
	// crash_guard.max_restarts defaults above 0, so the first crash stays resumable.
	if notes[0].Type != "session_crashed" || !strings.Contains(notes[0].Title, "Crashed (exit:3)") {
		t.Fatalf("notification %+v", notes[0])
	}
}

func TestRestartLadder(t *testing.T) {
	r := newRig(t)
	var relaunched []string
	var m *Manager
	m = r.manager(Deps{Relaunch: func(task int64, resume, auto string) (int64, error) {
		relaunched = append(relaunched, resume+"|"+auto)
		return m.Launch(shSpec("exec cat"))
	}})
	if _, err := r.db.Exec(`UPDATE task SET claude_session_id = 'conv-1' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	// A TUI that traps SIGTERM: the ladder SIGKILLs it at 3 s.
	run, err := m.Launch(shSpec(`trap "" TERM; printf UP; exec sleep 60`))
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "UP", func() bool { return strings.Contains(r.out(run), "UP") })
	next, err := m.Restart(run, "")
	if err != nil || next == 0 || next == run {
		t.Fatalf("restart %d %v", next, err)
	}
	if len(relaunched) != 1 || relaunched[0] != "conv-1|" {
		t.Fatalf("respawn resumes the task's session: %v", relaunched)
	}
	if m.Alive(run) || !m.Alive(next) {
		t.Fatal("old run gone, new run live")
	}
	if n, _ := m.Restart(9999, ""); n != 0 {
		t.Fatal("a run with no PTY restarts nothing")
	}
}

// ws-terminal's input-fence and rerender cases, minus agent-driver's hook route that triggers them.
func TestClearFenceRenameAndRerender(t *testing.T) {
	r := newRig(t)
	m := r.manager(Deps{})
	// Echo each line back as an OSC 0 title (what Claude paints after /rename), and report every SIGWINCH.
	run, err := m.Launch(shSpec(`trap 'echo "WINCH $(stty size)"' WINCH; printf UP; ` +
		`while :; do if read l; then printf '\033]0;%s\007' "$l"; fi; done`))
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "UP", func() bool { return strings.Contains(r.out(run), "UP") })

	m.FenceForClearReinject(run) // SessionEnd:clear
	if st := m.GetBufferState(run); !st.InputLocked || st.LockReason != "Renaming session…" {
		t.Fatalf("a late attach seeds the fence: %+v", st)
	}
	m.RenameAfterSettle(run, "sb-1-new title", 10*time.Millisecond) // SessionStart:clear claims it
	waitUntil(t, "the rename to apply and release the fence", func() bool { return !m.GetBufferState(run).InputLocked })
	if !strings.Contains(r.out(run), "\x1b]0;/rename sb-1-new title") {
		t.Fatalf("the /rename went in raw and was submitted: %q", r.out(run))
	}

	m.Resize(run, 100, 30)
	waitUntil(t, "the resize SIGWINCH", func() bool { return strings.Contains(r.out(run), "WINCH 30 100") })
	before := strings.Count(r.out(run), "WINCH")
	if m.Resize(run, 100, 30); !m.Rerender(run) {
		t.Fatal("rerender")
	}
	waitUntil(t, "the nudge's SIGWINCH", func() bool { return strings.Count(r.out(run), "WINCH") > before })
	if st := m.GetBufferState(run); st.Cols != 100 {
		t.Fatalf("the nudge returns to the real width, got %d", st.Cols)
	}
	m.Resize(run, 20, 30)
	if m.Rerender(run) {
		t.Fatal("no nudge at ≤ 20 cols")
	}
	m.Stop(run, StopOpts{Silent: true})
	waitUntil(t, "the exit", func() bool { return !m.Alive(run) })
}

// agy and cursor fire no SessionStart at launch or on /clear: the rename anchors on their composer
// painting, at first start and again after a /clear typed into the session.
func TestComposerRenameAfterStartAndClear(t *testing.T) {
	r := newRig(t)
	m := r.manager(Deps{TitleFor: func(int64) string { return "sb-1-again" }})
	// A fake agy: its idle composer, its rename confirmation, and a /clear that repaints the composer.
	// Auto and Plan mode paint their own hint in place of "? for shortcuts", cut short on a narrow pane;
	// bypass mode repaints only "▶▶ bypass permissions on" after a /clear.
	spec := shSpec(`printf 'Auto mode: edits & safe commands auto-approved (shift...\n'; while read l; do case "$l" in ` +
		`"/rename "*) printf 'Conversation renamed to: %s\n' "${l#/rename }";; /clear) printf '▶▶ bypass permissions on\n';; esac; done`)
	spec.Kind, spec.AutoTitle = "agy", "sb-1-title"
	run, err := m.Launch(spec)
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the first-start rename", func() bool {
		return strings.Contains(r.out(run), "Conversation renamed to: sb-1-title") && !m.GetBufferState(run).InputLocked
	})
	m.Write(run, "/clear\r", true)
	waitUntil(t, "the post-/clear rename", func() bool {
		return strings.Contains(r.out(run), "Conversation renamed to: sb-1-again") && !m.GetBufferState(run).InputLocked
	})
	m.Stop(run, StopOpts{Silent: true})
	waitUntil(t, "the exit", func() bool { return !m.Alive(run) })

	for _, c := range []struct{ out, title string }{
		{"• Session renamed to sb-1 x", "sb-1 x"},        // codex
		{"⎿  Conversation renamed to: sb-1 x", "sb-1 x"}, // agy
		{"Renamed chat to sb-1 x", "sb-1 x"},             // cursor
	} {
		if !regexp.MustCompile(renameApplied.String() + regexp.QuoteMeta(collapseWS(c.title))).MatchString(collapseWS(c.out)) {
			t.Errorf("confirmation %q not read as applied", c.out)
		}
	}
	for _, hint := range []string{"? for shortcuts", "Auto mode: edits", "Plan mode: research", "▶▶ bypass permissions on"} {
		if !composerReady["agy"].MatchString(hint) {
			t.Errorf("agy composer hint %q not read as ready", hint)
		}
	}
	for in, want := range map[string]bool{"/clear": true, "/new": true, "/new-chat": true, "/clearx": false, "clear": false} {
		if newConversation.MatchString(in) != want {
			t.Errorf("newConversation(%q) = %v", in, !want)
		}
	}
}
