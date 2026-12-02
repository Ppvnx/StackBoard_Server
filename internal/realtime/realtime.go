// Package realtime serves the host's two Server-Sent Events streams over the bus:
//
//   - GET /api/events/stream — the legacy stream: every bus event verbatim
//     (`event: <name>` / `data: <payload>`), pty.data only with ?pty=1, and nag.state re-seeded on
//     every connection. Retained for the CLI's `notifications watch` and terminal transport.
//   - GET /api/v2/events — the resource-typed stream: each bus event mapped to the v2 resource it
//     changed (`event: <resource>` / `data: {resource,id,change,project_id,event,data}`).
//
// Both open with `event: ping` / `{"ready":true}` and send a `: heartbeat` comment every 25 s — the
// client treats 75 s of silence as a dead stream, so never lengthen it. Neither replays: a client
// that reconnects refetches.
//
// Each route keeps ONE bus listener, installed while at least one client is connected, so an emit
// is serialized (and, on v2, mapped and schema-checked) once and the same bytes go to every client.
//
// Slow clients (new in Go — Node buffered without bound): each client has a bounded queue, and a
// client whose queue overflows is disconnected rather than allowed to block the bus. Both clients
// recover — the v2 client resyncs on reconnect, the legacy terminal path refetches on an offset gap.
package realtime

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
)

var (
	// heartbeatEvery is the keep-alive comment cadence. A var only so tests can shorten it.
	heartbeatEvery = 25 * time.Second
	// writeTimeout bounds one write to a client, so a dead socket cannot pin its goroutine forever.
	writeTimeout = 30 * time.Second
	logf         = log.Printf
)

// ponytail: 256 queued frames per client, then it is dropped. A pty.data frame can carry up to
// 64Ki chars, so the worst case is ~16 MB queued per ?pty=1 client; size by bytes if that bites.
const clientQueue = 256

// Config is what the streams need from the rest of the host.
type Config struct {
	// Bus is the bus both streams forward. Nil means bus.Default.
	Bus *bus.Bus
	// NagState returns the nag loop's current desired state (agent-driver's getNagState). The legacy
	// stream sends it as the second frame of EVERY connection: nag.state is not replayed, so a stop
	// emitted while a client was reconnecting would otherwise be lost and the loop play forever.
	// Nil sends no seed — wire it before the legacy stream carries real clients.
	NagState func() bus.NagStatePayload
	// Tasks resolves task vs orchestrator card for v2 frames (SQLTasks reads the task table). Nil
	// reads every task-scoped frame as a plain `task`.
	Tasks Tasks
}

// Register mounts GET /api/events/stream and GET /api/v2/events on mux.
func Register(mux *http.ServeMux, cfg Config) {
	s := newStreams(cfg)
	mux.HandleFunc("GET /api/events/stream", s.serveLegacy)
	mux.HandleFunc("GET /api/v2/events", s.serveV2)
}

type streams struct {
	cfg        Config
	legacy, v2 *hub
}

func newStreams(cfg Config) *streams {
	if cfg.Bus == nil {
		cfg.Bus = bus.Default
	}
	s := &streams{cfg: cfg, legacy: &hub{bus: cfg.Bus}, v2: &hub{bus: cfg.Bus}}
	s.legacy.onEmit = func(name string, payload any) {
		if name == bus.PtyData && !s.legacy.anyPty() {
			return // nobody wants the firehose: skip the marshal entirely
		}
		data, err := marshal(payload)
		if err != nil {
			logf("[events/stream] %s payload did not serialize: %v", name, err)
			return
		}
		s.legacy.broadcast(sseFrame(name, data), name == bus.PtyData)
	}
	s.v2.onEmit = func(name string, payload any) {
		if frames := toV2Frames(name, payload, cfg.Tasks); len(frames) > 0 {
			s.v2.broadcast(bytes.Join(frames, nil), false)
		}
	}
	return s
}

func (s *streams) serveLegacy(w http.ResponseWriter, r *http.Request) {
	c := &client{pty: r.URL.Query().Get("pty") == "1"}
	serve(w, r, s.legacy, c, func() [][]byte {
		pre := [][]byte{ping}
		if s.cfg.NagState != nil {
			if data, err := marshal(s.cfg.NagState()); err == nil {
				pre = append(pre, sseFrame(bus.NagState, data))
			}
		}
		return pre
	})
}

