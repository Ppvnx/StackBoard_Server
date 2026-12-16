//go:build !windows

// Package conformance is the host's black-box suite harness: it boots the `stackboard` binary on
// isolated state and drives it over HTTP, WebSocket and the CLI, exactly as a client would.
//
//	func TestMain(m *testing.M) { conformance.Main(m) } // one isolated host per test package
//
//	conformance.H                                  // its coordinates: BaseURL, DBPath, PtySock, pids …
//	conformance.API(t, "POST", "/api/v2/tasks", J{"title": "x"}) // JSON reply as a V; fails t on non-2xx
//	conformance.Do(t, "GET", path, nil, "x-hdr", "v")            // any status: .Status .Text .JSON .Header
//	conformance.Exec(t, "UPDATE task …", args…)  // straight to the host's SQLite (modernc.org/sqlite)
//	conformance.SeedTask / SeedRun / SeedFullFixture …            // seed.go
//	conformance.Eq / True / Until …                               // http.go
//	conformance.Subscribe(t, "/api/v2/events") / Dial(t, "/api/runs/7/ws") // recording SSE / WebSocket clients
//
// A file is ONE Test<Stem> (api-v2/tasks_test.go → TestTasks), its cases t.Run; a directory is one
// package, so file-local identifiers carry the stem (tasksCreate). Write request paths with fmt.Sprintf ("/api/v2/tasks/%d") or as literals, never by
// concatenation: internal/api's TestEveryContractRouteIsExercised greps this tree for its routes.
// cmd/testhost is the same host, seeded, for the client repo.
// The host is the binary at $STACKBOARD_BIN, else `go build ./cmd/stackboard` from this checkout.
// Tests in a package run one at a time against ONE host, so a test that flips host-global state
// (a bundled extension's switch, the settings) puts it back before it returns.
// Host-booting packages carry `//go:build conformance`; run them with conformance/run.sh (or
// `go test -tags conformance ./conformance/...`), which `stackboard gate` does. POSIX only (process
// groups, /bin/sh fixtures, the daemon's unix socket), so the harness builds nowhere else.
package conformance

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Host is one isolated host: `stackboard serve`, its `pty-daemon` and its `https-proxy`.
type Host struct {
	Dir          string   `json:"home"` // the run dir: DB, settings, socket, worktrees, logs — all in here
	Bin          string   `json:"bin"`
	Port         int      `json:"port"`
	TLSPort      int      `json:"tlsPort"`
	BaseURL      string   `json:"baseUrl"`
	TLSURL       string   `json:"tlsUrl"`
	DBPath       string   `json:"dbPath"`
	PtySock      string   `json:"ptySock"`
	ProcessesDir string   `json:"processesDir"`
	SeedRepo     string   `json:"seedRepo"` // a throwaway `git init` repo SeedRepo registers by default
	HostPid      int      `json:"hostPid"`
	DaemonPid    int      `json:"daemonPid"`
	ProxyPid     int      `json:"proxyPid"`
	Env          []string `json:"-"` // the isolation env the host runs under (a CLI run reuses it)

	procs []*exec.Cmd
}

// H is the host this process booted (Main or Start).
var H *Host

const runDirPrefix = "stackboard-gotest-"

// RepoRoot is this checkout: the directory above conformance/.
func RepoRoot() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Dir(filepath.Dir(file))
}

// Main boots the host, runs the package's tests and stops it, also on SIGINT/SIGTERM.
func Main(m *testing.M) {
	h, err := Start()
	if err != nil {
		fmt.Fprintln(os.Stderr, "conformance:", err)
		os.Exit(1)
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() { <-sig; h.Stop(); os.Exit(1) }()
	code := m.Run()
	h.Stop()
	os.Exit(code)
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

func run(dir string, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, out)
	}
	return nil
}

