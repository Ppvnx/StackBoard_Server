package ledger

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/paths"
)

// HostProcess is a host row as GET /api/v2/processes ships it.
type HostProcess struct {
	Kind      string `json:"kind"`
	PID       int    `json:"pid"`
	WorkerPID int    `json:"worker_pid"`
	Port      int    `json:"port"`
	Mode      string `json:"mode"`
	Root      string `json:"root"`
	StartedAt int64  `json:"started_at"`
	// Self: the host answering this request. Never stoppable through the API.
	Self bool `json:"self"`
}

// DaemonProcess is a PTY daemon row as GET /api/v2/processes ships it.
type DaemonProcess struct {
	Kind      string `json:"kind"`
	PID       int    `json:"pid"`
	Sock      string `json:"sock"`
	StartedAt int64  `json:"started_at"`
	// Connected: the daemon this host talks to. Never stoppable through the API.
	Connected bool      `json:"connected"`
	Sessions  []Session `json:"sessions"`
}

// Processes is GET /api/v2/processes.
type Processes struct {
	Hosts      []HostProcess   `json:"hosts"`
	PtyDaemons []DaemonProcess `json:"pty_daemons"`
}

// isSelf decides "mine" from the process tree, never an env var: the row's supervisor is this
// process's parent, or its worker is this process or its parent.
func isSelf(r Record) bool {
	pid, ppid := os.Getpid(), os.Getppid()
	return r.PID == ppid || r.WorkerPID == pid || r.WorkerPID == ppid
}

// List reads the ledger in dir (pruning dead rows) and flags this host and the connected daemon.
// daemonPID is the pid answering on the daemon socket, 0 for none. Rows of other kinds are ignored.
func List(dir string, daemonPID int) Processes {
	out := Processes{Hosts: []HostProcess{}, PtyDaemons: []DaemonProcess{}}
	for _, r := range Read(dir) {
		switch r.Kind {
		case "host":
			out.Hosts = append(out.Hosts, HostProcess{"host", r.PID, r.WorkerPID, r.Port, r.Mode, r.Root, r.StartedAt, isSelf(r)})
		case "pty_daemon":
			s := r.Sessions
			if s == nil {
				s = []Session{}
			}
			out.PtyDaemons = append(out.PtyDaemons, DaemonProcess{"pty_daemon", r.PID, r.Sock, r.StartedAt, daemonPID > 0 && r.PID == daemonPID, s})
		}
	}
	return out
}

var (
	ErrNotFound = errors.New("not in the ledger")
	ErrSelf     = errors.New("this host's own")
)

// Stop SIGTERMs one ledger row, by the user's hand. A pid the ledger does not hold is never
// signalled (ErrNotFound); this host and the connected daemon are refused (ErrSelf). A host is
// signalled through its SUPERVISOR alone while that lives — it forwards and escalates itself, and
// signalling the worker too races its quit flag and reads as a crash to respawn. Only an orphaned
// worker is signalled directly. Returns the pids signalled.
func Stop(dir, kind string, pid, daemonPID int) ([]int, error) {
	var rec *Record
	for _, r := range Read(dir) {
		if r.Kind == kind && r.PID == pid {
			rec = &r
			break
		}
	}
	if rec == nil {
		return nil, ErrNotFound
	}
	if (kind == "host" && isSelf(*rec)) || (kind != "host" && rec.PID == daemonPID) {
		return nil, ErrSelf
	}
	pids := rec.Pids()
	targets := []int{}
	if PidAlive(pids[0]) {
		targets = append(targets, pids[0])
	} else {
		for _, p := range pids[1:] {
			if PidAlive(p) {
				targets = append(targets, p)
			}
		}
	}
	for _, p := range targets {
		_ = terminate(p) // exited between read and signal
	}
	return targets, nil
}

// Dial connects to a local IPC address: a unix socket path, or a Windows named pipe (\\.\pipe\…),
// which opens as a file.
func Dial(addr string, timeout time.Duration) (io.ReadWriteCloser, error) {
	if paths.IsFilesystemSocket(addr) {
		return net.DialTimeout("unix", addr, timeout)
	}
	return os.OpenFile(addr, os.O_RDWR, 0)
}

// DaemonPID asks the PTY daemon on paths.PtySock() who it is (its `list` reply carries its pid).
// 0 when nothing answers within 5 s. ponytail: a one-shot connection per call; pty-terminals' own
// daemon client can replace it through Deps.DaemonPID.
func DaemonPID() int {
	type reply struct {
		T     string `json:"t"`
		ReqID *int   `json:"reqId"`
		PID   int    `json:"pid"`
	}
	conn, err := Dial(paths.PtySock(), 2*time.Second)
	if err != nil {
		return 0
	}
	got := make(chan int, 1)
	go func() {
		defer close(got)
		if _, err := io.WriteString(conn, `{"t":"list","reqId":0}`+"\n"); err != nil {
			return
		}
		sc := bufio.NewScanner(conn)
		sc.Buffer(make([]byte, 64<<10), 16<<20)
		for sc.Scan() {
			var m reply
			if json.Unmarshal(sc.Bytes(), &m) == nil && m.T == "sessions" && m.ReqID != nil && *m.ReqID == 0 {
				got <- m.PID
				return
			}
		}
	}()
	defer conn.Close()
	select {
	case pid := <-got:
		return pid
	case <-time.After(5 * time.Second):
		return 0
	}
}
