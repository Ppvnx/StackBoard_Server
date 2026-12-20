package daemon

import (
	"bytes"
	"encoding/json"
	"io"
	"sync"
	"time"
)

// The wire protocol is newline-delimited JSON, one frame per line, written whole — byte-compatible
// with scripts/pty-daemon.mjs and lib/pty_daemon.ts:
//
//	client → daemon: {t:"spawn",key,file,args,cwd,env,cols,rows,meta} {t:"write",key,data}
//	                 {t:"resize",key,cols,rows} {t:"kill",key,signal?} {t:"list",reqId} {t:"replay",key,reqId}
//	                 {t:"retire"} (heeded only by a daemon born into a dead login session)
//	daemon → client: {t:"spawned",key,pid} {t:"data",key,data,offset} {t:"exit",key,exitCode,signal}
//	                 {t:"retire",reason} {t:"sessions",reqId,pid,sessions,loginDead?} {t:"buffer",reqId,key,data,totalBytes,alive}
//
// Keys: positive = agent_run.id (managed runs), negative = -aux_session.id (aux panes).

// msg is any frame, read loosely as JSON.parse would: an absent field stays nil.
type msg struct {
	T         string            `json:"t"`
	Key       *int64            `json:"key"`
	File      string            `json:"file"`
	Args      []string          `json:"args"`
	Cwd       string            `json:"cwd"`
	Env       map[string]string `json:"env"`
	Cols      *float64          `json:"cols"`
	Rows      *float64          `json:"rows"`
	Meta      json.RawMessage   `json:"meta"`
	Data      *string           `json:"data"`
	Signal    json.RawMessage   `json:"signal"`
	ReqID     json.RawMessage   `json:"reqId"`
	Pid       int               `json:"pid"`
	Offset    int64             `json:"offset"`
	ExitCode  int               `json:"exitCode"`
	Reason    string            `json:"reason"`
	Total     int64             `json:"totalBytes"`
	Alive     bool              `json:"alive"`
	Sessions  []SessionInfo     `json:"sessions"`
	LoginDead bool              `json:"loginDead"`
}

// Meta is what a managed session's spawner records with it and gets back on re-attach.
type Meta struct {
	TaskID     int64   `json:"taskId"`
	Cwd        string  `json:"cwd"`
	RemoteHost *string `json:"remoteHost"`
	Fullscreen *bool   `json:"fullscreen,omitempty"`
	Kind       string  `json:"kind,omitempty"` // the harness: a re-attached session still knows how to rename
}

// SessionInfo is one entry of a `sessions` reply.
type SessionInfo struct {
	Key        int64           `json:"key"`
	Pid        int             `json:"pid"`
	Cols       int             `json:"cols"`
	Rows       int             `json:"rows"`
	TotalBytes int64           `json:"totalBytes"`
	Meta       json.RawMessage `json:"meta"`
}

// ParsedMeta decodes Meta, or nil when the session was spawned without one.
func (s SessionInfo) ParsedMeta() *Meta {
	if len(s.Meta) == 0 || string(s.Meta) == "null" {
		return nil
	}
	var m Meta
	if json.Unmarshal(s.Meta, &m) != nil {
		return nil
	}
	return &m
}

// jsInt is JS `n | 0` for a number field (absent → 0).
func jsInt(f *float64) int {
	if f == nil {
		return 0
	}
	return int(int32(int64(*f)))
}

// frame encodes v as one line: JSON.stringify (no HTML escaping) plus "\n".
func frame(v any) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil
	}
	return b.Bytes() // Encode already ends the line
}

// outbox writes frames to one connection in order, from its own goroutine, so a slow reader never
// blocks whoever produced the frame (Node's socket.write buffers the same way).
type outbox struct {
	w      io.WriteCloser
	mu     sync.Mutex
	q      [][]byte
	wake   chan struct{}
	closed bool
	done   chan struct{}
}

func newOutbox(w io.WriteCloser) *outbox {
	o := &outbox{w: w, wake: make(chan struct{}, 1), done: make(chan struct{})}
	go o.run()
	return o
}

func (o *outbox) send(b []byte) {
	if b == nil {
		return
	}
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return
	}
	o.q = append(o.q, b)
	o.mu.Unlock()
	select {
	case o.wake <- struct{}{}:
	default:
	}
}

func (o *outbox) run() {
	defer close(o.done)
	for range o.wake {
		for {
			o.mu.Lock()
			q := o.q
			o.q = nil
			closed := o.closed
			o.mu.Unlock()
			if len(q) == 0 {
				if closed {
					return
				}
				break
			}
			for _, b := range q {
				if _, err := o.w.Write(b); err != nil {
					o.close()
					return
				}
			}
		}
	}
}

// close stops accepting frames; what is queued still goes out.
func (o *outbox) close() {
	o.mu.Lock()
	if !o.closed {
		o.closed = true
		select {
		case o.wake <- struct{}{}:
		default:
		}
	}
	o.mu.Unlock()
}

// drain closes the outbox and waits (bounded) for the queue to reach the wire.
func (o *outbox) drain(timeout time.Duration) {
	o.close()
	select {
	case <-o.done:
	case <-time.After(timeout):
	}
}
