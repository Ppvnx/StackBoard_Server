package manager

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// The Manager pool lifecycle with no real `claude`: the launcher is `cat` behind sh, so a pasted
// prompt is echoed by the tty (the echo gate passes) and SIGTERM ends it.

type rec struct {
	mu       sync.Mutex
	unread   []int64
	verdicts []int64
	events   []string
}

func (r *rec) add(dst *[]int64, v int64) { r.mu.Lock(); *dst = append(*dst, v); r.mu.Unlock() }
func (r *rec) snapshot() (unread, verdicts []int64, events []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.unread), slices.Clone(r.verdicts), slices.Clone(r.events)
}

// fakeCmd is the "claude" every rig spawns.
var fakeCmd = "sh -c 'exec cat' x"

func rig(t *testing.T, extra map[string]any) (*Pool, *rec, *bus.Bus) {
	t.Helper()
	SpawnSettle, EchoTimeout, EchoPoll, SubmitConfirm = 30*time.Millisecond, 3*time.Second, 10*time.Millisecond, 300*time.Millisecond
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("STACKBOARD_DB", filepath.Join(home, "db.sqlite"))
	d, err := db.Open(filepath.Join(home, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	store, err := settings.Open(filepath.Join(home, "settings.json"), settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	_ = json.Unmarshal(settings.Stringify(store.Get().Doc(), ""), &raw)
	patch := map[string]any{
		"launchers": append(raw["launchers"].([]any),
			map[string]any{"name": "fake", "provider": "claude-sub", "cmd": fakeCmd}),
		"launcher_roles": map[string]any{"interactive_medium": "fake"},
	}
	for k, v := range extra {
		patch[k] = v
	}
	b, _ := json.Marshal(patch)
	if _, err := store.Patch(b); err != nil {
		t.Fatal(err)
	}
	r := &rec{}
	bu := bus.New()
	bu.OnAny(func(name string, p any) {
		j, _ := json.Marshal(p)
		r.mu.Lock()
		r.events = append(r.events, name+" "+string(j))
		r.mu.Unlock()
	})
	p := New(Deps{DB: d, Bus: bu, Settings: store.Get,
		MarkUnread:          func(id int64) { r.add(&r.unread, id) },
		ClearManagerVerdict: func(id int64) { r.add(&r.verdicts, id) }})
	t.Cleanup(func() { p.StopAll() })
	return p, r, bu
}

func waitFor(t *testing.T, what string, fn func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !fn(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func i64(v int64) *int64 { return &v }

func runRow(t *testing.T, p *Pool, id int64) (status string, task, notif *int64, sid *string) {
	t.Helper()
	if err := p.d.DB.QueryRow(`SELECT status, task_id, notification_id, claude_session_id FROM manager_run WHERE id = ?`, id).
		Scan(&status, &task, &notif, &sid); err != nil {
		t.Fatal(err)
	}
	return
}

func hasEvent(r *rec, want string) bool {
	_, _, ev := r.snapshot()
	return slices.Contains(ev, want)
}

func TestPoolLifecycle(t *testing.T) {
	p, r, _ := rig(t, nil)

	p.Dispatch(Pending{NotificationID: 11, NotificationTitle: "A", TaskID: i64(7), Prompt: "hello   manager"})
	st := p.PoolStatus()
	if st.MaxConcurrent != 2 || st.Queued != 0 || len(st.Items) != 1 || !st.Items[0].Busy || *st.Items[0].TaskID != 7 ||
		st.Items[0].LauncherName != "fake" {
		t.Fatalf("status after dispatch: %+v", st)
	}
	if !hasEvent(r, `manager.task_active {"taskId":7,"active":true}`) || !hasEvent(r, `manager.pool_changed {"busy":1}`) {
		t.Fatalf("events: %v", r.events)
	}
	waitFor(t, "manager.assigned", func() bool {
		return hasEvent(r, `manager.assigned {"managerId":1,"notificationId":11,"notificationTitle":"A","freshSpawn":true}`)
	})
	// The paste is echoed, then the separate Enter submits it: cat prints the line back.
	waitFor(t, "the submitted prompt", func() bool {
		return strings.Count(p.State(1).Data, "hello   manager") >= 2
	})
	if s, task, notif, _ := runRow(t, p, 1); s != "running" || *task != 7 || *notif != 11 {
		t.Fatalf("run row: %s %v %v", s, task, notif)
	}

	p.MarkRun(1, "0f9f4f8e-1c2b-4a3d-8e7f-000000000001", "/tmp/x.jsonl")
	if sid := p.SessionID(1); sid == nil || *sid != "0f9f4f8e-1c2b-4a3d-8e7f-000000000001" {
		t.Fatalf("session id: %v", sid)
	}
	if _, _, _, sid := runRow(t, p, 1); sid == nil {
		t.Fatal("manager_run.claude_session_id not stamped")
	}

	// A turn that never injected/answered hands its notification back.
	p.MarkIdle(1)
	unread, _, _ := r.snapshot()
	if !slices.Equal(unread, []int64{11}) || p.HasBusyManagerForTask(7) {
		t.Fatalf("resurface: unread %v", unread)
	}
	if !hasEvent(r, `manager.task_active {"taskId":7,"active":false}`) || !hasEvent(r, `manager.pool_changed {"busy":0}`) {
		t.Fatal("idle did not drop the badges")
	}

	// A follow-up typed into the idle Manager flips it busy; its Stop frees it again.
	p.MarkBusy(1)
	if !p.PoolStatus().Items[0].Busy {
		t.Fatal("MarkBusy")
	}
	p.MarkIdle(1)

	// Room under the cap: a fresh Manager, the idle one kept.
	p.Dispatch(Pending{NotificationID: 12, TaskID: i64(7), Prompt: "two"})
	if n := len(p.PoolStatus().Items); n != 2 {
		t.Fatalf("want 2 managers, got %d", n)
	}
	// At the cap: the oldest IDLE one is retired for the fresh spawn, and its exit reads killed.
	p.Dispatch(Pending{NotificationID: 13, Prompt: "three"})
	ids := []int64{}
	for _, m := range p.PoolStatus().Items {
		ids = append(ids, m.ID)
	}
	if !slices.Equal(ids, []int64{2, 3}) {
		t.Fatalf("pool after retire: %v", ids)
	}
	waitFor(t, "the retired run row", func() bool { s, _, _, _ := runRow(t, p, 1); return s == "killed" })

	// An acted turn stays resolved.
	p.MarkActed(2)
	p.MarkIdle(2)
	// A PTY that dies mid-turn hands its notification back; a SIGTERM death reads completed.
	waitFor(t, "manager 3 to settle", func() bool { return strings.Contains(p.State(3).Data, "three") })
	if !p.Stop(3) {
		t.Fatal("stop")
	}
	waitFor(t, "manager 3's exit", func() bool { s, _, _, _ := runRow(t, p, 3); return s == "completed" })
	unread, _, _ = r.snapshot()
	if !slices.Equal(unread, []int64{11, 13}) {
		t.Fatalf("unread after the acted idle + the crash: %v", unread)
	}
	if got := p.Activity(); len(got) != 1 || got[0].Label != "Manager 2" || got[0].PID == 0 {
		t.Fatalf("activity: %+v", got)
	}
}

func TestPoolQueuesWhenAllBusyAndDrainsOnIdle(t *testing.T) {
	p, _, _ := rig(t, nil)
	for n := int64(1); n <= 3; n++ {
		p.Dispatch(Pending{NotificationID: n, Prompt: "x"})
	}
	if st := p.PoolStatus(); len(st.Items) != 2 || st.Queued != 1 {
		t.Fatalf("want 2 live + 1 queued: %+v", st)
	}
	p.MarkIdle(1) // a free slot: the queued notification gets the idle Manager's place
	st := p.PoolStatus()
	if st.Queued != 0 || len(st.Items) != 2 || st.Items[1].ID != 3 {
		t.Fatalf("after drain: %+v", st)
	}
}

func TestPoolHeartbeatPrune(t *testing.T) {
	p, r, _ := rig(t, map[string]any{"concurrency": map[string]any{"working_heartbeat_sec": 0.05}})
	p.Dispatch(Pending{NotificationID: 5, TaskID: i64(3), Prompt: "x"})
	if !p.HasBusyManagerForTask(3) {
		t.Fatal("bound")
	}
	time.Sleep(80 * time.Millisecond)
	if p.IsHandlingTask(3) {
		t.Fatal("an expired heartbeat must not block the task")
	}
	unread, _, _ := r.snapshot()
	if !slices.Equal(unread, []int64{5}) {
		t.Fatalf("a hung Manager hands its notification back: %v", unread)
	}
}

// test/codex-launch-argv + agy-launch-argv: the pool refuses every non-Claude harness with the fix.
func TestPoolClaudeOnly(t *testing.T) {
	var p *Pool
	for _, launcher := range []string{"pi", "gemini-flash", "codex"} {
		p, _, _ = rig(t, map[string]any{"launcher_roles": map[string]any{"interactive_medium": launcher}})
		if _, err := p.spawnLocked(); err != ErrClaudeOnly || !strings.Contains(err.Error(), "Claude launcher in /agents") {
			t.Fatalf("%s must be refused with the fix: %v", launcher, err)
		}
	}
	p.Dispatch(Pending{NotificationID: 1, Prompt: "x"}) // must return (TS spun forever here)
	if st := p.PoolStatus(); len(st.Items) != 0 || st.Queued != 1 {
		t.Fatalf("a failed spawn leaves the item queued: %+v", st)
	}
}

func TestPreemptAndClear(t *testing.T) {
	p, r, _ := rig(t, nil)
	p.Dispatch(Pending{NotificationID: 21, TaskID: i64(9), Prompt: "x"})
	p.Dispatch(Pending{NotificationID: 22, TaskID: i64(9), Prompt: "y"})
	p.MarkRun(1, "aaaaaaaa-0000-4000-8000-000000000001", "")
	p.MarkActed(2) // already answered: the user is replying after it — left alone
	p.Dispatch(Pending{NotificationID: 23, TaskID: i64(9), Prompt: "queued"})
	if p.PoolStatus().Queued != 1 {
		t.Fatal("setup: one queued")
	}
	d := p.d.DB
	if _, err := d.Exec(`INSERT INTO task (id, title, column_id, jira_key) VALUES (9, 't', 'in_progress', 'SB-9')`); err != nil {
		t.Fatal(err)
	}
	for _, sid := range []string{"aaaaaaaa-0000-4000-8000-000000000001", "bbbbbbbb-0000-4000-8000-000000000002"} {
		if _, err := d.Exec(`INSERT INTO manager_decision (task_id, summary, manager_session_id) VALUES (9, ?, ?)`, "by "+sid, sid); err != nil {
			t.Fatal(err)
		}
	}

	p.PreemptForUserAction(9)
	req := httptest.NewRequest("POST", "/", nil)
	req.Header.Set("x-stackboard-manager", "1")
	if !p.IsVoidedRequest(req) {
		t.Fatal("the preempted Manager's late request must be refused")
	}
	req.Header.Set("x-stackboard-manager", "2")
	if p.IsVoidedRequest(req) {
		t.Fatal("the acted Manager is not voided")
	}
	if st := p.PoolStatus(); st.Queued != 0 {
		t.Fatal("the task's queued notification is pulled")
	}
	var left []string
	rows, _ := d.Query(`SELECT manager_session_id FROM manager_decision WHERE task_id = 9`)
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		left = append(left, s)
	}
	rows.Close()
	if !slices.Equal(left, []string{"bbbbbbbb-0000-4000-8000-000000000002"}) {
		t.Fatalf("only the killed Manager's decisions are voided: %v", left)
	}
	_, verdicts, _ := r.snapshot()
	if !slices.Equal(verdicts, []int64{9}) || !hasEvent(r, `manager.task_active {"taskId":9,"active":true}`) {
		t.Fatalf("verdict cleared / acted Manager keeps the badge: %v", verdicts)
	}
	waitFor(t, "the preempted PTY to exit", func() bool { return p.State(1) == nil })

	// /clear kills the acted one too, and resurfaces nothing.
	p.KillForClearedTask(9)
	waitFor(t, "the cleared PTY to exit", func() bool { return p.State(2) == nil })
	unread, _, _ := r.snapshot()
	if len(unread) != 0 {
		t.Fatalf("preempt and /clear resurface nothing: %v", unread)
	}
	if err := ClearDecisions(d, p.d.Bus, 9); err != nil || !hasEvent(r, `manager.decisions_cleared {"taskId":9}`) {
		t.Fatal("ClearDecisions")
	}
}

func TestVoidCap(t *testing.T) {
	p := New(Deps{})
	for id := int64(1); id <= voidCap+3; id++ {
		p.voidLocked(id)
	}
	if len(p.voided) != voidCap || p.voided[0] != 4 {
		t.Fatalf("oldest evicted first: len %d head %d", len(p.voided), p.voided[0])
	}
}

func TestManagerHooksRoute(t *testing.T) {
	p, _, _ := rig(t, nil)
	mux := http.NewServeMux()
	p.Register(mux)
	post := func(path, body string) {
		t.Helper()
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("POST", path, strings.NewReader(body)))
		if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"ok":true}` {
			t.Fatalf("%s → %d %s", path, w.Code, w.Body.String())
		}
	}
	p.Dispatch(Pending{NotificationID: 1, Prompt: "x"})
	post("/api/manager-hooks/Stop?manager=abc", "{}")
	post("/api/manager-hooks/Stop", "not json")
	// A Stop with a live background task is still mid-turn.
	post("/api/manager-hooks/Stop?manager=1", `{"session_id":"cccccccc-0000-4000-8000-000000000003","background_tasks":[{"status":"completed"},{"status":"running"}]}`)
	if !p.PoolStatus().Items[0].Busy || *p.SessionID(1) != "cccccccc-0000-4000-8000-000000000003" {
		t.Fatal("bg-live Stop must keep it busy; the session id is stamped on every hook")
	}
	post("/api/manager-hooks/Stop?manager=1", `{"background_tasks":[{"status":"killed"}]}`)
	if p.PoolStatus().Items[0].Busy {
		t.Fatal("Stop frees it")
	}
	post("/api/manager-hooks/UserPromptSubmit?manager=1", `{}`)
	if !p.PoolStatus().Items[0].Busy {
		t.Fatal("UserPromptSubmit flips an idle Manager busy")
	}
}

func TestRoutes(t *testing.T) {
	p, _, _ := rig(t, nil)
	mux := http.NewServeMux()
	p.Register(mux)
	get := func(method, path, body string) (int, string) {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		return w.Code, strings.TrimSpace(w.Body.String())
	}
	if c, b := get("GET", "/api/v2/manager", ""); c != 200 || b != `{"items":[],"max_concurrent":2,"queued":0}` {
		t.Fatalf("pool: %d %s", c, b)
	}
	if c, b := get("DELETE", "/api/v2/manager", ""); c != 200 || b != `{"stopped":0}` {
		t.Fatalf("stop all: %d %s", c, b)
	}
	for _, path := range []string{"/api/v2/manager/424242"} {
		if c, _ := get("GET", path, ""); c != 404 {
			t.Fatalf("%s → %d", path, c)
		}
		if c, _ := get("DELETE", path, ""); c != 404 {
			t.Fatalf("DELETE %s → %d", path, c)
		}
	}
	if c, _ := get("GET", "/api/v2/manager/abc", ""); c != 400 {
		t.Fatalf("non-integer id → %d", c)
	}
	if c, b := get("POST", "/api/v2/manager/424242/messages", `{"text":"hi"}`); c != 409 || !strings.Contains(b, "manager 424242 is not active") {
		t.Fatalf("messages: %d %s", c, b)
	}
	if c, _ := get("POST", "/api/v2/manager/424242/resize", `{"cols":80,"rows":24}`); c != 409 {
		t.Fatalf("resize: %d", c)
	}

	p.Dispatch(Pending{NotificationID: 1, Prompt: "x"})
	if c, b := get("GET", "/api/v2/manager/1", ""); c != 200 || !strings.Contains(b, `"launcher_name":"fake"`) ||
		!strings.Contains(b, `"claude_session_id":null`) {
		t.Fatalf("member: %d %s", c, b)
	}
	if c, _ := get("POST", "/api/v2/manager/1/messages", `{"text":"zzz","submit":false}`); c != 200 {
		t.Fatal("message to a live Manager")
	}
	waitFor(t, "the typed message", func() bool { return strings.Contains(p.State(1).Data, "zzz") })
	if c, b := get("DELETE", "/api/v2/manager/1", ""); c != 200 || b != `{"deleted":true}` {
		t.Fatalf("delete: %d %s", c, b)
	}

	for _, q := range []string{"0", "501", "1.5", "abc", ""} {
		if c, b := get("GET", "/api/v2/manager-runs/history?limit="+q, ""); c != 400 || !strings.Contains(b, "limit must be an integer from 1 to 500") {
			t.Fatalf("limit=%q → %d %s", q, c, b)
		}
	}
	if c, b := get("GET", "/api/v2/manager-runs/history?limit=1", ""); c != 200 || !strings.Contains(b, `"launcher":"fake"`) {
		t.Fatalf("history: %d %s", c, b)
	}
	if c, _ := get("GET", "/api/v2/manager-runs/..%2Fescape", ""); c != 404 {
		t.Fatalf("escape → %d", c)
	}
	if c, b := get("GET", "/api/v2/manager-runs", ""); c != 200 || b != `{"items":[]}` {
		t.Fatalf("summaries: %d %s", c, b)
	}
}

func TestRunLogPrune(t *testing.T) {
	_, _, _ = rig(t, nil)
	d, err := db.Open(os.Getenv("STACKBOARD_DB"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	dir := projectDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	first := "dddddddd-0000-4000-8000-000000000004"
	_ = os.WriteFile(filepath.Join(dir, first+".jsonl"), []byte("{}\n"), 0o644)
	id := recordSpawn(d, "x")
	markSession(d, id, first)
	for i := 0; i < maxRunRows; i++ {
		recordSpawn(d, "x")
	}
	var n int
	_ = d.QueryRow(`SELECT COUNT(*) FROM manager_run`).Scan(&n)
	if n != maxRunRows {
		t.Fatalf("capped at %d, got %d", maxRunRows, n)
	}
	if _, err := os.Stat(filepath.Join(dir, first+".jsonl")); !os.IsNotExist(err) {
		t.Fatal("a pruned row deletes its transcript")
	}
}

// The Manager's launch: its own cwd, the remote-control flag first, the manager hooks file, the host
// tree as --add-dir, its id stamped and an ambient STACKBOARD_INJECT_ONLY forced off.
func TestSpawnArgvAndEnv(t *testing.T) {
	t.Setenv("STACKBOARD_INJECT_ONLY", "1")
	fakeCmd = `sh -c 'printf "ARG<%s>\\n" "$@"; echo "ID<$STACKBOARD_MANAGER_ID> INJ<$STACKBOARD_INJECT_ONLY> CWD<$(pwd)>"; exec cat' x`
	defer func() { fakeCmd = "sh -c 'exec cat' x" }()
	p, _, _ := rig(t, nil)
	var families []string
	p.d.Harness = &pty.Harness{HooksConfig: func(family string, _ agents.EffectiveLauncher, _ settings.Settings) string {
		families = append(families, family)
		return "/tmp/manager-hooks-settings.json"
	}}
	p.Dispatch(Pending{NotificationID: 1, Prompt: "x"})
	waitFor(t, "the launch report", func() bool { return strings.Contains(p.State(1).Data, "CWD<") })
	out := p.State(1).Data
	wd, _ := os.Getwd()
	cwd, _ := filepath.EvalSymlinks(Cwd())
	for _, want := range []string{
		"ARG<--remote-control>\r\nARG<--settings>\r\nARG</tmp/manager-hooks-settings.json>\r\nARG<--add-dir>\r\nARG<" + wd + ">",
		"ID<1> INJ<> CWD<",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("launch report missing %q:\n%s", want, out)
		}
	}
	if got := out[strings.Index(out, "CWD<")+4:]; !strings.HasPrefix(got, cwd+">") && !strings.HasPrefix(got, Cwd()+">") {
		t.Fatalf("cwd: %q", got)
	}
	if !slices.Equal(families, []string{"manager"}) {
		t.Fatalf("hooks family: %v", families)
	}
}
