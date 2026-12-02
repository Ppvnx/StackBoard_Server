// Package terminal is the terminal WebSocket (lib/ws_terminal.ts) — one socket per live session at
// /api/<family>/<id>/ws — and the Toolbox's ad-hoc login shells (lib/terminal.ts).
package terminal

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"sync"

	"github.com/coder/websocket"

	"github.com/Ppvnx/StackBoard_Server/internal/daemon"
)

// State is a session's replay and its all-time END offset, read together so nothing can land between
// the two and be painted twice. Nil State = no live session.
type State struct {
	Data              string
	Offset            int64
	Running           bool
	Cols, Rows        int // 0 = untracked → 80x24
	Fullscreen        bool
	ScrollSensitivity float64 // 0 = 1
	InputLocked       bool
	LockReason        string
}

// Chunk is one piece of output with its first character's all-time offset. Every Go source mints
// offsets (TS let the contiguous families send none and assigned them here — equivalent, and the
// offset is what keeps a chunk racing the seed from being painted twice).
type Chunk struct {
	Data   string
	Offset int64
}

// Source is where one family's bytes come from. Subscribe's callbacks must not block (they only
// enqueue here) and must never be invoked while the source holds a lock State also takes... unless
// State is consistent with them: a source appends and notifies under one lock, and State reads under it.
type Source interface {
	State(id int64) *State
	Subscribe(id int64, onChunk func(Chunk), onExit func(status string)) (unsubscribe func())
	Write(id int64, data string)
	Resize(id int64, cols, rows int)
}

// Ensurer makes State answerable before it is read (a re-attached run whose seed fetch failed).
type Ensurer interface{ Ensure(id int64) }

// Locker announces input-fence changes. Only managed runs are ever fenced.
type Locker interface {
	SubscribeLock(id int64, onLock func(locked bool, reason string)) (unsubscribe func())
}

// Families is the WebSocket families, in the TS path regex's order.
var Families = []string{"runs", "aux-sessions", "manager", "chats", "terminals"}

var digits = regexp.MustCompile(`^\d+$`)

// RegisterWS mounts GET /api/<family>/{id}/ws for every family in sources. An unknown or dead id
// still upgrades and gets a seed with running:false — never a 404. No pings.
func RegisterWS(mux *http.ServeMux, sources map[string]Source) {
	for _, fam := range Families {
		src := sources[fam]
		if src == nil {
			continue
		}
		mux.HandleFunc("GET /api/"+fam+"/{id}/ws", func(w http.ResponseWriter, r *http.Request) {
			raw := r.PathValue("id")
			if !digits.MatchString(raw) {
				http.NotFound(w, r)
				return
			}
			id, _ := strconv.ParseInt(raw, 10, 64)
			c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, CompressionMode: websocket.CompressionDisabled})
			if err != nil {
				return
			}
			c.SetReadLimit(100 << 20) // the ws default maxPayload; a paste is one input frame
			attach(c, src, id)
		})
	}
}

// sender writes frames in order from one goroutine: a bus listener must never block on a socket.
type sender struct {
	c      *websocket.Conn
	mu     sync.Mutex
	q      [][]byte
	wake   chan struct{}
	closed bool
	closeC bool // close the socket once the queue drains (after an exit frame)
}

func (s *sender) send(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	s.mu.Lock()
	if !s.closed {
		s.q = append(s.q, b)
	}
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *sender) finish(closeSocket bool) {
	s.mu.Lock()
	s.closed = true
	s.closeC = s.closeC || closeSocket
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *sender) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		}
		for {
			s.mu.Lock()
			q, closed, closeC := s.q, s.closed, s.closeC
			s.q = nil
			s.mu.Unlock()
			for _, b := range q {
				if s.c.Write(ctx, websocket.MessageText, b) != nil {
					return
				}
			}
			if len(q) > 0 {
				continue
			}
			if closed {
				if closeC {
					s.c.Close(websocket.StatusNormalClosure, "")
				}
				return
			}
			break
		}
	}
}

