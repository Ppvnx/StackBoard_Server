//go:build unix

package supervisor

import (
	"errors"
	"io"
	"os"
	"os/signal"
	"syscall"
)

// installSignal routes SIGUSR2 to onRestart until uninstalled.
func installSignal(onRestart func()) (uninstall func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGUSR2)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-ch:
				onRestart()
			case <-done:
				return
			}
		}
	}()
	return func() { signal.Stop(ch); close(done) }
}

// signalRestart sends the POSIX trigger to the supervisor.
func signalRestart(pid int) error { return syscall.Kill(pid, syscall.SIGUSR2) }

func listenPipe(string) (func() (io.ReadWriteCloser, error), func(), error) {
	return nil, nil, errors.New("named pipes exist only on Windows")
}

// quitSignals are what stop a supervisor or a worker: Ctrl-C and `stackboard stop`'s SIGTERM.
var quitSignals = []os.Signal{os.Interrupt, syscall.SIGTERM}

// forward passes a quit signal on to a child (SIGINT stays SIGINT, SIGTERM stays SIGTERM).
func forward(p *os.Process, sig os.Signal) { _ = p.Signal(sig) }

// ignoreSigpipe: a supervisor whose terminal went away must keep supervising — a write to a closed
// stdout must fail, not kill the process (Go's default for fds 1 and 2). HANDLED, never
// signal.Ignore: an ignored SIGPIPE survives exec into every child, and a shell started with it
// ignored can never restore it (`yes | head` would spin forever in a session).
func ignoreSigpipe() { signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE) }

// termSignal is what a recycle sends the worker.
var termSignal os.Signal = syscall.SIGTERM
