// Package git is the host's git and ssh layer (lib/git.ts, the exec half of lib/ssh.ts, lib/memory.ts):
// every git subprocess StackBoard runs — locally, or over ssh for a repo on another machine — the
// worktree layout, and the Claude project-dir links that share a repo's memory across its worktrees.
//
// Everything is an argv exec (never a shell) locally, or ONE shell-quoted command line over ssh. A
// repo's location is a (path, host) pair: host "" is this machine.
package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/paths"
)

// CmdError is a failed subprocess, worded as Node's execFileSync error ("Command failed: <argv>\n
// <stderr>") because that message is what the routes surface — the workspaces route turns a failed
// provision into a 400 carrying it.
type CmdError struct {
	Argv   []string
	Stderr string
	Err    error
}

func (e *CmdError) Error() string {
	msg := "Command failed: " + strings.Join(e.Argv, " ")
	if s := strings.TrimRight(e.Stderr, "\n"); s != "" {
		msg += "\n" + s
	}
	return msg
}

func (e *CmdError) Unwrap() error { return e.Err }

// runLocal runs argv with no shell. timeout 0 = none (Node's execFileSync default). It returns stdout
// even on failure: `git diff --no-index` exits 1 when the files differ and its answer is on stdout.
func runLocal(timeout time.Duration, env []string, name string, args ...string) (string, error) {
	ctx := context.Background()
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, name, args...)
	if env != nil {
		cmd.Env = env
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), &CmdError{Argv: append([]string{name}, args...), Stderr: stderr.String(), Err: err}
	}
	return stdout.String(), nil
}

// Run runs `git -C dir args…` locally, or over ssh when host is set (args shell-quoted into one
// command line). timeout 0: none locally, ssh's 30 s default remotely.
func Run(dir, host string, timeout time.Duration, args ...string) (string, error) {
	if host != "" {
		q := make([]string, len(args))
		for i, a := range args {
			q[i] = ShellQuote(a)
		}
		return RunRemote(host, "git -C "+ShellQuote(dir)+" "+strings.Join(q, " "), timeout)
	}
	return runLocal(timeout, nil, "git", append([]string{"-C", dir}, args...)...)
}

// ── ssh ──────────────────────────────────────────────────────────────────────

const (
	remoteDefaultTimeout = 30 * time.Second
	remoteMaxStdout      = 16 << 20
)

var safeShellWord = regexp.MustCompile(`^[A-Za-z0-9_\-./:=@,+]+$`)

