package realtime

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
)

type sseFrameT struct{ event, data, comment string }

// sseClient reads one stream frame by frame.
type sseClient struct {
	t      *testing.T
	resp   *http.Response
	frames chan sseFrameT
	cancel context.CancelFunc
}

func dial(t *testing.T, url string) *sseClient {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	c := &sseClient{t: t, resp: resp, frames: make(chan sseFrameT, 64), cancel: cancel}
	go func() {
		defer close(c.frames)
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(nil, 1<<20)
		var f sseFrameT
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				c.frames <- f
				f = sseFrameT{}
			case strings.HasPrefix(line, "event: "):
				f.event = line[len("event: "):]
			case strings.HasPrefix(line, "data: "):
				f.data = line[len("data: "):]
			case strings.HasPrefix(line, ":"):
				f.comment = line
			}
		}
	}()
	t.Cleanup(c.close)
	return c
}

func (c *sseClient) close() { c.cancel(); c.resp.Body.Close() }

func (c *sseClient) next() sseFrameT {
	c.t.Helper()
	select {
	case f, ok := <-c.frames:
		if !ok {
			c.t.Fatal("stream closed")
		}
		return f
	case <-time.After(5 * time.Second):
		c.t.Fatal("timed out waiting for a frame")
	}
	return sseFrameT{}
}

func (c *sseClient) expect(event, data string) {
	c.t.Helper()
	f := c.next()
	if f.event != event || (data != "" && f.data != data) {
		c.t.Fatalf("got frame %q %s, want %q %s", f.event, f.data, event, data)
	}
}

func newTestServer(t *testing.T, cfg Config) (*httptest.Server, *streams) {
	t.Helper()
	s := newStreams(cfg)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/events/stream", s.serveLegacy)
	mux.HandleFunc("GET /api/v2/events", s.serveV2)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, s
}

// waitFor polls cond to a deadline — no fixed sleeps.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func clients(h *hub) (n int, listening bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.clients), h.off != nil
}

