package runs_test

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/contract"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/git/gittest"
	"github.com/Ppvnx/StackBoard_Server/internal/repos"
	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/worktrees"
)

// fakePTY is the PTY layer: a run is live while it is in the map. Start creates the row through the
// store the way ptyManager.start does.
type fakePTY struct {
	mu      sync.Mutex
	store   *runs.Store
	live    map[int64]int64 // run → task
	cwd     string
	written []string
	starts  []runs.StartOpts
}

func (f *fakePTY) Alive(id int64) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.live[id]
	return ok
}
func (f *fakePTY) Stopping(int64) bool { return false }
func (f *fakePTY) Cwd(id int64) string {
	if f.Alive(id) {
		return f.cwd
	}
	return ""
}
func (f *fakePTY) RemoteHost(int64) string { return "" }
func (f *fakePTY) LiveRunIDForTask(task int64) (int64, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for r, t := range f.live {
		if t == task {
			return r, true
		}
	}
	return 0, false
}
func (f *fakePTY) LiveRunIDs() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []int64
	for r := range f.live {
		ids = append(ids, r)
	}
	return ids
}
func (f *fakePTY) Start(task int64, o runs.StartOpts) (int64, error) {
	r, err := f.store.Create(task, runs.CreateOpts{ResumesConversation: o.ResumeTitle != "", Role: o.Role})
	if err != nil {
		return 0, err
	}
	f.mu.Lock()
	f.live[r.ID] = task
	f.starts = append(f.starts, o)
	f.mu.Unlock()
	return r.ID, nil
}
func (f *fakePTY) Kill(id int64, hard, silent bool) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.live[id]; !ok {
		return false
	}
	delete(f.live, id)
	return true
}
func (f *fakePTY) Restart(id int64) (int64, bool, error) {
	f.mu.Lock()
	task, ok := f.live[id]
	f.mu.Unlock()
	if !ok {
		return 0, false, nil
	}
	f.Kill(id, false, true)
	n, err := f.Start(task, runs.StartOpts{ResumeTitle: "x"})
	return n, true, err
}
func (f *fakePTY) Write(id int64, data string, _ bool) bool {
	if !f.Alive(id) {
		return false
	}
	f.mu.Lock()
	f.written = append(f.written, data)
	f.mu.Unlock()
	return true
}
func (f *fakePTY) WriteAndSubmit(id int64, text string) bool { return f.Write(id, text+"\r", true) }
func (f *fakePTY) Resize(id int64, c, r int) bool            { return f.Alive(id) }
func (f *fakePTY) Buffer(id int64) runs.Buffer {
	if f.Alive(id) {
		return runs.Buffer{Data: "hello", Offset: 5, Running: true, Cols: 120, Rows: 40}
	}
	return runs.Buffer{Cols: 120, Rows: 40}
}

type env struct {
	srv   *httptest.Server
	db    *sql.DB
	pty   *fakePTY
	store *runs.Store
	moved []string
}

