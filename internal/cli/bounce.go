package cli

import (
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/ledger"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
)

// bouncing announces a bounce ON DISK for the length of run, so a client that did not start it knows
// one is in flight: half of a rebuild is a host that is DOWN, with no HTTP to report it over, so this
// goes where StackBoard processes already say "I am here" — a heartbeaten `bounce` row in the process
// ledger (bounce-<pid>.json, {kind, pid, started_at, verb}), which a killed CLI lets go stale in
// seconds instead of pinning the client's progress strip up forever. The three verbs that STOP the
// host — restart, rebuild, update — and nothing else run through here.
func (c *cli) bouncing(verb string, run func()) {
	done := ledger.AnnounceBounce(verb)
	closeLog := c.teeBounceLog(verb)
	c.exitHooks = append(c.exitHooks, func(code int) {
		done()
		closeLog(code)
	})
	defer done()
	run()
}

// teeBounceLog records the bounce in logs/bounce-<stamp>.log as well as on the terminal, and stops a
// dead terminal from killing it. Until it existed, the step that brings a host back reported only to
// whoever typed the command: a rebuild whose final start never completed left a machine with no
// server and not one line anywhere saying why.
//
//   - Plain synchronous writes to a raw fd: the trailer is written on the way out (Run's exit hooks,
//     a fail() included), and nothing queued may be dropped there.
//   - stdout/stderr lose their power to end the process: a write to a closed pipe — the parent that
//     spawned this CLI went away, a menu-bar Rebuild whose client quit — fails with EPIPE, is dropped,
//     and the bounce runs to the end. The log still records it, because the fd is not the pipe.
//
// Returns the closer, which writes the trailer.
func (c *cli) teeBounceLog(verb string) func(code int) {
	ignoreSigpipe()
	dir := paths.Logs(c.root())
	if os.MkdirAll(dir, 0o755) != nil {
		return func(int) {} // logs dir unwritable — the bounce still runs
	}
	rotateLogs(dir, "bounce", 4)
	f, err := os.OpenFile(filepath.Join(dir, "bounce-"+logStamp(time.Now())+".log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return func(int) {}
	}
	var mu sync.Mutex
	write := func(s []byte) {
		mu.Lock()
		defer mu.Unlock()
		_, _ = f.Write(s) // disk full / fd gone: never take the bounce down with it
	}
	write([]byte("\n=== stackboard " + verb + " " + isoString(time.Now()) + " (pid " + strconv.Itoa(os.Getpid()) + ") ===\n"))
	c.out = teeWriter{c.out, write}
	c.errw = teeWriter{c.errw, write}
	return func(code int) {
		write([]byte("\n=== stackboard " + verb + " exited code=" + strconv.Itoa(code) + " at " + isoString(time.Now()) + " ===\n"))
		_ = f.Close()
	}
}

// teeWriter copies everything to the bounce log, then to the terminal — whose errors (EPIPE) are
// swallowed, so a lost terminal never fails a write.
type teeWriter struct {
	term io.Writer
	log  func([]byte)
}

func (t teeWriter) Write(p []byte) (int, error) {
	t.log(p)
	_, _ = t.term.Write(p)
	return len(p), nil
}
