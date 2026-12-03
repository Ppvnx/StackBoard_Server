//go:build unix

package ledger

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"
	"time"
)

// deadPid is a pid that just exited.
func deadPid(t *testing.T) int {
	c := exec.Command("true")
	if err := c.Run(); err != nil {
		t.Fatal(err)
	}
	return c.Process.Pid
}

// idle is a process that lives until signalled; wait reports how it ended.
func idle(t *testing.T) (pid int, wait func() string) {
	c := exec.Command("sleep", "60")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan string, 1)
	go func() {
		_ = c.Wait()
		if ws, ok := c.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			done <- ws.Signal().String()
			return
		}
		done <- "exited"
	}()
	t.Cleanup(func() { _ = c.Process.Kill() })
	return c.Process.Pid, func() string {
		select {
		case s := <-done:
			return s
		case <-time.After(5 * time.Second):
			return "still running"
		}
	}
}

func write(t *testing.T, dir, name, body string) string {
	t.Helper()
	f := filepath.Join(dir, name)
	if err := os.WriteFile(f, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestReadPrunes(t *testing.T) {
	dir := t.TempDir()
	dead := deadPid(t)
	live, _ := idle(t)
	deadFile := write(t, dir, fmt.Sprintf("pty_daemon-%d.json", dead), fmt.Sprintf(`{"kind":"pty_daemon","pid":%d,"started_at":1,"sock":"/x","sessions":[]}`, dead))
	orphan := write(t, dir, fmt.Sprintf("host-%d.json", dead), fmt.Sprintf(`{"kind":"host","pid":%d,"started_at":1,"worker_pid":%d,"port":1,"mode":"dev","root":"/r"}`, dead, live))
	torn := write(t, dir, "host-1.json", `{"kind":"ho`)
	nokind := write(t, dir, "x-2.json", fmt.Sprintf(`{"pid":%d}`, dead))
	write(t, dir, "notes.txt", "ignored")

	rows := Read(dir)
	if len(rows) != 1 || rows[0].Kind != "host" || rows[0].WorkerPID != live {
		t.Fatalf("rows: %+v", rows)
	}
	if _, err := os.Stat(deadFile); !os.IsNotExist(err) {
		t.Error("a row whose every pid is dead is deleted as it is read")
	}
	for _, f := range []string{orphan, torn, nokind} {
		if _, err := os.Stat(f); err != nil {
			t.Errorf("%s must be left alone: %v", filepath.Base(f), err)
		}
	}
	if Read(filepath.Join(dir, "missing")) != nil {
		t.Error("a missing dir reads as no rows")
	}
}

func TestListAndStop(t *testing.T) {
	dir := t.TempDir()
	me := os.Getpid()
	write(t, dir, fmt.Sprintf("host-%d.json", os.Getppid()), fmt.Sprintf(`{"kind":"host","pid":%d,"started_at":10,"worker_pid":%d,"port":8442,"mode":"dev","root":"/r"}`, os.Getppid(), me))
	daemon, _ := idle(t)
	write(t, dir, fmt.Sprintf("pty_daemon-%d.json", daemon), fmt.Sprintf(`{"kind":"pty_daemon","pid":%d,"started_at":20,"sock":"/s","sessions":[{"key":7,"pid":1,"task_id":null,"cwd":null,"started_at":30,"extra":true}]}`, daemon))
	write(t, dir, fmt.Sprintf("bounce-%d.json", me), fmt.Sprintf(`{"kind":"bounce","pid":%d,"started_at":1,"verb":"restart"}`, me))

	p := List(dir, daemon)
	if len(p.Hosts) != 1 || !p.Hosts[0].Self || p.Hosts[0].Mode != "dev" {
		t.Errorf("hosts: %+v", p.Hosts)
	}
	if len(p.PtyDaemons) != 1 || !p.PtyDaemons[0].Connected || len(p.PtyDaemons[0].Sessions) != 1 {
		t.Errorf("daemons: %+v", p.PtyDaemons)
	}
	if _, err := Stop(dir, "host", os.Getppid(), daemon); err != ErrSelf {
		t.Errorf("self host: %v", err)
	}
	if _, err := Stop(dir, "pty_daemon", daemon, daemon); err != ErrSelf {
		t.Errorf("connected daemon: %v", err)
	}

	// A stray host is stopped through its supervisor alone.
	sup, supDone := idle(t)
	write(t, dir, fmt.Sprintf("host-%d.json", sup), fmt.Sprintf(`{"kind":"host","pid":%d,"started_at":1,"worker_pid":%d,"port":1,"mode":"prod","root":"/n"}`, sup, sup))
	if got, err := Stop(dir, "host", sup, daemon); err != nil || !reflect.DeepEqual(got, []int{sup}) {
		t.Errorf("stray host: %v %v", got, err)
	}
	if s := supDone(); s != "terminated" {
		t.Errorf("supervisor got %q, want SIGTERM", s)
	}

	// An orphaned worker (supervisor dead) is signalled directly.
	worker, workerDone := idle(t)
	gone := deadPid(t)
	write(t, dir, fmt.Sprintf("host-%d.json", gone), fmt.Sprintf(`{"kind":"host","pid":%d,"started_at":1,"worker_pid":%d,"port":2,"mode":"dev","root":"/n"}`, gone, worker))
	if got, err := Stop(dir, "host", gone, daemon); err != nil || !reflect.DeepEqual(got, []int{worker}) {
		t.Errorf("orphan worker: %v %v", got, err)
	}
	if s := workerDone(); s != "terminated" {
		t.Errorf("worker got %q", s)
	}

	// A live pid the ledger does not hold is never signalled.
	bystander, bystanderDone := idle(t)
	if _, err := Stop(dir, "host", bystander, daemon); err != ErrNotFound {
		t.Errorf("bystander: %v", err)
	}
	_ = bystanderDone // still running: checked by the cleanup kill succeeding silently
	if !PidAlive(bystander) {
		t.Error("bystander was touched")
	}
}

func TestRoutes(t *testing.T) {
	dir := t.TempDir()
	mux := http.NewServeMux()
	Register(mux, Deps{Dir: dir, DaemonPID: func() int { return 0 }})
	call := func(method, path string) (int, map[string]any) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
		var body map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return rec.Code, body
	}
	if code, body := call("GET", "/api/v2/processes"); code != 200 || fmt.Sprint(body) != "map[hosts:[] pty_daemons:[]]" {
		t.Errorf("empty ledger: %d %v", code, body)
	}
	stray, done := idle(t)
	write(t, dir, fmt.Sprintf("pty_daemon-%d.json", stray), fmt.Sprintf(`{"kind":"pty_daemon","pid":%d,"started_at":1,"sock":"/s","sessions":[]}`, stray))
	if code, body := call("DELETE", fmt.Sprintf("/api/v2/processes/pty_daemon/%d", stray)); code != 200 || fmt.Sprint(body["signalled"]) != fmt.Sprintf("[%d]", stray) {
		t.Errorf("stop stray: %d %v", code, body)
	}
	if s := done(); s != "terminated" {
		t.Errorf("stray got %q", s)
	}
	for path, want := range map[string]int{
		"/api/v2/processes/cron/12":      404,
		"/api/v2/processes/host/abc":     400,
		"/api/v2/processes/host/0":       400,
		"/api/v2/processes/host/1.5":     400,
		"/api/v2/processes/host/9999999": 404,
	} {
		if code, body := call("DELETE", path); code != want {
			t.Errorf("DELETE %s = %d %v, want %d", path, code, body, want)
		}
	}
	if _, body := call("DELETE", "/api/v2/processes/cron/12"); body["error"].(map[string]any)["message"] != `process kind "cron" not found` {
		t.Errorf("unknown kind message: %v", body)
	}

	code, body := call("GET", "/api/v2/processes/activity")
	if code != 200 || body["window_ms"] != nil || body["cpu_cores"].(float64) < 1 || body["total_mem"].(float64) < 1<<20 {
		t.Errorf("activity: %d %v", code, body)
	}
	// This process is always a row (tagged server, self), whatever the ledger says.
	found := false
	for _, r := range body["rows"].([]any) {
		row := r.(map[string]any)
		if int(row["pid"].(float64)) == os.Getpid() && row["kind"] == "server" && row["self"] == true {
			found = true
		}
	}
	if !found {
		t.Error("the activity rows must include this process as a self server")
	}
	if _, body := call("GET", "/api/v2/processes/activity"); body["window_ms"] == nil {
		t.Error("the second read has a window")
	}
}

// Ours is a row standing on the pid, or a StackBoard binary — a test binary with neither is the user's
// program, which StackBoard names and never signals.
func TestOurs(t *testing.T) {
	t.Setenv("STACKBOARD_PROCESSES", t.TempDir())
	if Ours(os.Getpid()) {
		t.Fatal("no row, not a StackBoard binary: the user's program")
	}
	h := RegisterProcess("host", Host{Port: 1})
	defer h.Unregister()
	if !Ours(os.Getpid()) {
		t.Fatal("a row stands on it")
	}
}
