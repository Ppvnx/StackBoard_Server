// Package ledger is the process ledger: every long-lived process StackBoard starts writes its own
// record at start and removes it at exit, so a host lists what runs beside it with one readdir — no
// ps scan, no sweeper. It mirrors lib/process_ledger.mjs, file for file and byte for byte: the
// desktop client reads bounce-<pid>.json directly, and during the strangler the TypeScript host and
// this one read each other's rows.
//
// One compact-JSON file per process, <kind>-<pid>.json under paths.Processes() (beside the DB),
// written tmp+rename so a reader never sees a torn record. A record whose every pid is dead is
// dropped as it is READ — bookkeeping about a process that already ended, never a kill. Nothing in
// this file signals anything.
package ledger

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/procname"
)

// The record bodies, field order = the TS writers' key order (the files are byte-compatible).

// Host is a supervisor's row: pid is the SUPERVISOR (the host's identity — what `stop` signals),
// WorkerPID follows every respawn.
type Host struct {
	WorkerPID int    `json:"worker_pid"`
	Port      int    `json:"port"`
	Mode      string `json:"mode"` // "prod" | "dev"
	Root      string `json:"root"`
	// LoginSessionEnded: the macOS login this host was started in has ended under it (a log out, or a
	// restart that stopped at one), so nothing it spawns can resolve users, DNS or the keychain. The
	// desktop app replaces a host that says so, from its own — live — session.
	LoginSessionEnded bool `json:"login_session_ended,omitempty"`
}

// PtyDaemon is the PTY daemon's row; Sessions is exactly what stopping it would end.
type PtyDaemon struct {
	Sock     string    `json:"sock"`
	Sessions []Session `json:"sessions"`
}

// Session is one task session a daemon holds.
type Session struct {
	Key       int64   `json:"key"`
	PID       int     `json:"pid"`
	TaskID    *int64  `json:"task_id"`
	Cwd       *string `json:"cwd"`
	StartedAt int64   `json:"started_at"`
}

// Bounce is the CLI's row while `restart|rebuild|update` runs — a contract with the desktop client,
// which reads verb + started_at and ignores a row whose mtime stopped moving (rewrite it every 2 s).
type Bounce struct {
	Verb string `json:"verb"`
}

// Build is the one-`next build`-per-tree lock (legacy child only).
type Build struct {
	Root      string `json:"root"`
	Reason    string `json:"reason"`
	WorkerPID int    `json:"worker_pid,omitempty"` // absent until the build process is attached
}

// Record is a row as read back, any kind.
type Record struct {
	Kind      string    `json:"kind"`
	PID       int       `json:"pid"`
	StartedAt int64     `json:"started_at"`
	WorkerPID int       `json:"worker_pid"`
	Port      int       `json:"port"`
	Mode      string    `json:"mode"`
	Root      string    `json:"root"`
	Sock      string    `json:"sock"`
	Sessions  []Session `json:"sessions"`
	Verb      string    `json:"verb"`
	Reason    string    `json:"reason"`
}

// Pids are the pids a record stands on. A host stands on its supervisor AND its worker: a SIGKILLed
// supervisor orphans a worker that keeps serving.
func (r Record) Pids() []int {
	var out []int
	for _, p := range []int{r.PID, r.WorkerPID} {
		if p > 0 {
			out = append(out, p)
		}
	}
	return out
}

func (r Record) alive() bool {
	for _, p := range r.Pids() {
		if PidAlive(p) {
			return true
		}
	}
	return false
}

// Handle is this process's registered row.
type Handle struct {
	mu      sync.Mutex
	file    string
	head    []byte // {"kind":…,"pid":…,"started_at":…
	current any
}

// RegisterProcess records THIS process as kind under paths.Processes().
func RegisterProcess(kind string, record any) *Handle {
	return RegisterProcessIn(paths.Processes(), kind, record)
}