func setup(t *testing.T) *env {
	t.Helper()
	gittest.Isolate(t)
	tmp := t.TempDir()
	t.Setenv("STACKBOARD_WORKTREES", filepath.Join(tmp, "wts"))
	t.Setenv("STACKBOARD_VALIDATE_RESPONSES", "1")
	d, err := db.Open(filepath.Join(tmp, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	st, err := settings.Open(filepath.Join(tmp, "settings.json"), settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	e := &env{db: d}
	e.store = &runs.Store{DB: d}
	e.pty = &fakePTY{store: e.store, live: map[int64]int64{}, cwd: gittest.Repo(t, tmp, "cwd")}
	wt := &worktrees.Service{DB: d, Repos: &repos.Store{DB: d}, Settings: st}
	svc := runs.New(runs.Deps{
		Runs: e.store, Worktrees: wt, Sessions: e.pty,
		MoveTask: func(id int64, col string) error {
			e.moved = append(e.moved, col)
			_, err := d.Exec("UPDATE task SET column_id = ? WHERE id = ?", col, id)
			return err
		},
	})
	mux := http.NewServeMux()
	runs.Register(mux, svc)
	e.srv = httptest.NewServer(contract.Handler(mux))
	t.Cleanup(e.srv.Close)
	return e
}

func (e *env) exec(t *testing.T, q string, args ...any) int64 {
	t.Helper()
	res, err := e.db.Exec(q, args...)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

func (e *env) do(t *testing.T, method, path, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(method, e.srv.URL+path, strings.NewReader(body))
	req.Header.Set("content-type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	if res.StatusCode == 500 {
		t.Fatalf("%s %s → 500 %s", method, path, b)
	}
	return res.StatusCode, out
}

func TestListPresentsAndPages(t *testing.T) {
	e := setup(t)
	task := e.exec(t, `INSERT INTO task (title, jira_key) VALUES ('t', 'SB-1')`)
	live := e.exec(t, `INSERT INTO agent_run (task_id, status, claude_session_id) VALUES (?, 'running', 'sess')`, task)
	e.pty.live[live] = task
	done := e.exec(t, `INSERT INTO agent_run (task_id, status, ended_at, exit_reason, duration_ms, cost_usd) VALUES (?, 'completed', unixepoch(), 'test-fixture', 1234, 0.5)`, task)
	// Another task's live run on the same transcript: session_id_shared.
	other := e.exec(t, `INSERT INTO task (title, jira_key) VALUES ('o', 'SB-2')`)
	e.exec(t, `INSERT INTO agent_run (task_id, status, claude_session_id) VALUES (?, 'running', 'sess')`, other)

	_, page := e.do(t, "GET", fmt.Sprintf("/api/v2/runs?task_id=%d", task), "")
	items := page["items"].([]any)
	if len(items) != 2 || page["next_cursor"] != nil {
		t.Fatalf("page = %v", page)
	}
	var keys []string
	for k := range items[0].(map[string]any) {
		keys = append(keys, k)
	}
	if len(keys) != 17 {
		t.Fatalf("exactly the declared fields, got %d: %v", len(keys), keys)
	}
	d, l := items[0].(map[string]any), items[1].(map[string]any)
	if int64(d["id"].(float64)) != done || d["session"] != nil || d["exit_reason"] != "test-fixture" || d["cost_usd"] != 0.5 {
		t.Fatalf("historical = %v", d)
	}
	s := l["session"].(map[string]any)
	if s["cwd"] != e.pty.cwd || s["remote_host"] != nil || s["stopping"] != false || l["session_id_shared"] != true {
		t.Fatalf("live = %v", l)
	}
	if l["started_at"].(float64) < 1e12 {
		t.Fatal("started_at must be epoch ms")
	}

	_, p1 := e.do(t, "GET", fmt.Sprintf("/api/v2/runs?task_id=%d&limit=1", task), "")
	if p1["next_cursor"] != fmt.Sprint(done) {
		t.Fatalf("cursor = %v", p1["next_cursor"])
	}
	_, p2 := e.do(t, "GET", fmt.Sprintf("/api/v2/runs?task_id=%d&limit=1&cursor=%d", task, done), "")
	if got := p2["items"].([]any)[0].(map[string]any)["id"].(float64); int64(got) != live || p2["next_cursor"] != nil {
		t.Fatalf("page 2 = %v", p2)
	}
	_, running := e.do(t, "GET", fmt.Sprintf("/api/v2/runs?task_id=%d&status=running", task), "")
	if len(running["items"].([]any)) != 1 {
		t.Fatalf("status filter = %v", running)
	}
	keeper := e.exec(t, `INSERT INTO agent_run (task_id, status, role) VALUES (?, 'completed', 'keeper')`, task)
	_, anyRole := e.do(t, "GET", fmt.Sprintf("/api/v2/runs?task_id=%d&role=any", task), "")
	if ids := anyRole["items"].([]any); len(ids) != 1 || int64(ids[0].(map[string]any)["id"].(float64)) != keeper {
		t.Fatalf("role=any = %v", anyRole)
	}
	for _, q := range []string{"role=nope", "status=nonsense", "limit=0", "limit=501", "task_id=abc", "cursor=-1", "role="} {
		if code, _ := e.do(t, "GET", "/api/v2/runs?"+q, ""); code != 400 {
			t.Errorf("?%s → %d, want 400", q, code)
		}
	}
	if code, _ := e.do(t, "GET", "/api/v2/runs/99999", ""); code != 404 {
		t.Fatalf("unknown run: %d", code)
	}
	if code, _ := e.do(t, "GET", "/api/v2/runs/not-an-id", ""); code != 400 {
		t.Fatalf("bad id: %d", code)
	}
	if code, b := e.do(t, "GET", "/api/v2/runs/99999/buffer", ""); code != 200 || b["data"] != "" || b["running"] != false {
		t.Fatalf("unknown buffer: %d %v", code, b)
	}
}

func TestQuestionPassthrough(t *testing.T) {
	e := setup(t)
	task := e.exec(t, `INSERT INTO task (title, jira_key) VALUES ('t', 'SB-1')`)
	run := e.exec(t, `INSERT INTO agent_run (task_id, status) VALUES (?, 'completed')`, task)
	path := fmt.Sprintf("/api/v2/runs/%d/question", run)
	if _, b := e.do(t, "GET", path, ""); b["question"] != nil {
		t.Fatal("no question → null")
	}
	payload := `{"questions":[{"question":"Which?","header":"H","multiSelect":false,"options":[{"label":"A","description":"d"}],"preview":"x"}]}`
	e.exec(t, `UPDATE agent_run SET pending_question = ? WHERE id = ?`, payload, run)
	if _, b := e.do(t, "GET", path, ""); !strings.Contains(mustJSON(b["question"]), `"preview":"x"`) {
		t.Fatalf("passthrough lost a field: %v", b)
	}
	e.exec(t, `UPDATE agent_run SET pending_question = '{not json' WHERE id = ?`, run)
	if code, b := e.do(t, "GET", path, ""); code != 200 || b["question"] != nil {
		t.Fatal("corrupt JSON is no question")
	}
}

func TestStartLifecycle(t *testing.T) {
	e := setup(t)
	task := e.exec(t, `INSERT INTO task (title, jira_key) VALUES ('Fix the thing', 'SB-3')`)
	start := func() (int, map[string]any) {
		return e.do(t, "POST", "/api/v2/runs", fmt.Sprintf(`{"task_id":%d}`, task))
	}
	if code, b := start(); code != 400 || !strings.Contains(mustJSON(b), "attach at least one repo") {
		t.Fatalf("no workspace: %d %v", code, b)
	}
	repo, err := (&repos.Store{DB: e.db}).Add(e.pty.cwd, "")
	if err != nil {
		t.Fatal(err)
	}
	e.exec(t, `INSERT INTO workspace (task_id, repo_id, use_worktree, is_primary) VALUES (?, ?, 0, 1)`, task, repo.ID)
	// History: a worker, then a transient verifier — a role-less start inherits the WORKER.
	e.exec(t, `INSERT INTO agent_run (task_id, status, role, ended_at) VALUES (?, 'completed', 'worker', unixepoch())`, task)
	e.exec(t, `INSERT INTO agent_run (task_id, status, role, ended_at) VALUES (?, 'completed', 'verifier', unixepoch())`, task)
	// A stale 'running' row with no PTY is swept, not a lockout.
	stale := e.exec(t, `INSERT INTO agent_run (task_id, status) VALUES (?, 'running')`, task)

	code, run := start()
	if code != 200 || run["role"] != "worker" || run["status"] != "running" || run["session"] == nil {
		t.Fatalf("start: %d %v", code, run)
	}
	if len(e.moved) != 1 || e.moved[0] != "in_progress" {
		t.Fatalf("a backlog start moves to in_progress: %v", e.moved)
	}
	if e.pty.starts[0].AutoTitle != "sb-3-fix-the-thing" || e.pty.starts[0].ResumeTitle != "" {
		t.Fatalf("first start auto-titles: %+v", e.pty.starts[0])
	}
	var st, reason string
	_ = e.db.QueryRow("SELECT status, exit_reason FROM agent_run WHERE id = ?", stale).Scan(&st, &reason)
	if st != "killed" || reason != "stale-no-pty" {
		t.Fatalf("stale row = %s %s", st, reason)
	}
	runID := int64(run["id"].(float64))
	if code, b := start(); code != 409 || !strings.Contains(mustJSON(b), fmt.Sprint(runID)) {
		t.Fatalf("second start: %d %v", code, b)
	}
	if code, _ := e.do(t, "POST", "/api/v2/runs", `{"task_id":99999}`); code != 404 {
		t.Fatalf("unknown task: %d", code)
	}
	if code, b := e.do(t, "POST", "/api/v2/runs", `{"task_id":"twenty-seven"}`); code != 400 || b["error"].(map[string]any)["details"] == nil {
		t.Fatalf("bad body: %d %v", code, b)
	}

	base := fmt.Sprintf("/api/v2/runs/%d", runID)
	if code, b := e.do(t, "POST", base+"/feedback", `{"text":"hi"}`); code != 200 || b["ok"] != true || e.pty.written[0] != "hi\r" {
		t.Fatalf("feedback: %d %v %v", code, b, e.pty.written)
	}
	if code, _ := e.do(t, "POST", base+"/feedback", `{"text":"raw","submit":false}`); code != 200 || e.pty.written[1] != "raw" {
		t.Fatal("submit:false writes without Enter")
	}
	if code, _ := e.do(t, "POST", base+"/resize", `{"cols":96,"rows":24}`); code != 200 {
		t.Fatal("resize")
	}
	if code, _ := e.do(t, "POST", base+"/launcher-swap", `{}`); code != 200 {
		t.Fatal("launcher swap")
	}
	// The swap restarts in the background; wait for the new run.
	var newID int64
	for i := 0; i < 200 && newID == 0; i++ {
		if id, ok := e.pty.LiveRunIDForTask(task); ok && id != runID {
			newID = id
		}
		time.Sleep(10 * time.Millisecond)
	}
	if newID == 0 {
		t.Fatal("launcher swap did not respawn")
	}
	code, rs := e.do(t, "POST", fmt.Sprintf("/api/v2/runs/%d/restart", newID), "{}")
	if code != 200 || int64(rs["id"].(float64)) == newID {
		t.Fatalf("restart: %d %v", code, rs)
	}
	newID = int64(rs["id"].(float64))
	if code, b := e.do(t, "POST", fmt.Sprintf("/api/v2/runs/%d/stop", newID), "{}"); code != 200 || b["ok"] != true {
		t.Fatalf("stop: %d", code)
	}
	var parked int
	_ = e.db.QueryRow("SELECT auto_resume_suppressed FROM task WHERE id = ?", task).Scan(&parked)
	if parked != 1 {
		t.Fatal("an explicit stop parks the session")
	}
	// Every write to a run with no live session.
	for path, want := range map[string]int{"/feedback": 409, "/resize": 409, "/stop": 409, "/restart": 404, "/launcher-swap": 404} {
		body := "{}"
		switch path {
		case "/feedback":
			body = `{"text":"x"}`
		case "/resize":
			body = `{"cols":80,"rows":24}`
		}
		if code, _ := e.do(t, "POST", fmt.Sprintf("/api/v2/runs/%d%s", newID, path), body); code != want {
			t.Errorf("%s on a dead run → %d, want %d", path, code, want)
		}
	}

	// Resume a named run: it must be this task's and carry a transcript session.
	other := e.exec(t, `INSERT INTO task (title, jira_key) VALUES ('o', 'SB-4')`)
	foreign := e.exec(t, `INSERT INTO agent_run (task_id, status, claude_session_id) VALUES (?, 'completed', 's')`, other)
	if code, _ := e.do(t, "POST", "/api/v2/runs", fmt.Sprintf(`{"task_id":%d,"resume_run_id":%d}`, task, foreign)); code != 404 {
		t.Fatalf("foreign resume: %d", code)
	}
	bare := e.exec(t, `INSERT INTO agent_run (task_id, status) VALUES (?, 'completed')`, task)
	if code, _ := e.do(t, "POST", "/api/v2/runs", fmt.Sprintf(`{"task_id":%d,"resume_run_id":%d}`, task, bare)); code != 400 {
		t.Fatalf("session-less resume: %d", code)
	}
	named := e.exec(t, `INSERT INTO agent_run (task_id, status, role, claude_session_id) VALUES (?, 'completed', 'designer', 'abc')`, task)
	code, resumed := e.do(t, "POST", "/api/v2/runs", fmt.Sprintf(`{"task_id":%d,"resume_run_id":%d}`, task, named))
	last := e.pty.starts[len(e.pty.starts)-1]
	if code != 200 || last.ResumeTitle != "abc" || last.Role != "designer" || resumed["role"] != "designer" {
		t.Fatalf("named resume: %d %+v %v", code, last, resumed)
	}

	// restart-all: every live run, per-entry results.
	_, all := e.do(t, "POST", "/api/v2/runs/restart-all", "")
	if items := all["items"].([]any); len(items) != 1 || items[0].(map[string]any)["new_run_id"] == nil {
		t.Fatalf("restart-all = %v", all)
	}
}

func TestUploadsLandUnderTheCwdAndStayOutOfGit(t *testing.T) {
	e := setup(t)
	task := e.exec(t, `INSERT INTO task (title, jira_key) VALUES ('t', 'SB-1')`)
	run := e.exec(t, `INSERT INTO agent_run (task_id, status) VALUES (?, 'running')`, task)
	e.pty.live[run] = task
	upload := func(name, content string) []any {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, _ := mw.CreateFormFile("file", name)
		fw.Write([]byte(content))
		mw.Close()
		res, err := http.Post(fmt.Sprintf("%s/api/v2/runs/%d/uploads", e.srv.URL, run), mw.FormDataContentType(), &buf)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out map[string]any
		json.NewDecoder(res.Body).Decode(&out)
		if res.StatusCode != 200 {
			t.Fatalf("upload: %d %v", res.StatusCode, out)
		}
		return out["paths"].([]any)
	}
	p1 := upload("shot.png", "one")[0].(string)
	p2 := upload("shot.png", "two")[0].(string)
	if p1 != filepath.Join(e.pty.cwd, ".stackboard-drops", "shot.png") || filepath.Base(p2) != "shot-1.png" {
		t.Fatalf("paths %s %s", p1, p2)
	}
	if b, _ := os.ReadFile(p2); string(b) != "two" {
		t.Fatal("bytes not on disk")
	}
	exclude, _ := os.ReadFile(filepath.Join(e.pty.cwd, ".git", "info", "exclude"))
	if strings.Count(string(exclude), ".stackboard-drops/\n") != 1 {
		t.Fatalf("info/exclude = %q", exclude)
	}
	if out := gittest.Git(t, e.pty.cwd, "status", "--porcelain"); out != "" {
		t.Fatalf("drops visible to git status: %q", out)
	}
	if code, _ := e.do(t, "POST", "/api/v2/runs/99999/uploads", ""); code != 409 {
		t.Fatalf("no live session: %d", code)
	}
}

func TestLegacyRoutes(t *testing.T) {
	e := setup(t)
	task := e.exec(t, `INSERT INTO task (title, jira_key) VALUES ('t', 'SB-1')`)
	run := e.exec(t, `INSERT INTO agent_run (task_id, status) VALUES (?, 'running')`, task)
	e.pty.live[run] = task

	post := func(path, body string) (int, map[string]any) {
		res, err := http.Post(e.srv.URL+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out map[string]any
		json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out
	}
	if code, b := post(fmt.Sprintf("/api/runs/context?run=%d", run), `{"tokens":1234.6}`); code != 200 || b["ok"] != true {
		t.Fatal("context")
	}
	var tokens int64
	_ = e.db.QueryRow("SELECT context_tokens FROM agent_run WHERE id = ?", run).Scan(&tokens)
	if tokens != 1235 {
		t.Fatalf("context_tokens = %d", tokens)
	}
	if code, _ := post("/api/runs/context", `not json`); code != 200 {
		t.Fatal("bad JSON is still ok")
	}
	if code, b := post(fmt.Sprintf("/api/runs/%d/feedback", run), `{}`); code != 400 || b["error"] != "data required" {
		t.Fatalf("legacy feedback without data: %d %v", code, b)
	}
	if code, _ := post(fmt.Sprintf("/api/runs/%d/feedback", run), `{"data":"\u001b[A"}`); code != 200 {
		t.Fatal("raw keystrokes")
	}
	if code, b := post("/api/runs/99999/feedback", `{"data":"x"}`); code != 409 || b["error"] != "run not active" {
		t.Fatalf("dead run: %d %v", code, b)
	}
	res, _ := http.Get(fmt.Sprintf("%s/api/runs/%d/buffer", e.srv.URL, run))
	var legacy map[string]any
	json.NewDecoder(res.Body).Decode(&legacy)
	res.Body.Close()
	_, v2 := e.do(t, "GET", fmt.Sprintf("/api/v2/runs/%d/buffer", run), "")
	if legacy["data"] != v2["data"] || legacy["offset"] != v2["offset"] || legacy["inputLocked"] != false {
		t.Fatalf("legacy %v vs v2 %v", legacy, v2)
	}
	res, _ = http.Get(e.srv.URL + "/api/runs/abc/buffer")
	if res.StatusCode != 400 {
		t.Fatalf("legacy bad id: %d", res.StatusCode)
	}
	res.Body.Close()
}

func TestCreateCarriesTheConversationForward(t *testing.T) {
	e := setup(t)
	task := e.exec(t, `INSERT INTO task (title, jira_key) VALUES ('t', 'SB-1')`)
	e.exec(t, `INSERT INTO agent_run (task_id, status, last_activity_at, cleared_at) VALUES (?, 'completed', 100, 90)`, task)
	fresh, _ := e.store.Create(task, runs.CreateOpts{})
	if fresh.LastActivityAt != nil || fresh.ClearedAt != nil {
		t.Fatal("a fresh start has no warm cache")
	}
	resumed, _ := e.store.Create(task, runs.CreateOpts{ResumesConversation: true})
	if resumed.LastActivityAt != nil {
		t.Fatal("the resume inherits the LATEST run (the fresh one, null)")
	}
	e.exec(t, `UPDATE agent_run SET last_activity_at = 200, cleared_at = 150 WHERE id = ?`, resumed.ID)
	again, _ := e.store.Create(task, runs.CreateOpts{ResumesConversation: true})
	if *again.LastActivityAt != 200 || *again.ClearedAt != 150 {
		t.Fatalf("resume = %+v", again)
	}
	var settled []int64
	e.store.OnEnded = func(id int64) { settled = append(settled, id) }
	if err := e.store.SetStatus(again.ID, "killed", runs.EndFields{}); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.store.Get(again.ID); got.EndedAt == nil || len(settled) != 1 {
		t.Fatal("a terminal status stamps ended_at and settles background work")
	}
	if ok, _ := e.store.ConsumeAutoCompactPending(again.ID); ok {
		t.Fatal("nothing pending")
	}
	e.store.MarkAutoCompactPending(again.ID)
	if ok, _ := e.store.ConsumeAutoCompactPending(again.ID); !ok {
		t.Fatal("pending → consumed")
	}
	if ok, _ := e.store.ConsumeAutoCompactPending(again.ID); ok {
		t.Fatal("read-and-clear")
	}
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }
