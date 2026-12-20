package auxsession

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/daemon"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/hooks"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/terminal"
)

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

// A shell pane on the daemon under its negative key: create, stream, stop (row kept, dormant),
// resume, and re-attach from a fresh manager (a host restart) with the replay intact.
func TestShellPaneLifecycle(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	dir := t.TempDir()
	sqlDB, err := db.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sqlDB.Close() })
	short, _ := os.MkdirTemp("", "sba")
	t.Cleanup(func() { os.RemoveAll(short) })
	stop, err := daemon.ServeInProcess(filepath.Join(short, "d.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stop(); time.Sleep(100 * time.Millisecond) })
	for _, q := range []string{
		`INSERT INTO repo (id, name, path) VALUES (1, 'r', '` + dir + `')`,
		`INSERT INTO task (id, title, jira_key) VALUES (1, 't', 'SB-1')`,
		`INSERT INTO workspace (task_id, repo_id, use_worktree, is_primary) VALUES (1, 1, 0, 1)`,
	} {
		if _, err := sqlDB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	store, _ := settings.Open(filepath.Join(dir, "settings.json"), settings.Options{})
	client := daemon.NewClient(filepath.Join(short, "d.sock"))
	m := New(Deps{DB: sqlDB, Bus: bus.New(), Settings: store.Get, Daemon: client})

	row, err := m.Create(1, "shell", "Terminal 1", "")
	if err != nil {
		t.Fatal(err)
	}
	if row.Cwd != dir || row.Status != "running" {
		t.Fatalf("row %+v", row)
	}
	var mu sync.Mutex
	var got strings.Builder
	exited := make(chan string, 2)
	unsub := m.Subscribe(row.ID, func(c terminal.Chunk) { mu.Lock(); got.WriteString(c.Data); mu.Unlock() }, func(s string) { exited <- s })
	defer unsub()
	m.WriteTo(row.ID, "printf 'PANE_%s\\n' UP\n")
	waitUntil(t, "pane output", func() bool { mu.Lock(); defer mu.Unlock(); return strings.Contains(got.String(), "PANE_UP") })
	if l := client.List(); len(l) != 1 || l[0].Key != -row.ID {
		t.Fatalf("daemon key must be -id: %+v", l)
	}

	m.Stop(row.ID)
	if s := <-exited; s != "stopped" {
		t.Fatal(s)
	}
	waitUntil(t, "row parked", func() bool { r, _ := m.GetRow(row.ID); return r.Status == "stopped" && r.EndedAt != nil })
	if vs, _ := m.ListForTask(1); len(vs) != 1 || vs[0].Live || vs[0].Crashed {
		t.Fatalf("a stopped pane is dormant, not crashed: %+v", vs)
	}

	if _, err := m.Resume(row.ID); err != nil {
		t.Fatal(err)
	}
	m.WriteTo(row.ID, "printf 'PANE_%s\\n' AGAIN\n")
	waitUntil(t, "resumed output", func() bool { st := m.State(row.ID); return st != nil && strings.Contains(st.Data, "PANE_AGAIN") })
	before := m.State(row.ID)

	m2 := New(Deps{DB: sqlDB, Bus: bus.New(), Settings: store.Get, Daemon: client})
	if n := m2.ReattachAll(); n != 1 {
		t.Fatalf("re-attached %d", n)
	}
	if st := m2.State(row.ID); st == nil || st.Offset != before.Offset || st.Data != before.Data {
		t.Fatalf("re-attach seed %+v, want offset %d", st, before.Offset)
	}
	m2.Remove(row.ID)
	if r, _ := m2.GetRow(row.ID); r != nil {
		t.Fatal("remove deletes the row")
	}
}

// pi and Codex have no Langfuse hook: their panes' Stop (the hook URL names harness=) is traced by the host,
// an aux pane's under its task; any other pane's Stop is not (Claude's own hook sends it).
func TestPiPaneStopIsTraced(t *testing.T) {
	dir := t.TempDir()
	sqlDB, err := db.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sqlDB.Close() })
	for _, q := range []string{
		`INSERT INTO task (id, title, jira_key) VALUES (7, 't', 'SB-7')`,
		`INSERT INTO aux_session (id, task_id, kind, label, cwd) VALUES (5, 7, 'agent', 'Agent 1', '/w')`,
	} {
		if _, err := sqlDB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	store, _ := settings.Open(filepath.Join(dir, "settings.json"), settings.Options{})
	var mu sync.Mutex
	var got []hooks.Trace
	m := New(Deps{DB: sqlDB, Bus: bus.New(), Settings: store.Get,
		TraceTurns: func(tr hooks.Trace) { mu.Lock(); got = append(got, tr); mu.Unlock() }})
	mux := http.NewServeMux()
	m.RegisterHooks(mux, nil)
	post := func(url string) {
		body := `{"session_id":"s1","transcript_path":"/p/s1.jsonl","cwd":"/w"}`
		mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", url, strings.NewReader(body)))
	}
	post("/api/aux-hooks/Stop?aux=5&harness=pi")
	post("/api/aux-hooks/Stop?chat=3&harness=pi")
	post("/api/aux-hooks/Stop?aux=5")
	post("/api/aux-hooks/UserPromptSubmit?aux=5&harness=pi")
	post("/api/aux-hooks/Stop?harness=codex&aux=5")
	want := []hooks.Trace{{Backend: "pi", SessionID: "s1", TranscriptPath: "/p/s1.jsonl", Cwd: "/w", TaskID: 7},
		{Backend: "codex", SessionID: "s1", TranscriptPath: "/p/s1.jsonl", Cwd: "/w", TaskID: 7},
		{Backend: "pi", SessionID: "s1", TranscriptPath: "/p/s1.jsonl", Cwd: "/w"}}
	waitUntil(t, "three traces", func() bool { mu.Lock(); defer mu.Unlock(); return len(got) >= 3 })
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	slices.SortFunc(got, func(a, b hooks.Trace) int {
		if a.TaskID != b.TaskID {
			return int(b.TaskID - a.TaskID)
		}
		return strings.Compare(b.Backend, a.Backend)
	})
	if !slices.Equal(got, want) {
		t.Errorf("traces %+v", got)
	}
}

type chatIDs map[int64]string

func (c chatIDs) SetClaudeSessionID(id int64, uuid string) { c[id] = uuid }
func (chatIDs) SetLastPrompt(int64, string)                {}
func (chatIDs) ClearLastPrompt(int64)                      {}

// BBot on agy: its chat's SessionStart is agy's own payload, which names the conversation
// `conversationId` — the id the chat resumes by and its claims belong to.
func TestAgyChatSessionStartReportsItsConversation(t *testing.T) {
	m := New(Deps{Bus: bus.New()})
	mux := http.NewServeMux()
	got := chatIDs{}
	m.RegisterHooks(mux, got)
	body := `{"conversationId":"c-1","rootConversationId":"c-1","cwd":"/w","hookEventName":"SessionStart"}`
	mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/api/aux-hooks/SessionStart?chat=3", strings.NewReader(body)))
	if got[3] != "c-1" {
		t.Errorf("chat 3's session = %q, want c-1", got[3])
	}
}
