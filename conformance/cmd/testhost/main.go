//go:build !windows

// Command testhost boots an isolated, fully seeded host for the client's integration tests and
// fixture captures — the conformance harness's host (temp SQLite, settings, PTY socket, worktrees
// root, free HTTP and TLS ports: the real board under ~/.stackboard is never read or written).
//
//	go run ./conformance/cmd/testhost        # from the server checkout; STACKBOARD_BIN = a prebuilt binary
//
// Seeded with conformance.SeedFullFixture (a repo, a task in every column, a task with a live session
// and a worktree carrying a commit, an Orchestrator project with a contract, cards and a ledger, a
// custom tab, an unread notification, a queued Slack send) plus a shell session that RUNS what is
// typed at it (stty -echo; a read/eval loop), for the terminal's correctness assertions. It returns
// once both sessions' replays have reached the host.
//
// Contract: stdout gets exactly ONE line of JSON, then nothing; logs go to stderr.
//
//	host, tlsHost             the plain and TLS base URLs (loopback needs no token)
//	STACKBOARD_HOST, STACKBOARD_TLS_HOST, STACKBOARD_FIXTURE (the fixture as a JSON string),
//	STACKBOARD_RUN_ID, STACKBOARD_READY_MARKER, STACKBOARD_SHELL_RUN_ID, STACKBOARD_SHELL_MARKER
//	                          the client's --dart-defines, every value a string
//	fixture                   the same fixture, as an object
//	home, port, tlsPort, dbPath, ptySock    the run dir and its coordinates
//
// It stops the host and removes what it seeded on SIGTERM, SIGINT or EOF on stdin — so a caller keeps
// stdin open (a pipe) for as long as it needs the host. Exit 0 after a clean stop, 1 if boot or
// seeding failed (the host is torn down first; the reason is on stderr).
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/conformance"
)

const (
	shellMarker = "STACKBOARD_TEST_SHELL_READY"
	// stty -echo, so every byte in the buffer is a command's output; not an interactive shell, whose
	// readline would turn echo back on and paint a prompt over the evidence.
	shellScript = "stty -echo; printf '%s\\n' " + shellMarker + "; while read -r line; do eval \"$line\"; done"
)

// tb lets the harness's seed helpers (written for tests) run here: a failure panics, main reports it.
type tb struct{ testing.TB }

func (tb) Helper()                      {}
func (tb) Cleanup(func())               {}
func (tb) Fatal(args ...any)            { panic(fmt.Sprint(args...)) }
func (tb) Fatalf(f string, args ...any) { panic(fmt.Sprintf(f, args...)) }
func (tb) Errorf(f string, args ...any) { panic(fmt.Sprintf(f, args...)) }
func (tb) Logf(f string, args ...any)   { fmt.Fprintf(os.Stderr, f+"\n", args...) }

type fixture struct {
	conformance.FullFixture
	ShellTaskID int64 `json:"shellTaskId"`
	ShellRunID  int64 `json:"shellRunId"`
}

func seed() (f fixture, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%v", r)
		}
	}()
	t := tb{}
	f.FullFixture = conformance.SeedFullFixture(t)
	// A task of its own, so the full fixture's live task keeps its one-session shape.
	f.ShellTaskID = conformance.API(t, "POST", "/api/v2/tasks", conformance.J{"title": "Fixture — shell session"}).Get("id").Int()
	f.ShellRunID, _ = conformance.SeedRun(t, f.ShellTaskID, shellScript)
	replayed := func(run int64, marker string) bool {
		return strings.Contains(conformance.Get(t, fmt.Sprintf("/api/runs/%d/buffer", run)).Get("data").Str(), marker)
	}
	conformance.Until(t, "both fixture sessions' replays to reach the host", 60*time.Second, func() bool {
		return replayed(f.Live.RunID, conformance.PtyReadyMarker) && replayed(f.ShellRunID, shellMarker)
	})
	return f, nil
}

func main() {
	h, err := conformance.Start()
	if err != nil {
		fmt.Fprintln(os.Stderr, "testhost:", err)
		os.Exit(1)
	}
	f, err := seed()
	if err != nil {
		h.Stop()
		conformance.CleanupFixture(f.RepoDir, &f.Live)
		fmt.Fprintln(os.Stderr, "testhost: seeding failed:", err)
		os.Exit(1)
	}
	fx, _ := json.Marshal(f)
	line, _ := json.Marshal(map[string]any{
		"host": h.BaseURL, "tlsHost": h.TLSURL,
		"STACKBOARD_HOST": h.BaseURL, "STACKBOARD_TLS_HOST": h.TLSURL,
		"STACKBOARD_FIXTURE":      string(fx),
		"STACKBOARD_RUN_ID":       strconv.FormatInt(f.Live.RunID, 10),
		"STACKBOARD_READY_MARKER": conformance.PtyReadyMarker,
		"STACKBOARD_SHELL_RUN_ID": strconv.FormatInt(f.ShellRunID, 10),
		"STACKBOARD_SHELL_MARKER": shellMarker,
		"fixture":                 f,
		"home":                    h.Dir, "port": h.Port, "tlsPort": h.TLSPort, "dbPath": h.DBPath, "ptySock": h.PtySock,
	})
	fmt.Println(string(line))

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	go func() { _, _ = io.Copy(io.Discard, os.Stdin); stop <- syscall.SIGTERM }()
	<-stop
	h.Stop()
	conformance.CleanupFixture(f.RepoDir, &f.Live)
}
