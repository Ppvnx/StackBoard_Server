package tasks

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
)

// fakeSessions stands in for internal/pty's manager.
type fakeSessions struct {
	live    map[int64]int64 // task → run
	pending bool
	stops   []string
	writes  []string
}

func (f *fakeSessions) LiveRunIDForTask(task int64) (int64, bool) {
	r, ok := f.live[task]
	return r, ok
}
func (f *fakeSessions) LiveRunIDs() []int64 {
	var out []int64
	for _, r := range f.live {
		out = append(out, r)
	}
	return out
}
func (f *fakeSessions) Stop(run int64, hard bool) {
	f.stops = append(f.stops, map[bool]string{true: "hard", false: "soft"}[hard]+":"+itoa(run))
}
func (f *fakeSessions) Write(run int64, text string) bool {
	f.writes = append(f.writes, text)
	return true
}
func (f *fakeSessions) HasPendingInput(int64) bool { return f.pending }

func call(t *testing.T, mux *http.ServeMux, method, path, body string, hdr ...string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	b, _ := io.ReadAll(rec.Body)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return rec.Code, out
}

func setup(t *testing.T) (*Service, *fakeSessions, *http.ServeMux) {
	s := testService(t, "{}")
	s.Bus = bus.New()
	fs := &fakeSessions{live: map[int64]int64{}}
	s.Sessions = fs
	mux := http.NewServeMux()
	Register(mux, s)
	if code, _ := call(t, mux, "POST", "/api/v2/tasks", `{"title":" a "}`); code != 200 {
		t.Fatalf("create: %d", code)
	}
	return s, fs, mux
}

func TestRoutesDriveTheSessionManager(t *testing.T) {
	s, fs, mux := setup(t)
	var flushed, kicked []int64
	s.Hooks.FlushQueue = func(task, run int64) { flushed = append(flushed, run) }
	s.Hooks.DeliverKickoffNow = func(task, run int64) { kicked = append(kicked, run) }

	if code, body := call(t, mux, "POST", "/api/v2/tasks/1/queue", `{"message":"hi"}`); code != 200 || body["injected"] != false {
		t.Fatalf("enqueue: %d %v", code, body)
	}
	if code, _ := call(t, mux, "POST", "/api/v2/tasks/1/queue/flush", ""); code != 409 {
		t.Errorf("flush with no live session: %d, want 409", code)
	}
	fs.live[1] = 7
	fs.pending = true
	if code, _ := call(t, mux, "POST", "/api/v2/tasks/1/queue/flush", ""); code != 409 {
		t.Errorf("flush over unsent composer text: %d, want 409", code)
	}
	fs.pending = false
	if code, body := call(t, mux, "POST", "/api/v2/tasks/1/queue/flush", ""); code != 200 || body["run_id"] != float64(7) || len(flushed) != 1 {
		t.Errorf("flush: %d %v %v", code, body, flushed)
	}

	// inject_only pastes into the live composer and leaves the queue alone
	if code, body := call(t, mux, "POST", "/api/v2/tasks/1/queue", `{"message":"pasted","inject_only":true}`); code != 200 || body["injected"] != true {
		t.Errorf("inject: %d %v", code, body)
	}
	if got := fs.writes; len(got) != 1 || got[0] != "pasted" {
		t.Errorf("writes %q", got)
	}
	// a Manager's message is prefixed (not a slash command) and delivered at once
	call(t, mux, "POST", "/api/v2/tasks/1/queue", `{"message":"advice"}`, "x-stackboard-manager", "3")
	q, _ := s.QueuedMessages(t.Context(), 1)
	if last := q[len(q)-1]; !strings.HasPrefix(last, "[Injected by a StackBoard Manager") || len(kicked) != 1 {
		t.Errorf("manager message %q kicked %v", last, kicked)
	}
	call(t, mux, "POST", "/api/v2/tasks/1/queue", `{"message":"/compact"}`, "x-stackboard-manager", "3")
	q, _ = s.QueuedMessages(t.Context(), 1)
	if q[len(q)-1] != "/compact" {
		t.Errorf("a slash command keeps no prefix: %q", q[len(q)-1])
	}

	// done stops the live run softly; delete stops it hard
	if code, _ := call(t, mux, "PATCH", "/api/v2/tasks/1", `{"column_id":"done"}`); code != 200 {
		t.Fatal(code)
	}
	if code, body := call(t, mux, "DELETE", "/api/v2/tasks/1", ""); code != 200 || body["deleted"] != true {
		t.Fatal(code, body)
	}
	if got := strings.Join(fs.stops, ","); got != "soft:7,hard:7" {
		t.Errorf("stops %q", got)
	}
}

