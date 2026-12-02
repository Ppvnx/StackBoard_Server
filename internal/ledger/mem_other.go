//go:build !windows

package ledger

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
)

// totalMem is physical memory in bytes: /proc/meminfo on Linux, sysctl hw.memsize on macOS/BSD.
var totalMem = sync.OnceValue(func() int64 {
	if b, err := os.ReadFile("/proc/meminfo"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if f := strings.Fields(line); len(f) >= 2 && f[0] == "MemTotal:" {
				if kb, err := strconv.ParseInt(f[1], 10, 64); err == nil && kb > 0 {
					return kb * 1024
				}
			}
		}
	}
	if out, err := exec.Command("sysctl", "-n", "hw.memsize").Output(); err == nil {
		if n, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64); err == nil && n > 0 {
			return n
		}
	}
	return 1 // the schema wants a positive number; nothing above can do better
})