type bufferFrame struct {
	T                 string  `json:"t"`
	Key               int64   `json:"key"`
	Data              string  `json:"data"`
	Offset            int64   `json:"offset"`
	Running           bool    `json:"running"`
	Cols              int     `json:"cols"`
	Rows              int     `json:"rows"`
	Fullscreen        bool    `json:"fullscreen"`
	ScrollSensitivity float64 `json:"scrollSensitivity"`
	InputLocked       bool    `json:"input_locked"`
	LockReason        string  `json:"lock_reason"`
}

type dataFrame struct {
	T      string `json:"t"`
	Key    int64  `json:"key"`
	Data   string `json:"data"`
	Offset int64  `json:"offset"`
}

// attach is lib/ws_terminal.ts attach: subscribe FIRST (chunks before the seed are queued), make
// state answerable, read it ONCE and send the seed, then forward offset-deduped; lock changes are
// subscribed right after the seed so none is lost.
func attach(c *websocket.Conn, src Source, id int64) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := &sender{c: c, wake: make(chan struct{}, 1)}
	go out.run(ctx)

	var mu sync.Mutex
	seeded := false
	var sent int64
	var queued []Chunk
	forward := func(ch Chunk) { // mu held
		data, off := ch.Data, ch.Offset
		n := int64(daemon.Len16(data))
		if off+n <= sent {
			return
		}
		if off < sent {
			data = daemon.Drop16(data, int(sent-off))
			off = sent
		}
		sent = off + int64(daemon.Len16(data))
		out.send(dataFrame{"data", id, data, off})
	}
	unsub := src.Subscribe(id, func(ch Chunk) {
		mu.Lock()
		defer mu.Unlock()
		if !seeded {
			queued = append(queued, ch)
		} else {
			forward(ch)
		}
	}, func(status string) {
		out.send(map[string]any{"t": "exit", "key": id, "status": status})
		out.finish(true)
	})
	defer unsub()

	if e, ok := src.(Ensurer); ok {
		e.Ensure(id)
	}
	st := src.State(id)
	f := bufferFrame{T: "buffer", Key: id, Cols: 80, Rows: 24, ScrollSensitivity: 1}
	if st != nil {
		f.Data, f.Offset, f.Running = st.Data, st.Offset, st.Running
		if st.Cols > 0 {
			f.Cols = st.Cols
		}
		if st.Rows > 0 {
			f.Rows = st.Rows
		}
		f.Fullscreen = st.Fullscreen
		if st.ScrollSensitivity > 0 {
			f.ScrollSensitivity = st.ScrollSensitivity
		}
		f.InputLocked, f.LockReason = st.InputLocked, st.LockReason
	}
	mu.Lock()
	out.send(f)
	sent, seeded = f.Offset, true
	for _, ch := range queued {
		forward(ch)
	}
	queued = nil
	mu.Unlock()

	if l, ok := src.(Locker); ok {
		unlock := l.SubscribeLock(id, func(locked bool, reason string) {
			out.send(map[string]any{"t": "lock", "key": id, "locked": locked, "reason": reason})
		})
		defer unlock()
	}

	for {
		_, raw, err := c.Read(ctx)
		if err != nil {
			out.finish(false)
			return
		}
		var m struct {
			T    string `json:"t"`
			Data any    `json:"data"`
			Cols any    `json:"cols"`
			Rows any    `json:"rows"`
		}
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		switch m.T {
		case "input":
			if s, ok := m.Data.(string); ok {
				src.Write(id, s)
			}
		case "resize":
			cols, ok1 := m.Cols.(float64)
			rows, ok2 := m.Rows.(float64)
			if ok1 && ok2 {
				src.Resize(id, jsInt(cols), jsInt(rows))
			}
		}
	}
}

// jsInt is JS `n | 0`.
func jsInt(f float64) int { return int(int32(int64(f))) }
