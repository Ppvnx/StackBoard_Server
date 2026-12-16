// Package platform holds the host's platform decisions, one function per concern, each a pure
// function of the platform (GOOS) where it branches, so every branch is testable on macOS — the
// port of lib/platform/binaries.mjs, lib/platform/memory_link.mjs and lib/claude_nesting_env.mjs,
// plus the two ssh helpers every remote spawn shares (lib/ssh.ts shellQuote / controlOpts).
package platform

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/paths"
)

// ── Claude nesting markers (lib/claude_nesting_env.mjs) ─────────────────────

// ClaudeNestingEnvVars are the env vars `claude` sets so a session spawned from inside another
// session knows it is a nested CHILD. A StackBoard session that inherits them never persists its
// transcript (resume silently breaks), so they are stripped from every spawn env and from the host's
// and daemon's own env at boot. ONE list, so the daemon and the boot scrub cannot drift.
var ClaudeNestingEnvVars = []string{
	"CLAUDECODE",
	"CLAUDE_CODE_CHILD_SESSION",
	"CLAUDE_CODE_SESSION_ID",
	"CLAUDE_CODE_ENTRYPOINT",
	"CLAUDE_CODE_SSE_PORT",
	// Groups every inheriting session into ONE Claude job: a /rename in any member renamed them all.
	"CLAUDE_JOB_DIR",
}

// BlankedEnvVars are deleted only when EMPTY: AWS_PROFILE="" is the profile named "", which breaks
// every aws call; a real profile is the user's and is kept.
var BlankedEnvVars = []string{"AWS_PROFILE", "AWS_REGION"}

// StripClaudeNesting deletes the nesting markers (and the blanked vars, when empty) from env in place.
func StripClaudeNesting(env map[string]string) map[string]string {
	if env == nil {
		return env
	}
	for _, k := range ClaudeNestingEnvVars {
		delete(env, k)
	}
	for _, k := range BlankedEnvVars {
		if v, ok := env[k]; ok && v == "" {
			delete(env, k)
		}
	}
	return env
}

// ScrubProcessEnv applies StripClaudeNesting to this process's own environment (the boot scrub).
func ScrubProcessEnv() {
	for _, k := range ClaudeNestingEnvVars {
		os.Unsetenv(k)
	}
	for _, k := range BlankedEnvVars {
		if v, ok := os.LookupEnv(k); ok && v == "" {
			os.Unsetenv(k)
		}
	}
}

// EnvMap is os.Environ as a map.
func EnvMap() map[string]string {
	m := map[string]string{}
	for _, kv := range os.Environ() {
		if i := strings.IndexByte(kv, '='); i > 0 {
			m[kv[:i]] = kv[i+1:]
		}
	}
	return m
}

// EnvList is a map as an exec env list.
func EnvList(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	return out
}

// ── shells ────────────────────────────────────────────────────────────────

// LoginShell is the interactive shell the Terminal tab and a shell pane spawn: $SHELL -l (else
// /bin/zsh -l); PowerShell on Windows, which has no $SHELL and no -l.
func LoginShell(goos string, env map[string]string) (string, []string) {
	if goos == "windows" {
		return "powershell.exe", []string{"-NoLogo"}
	}
	if sh := env["SHELL"]; sh != "" {
		return sh, []string{"-l"}
	}
	return "/bin/zsh", []string{"-l"}
}

// LoginShellRun runs ONE command (built from constants — it is a shell string) through the login shell.
func LoginShellRun(goos, command string, env map[string]string) (string, []string) {
	sh, args := LoginShell(goos, env)
	if goos == "windows" {
		return sh, append(args, "-NonInteractive", "-Command", command)
	}
	return sh, []string{"-lc", command}
}

var (
	loginPathMu    sync.Mutex
	loginPath      string
	loginPathTried time.Time
)

