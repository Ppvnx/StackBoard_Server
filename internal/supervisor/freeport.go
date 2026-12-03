package supervisor

import (
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/ledger"
)

// listenerProbe is the command listing the pids LISTENING on port — LISTEN only: a bare
// `lsof -ti :PORT` also matches browser tabs connected to it, and SIGKILLed them.
func listenerProbe(goos, port string) []string {
	if goos == "windows" {
		return []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
			"(Get-NetTCPConnection -LocalPort " + port + " -State Listen -ErrorAction SilentlyContinue).OwningProcess"}
	}
	return []string{"lsof", "-ti", ":" + port, "-sTCP:LISTEN"}
}

// parsePids reads bare pids, one per line (both probes print that), deduplicated.
func parsePids(out string) []int {
	var pids []int
	seen := map[int]bool{}
	for _, f := range strings.Fields(out) {
		if n, err := strconv.Atoi(f); err == nil && n > 0 && !seen[n] {
			seen[n] = true
			pids = append(pids, n)
		}
	}
	return pids
}

// freePort SIGKILLs a process of ours still listening on port (a dying worker), right before a respawn
// binds it — never the user's program (ledger.Ours). A missing probe
// or no match frees nothing; a sweep is never fatal. ponytail: lib/platform/binaries.mjs's freePort,
// local to the supervisor until internal/platform exists to own it.
func freePort(goos, port string) []int {
	argv := listenerProbe(goos, port)
	out, _ := exec.Command(argv[0], argv[1:]...).Output()
	pids := parsePids(string(out))
	for _, pid := range pids {
		if pid == os.Getpid() || !ledger.Ours(pid) {
			continue
		}
		if p, err := os.FindProcess(pid); err == nil {
			_ = p.Kill()
		}
	}
	return pids
}