// Start boots an isolated host and sets H. Every ~/.stackboard path is redirected into a fresh temp
// dir and both ports are free ones, so a run never reads or writes the real board (8442/8443).
func Start() (*Host, error) {
	reapAbandonedRuns()
	dir, err := os.MkdirTemp("", runDirPrefix)
	if err != nil {
		return nil, err
	}
	h := &Host{Dir: dir, Bin: os.Getenv("STACKBOARD_BIN")}
	fail := func(err error) (*Host, error) { h.Stop(); return nil, err }
	if h.Bin == "" {
		h.Bin = filepath.Join(dir, "stackboard")
		if err := run(RepoRoot(), "go", "build", "-o", h.Bin, "./cmd/stackboard"); err != nil {
			return fail(err)
		}
	}
	if h.Bin, err = filepath.Abs(h.Bin); err != nil {
		return fail(err)
	}
	if h.Port, err = freePort(); err != nil {
		return fail(err)
	}
	if h.TLSPort, err = freePort(); err != nil {
		return fail(err)
	}
	h.BaseURL = "http://127.0.0.1:" + strconv.Itoa(h.Port)
	h.TLSURL = "https://127.0.0.1:" + strconv.Itoa(h.TLSPort)
	h.DBPath = filepath.Join(dir, "db.sqlite")
	h.PtySock = filepath.Join(dir, "pty.sock")
	h.ProcessesDir = filepath.Join(dir, "processes")

	// The fixture repo SeedRepo registers: a test that cuts a branch or adds a worktree must never
	// do it in this checkout.
	h.SeedRepo = filepath.Join(dir, "seed-repo")
	if err := os.MkdirAll(h.SeedRepo, 0o755); err != nil {
		return fail(err)
	}
	_ = os.WriteFile(filepath.Join(h.SeedRepo, "README.md"), []byte("# conformance fixture repo\n"), 0o644)
	if err := run(h.SeedRepo, "git", "init", "-q"); err != nil {
		return fail(err)
	}
	if err := run(h.SeedRepo, "git", "add", "-A"); err != nil {
		return fail(err)
	}
	// A throwaway host is SILENT: the default nag would loop audibly through a client test run.
	_ = os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"notifications":{"nag_enabled":false,"notification_sound":"silent"}}`), 0o644)

	env := []string{}
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		// The host under test answers alone, whatever the runner's environment says.
		case "STACKBOARD_UPSTREAM", "STACKBOARD_LEGACY_ROOT", "STACKBOARD_ADDR", "PORT", "HTTPS_PORT", "TARGET_PORT":
			continue
		// A runner inside a StackBoard session carries ITS host's hook URL and run: kept, every session
		// the host under test spawns would report its hooks to the live board.
		case "STACKBOARD_HOOK_URL", "HOOK_BASE_URL", "STACKBOARD_RUN_ID":
			continue
		}
		env = append(env, kv)
	}
	j := func(name string) string { return filepath.Join(dir, name) }
	h.Env = append(env,
		"PORT="+strconv.Itoa(h.Port),
		"HTTPS_PORT="+strconv.Itoa(h.TLSPort),
		"TARGET_PORT="+strconv.Itoa(h.Port),
		"STACKBOARD_DB="+h.DBPath,
		"STACKBOARD_SETTINGS="+j("settings.json"),
		"STACKBOARD_PTY_SOCK="+h.PtySock,
		"STACKBOARD_VAPID="+j("vapid.json"),
		"STACKBOARD_MEET_DIR="+j("meet"),
		"STACKBOARD_FCM="+j("fcm-service-account.json"), // never exists: push is provably inert
		// gcOrphanWorktrees reconciles this root against the (empty) DB: the real one would be wiped.
		"STACKBOARD_WORKTREES="+j("worktrees"),
		"STACKBOARD_EXTENSIONS="+j("extensions"),
		"STACKBOARD_GFLOW="+j("no-gflow"),
		"STACKBOARD_CLAUDE_PROJECTS="+j("claude-projects"),
		"STACKBOARD_FORCED_BREAK_HID=0",
		"STACKBOARD_LOGS="+j("logs"),
		"STACKBOARD_CERTS="+j("certs"),
		"STACKBOARD_HOOKS_DIR="+j("hooks"),
		// Every 2xx is checked against its declared schema/v2 shape, so a passing test is also a
		// schema assertion.
		"STACKBOARD_VALIDATE_RESPONSES=1",
	)

	logf, err := os.OpenFile(j("host.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fail(err)
	}
	defer logf.Close()
	spawn := func(args ...string) (*exec.Cmd, error) {
		cmd := exec.Command(h.Bin, args...)
		cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = RepoRoot(), h.Env, logf, logf
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // its own group: Stop takes the tree
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		h.procs = append(h.procs, cmd)
		go func() { _ = cmd.Wait() }()
		return cmd, nil
	}
	// The daemon first, so a seeded run can spawn on it straight away. --dev: the ledger row says "dev".
	daemon, err := spawn("pty-daemon")
	if err != nil {
		return fail(err)
	}
	host, err := spawn("serve", "--dev", "--addr", "127.0.0.1:"+strconv.Itoa(h.Port))
	if err != nil {
		return fail(err)
	}
	proxy, err := spawn("https-proxy")
	if err != nil {
		return fail(err)
	}
	h.DaemonPid, h.HostPid, h.ProxyPid = daemon.Process.Pid, host.Process.Pid, proxy.Process.Pid
	b, _ := json.Marshal(map[string]any{"ownerPid": os.Getpid(), "pids": []int{h.ProxyPid, h.HostPid, h.DaemonPid}})
	_ = os.WriteFile(j("host.json"), b, 0o644)

	// Ready means MIGRATED (a DB-backed route answers), not merely listening: a test whose first act
	// is a direct SQLite write would otherwise create an empty file beside the host.
	timeout := 30 * time.Second
	if ms, err := strconv.Atoi(os.Getenv("STACKBOARD_TEST_BOOT_TIMEOUT_MS")); err == nil {
		timeout = time.Duration(ms) * time.Millisecond
	}
	client := &http.Client{Timeout: 5 * time.Second}
	for deadline := time.Now().Add(timeout); ; time.Sleep(100 * time.Millisecond) {
		if host.ProcessState != nil || syscall.Kill(h.HostPid, 0) != nil {
			return fail(fmt.Errorf("the test host died while booting — see %s", j("host.log")))
		}
		if res, err := client.Get(h.BaseURL + "/api/v2/tasks"); err == nil {
			res.Body.Close()
			if res.StatusCode == 200 {
				break
			}
		}
		if time.Now().After(deadline) {
			return fail(fmt.Errorf("timed out after %s waiting for %s/api/v2/tasks — see %s", timeout, h.BaseURL, j("host.log")))
		}
	}
	H = h
	return h, nil
}

// Stop ends the host's three processes (SIGTERM, then SIGKILL after 10s) and removes the run dir.
func (h *Host) Stop() {
	if h == nil {
		return
	}
	for _, c := range h.procs {
		_ = syscall.Kill(-c.Process.Pid, syscall.SIGTERM)
	}
	deadline := time.Now().Add(10 * time.Second)
	for _, c := range h.procs {
		for syscall.Kill(c.Process.Pid, 0) == nil && time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
		}
		_ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
	}
	if os.Getenv("STACKBOARD_TEST_KEEP") == "" {
		_ = os.RemoveAll(h.Dir)
	}
}

// reapAbandonedRuns stops the processes of every earlier run whose owner died without Stop (a
// SIGKILLed `go test`, a -timeout panic) and removes its dir. A pid is signalled only while its
// command line is still a `stackboard` subcommand — never a recycled stranger.
func reapAbandonedRuns() {
	dirs, _ := filepath.Glob(filepath.Join(os.TempDir(), runDirPrefix+"*"))
	for _, dir := range dirs {
		var lock struct {
			OwnerPid int   `json:"ownerPid"`
			Pids     []int `json:"pids"`
		}
		b, err := os.ReadFile(filepath.Join(dir, "host.json"))
		if err != nil || json.Unmarshal(b, &lock) != nil || lock.OwnerPid == 0 || !errors.Is(syscall.Kill(lock.OwnerPid, 0), syscall.ESRCH) {
			continue // not ours, or its owner is still running
		}
		for _, pid := range lock.Pids {
			out, err := exec.Command("ps", "-o", "command=", "-p", strconv.Itoa(pid)).Output()
			if err == nil && strings.Contains(string(out), "stackboard") {
				_ = syscall.Kill(-pid, syscall.SIGTERM)
			}
		}
		_ = os.RemoveAll(dir)
	}
}