// WithLoginPath is path plus the login shell's PATH entries it lacks (path's own order wins, as the
// app's hostSearchPath does): every session's PATH, so a host launched without the user's nvm/asdf
// directories still hands them to its sessions. The app probes the login shell ONCE, 5s, at launch;
// a cold boot that blew that left the host — which outlives the app — on launchd's PATH for its whole
// life, and every session's `node` hooks exited 127 (2026-12-16). So: probed here, lazily, a success
// cached for the host's life, a failure retried — at most once a minute, so a profile that hangs
// costs one spawn a minute, not every spawn.
func WithLoginPath(goos, path string) string {
	if goos == "windows" {
		return path
	}
	loginPathMu.Lock()
	defer loginPathMu.Unlock()
	if loginPath == "" && time.Since(loginPathTried) >= time.Minute {
		loginPathTried = time.Now()
		loginPath = probeLoginPath(goos)
	}
	if loginPath == "" {
		return path
	}
	seen := map[string]bool{}
	var out []string
	for _, d := range append(filepath.SplitList(path), filepath.SplitList(loginPath)...) {
		if d != "" && !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	return strings.Join(out, string(os.PathListSeparator))
}

// probeLoginPath is `$SHELL -lic 'printf %s "$PATH"'` — -i as well as -l, because nvm & co. write
// to .zshrc, which a login shell alone never reads. Its last line, so an rc's banner is skipped.
func probeLoginPath(goos string) string {
	sh, _ := LoginShell(goos, map[string]string{"SHELL": os.Getenv("SHELL")})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, sh, "-lic", `printf %s "$PATH"`)
	cmd.WaitDelay = time.Second // a background job the rc started must not hold stdout open past the kill
	out, err := cmd.Output()
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if p := lines[len(lines)-1]; err == nil && strings.Contains(p, ":") {
		return p
	}
	return ""
}

var safeArg = regexp.MustCompile(`^[A-Za-z0-9_\-./:=@,+]+$`)

// ShellQuote single-quotes s for a POSIX shell (lib/ssh.ts shellQuote): ” for empty, bare when safe.
func ShellQuote(s string) string {
	if s == "" {
		return "''"
	}
	if safeArg.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// SSHControlOpts are the shared -o flags every ssh/scp to a remote host rides (one multiplexed
// ControlMaster connection per host).
func SSHControlOpts() []string {
	dir := filepath.Join(paths.Dir(), "ssh")
	_ = os.MkdirAll(dir, 0o755)
	return []string{
		"-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "ConnectTimeout=10",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"-o", "ControlMaster=auto",
		"-o", "ControlPath=" + filepath.Join(dir, "cm-%C.sock"),
		"-o", "ControlPersist=300",
	}
}

// ── port listeners ────────────────────────────────────────────────────────

// Probe is a command to run.
type Probe struct {
	Command string
	Args    []string
}

// PortListenerProbe asks who is LISTENING on port (never a client connected to it).
func PortListenerProbe(goos string, port int) Probe { return listenerProbe(goos, &port) }

// AnyListenerProbe asks for every TCP listener on the machine.
func AnyListenerProbe(goos string) Probe { return listenerProbe(goos, nil) }

func listenerProbe(goos string, port *int) Probe {
	if goos == "windows" {
		filter := ""
		if port != nil {
			filter = " -LocalPort " + strconv.Itoa(*port)
		}
		return Probe{"powershell.exe", []string{"-NoProfile", "-NonInteractive", "-Command",
			"(Get-NetTCPConnection" + filter + " -State Listen -ErrorAction SilentlyContinue).OwningProcess"}}
	}
	target := "TCP"
	if port != nil {
		target = ":" + strconv.Itoa(*port)
	}
	return Probe{"lsof", []string{"-ti", target, "-sTCP:LISTEN"}}
}

// ParsePids reads bare pids, one per line (lsof -t, .OwningProcess, ps -o pgid=), deduped in order.
func ParsePids(out string) []int {
	var pids []int
	seen := map[int]bool{}
	for _, f := range strings.Fields(out) {
		n, err := strconv.Atoi(f)
		if err != nil || n <= 0 || seen[n] {
			continue
		}
		seen[n] = true
		pids = append(pids, n)
	}
	return pids
}

func run(p Probe, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, p.Command, p.Args...).Output()
	return string(out), err
}

// ListenerPids are the pids listening on port, or none (a missing probe binary included).
func ListenerPids(goos string, port int) []int {
	out, err := run(PortListenerProbe(goos, port), 10*time.Second)
	if err != nil {
		return nil
	}
	return ParsePids(out)
}

// FreePort SIGKILLs whatever listens on port and returns the pids it signalled.
func FreePort(goos string, port int) []int {
	pids := ListenerPids(goos, port)
	for _, p := range pids {
		_ = KillPid(p)
	}
	return pids
}

// ── worktree sweep ────────────────────────────────────────────────────────