func TestManagerMoves(t *testing.T) {
	s, fs, mux := setup(t)
	voided := false
	s.Hooks.ManagerVoided = func(*http.Request) bool { return voided }
	preempted := 0
	s.Hooks.PreemptManagers = func(int64) { preempted++ }
	mgr := []string{"x-stackboard-manager", "9"}

	if code, _ := call(t, mux, "PATCH", "/api/v2/tasks/1", `{"column_id":"in_testing"}`, mgr...); code != 409 {
		t.Errorf("manager in_testing without a live bg task: %d, want 409", code)
	}
	fs.live[1] = 4
	s.DB.Exec(`INSERT INTO agent_run (id, task_id, status, bg_task_at) VALUES (4, 1, 'running', 1)`)
	if code, body := call(t, mux, "PATCH", "/api/v2/tasks/1", `{"column_id":"in_testing"}`, mgr...); code != 200 ||
		body["judge_last_source"] != "manager" || body["judge_last_reason"] != "lane set by manager" || body["agent"] != nil {
		t.Errorf("manager move: %d %v", code, body)
	}
	if preempted != 0 {
		t.Error("a Manager's own move preempted it")
	}
	// Blocked is the user's lane (#4820): a Manager and an agent session are refused, their lanes still move.
	for _, h := range [][]string{mgr, {"x-stackboard-session", "1"}} {
		code, body := call(t, mux, "PATCH", "/api/v2/tasks/1", `{"column_id":"blocked","column_reason":"waiting on infra"}`, h...)
		if msg, _ := body["error"].(map[string]any)["message"].(string); code != 409 || !strings.Contains(msg, "awaiting_user_action") {
			t.Errorf("%v blocked move: %d %v", h, code, body)
		}
		if code, body := call(t, mux, "PATCH", "/api/v2/tasks/1", `{"column_id":"awaiting_user_action"}`, h...); code != 200 ||
			body["column_id"] != "awaiting_user_action" {
			t.Errorf("%v awaiting_user_action move: %d %v", h, code, body)
		}
	}
	preempted = 0
	if code, body := call(t, mux, "PATCH", "/api/v2/tasks/1", `{"column_id":"blocked","column_reason":" waiting on infra "}`); code != 200 ||
		body["judge_last_source"] != "user" || body["judge_last_reason"] != "waiting on infra" || preempted != 1 {
		t.Errorf("user blocked move: %d %v preempted=%d", code, body, preempted)
	}
	voided = true
	if code, _ := call(t, mux, "PATCH", "/api/v2/tasks/1", `{"column_id":"in_review"}`, mgr...); code != 409 {
		t.Errorf("a preempted Manager's write: %d, want 409", code)
	}
	if code, _ := call(t, mux, "POST", "/api/v2/tasks/1/decisions", `{"summary":"x"}`, mgr...); code != 409 {
		t.Errorf("a preempted Manager's decision: %d, want 409", code)
	}
}

func TestStartDelegatesAndPathErrors(t *testing.T) {
	s := testService(t, "{}")
	var got []any
	s.Hooks.StartSession = func(_ context.Context, task int64, resume *int64, prompt *string) (any, error) {
		got = append(got, task, *resume, *prompt)
		return map[string]any{"id": 1}, nil
	}
	mux := http.NewServeMux()
	Register(mux, s)
	if code, _ := call(t, mux, "POST", "/api/v2/tasks/5/start", `{"resume_run_id":3,"prompt":"go"}`); code != 200 || len(got) != 3 {
		t.Errorf("start: %d %v", code, got)
	}
	if code, body := call(t, mux, "GET", "/api/v2/tasks/abc", ""); code != 400 || !strings.Contains(body["error"].(map[string]any)["message"].(string), `"abc"`) {
		t.Errorf("non-integer id: %d %v", code, body)
	}
	if code, body := call(t, mux, "GET", "/api/v2/tasks/99", ""); code != 404 || body["error"].(map[string]any)["message"] != "task 99 not found" {
		t.Errorf("missing task: %d %v", code, body)
	}
}
