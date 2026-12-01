// Package supervisor is `stackboard serve`: a supervisor process that owns the host's identity (its
// ledger row) and a worker it spawns, kills and respawns — plus the restart trigger between them and
// the two restart routes. It mirrors scripts/{serve,dev}-with-log.mjs, lib/platform/restart.mjs,
// app/api/restart and app/api/v2/host/restart.
package supervisor

import (
	"io"
	"net"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/ledger"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
)

// Trigger is how a restart is asked for on a platform: SIGUSR2 to the supervisor on POSIX — NOT
// SIGHUP, which fires on terminal hangup and must still exit — or, on Windows, which has no signals,
// the message "restart" on a named pipe namespaced by port so two hosts never collide.
type Trigger struct {
	Kind    string `json:"kind"`              // "signal" | "channel"
	Signal  string `json:"signal,omitempty"`  // "SIGUSR2"
	Channel string `json:"channel,omitempty"` // \\.\pipe\stackboard-restart-<port>
}

// ResolveTrigger is the trigger on goos for a host on port. Pure: the platform is an argument, so
// both branches are testable anywhere.
func ResolveTrigger(goos, port string) Trigger {
	if goos == "windows" {
		return Trigger{Kind: "channel", Channel: paths.PipePrefix + "stackboard-restart-" + port}
	}
	return Trigger{Kind: "signal", Signal: "SIGUSR2"}
}

// restartMessage is what a channel connection must say. A connection alone is not a restart, so a
// stray probe of the pipe can never bounce the host.
const restartMessage = "restart"

// installTrigger installs t in the supervisor; onRestart(reason) is the kill-and-respawn. A
// supervisor that cannot listen must still supervise, so a failed listen is not an error — the route
// just fails to connect, as it fails to find a supervisor pid on POSIX. Takes the resolved trigger
// (not the platform) so the channel branch runs on any OS over a unix socket path.
func installTrigger(t Trigger, onRestart func(reason string)) (uninstall func()) {
	if t.Kind == "channel" {
		return listenChannel(t.Channel, func() { onRestart("control message (/api/restart)") })
	}
	return installSignal(func() { onRestart(t.Signal + " (/api/restart)") })
}

// listenChannel serves the channel: a unix socket path, or a Windows named pipe.
func listenChannel(channel string, fire func()) (close func()) {
	var accept func() (io.ReadWriteCloser, error)
	var stop func()
	if paths.IsFilesystemSocket(channel) {
		l, err := net.Listen("unix", channel)
		if err != nil {
			return func() {}
		}
		accept, stop = func() (io.ReadWriteCloser, error) { return l.Accept() }, func() { l.Close() }
	} else {
		var err error
		if accept, stop, err = listenPipe(channel); err != nil {
			return func() {}
		}
	}
	var closed atomic.Bool
	go func() {
		for !closed.Load() {
			c, err := accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				var buf []byte
				chunk := make([]byte, 64)
				for len(buf) <= 256 {
					n, err := c.Read(chunk)
					buf = append(buf, chunk[:n]...)
					if strings.TrimSpace(string(buf)) == restartMessage {
						fire()
						return
					}
					if err != nil {
						return
					}
				}
			}()
		}
	}()
	return func() { closed.Store(true); stop() }
}

// RequestRestart is the asking side of the channel branch: it returns once the supervisor has the
// message (it closes the connection), or the error when nobody is listening.
func RequestRestart(channel string) error {
	c, err := ledger.Dial(channel, 2*time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	if _, err := io.WriteString(c, restartMessage); err != nil {
		return err
	}
	done := make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, c); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
	}
	return nil
}