// WorktreeSweepScript is the cwd-rooted TERM-then-KILL sweep as a POSIX script (also what runs on a
// remote host). quotedWorktree must already be shell-quoted.
func WorktreeSweepScript(quotedWorktree string) string {
	return "WT=" + quotedWorktree + "; " +
		`scan(){ if [ -d /proc ]; then for d in /proc/[0-9]*; do ` +
		`c=$(readlink "$d/cwd" 2>/dev/null)||continue; ` +
		`case "$c" in "$WT"|"$WT"/*) echo "${d#/proc/}";; esac; done; ` +
		`else lsof -t -a -d cwd +D "$WT" 2>/dev/null; fi; }; ` +
		`p=$(scan|tr "\n" " "); ` +
		`[ -n "$p" ]&&{ kill -TERM $p 2>/dev/null; sleep 2; kill -KILL $p 2>/dev/null; }; exit 0`
}

// ── background-task process groups ────────────────────────────────────────

// FileHolderProbe asks who holds path open; nil on Windows (no built-in reports a file's holders).
func FileHolderProbe(goos, path string) *Probe {
	if goos == "windows" {
		return nil
	}
	return &Probe{"lsof", []string{"-t", path}}
}

// ProcessGroupProbe asks for the process group of each pid.
func ProcessGroupProbe(goos string, pids []int) *Probe {
	if goos == "windows" || len(pids) == 0 {
		return nil
	}
	s := make([]string, len(pids))
	for i, p := range pids {
		s[i] = strconv.Itoa(p)
	}
	return &Probe{"ps", []string{"-o", "pgid=", "-p", strings.Join(s, ",")}}
}

// BackgroundTaskGroups are the process groups writing to path (none when nothing holds it).
func BackgroundTaskGroups(goos, path string) []int {
	h := FileHolderProbe(goos, path)
	if h == nil {
		return nil
	}
	out, err := run(*h, 10*time.Second)
	if err != nil {
		return nil // lsof exits 1 with no holder: already finished
	}
	g := ProcessGroupProbe(goos, ParsePids(out))
	if g == nil {
		return nil
	}
	out, err = run(*g, 10*time.Second)
	if err != nil {
		return nil
	}
	return ParsePids(out)
}

// TerminateBackgroundTask SIGTERMs every process group writing to path and returns the groups
// signalled. Never group 0/1 or the host's own group.
func TerminateBackgroundTask(goos, path string) []int {
	own := ownPgrp()
	var signalled []int
	for _, pgid := range BackgroundTaskGroups(goos, path) {
		if pgid <= 1 || pgid == own {
			continue
		}
		if termGroup(pgid) == nil {
			signalled = append(signalled, pgid)
		}
	}
	return signalled
}

// ── login-session liveness (the PTY daemon's watchdog) ────────────────────

// LoginSessionProbe is how a detached process learns its macOS login session is gone; nil elsewhere.
func LoginSessionProbe(goos string) *Probe {
	if goos == "darwin" {
		return &Probe{"id", []string{"-un"}}
	}
	return nil
}

var allDigits = regexp.MustCompile(`^\d+$`)

// LoginSessionAnswerOk: the probe named a user (a bare number is the dead-session signature).
func LoginSessionAnswerOk(out string) bool {
	s := strings.TrimSpace(out)
	return s != "" && !allDigits.MatchString(s)
}

// LoginSessionAlive runs the probe once; true where the platform has none.
func LoginSessionAlive(goos string) bool {
	p := LoginSessionProbe(goos)
	if p == nil {
		return true
	}
	out, err := run(*p, 5*time.Second)
	return err == nil && LoginSessionAnswerOk(out)
}

// ── paths (lib/platform/memory_link.mjs) ──────────────────────────────────

// SamePath compares two paths as goos does: byte-exact after resolving on POSIX, case- and
// separator-insensitive on Windows.
func SamePath(goos, a, b string) bool {
	if goos != "windows" {
		return posixResolve(a) == posixResolve(b)
	}
	return winResolve(a) == winResolve(b)
}

func posixResolve(p string) string {
	if !strings.HasPrefix(p, "/") {
		wd, _ := os.Getwd()
		p = wd + "/" + p
	}
	return cleanSlash(p, "/")
}

func winResolve(p string) string {
	p = strings.ToLower(strings.ReplaceAll(p, "/", `\`))
	return strings.TrimRight(cleanSlash(p, `\`), `\`)
}

// cleanSlash resolves . and .. segments with sep, keeping a leading root.
func cleanSlash(p, sep string) string {
	var out []string
	for _, seg := range strings.Split(p, sep) {
		switch seg {
		case "", ".":
		case "..":
			if len(out) > 0 {
				out = out[:len(out)-1]
			}
		default:
			out = append(out, seg)
		}
	}
	lead := ""
	if strings.HasPrefix(p, sep) {
		lead = sep
	}
	return lead + strings.Join(out, sep)
}
