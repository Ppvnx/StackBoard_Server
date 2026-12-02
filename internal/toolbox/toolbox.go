// Package toolbox is the host's utilities that drive an outside CLI: the two destructive Toolbox
// kills (GET /api/v2/toolbox, POST /api/v2/toolbox/{kill-playwright,kill-simulators};
// app/api/v2/toolbox) and the launcher OAuth-token capture out of `claude setup-token`
// (POST /api/v2/launchers/setup-token; lib/setup_token.ts).
package toolbox

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
)

// Action is one utility and how much it would act on right now. Supported false means this host
// cannot run it at all (no xcrun), a different fact from "nothing matched".
type Action struct {
	ID        string `json:"id"`
	Matched   int    `json:"matched"`
	Supported bool   `json:"supported"`
}

// Register mounts the three Toolbox routes and the setup-token route.
func Register(mux *http.ServeMux, tokens *SetupTokens) {
	mux.HandleFunc("GET /api/v2/toolbox", api.Handle(func(r *http.Request) (any, error) {
		pids, err := playwrightPids(r.Context())
		if err != nil {
			return nil, err
		}
		sims, ok := bootedSimulators(r.Context())
		return api.Items([]Action{{"kill-playwright", len(pids), true}, {"kill-simulators", sims, ok}}), nil
	}))
	mux.HandleFunc("POST /api/v2/toolbox/kill-playwright", api.Handle(func(r *http.Request) (any, error) {
		dry, err := dryRun(r)
		if err != nil {
			return nil, err
		}
		pids, err := playwrightPids(r.Context())
		if err != nil {
			return nil, err
		}
		if dry {
			return killed{len(pids), 0}, nil
		}
		for _, pid := range pids {
			if p, err := os.FindProcess(pid); err == nil {
				_ = p.Kill() // SIGKILL; an already-dead pid is a race, not an error
			}
		}
		return killed{len(pids), len(pids)}, nil
	}))
	mux.HandleFunc("POST /api/v2/toolbox/kill-simulators", api.Handle(func(r *http.Request) (any, error) {
		dry, err := dryRun(r)
		if err != nil {
			return nil, err
		}
		n, _ := bootedSimulators(r.Context())
		if dry {
			return killed{n, 0}, nil
		}
		if _, err := run(r.Context(), 60*time.Second, "xcrun", "simctl", "shutdown", "all"); err != nil {
			return nil, err
		}
		_, _ = run(r.Context(), 0, "killall", "Simulator") // exits 1 when Simulator.app is not running
		return killed{n, n}, nil
	}))
	mux.HandleFunc("POST /api/v2/launchers/setup-token", api.Handle(tokens.handle))
}

type killed struct {
	Matched int `json:"matched"`
	Killed  int `json:"killed"`
}

// dryRun reads killBody: `{"dry_run": true}` counts what WOULD be killed and kills nothing — which is
// what lets a test exercise the detection without killing the developer's browsers.
func dryRun(r *http.Request) (bool, error) {
	var b struct {
		DryRun bool `json:"dry_run"`
	}
	err := api.ReadJSON(r, &b)
	return b.DryRun, err
}

var psLine = regexp.MustCompile(`^\s*(\d+)\s+(.*)$`)
var playwright = regexp.MustCompile(`(?i)playwright`)

// playwrightPids are the Playwright-launched browsers: a command carrying BOTH --user-data-dir and
// "playwright", which spares the @playwright/mcp node servers (they relaunch a fresh browser on the
// next tool call). A failing ps is the 500 it is in TS.
func playwrightPids(ctx context.Context) ([]int, error) {
	out, err := run(ctx, 10*time.Second, "ps", "-eo", "pid=,command=")
	if err != nil {
		return nil, err
	}
	var pids []int
	for _, line := range strings.Split(out, "\n") {
		m := psLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		if strings.Contains(m[2], "--user-data-dir") && playwright.MatchString(m[2]) {
			pid, _ := strconv.Atoi(m[1])
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

// bootedSimulators counts the "(Booted)" lines simctl lists; ok is false when xcrun cannot run here.
func bootedSimulators(ctx context.Context) (n int, ok bool) {
	out, err := run(ctx, 15*time.Second, "xcrun", "simctl", "list", "devices", "booted")
	if err != nil {
		return 0, false
	}
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "(Booted)") {
			n++
		}
	}
	return n, true
}

func run(ctx context.Context, timeout time.Duration, name string, args ...string) (string, error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	out, err := exec.CommandContext(ctx, name, args...).Output()
	return string(out), err
}
