package remote

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/git"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
)

// BinFile is where the stackboard binary lands under the runtime dir: what a remote session's hooks,
// statusline and MCP server run.
const BinFile = "bin/stackboard"

var (
	platMu     sync.Mutex
	platformOf = map[string][2]string{} // host → {goos, goarch}; the answer is stable
	unameLine  = regexp.MustCompile(`SBUNAME:(\S+) (\S+)`)
)

// Platform is host's GOOS/GOARCH, from `uname -sm`.
func Platform(host string) (goos, goarch string, err error) {
	platMu.Lock()
	p, ok := platformOf[host]
	platMu.Unlock()
	if ok {
		return p[0], p[1], nil
	}
	out, err := git.RunRemote(host, `printf "SBUNAME:%s %s\n" "$(uname -s)" "$(uname -m)"`, 20*time.Second)
	if err != nil {
		return "", "", err
	}
	m := unameLine.FindStringSubmatch(out)
	if m == nil {
		return "", "", fmt.Errorf("remote host %s: no `uname -sm` answer", host)
	}
	goos, goarch = GoPlatform(m[1], m[2])
	platMu.Lock()
	platformOf[host] = [2]string{goos, goarch}
	platMu.Unlock()
	return goos, goarch, nil
}

// GoPlatform names `uname -s` / `uname -m` the way Go does.
func GoPlatform(sysname, machine string) (goos, goarch string) {
	goos = strings.ToLower(sysname)
	switch strings.ToLower(machine) {
	case "x86_64", "amd64":
		goarch = "amd64"
	case "aarch64", "arm64":
		goarch = "arm64"
	case "i386", "i686":
		goarch = "386"
	default:
		goarch = strings.ToLower(machine)
		if strings.HasPrefix(goarch, "armv") {
			goarch = "arm"
		}
	}
	return goos, goarch
}

var (
	buildMu sync.Mutex
	built   = map[string]string{} // goos-goarch → the binary this process cross-built
)

// BinaryFor is a stackboard binary that runs on goos/goarch: this one when the platforms match; in a
// checkout, one cross-built from it (once per process — a bounce rebuilds); else the
// remote/stackboard-<goos>-<goarch> `stackboard bundle` stages beside a bundle's binary.
func BinaryFor(goos, goarch string) (string, error) {
	if goos == runtime.GOOS && goarch == runtime.GOARCH {
		return os.Executable()
	}
	name := "stackboard-" + goos + "-" + goarch
	root := paths.Root()
	if _, err := os.Stat(filepath.Join(root, "cmd", "stackboard", "main.go")); err == nil {
		return crossBuild(root, goos, goarch, name)
	}
	if p := filepath.Join(root, "remote", name); fileExists(p) {
		return p, nil
	}
	return "", fmt.Errorf("this host has no stackboard binary for %s/%s, which a session there runs (its hooks and MCP server) — a bundle stages linux/amd64 and linux/arm64; run the host from a checkout to cross-build any other", goos, goarch)
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

func crossBuild(root, goos, goarch, name string) (string, error) {
	buildMu.Lock()
	defer buildMu.Unlock()
	if p, ok := built[name]; ok {
		return p, nil
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		cache = os.TempDir()
	}
	out := filepath.Join(cache, "stackboard", "remote", name)
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return "", err
	}
	log.Printf("[remote-runtime] go build ./cmd/stackboard for %s/%s (a remote session runs it there)", goos, goarch)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	tmp := fmt.Sprintf("%s.build-%d", out, os.Getpid())
	cmd := exec.CommandContext(ctx, "go", "build", "-trimpath", "-ldflags=-s -w", "-o", tmp, "./cmd/stackboard")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GOOS="+goos, "GOARCH="+goarch, "CGO_ENABLED=0")
	if b, err := cmd.CombinedOutput(); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("go build for %s/%s: %v: %s", goos, goarch, err, strings.TrimSpace(string(b)))
	}
	if err := os.Rename(tmp, out); err != nil {
		return "", err
	}
	built[name] = out
	return out, nil
}
