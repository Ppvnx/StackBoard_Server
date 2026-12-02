package ssh

import (
	"log"
	"os/exec"
	"strconv"
	"sync"
	"time"
)

// The persistent reverse tunnel: an agent on the remote reaches this host's localhost:<port> (hooks,
// the stackboard MCP server) through `ssh -NR`. It is owned by the HOST, not by any session — one per
// host::port, supervised with backoff — so it survives sessions starting and ending, which is what
// keeps N parallel remote agents on one host working.

type tunnel struct {
	host     string
	port     int
	proc     *exec.Cmd
	retry    *time.Timer
	backoff  time.Duration
	failures int // consecutive 255 exits since the last tunnel that stuck
}

// Tuned in tests.
var (
	tunnelBackoff    = 500 * time.Millisecond
	tunnelMaxBackoff = 30 * time.Second
	tunnelSettle     = 5 * time.Second // a connection that lasts this long resets the backoff
)

var (
	tunnelMu sync.Mutex
	tunnels  = map[string]*tunnel{}
)

// EnsureReverseTunnel brings up host's reverse tunnel for port (0 = LocalPort) if it is not already
// up or waiting to respawn. Returns at once; the supervisor keeps it alive.
func EnsureReverseTunnel(host string, port int) {
	if port == 0 {
		port = LocalPort()
	}
	key := host + "::" + strconv.Itoa(port)
	tunnelMu.Lock()
	defer tunnelMu.Unlock()
	if t := tunnels[key]; t != nil && (t.proc != nil || t.retry != nil) {
		return
	}
	t := &tunnel{host: host, port: port, backoff: tunnelBackoff}
	tunnels[key] = t
	t.spawnLocked()
}

// spawnLocked starts one ssh -NR. tunnelMu held.
func (t *tunnel) spawnLocked() {
	t.retry = nil
	fwd := strconv.Itoa(t.port) + ":localhost:" + strconv.Itoa(t.port)
	// Reap orphans first: a previous host process's ssh children survive it and keep the remote port
	// bound, so every respawn would exit 255 forever. Matches only this exact -R signature; session
	// ssh's use -tt, and our own live proc is nil here.
	_ = exec.Command("pkill", "-f", "ssh.*-R "+fwd+" "+t.host).Run()
	// ExitOnForwardFailure turns a port clash on the remote into an exit to back off and retry.
	cmd := exec.Command("ssh", "-N", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=accept-new",
		"-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=3", "-o", "ExitOnForwardFailure=yes",
		"-R", fwd, t.host)
	if err := cmd.Start(); err != nil {
		log.Printf("[ssh-tunnel] %s reverse tunnel did not start: %v", t.host, err)
		t.scheduleLocked(-1)
		return
	}
	t.proc = cmd
	time.AfterFunc(tunnelSettle, func() {
		tunnelMu.Lock()
		defer tunnelMu.Unlock()
		if t.proc == cmd {
			t.backoff, t.failures = tunnelBackoff, 0
		}
	})
	go func() {
		code := exitCode(cmd.Wait())
		tunnelMu.Lock()
		defer tunnelMu.Unlock()
		t.proc = nil
		t.scheduleLocked(code)
	}()
}

// scheduleLocked backs off and respawns after an exit. 255 with ExitOnForwardFailure is almost always
// the remote port held: after a couple of retries (our own just-killed client can hold it a beat),
// every third one reaps the remote side, where a stale bind never clears on its own.
func (t *tunnel) scheduleLocked(code int) {
	if code == 255 {
		t.failures++
		if t.failures%3 == 0 {
			go reapRemoteForwards(t.host)
		}
	}
	delay := t.backoff
	t.backoff = min(t.backoff*2, tunnelMaxBackoff)
	log.Printf("[ssh-tunnel] %s reverse tunnel exited (code=%d); respawning in %s", t.host, code, delay)
	t.retry = time.AfterFunc(delay, func() {
		tunnelMu.Lock()
		defer tunnelMu.Unlock()
		t.spawnLocked()
	})
}

// reapRemoteForwards clears a STALE remote bind. When a client dies without the remote noticing (a
// restart SIGKILLs it, then the laptop sleeps and the FIN never lands) sshd keeps localhost:<port>
// forever — and agent hooks CONNECT to that zombie listener and hang, wedging every remote session at
// SessionStart. The holder cannot be identified (sshd's /proc is root-owned), so kill its class:
// forward-only sessions, titled exactly "sshd: <user>" (sshd-session on 9.8+, space-padded). Task
// PTYs ("…@pts/N") and command runs ("…@notty") never match; a live tunnel of ours respawns.
func reapRemoteForwards(host string) {
	log.Printf("[ssh-tunnel] %s: reaping stale forward-only sshd sessions on the remote", host)
	_ = exec.Command("ssh", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=accept-new", "-o", "ConnectTimeout=10",
		host, `pkill -f "^sshd(-session)?: $(id -un) *\$"`).Run()
}

// KilledByStop classifies a remote session's exit: a deliberate Stop SIGTERMs the local `ssh -tt`,
// which exits 255 ("Killed by signal 15") rather than 128+15 — so without this the run records
// failed/exit:255 and reads as a crash. 255 is also ssh's generic connection failure, so it means
// "killed" only when a Stop was asked for.
func KilledByStop(remote, stopping bool, exitCode int) bool {
	return remote && stopping && exitCode == 255
}