func (s *streams) serveV2(w http.ResponseWriter, r *http.Request) {
	serve(w, r, s.v2, &client{}, func() [][]byte { return [][]byte{ping} })
}

var ping = sseFrame("ping", []byte(`{"ready":true}`))

func sseFrame(event string, data []byte) []byte {
	b := make([]byte, 0, len(event)+len(data)+16)
	b = append(b, "event: "...)
	b = append(b, event...)
	b = append(b, "\ndata: "...)
	b = append(b, data...)
	return append(b, "\n\n"...)
}

// marshal is JSON.stringify: no HTML escaping, no trailing newline. (One byte difference remains:
// encoding/json always escapes U+2028/U+2029 — the same JSON to every decoder.) A nil payload is
// {} — every bus payload is an object, and Empty{} is easy to forget.
func marshal(v any) ([]byte, error) {
	if v == nil {
		return []byte("{}"), nil
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// ── the shared listener and its clients ─────────────────────────────────

type client struct {
	pty    bool
	queue  chan []byte
	kicked chan struct{}
	kick   sync.Once
}

func (c *client) drop() { c.kick.Do(func() { close(c.kicked) }) }

type hub struct {
	bus     *bus.Bus
	onEmit  func(name string, payload any)
	mu      sync.Mutex
	clients map[*client]struct{}
	off     func()
}

// attach adds c, installing the hub's one bus listener if c is the first client.
func (h *hub) attach(c *client) {
	c.queue = make(chan []byte, clientQueue)
	c.kicked = make(chan struct{})
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.clients == nil {
		h.clients = map[*client]struct{}{}
	}
	h.clients[c] = struct{}{}
	if h.off == nil {
		h.off = h.bus.OnAny(h.onEmit)
	}
}

// detach removes c (idempotent) and drops the bus listener with the last client.
func (h *hub) detach(c *client) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.removeLocked(c)
}

func (h *hub) removeLocked(c *client) {
	delete(h.clients, c)
	if len(h.clients) == 0 && h.off != nil {
		h.off()
		h.off = nil
	}
}

func (h *hub) anyPty() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.clients {
		if c.pty {
			return true
		}
	}
	return false
}

// broadcast queues frame for every client (only ?pty=1 clients when ptyOnly). It never blocks: a
// client with a full queue is dropped, and its handler returns and closes the connection.
func (h *hub) broadcast(frame []byte, ptyOnly bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.clients {
		if ptyOnly && !c.pty {
			continue
		}
		select {
		case c.queue <- frame:
		default:
			logf("[events] a client fell %d frames behind — disconnecting it", clientQueue)
			c.drop()
			h.removeLocked(c)
		}
	}
}

// serve runs one SSE connection until the client goes away or is dropped. The client is attached
// BEFORE the preamble is computed, so nothing emitted in between is lost (it queues behind it).
func serve(w http.ResponseWriter, r *http.Request, h *hub, c *client, preamble func() [][]byte) {
	h.attach(c)
	defer h.detach(c)

	hdr := w.Header()
	hdr.Set("Content-Type", "text/event-stream; charset=utf-8")
	hdr.Set("Cache-Control", "no-store")
	hdr.Set("Connection", "keep-alive")
	hdr.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	rc := http.NewResponseController(w)
	write := func(chunks ...[]byte) bool {
		_ = rc.SetWriteDeadline(time.Now().Add(writeTimeout)) // unsupported on some writers: fine
		for _, b := range chunks {
			if _, err := w.Write(b); err != nil {
				return false
			}
		}
		return rc.Flush() == nil
	}
	if !write(preamble()...) {
		return
	}

	beat := time.NewTicker(heartbeatEvery)
	defer beat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-c.kicked:
			return
		case <-beat.C:
			if !write([]byte(": heartbeat\n\n")) {
				return
			}
		case frame := <-c.queue:
			batch := [][]byte{frame}
			for more := true; more && len(batch) < clientQueue; {
				select {
				case f := <-c.queue:
					batch = append(batch, f)
				default:
					more = false
				}
			}
			if !write(batch...) {
				return
			}
		}
	}
}