func TestLegacyStream(t *testing.T) {
	b := bus.New()
	var playing atomic.Bool
	playing.Store(true)
	srv, s := newTestServer(t, Config{Bus: b, NagState: func() bus.NagStatePayload {
		return bus.NagStatePayload{Playing: playing.Load(), Sound: "chime"}
	}})

	plain := dial(t, srv.URL+"/api/events/stream")
	for k, want := range map[string]string{
		"Content-Type":      "text/event-stream; charset=utf-8",
		"Cache-Control":     "no-store",
		"Connection":        "keep-alive",
		"X-Accel-Buffering": "no",
	} {
		if got := plain.resp.Header.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	plain.expect("ping", `{"ready":true}`)
	plain.expect("nag.state", `{"playing":true,"sound":"chime","backgroundOnly":false}`)

	firehose := dial(t, srv.URL+"/api/events/stream?pty=1")
	firehose.expect("ping", `{"ready":true}`)
	playing.Store(false) // re-seeded per connection: the newest state, not the first client's
	firehose.expect("nag.state", `{"playing":true,"sound":"chime","backgroundOnly":false}`)
	late := dial(t, srv.URL+"/api/events/stream")
	late.expect("ping", "")
	late.expect("nag.state", `{"playing":false,"sound":"chime","backgroundOnly":false}`)

	if n, on := clients(s.legacy); n != 3 || !on {
		t.Fatalf("legacy hub: %d clients, listening=%v", n, on)
	}
	b.Emit(bus.PtyData, bus.PtyDataPayload{RunID: 5, Data: "\x1b[1mhi\r\n", Offset: 10})
	b.Emit(bus.TaskColumnChanged, bus.TaskColumnChangedPayload{TaskID: 1, Column: "in_review"})

	// Without ?pty=1 the firehose is skipped: the next frame is the column change.
	plain.expect("task.column_changed", `{"taskId":1,"column":"in_review","from":null}`)
	firehose.expect("pty.data", `{"runId":5,"data":"\u001b[1mhi\r\n","offset":10}`)
	firehose.expect("task.column_changed", `{"taskId":1,"column":"in_review","from":null}`)
}

func TestV2Stream(t *testing.T) {
	b := bus.New()
	srv, s := newTestServer(t, Config{Bus: b, Tasks: fakeTasks(fakeRows),
		NagState: func() bus.NagStatePayload { t.Error("v2 must not seed nag.state"); return bus.NagStatePayload{} }})

	if n, on := clients(s.v2); n != 0 || on {
		t.Fatalf("an idle host must hold no bus listener (clients=%d listening=%v)", n, on)
	}
	c1 := dial(t, srv.URL+"/api/v2/events")
	c2 := dial(t, srv.URL+"/api/v2/events")
	c1.expect("ping", `{"ready":true}`)
	c2.expect("ping", `{"ready":true}`)
	if n, on := clients(s.v2); n != 2 || !on {
		t.Fatalf("v2 hub: %d clients, listening=%v", n, on)
	}

	b.Emit(bus.PtyData, bus.PtyDataPayload{RunID: 5, Data: "x"})
	b.Emit(bus.SizeChallenge, bus.SizeChallengePayload{RunID: 5})
	b.Emit(bus.TaskColumnChanged, bus.TaskColumnChangedPayload{TaskID: 3, Column: "pending_done"})
	b.Emit(bus.CISnapshotChanged, bus.CISnapshotChangedPayload{TaskID: 1, Kind: "pr", URL: "https://example.test/pr/1"})
	for _, c := range []*sseClient{c1, c2} {
		c.expect("card", `{"resource":"card","id":3,"change":"updated","project_id":2,"event":"task.column_changed","data":{"taskId":3,"column":"pending_done","from":null}}`)
		c.expect("task", `{"resource":"task","id":1,"change":"updated","project_id":null,"event":"ci.snapshot_changed","data":{"taskId":1,"kind":"pr","url":"https://example.test/pr/1"}}`)
		c.expect("pr", `{"resource":"pr","id":"https://example.test/pr/1","change":"updated","project_id":null,"event":"ci.snapshot_changed","data":{"taskId":1,"kind":"pr","url":"https://example.test/pr/1"}}`)
	}

	// Disconnect cleanup: the listener goes with the last client.
	c1.close()
	waitFor(t, "the first client to detach", func() bool { n, on := clients(s.v2); return n == 1 && on })
	c2.close()
	waitFor(t, "the bus listener to go", func() bool { n, on := clients(s.v2); return n == 0 && !on })
	b.Emit(bus.TaskChanged, bus.TaskRef{TaskID: 1}) // nobody listening: must not panic or block
}

func TestHeartbeat(t *testing.T) {
	prev := heartbeatEvery
	heartbeatEvery = 20 * time.Millisecond
	t.Cleanup(func() { heartbeatEvery = prev })
	srv, _ := newTestServer(t, Config{Bus: bus.New()})
	for _, path := range []string{"/api/v2/events", "/api/events/stream"} {
		c := dial(t, srv.URL+path)
		c.expect("ping", "")
		if f := c.next(); f.comment != ": heartbeat" || f.event != "" {
			t.Fatalf("%s: got %+v, want a heartbeat comment", path, f)
		}
	}
}

// One emit is serialized once, however many clients hear it.
type counted struct{ n *atomic.Int32 }

func (c counted) MarshalJSON() ([]byte, error) { c.n.Add(1); return []byte(`{"taskId":1}`), nil }

func TestSerializedOncePerEmit(t *testing.T) {
	b := bus.New()
	srv, _ := newTestServer(t, Config{Bus: b})
	var cs []*sseClient
	for range 3 {
		c := dial(t, srv.URL+"/api/events/stream?pty=1")
		c.expect("ping", "")
		cs = append(cs, c)
	}
	var n atomic.Int32
	b.Emit(bus.TaskChanged, counted{&n})
	for _, c := range cs {
		c.expect("task.changed", `{"taskId":1}`)
	}
	if n.Load() != 1 {
		t.Fatalf("legacy marshalled the payload %d times for 3 clients", n.Load())
	}

	n.Store(0)
	for range 3 {
		c := dial(t, srv.URL+"/api/v2/events")
		c.expect("ping", "")
		cs = append(cs, c)
	}
	b.Emit(bus.TaskChanged, counted{&n})
	for _, c := range cs[3:] {
		c.expect("task", "")
	}
	if n.Load() != 2 { // once for the legacy route's listener, once for v2's
		t.Fatalf("marshalled %d times for 2 routes x 3 clients", n.Load())
	}
}

// A client that stops reading is dropped, never allowed to block the emitter.
func TestSlowClientIsDropped(t *testing.T) {
	silence(t)
	b := bus.New()
	h := &hub{bus: b}
	h.onEmit = func(string, any) {}
	slow, fine := &client{}, &client{}
	h.attach(slow)
	h.attach(fine)
	for i := range clientQueue + 1 {
		h.broadcast([]byte("x"), false)
		if i < clientQueue {
			<-fine.queue
		}
	}
	select {
	case <-slow.kicked:
	default:
		t.Fatal("an overflowing client was not dropped")
	}
	select {
	case <-fine.kicked:
		t.Fatal("a reading client was dropped")
	default:
	}
	if n, on := clients(h); n != 1 || !on {
		t.Fatalf("after the drop: %d clients, listening=%v", n, on)
	}
	h.detach(slow) // the handler's deferred detach: idempotent
	h.detach(fine)
	if n, on := clients(h); n != 0 || on {
		t.Fatalf("after detach: %d clients, listening=%v", n, on)
	}
}

// The dropped client's connection really ends, so its client reconnects.
func TestDroppedClientConnectionCloses(t *testing.T) {
	silence(t)
	b := bus.New()
	srv, s := newTestServer(t, Config{Bus: b})
	c := dial(t, srv.URL+"/api/v2/events")
	c.expect("ping", "")
	s.v2.mu.Lock()
	for cl := range s.v2.clients {
		cl.drop()
	}
	s.v2.mu.Unlock()
	select {
	case _, ok := <-c.frames:
		for ok {
			_, ok = <-c.frames
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a dropped client's stream stayed open")
	}
	waitFor(t, "the dropped client to detach", func() bool { n, on := clients(s.v2); return n == 0 && !on })
}

func TestRegister(t *testing.T) {
	mux := http.NewServeMux()
	b := bus.New()
	Register(mux, Config{Bus: b})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	for _, path := range []string{"/api/events/stream", "/api/v2/events"} {
		c := dial(t, srv.URL+path)
		if c.resp.StatusCode != 200 {
			t.Fatalf("%s: %d", path, c.resp.StatusCode)
		}
		c.expect("ping", `{"ready":true}`)
	}
	resp, err := http.Post(srv.URL+"/api/v2/events", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST /api/v2/events = %d", resp.StatusCode)
	}
}