// RegisterProcessIn records THIS process as kind under dir. record is one of the bodies above (any struct
// marshalling to a JSON object). A ledger that cannot be written must never take the process down,
// so every write swallows its error — the cost is one untracked process.
func RegisterProcessIn(dir, kind string, record any) *Handle {
	pid := os.Getpid()
	k, _ := marshal(kind)
	h := &Handle{
		file:    filepath.Join(dir, fmt.Sprintf("%s-%d.json", kind, pid)),
		head:    fmt.Appendf(nil, `{"kind":%s,"pid":%d,"started_at":%d`, k, pid, time.Now().UnixMilli()),
		current: record,
	}
	h.write()
	return h
}

// Update replaces the record body and rewrites the file (also the heartbeat: Update with the same body).
func (h *Handle) Update(record any) {
	h.mu.Lock()
	h.current = record
	h.mu.Unlock()
	h.write()
}

// Unregister removes the row.
func (h *Handle) Unregister() { _ = os.Remove(h.file) }

func (h *Handle) write() {
	h.mu.Lock()
	defer h.mu.Unlock()
	body, err := marshal(h.current)
	if err != nil || len(body) < 2 || body[0] != '{' {
		return
	}
	out := append([]byte{}, h.head...)
	if inner := body[1 : len(body)-1]; len(inner) > 0 {
		out = append(append(out, ','), inner...)
	}
	out = append(out, '}')
	dir := filepath.Dir(h.file)
	_ = os.MkdirAll(dir, 0o755)
	tmp := fmt.Sprintf("%s.%d.tmp", h.file, os.Getpid())
	if os.WriteFile(tmp, out, 0o644) == nil {
		_ = os.Rename(tmp, h.file)
	}
}

// marshal is JSON.stringify: no HTML escaping, no trailing newline.
func marshal(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

// Read returns every registered process under dir that is still alive. A record none of whose pids
// is alive is deleted as it is read. An unparseable file is left alone — it is mid-rename or someone
// else's, and the next read will know which.
func Read(dir string) []Record {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []Record
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		file := filepath.Join(dir, e.Name())
		b, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		var probe struct {
			Kind *string `json:"kind"`
			PID  *int    `json:"pid"`
		}
		var rec Record
		if json.Unmarshal(b, &probe) != nil || probe.Kind == nil || probe.PID == nil || json.Unmarshal(b, &rec) != nil {
			continue
		}
		if !rec.alive() {
			_ = os.Remove(file)
			continue
		}
		out = append(out, rec)
	}
	return out
}

// BounceHeartbeat is how often a bounce row is rewritten; the client ignores one that went stale.
const BounceHeartbeat = 2 * time.Second

// AnnounceBounce registers a bounce row for `stackboard restart|rebuild|update` and heartbeats it
// until done is called. Half of a bounce is a host that is DOWN, with no API to report it over, so
// this is how a client that did not start it knows one is in flight; a CLI killed mid-bounce stops
// heartbeating and its row goes stale in seconds instead of pinning the client's progress strip up.
func AnnounceBounce(verb string) (done func()) {
	h := RegisterProcess("bounce", Bounce{Verb: verb})
	stop := make(chan struct{})
	go func() {
		t := time.NewTicker(BounceHeartbeat)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				h.Update(Bounce{Verb: verb})
			case <-stop:
				return
			}
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(stop); h.Unregister() }) }
}

// Ours: pid is StackBoard's — a live row stands on it, or it runs a StackBoard binary (a dying worker
// whose row is already gone). Whatever else listens on our port is the user's program: StackBoard says
// so and never signals it.
func Ours(pid int) bool {
	for _, r := range Read(paths.Processes()) {
		if slices.Contains(r.Pids(), pid) {
			return true
		}
	}
	if runtime.GOOS == "windows" {
		return false // ponytail: no ps there — a row is the only proof
	}
	out, _ := exec.Command("ps", "-o", "args=", "-p", strconv.Itoa(pid)).Output()
	args := strings.TrimSpace(string(out))
	return strings.Contains(args, procname.HostProcessName) || filepath.Base(strings.SplitN(args, " ", 2)[0]) == "stackboard"
}
