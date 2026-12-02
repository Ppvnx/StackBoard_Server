//go:build unix

package supervisor

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/ledger"
)

// In helper mode the test binary is `stackboard serve`: the supervisor, and — re-executed by it — the
// worker, which answers /pid and the restart routes.
func TestMain(m *testing.M) {
	if os.Getenv("SB_SERVE_HELPER") != "1" {
		os.Exit(m.Run())
	}
	addr := os.Getenv("SB_ADDR")
	_, port, _ := net.SplitHostPort(addr)
	os.Exit(Main(Config{Addr: addr, Mode: "dev", Root: os.Getenv("SB_ROOT")}, func() (http.Handler, error) {
		mux := http.NewServeMux()
		Register(mux, port)
		mux.HandleFunc("GET /pid", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, os.Getpid()) })
		// A worker wedged so SIGTERM is not enough: only the supervisor's SIGKILL ends it.
		mux.HandleFunc("POST /wedge", func(http.ResponseWriter, *http.Request) { signal.Ignore(syscall.SIGTERM) })
		return mux, nil
	}))
}

type helper struct {
	t        *testing.T
	cmd      *exec.Cmd
	base     string
	dir      string
	exitCode chan int
}

func startHelper(t *testing.T) *helper {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "SB_SERVE_HELPER=1", "SB_ADDR="+addr, "SB_ROOT="+dir,
		"STACKBOARD_PROCESSES="+filepath.Join(dir, "processes"), "STACKBOARD_LOGS="+filepath.Join(dir, "logs"))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	h := &helper{t, cmd, "http://" + addr, dir, make(chan int, 1)}
	go func() { _ = cmd.Wait(); h.exitCode <- cmd.ProcessState.ExitCode() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	return h
}

// workerPid waits for a worker other than not to answer, and returns its pid.
func (h *helper) workerPid(not int) int {
	h.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if res, err := http.Get(h.base + "/pid"); err == nil {
			b, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if pid, _ := strconv.Atoi(string(b)); pid > 0 && pid != not {
				return pid
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	h.t.Fatalf("no worker (other than %d) answered", not)
	return 0
}

func (h *helper) row() *ledger.Record {
	for _, r := range ledger.Read(filepath.Join(h.dir, "processes")) {
		if r.Kind == "host" {
			return &r
		}
	}
	return nil
}

func (h *helper) restart(body string) map[string]any {
	res, err := http.Post(h.base+"/api/v2/host/restart", "application/json", strings.NewReader(body))
	if err != nil {
		h.t.Fatal(err)
	}
	defer res.Body.Close()
	var m map[string]any
	_ = json.NewDecoder(res.Body).Decode(&m)
	return m
}

func (h *helper) exit() int {
	select {
	case code := <-h.exitCode:
		return code
	case <-time.After(20 * time.Second):
		h.t.Fatal("the supervisor never exited")
		return 0
	}
}

func TestServe(t *testing.T) {
	h := startHelper(t)
	w1 := h.workerPid(0)

	// The SUPERVISOR is the host's identity; worker_pid follows the worker.
	row := h.row()
	if row == nil || row.PID != h.cmd.Process.Pid || row.WorkerPID != w1 || row.Mode != "dev" || row.Root != h.dir {
		t.Fatalf("ledger host row %+v (supervisor %d, worker %d)", row, h.cmd.Process.Pid, w1)
	}

	if m := h.restart(`{"dry_run":true}`); m["supervised"] != true || m["restarting"] != false || m["trigger"] != "signal" {
		t.Errorf("dry run under a supervisor: %v", m)
	}
	if m := h.restart(`{}`); m["restarting"] != true {
		t.Fatalf("restart: %v", m)
	}
	w2 := h.workerPid(w1)
	if r := h.row(); r == nil || r.WorkerPID != w2 || r.PID != h.cmd.Process.Pid {
		t.Errorf("after a recycle the row follows the new worker: %+v", r)
	}

	// The legacy route recycles too.
	res, err := http.Post(h.base+"/api/restart", "", nil)
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("legacy restart: %v %v", res, err)
	}
	res.Body.Close()
	w3 := h.workerPid(w2)

	// An unexpected death is respawned.
	_ = syscall.Kill(w3, syscall.SIGKILL)
	w4 := h.workerPid(w3)

	// A worker that ignores SIGTERM is SIGKILLed after the grace, then respawned.
	if res, err := http.Post(h.base+"/wedge", "", nil); err == nil {
		res.Body.Close()
	}
	t0 := time.Now()
	h.restart(`{}`)
	h.workerPid(w4)
	if waited := time.Since(t0); waited < sigkillGrace-time.Second {
		t.Errorf("respawned after %v — the wedged worker should have held out until the SIGKILL", waited)
	}

	// SIGTERM stops the pair; the row goes with them.
	_ = h.cmd.Process.Signal(syscall.SIGTERM)
	if code := h.exit(); code != 0 {
		t.Errorf("exit code %d", code)
	}
	if h.row() != nil {
		t.Error("the ledger row outlived the supervisor")
	}
	logs, _ := filepath.Glob(filepath.Join(h.dir, "logs", "dev-*.log"))
	if len(logs) != 1 {
		t.Fatalf("logs: %v", logs)
	}
	b, _ := os.ReadFile(logs[0])
	for _, want := range []string{"recycling — SIGUSR2 (/api/restart)", "died unexpectedly — respawning (1/3", "worker (re)started"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("log lacks %q:\n%s", want, b)
		}
	}
}

// More than three deaths inside a minute is a crash loop: the supervisor gives up loudly.
func TestServeGivesUp(t *testing.T) {
	h := startHelper(t)
	pid := h.workerPid(0)
	for i := 0; i < crashMax; i++ {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		pid = h.workerPid(pid)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	if code := h.exit(); code != 1 {
		t.Errorf("a crash-looping host exits 1, got %d", code)
	}
	if h.row() != nil {
		t.Error("the ledger row outlived the supervisor")
	}
}