// ShellQuote single-quotes s for a remote shell: ” for empty, bare when it is one safe word.
func ShellQuote(s string) string {
	if s == "" {
		return "''"
	}
	if safeShellWord.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// SSHOpts are the shared -o flags: non-interactive, multiplexed over one ControlMaster per host
// (keyed by %C), kept alive. Reused by scp/rsync so file transfer rides the same connection.
func SSHOpts() []string {
	dir := filepath.Join(paths.Dir(), "ssh")
	_ = os.MkdirAll(dir, 0o777)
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

var needsKey = regexp.MustCompile(`(?i)permission denied|publickey|password|authentication failed`)

// RunRemote runs command on host over the multiplexed connection and returns stdout. A non-zero exit
// or a timeout is an error with stderr folded in (and a key-setup hint when ssh wanted a password).
// timeout 0 = 30 s.
func RunRemote(host, command string, timeout time.Duration) (string, error) {
	if timeout <= 0 {
		timeout = remoteDefaultTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ssh", append(SSHOpts(), host, command)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &capped{buf: &stdout, max: remoteMaxStdout}, &stderr
	err := cmd.Run()
	if err == nil && stdout.Len() > remoteMaxStdout {
		err = errors.New("stdout maxBuffer length exceeded")
	}
	if err != nil {
		base := strings.TrimSpace(stderr.String())
		if base == "" {
			base = err.Error()
		}
		hint := ""
		if needsKey.MatchString(base) {
			hint = " — key not installed on this host. Run once: ssh-copy-id " + host
		}
		return "", fmt.Errorf("ssh %s failed: %s%s", host, base, hint)
	}
	return stdout.String(), nil
}

// capped stops buffering past max (+1 byte, so the overflow is detectable) without stalling the child.
type capped struct {
	buf *bytes.Buffer
	max int
}

func (c *capped) Write(p []byte) (int, error) {
	if room := c.max + 1 - c.buf.Len(); room > 0 {
		if len(p) > room {
			c.buf.Write(p[:room])
		} else {
			c.buf.Write(p)
		}
	}
	return len(p), nil
}

// RemoteExists reports whether path exists on host (15 s).
func RemoteExists(host, path string) bool {
	_, err := RunRemote(host, "test -e "+ShellQuote(path), 15*time.Second)
	return err == nil
}

var homeCache sync.Map // host → $HOME

// RemoteHome is the remote login user's $HOME, cached for the life of the process.
func RemoteHome(host string) (string, error) {
	if v, ok := homeCache.Load(host); ok {
		return v.(string), nil
	}
	out, err := RunRemote(host, `printf %s "$HOME"`, 0)
	if err != nil {
		return "", err
	}
	home := strings.TrimSpace(out)
	if home == "" {
		return "", fmt.Errorf("could not resolve $HOME on %s", host)
	}
	homeCache.Store(host, home)
	return home, nil
}

// RemoteWorktreesRoot is host's worktrees root, mirroring the local layout under its $HOME.
func RemoteWorktreesRoot(host string) (string, error) {
	home, err := RemoteHome(host)
	if err != nil {
		return "", err
	}
	return home + "/.stackboard/worktrees", nil
}

// ── fire-and-forget teardown ─────────────────────────────────────────────────

// disposable guards every destructive helper: only a path inside the per-task worktrees layout. A
// use_worktree=0 task's cwd is a real checkout (possibly StackBoard's own), and a blind sweep there
// would take out its siblings and the host itself.
func disposable(p string) bool {
	return strings.Contains(filepath.ToSlash(p), "/.stackboard/worktrees/")
}

// sweepScript kills every process whose cwd is inside $WT: TERM, then KILL the SAME set after a grace
// (never a re-scan — that reaps the successor session spawned into the worktree meanwhile).
func sweepScript(quotedWorktree string) string {
	return `WT=` + quotedWorktree + `; ` +
		`scan(){ if [ -d /proc ]; then for d in /proc/[0-9]*; do ` +
		`c=$(readlink "$d/cwd" 2>/dev/null)||continue; ` +
		`case "$c" in "$WT"|"$WT"/*) echo "${d#/proc/}";; esac; done; ` +
		`else lsof -t -a -d cwd +D "$WT" 2>/dev/null; fi; }; ` +
		`p=$(scan|tr "\n" " "); ` +
		`[ -n "$p" ]&&{ kill -TERM $p 2>/dev/null; sleep 2; kill -KILL $p 2>/dev/null; }; exit 0`
}

// KillWorktreeProcesses reaps whatever still runs inside a worktree (the dev-server chain a session
// left behind), detached and best-effort. Locally a no-op on Windows, which exposes no process cwd.
func KillWorktreeProcesses(cwd, host string) {
	if cwd == "" || !disposable(cwd) {
		return
	}
	script := sweepScript(ShellQuote(cwd))
	if host != "" {
		spawnDetached("ssh", append(SSHOpts(), host, script)...)
		return
	}
	if localSweepSupported {
		spawnDetached("sh", "-c", script)
	}
}

// RemoveWorktreeDirs rm -rf's orphaned worktree dirs, detached, at idle IO priority where ionice
// exists. Safe to detach: the orphan GC re-lists the root next pass, so a failure is simply retried.
func RemoveWorktreeDirs(host string, dirs []string) {
	var q []string
	for _, d := range dirs {
		if disposable(d) {
			q = append(q, ShellQuote(d))
		}
	}
	if len(q) == 0 {
		return
	}
	rm := "rm -rf " + strings.Join(q, " ")
	script := "command -v ionice >/dev/null 2>&1 && exec ionice -c3 " + rm + "; " + rm
	if host != "" {
		spawnDetached("ssh", append(SSHOpts(), host, script)...)
		return
	}
	spawnDetached("sh", "-c", script)
}

// spawnDetached starts a child in its own session and reaps it in the background; failures are
// swallowed (teardown never fails because a cleanup did not launch).
func spawnDetached(name string, args ...string) {
	cmd := exec.Command(name, args...)
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return
	}
	go func() { _ = cmd.Wait() }()
}
