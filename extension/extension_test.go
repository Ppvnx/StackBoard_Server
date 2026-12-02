package extension

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

// fakeHost is the host's end of the pipes: it writes lines to the extension and reads what it sends.
type fakeHost struct {
	t      *testing.T
	in     *io.PipeWriter
	lines  chan map[string]any
	nextID int
	done   chan struct{}
}

func start(t *testing.T, register func(h *Host) error) *fakeHost {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	f := &fakeHost{t: t, in: inW, lines: make(chan map[string]any, 100), done: make(chan struct{})}
	go func() {
		serve(inR, outW, register)
		close(f.done)
	}()
	go func() {
		sc := bufio.NewScanner(outR)
		for sc.Scan() {
			var m map[string]any
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
				t.Errorf("unreadable line %q", sc.Text())
				continue
			}
			f.lines <- m
		}
	}()
	t.Cleanup(func() { inW.Close(); outW.Close() })
	return f
}

func (f *fakeHost) write(m map[string]any) {
	f.t.Helper()
	m["jsonrpc"] = "2.0"
	b, _ := json.Marshal(m)
	if _, err := f.in.Write(append(b, '\n')); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeHost) next() map[string]any {
	f.t.Helper()
	select {
	case m := <-f.lines:
		return m
	case <-time.After(5 * time.Second):
		f.t.Fatal("the extension sent nothing")
		return nil
	}
}

// call sends one request and returns its reply plus every notification sent before it, in order.
func (f *fakeHost) call(method string, params any) (reply map[string]any, notes []map[string]any) {
	f.t.Helper()
	f.nextID++
	id := float64(f.nextID)
	f.write(map[string]any{"id": id, "method": method, "params": params})
	for {
		m := f.next()
		if m["method"] == nil && m["id"] == id {
			return m, notes
		}
		notes = append(notes, m)
	}
}

func (f *fakeHost) result(method string, params any) string {
	f.t.Helper()
	r, _ := f.call(method, params)
	if r["error"] != nil {
		f.t.Fatalf("%s: %v", method, r["error"])
	}
	b, _ := json.Marshal(r["result"])
	return string(b)
}

func initParams(settings string) map[string]any {
	return map[string]any{"id": "demo", "dir": "/ext/demo", "main": ".", "apiBase": "http://127.0.0.1:1",
		"dbPath": "/db.sqlite", "settings": json.RawMessage(settings)}
}

func TestProtocol(t *testing.T) {
	var disabled = make(chan struct{})
	release := make(chan struct{})
	f := start(t, func(h *Host) error {
		if h.ID() != "demo" || h.Dir() != "/ext/demo" || h.DBPath() != "/db.sqlite" {
			t.Errorf("init params: %q %q %q", h.ID(), h.Dir(), h.DBPath())
		}
		h.Page("home", func(_ context.Context, q map[string]any) (any, error) {
			return []map[string]any{{"type": "markdown", "body": "# " + h.Config()["greeting"].(string) + " " + q["who"].(string)}}, nil
		})
		var seen string
		h.On("task.changed", func(name string, payload json.RawMessage) { seen = name + string(payload) })
		h.Route("GET", "/seen", func(context.Context, Request) (any, error) { return map[string]string{"seen": seen}, nil })
		h.Route("POST", "self", func(_ context.Context, r Request) (any, error) {
			if string(r.Body) != `{"x":1}` || r.Query["q"] != "1" {
				t.Errorf("request = %+v", r)
			}
			if err := h.SetConfig(map[string]any{"greeting": "self", "gone": nil}); err != nil {
				return nil, err
			}
			return h.Config(), nil
		})
		h.Route("GET", "typed", func(context.Context, Request) (any, error) { return nil, HTTPError("conflict", "busy") })
		h.Route("GET", "panics", func(context.Context, Request) (any, error) { panic("oops") })
		h.Route("GET", "nil", func(context.Context, Request) (any, error) { return nil, nil })
		h.Tool("boom", "d", map[string]ToolInput{"x": {Type: "string", Required: true}}, func(context.Context, map[string]any) (string, error) {
			return "", errors.New("nope")
		})
		h.Check("ok", "OK", func(context.Context) (any, error) { return map[string]any{"ok": true, "detail": "fine"}, nil })
		h.Check("bad", "Bad", func(context.Context) (any, error) { return nil, errors.New("down") })
		h.Job("tick", "Tick", "0 0 1 1 *", func(_ context.Context, log func(string)) error { log("ticked"); return nil })
		h.OnConfig(func(next, prev map[string]any) error {
			if next["greeting"] == "refuse" {
				return HTTPError("invalid_request", "no")
			}
			return nil
		})
		h.OnDisable(func(context.Context) {
			close(disabled)
			<-release
			h.ClearNotify("extension", "gone")
		})
		h.MCPServer(func(harness string) (any, error) {
			if harness != "pi" {
				return nil, nil
			}
			return map[string]any{"id": "demo", "transport": "stdio", "command": "x"}, nil
		})
		h.Preset(map[string]any{"id": "p"})
		h.Notify(Notification{Title: "hi", Once: "h", Fix: map[string]any{"title": "Fix", "key": "k"}})
		return nil
	})

	reply, notes := f.call("init", initParams(`{"extensions":{"config":{"demo":{"greeting":"hello","gone":1}}}}`))
	if b, _ := json.Marshal(reply["result"]); string(b) != `{"ok":true}` {
		t.Fatalf("init = %v", reply)
	}
	var kinds []string
	for _, n := range notes {
		p := n["params"].(map[string]any)
		switch n["method"] {
		case "reg":
			kinds = append(kinds, p["kind"].(string))
		case "subscribe":
			kinds = append(kinds, "subscribe:"+p["name"].(string))
		case "notify":
			b, _ := json.Marshal(p)
			if string(b) != `{"fix":{"key":"k","title":"Fix"},"once":"h","taskId":null,"title":"hi","type":"action_items"}` {
				t.Errorf("notify = %s", b)
			}
		}
	}
	if got := strings.Join(kinds, ","); got != "page,subscribe:task.changed,route,route,route,route,route,tool,check,check,job,onConfig,onDisable,mcpServer,preset" {
		t.Errorf("registrations = %s", got)
	}

	if got := f.result("call.page", map[string]any{"pageId": "home", "query": map[string]any{"who": "you"}}); got != `[{"body":"# hello you","type":"markdown"}]` {
		t.Errorf("page = %s", got)
	}
	// An event runs its listener before the next message is read.
	f.write(map[string]any{"method": "event", "params": map[string]any{"name": "task.changed", "payload": map[string]any{"id": 3}}})
	if got := f.result("call.route", map[string]any{"method": "GET", "path": "seen", "query": map[string]any{}}); got != `{"seen":"task.changed{\"id\":3}"}` {
		t.Errorf("seen = %s", got)
	}
	// setConfig: the notification lands before the reply, and the mirror reads it back.
	reply, notes = f.call("call.route", map[string]any{"method": "POST", "path": "self", "query": map[string]any{"q": "1"}, "body": map[string]any{"x": 1}})
	if b, _ := json.Marshal(reply["result"]); string(b) != `{"greeting":"self"}` {
		t.Errorf("self = %s", b)
	}
	if len(notes) != 1 || notes[0]["method"] != "setConfig" {
		t.Fatalf("notes = %v", notes)
	}
	if b, _ := json.Marshal(notes[0]["params"]); string(b) != `{"patch":{"gone":null,"greeting":"self"}}` {
		t.Errorf("setConfig = %s", b)
	}
	// A settings push replaces the mirror.
	f.write(map[string]any{"method": "settings", "params": map[string]any{"extensions": map[string]any{"config": map[string]any{"demo": map[string]any{"greeting": "pushed"}}}}})
	if got := f.result("call.page", map[string]any{"pageId": "home", "query": map[string]any{"who": "x"}}); !strings.Contains(got, "# pushed x") {
		t.Errorf("after the push: %s", got)
	}

	errOf := func(method string, params any) (string, any) {
		t.Helper()
		r, _ := f.call(method, params)
		e, _ := r["error"].(map[string]any)
		if e == nil {
			t.Fatalf("%s %v: no error: %v", method, params, r)
		}
		var typ any
		if d, ok := e["data"].(map[string]any); ok {
			typ = d["type"]
		}
		return e["message"].(string), typ
	}
	if msg, typ := errOf("call.route", map[string]any{"method": "GET", "path": "typed"}); msg != "busy" || typ != "conflict" {
		t.Errorf("typed = %q %v", msg, typ)
	}
	if msg, typ := errOf("call.route", map[string]any{"method": "GET", "path": "nope"}); msg != "GET demo/routes/nope" || typ != "not_found" {
		t.Errorf("unknown route = %q %v", msg, typ)
	}
	if msg, _ := errOf("call.route", map[string]any{"method": "GET", "path": "panics"}); msg != "panic: oops" {
		t.Errorf("panic = %q", msg)
	}
	if got := f.result("call.route", map[string]any{"method": "GET", "path": "nil"}); got != "null" {
		t.Errorf("nil route = %s", got)
	}
	if got := f.result("call.tool", map[string]any{"name": "boom", "input": nil}); got != `{"content":"nope","is_error":true}` {
		t.Errorf("tool = %s", got)
	}
	if got := f.result("call.check", map[string]any{"id": "ok"}); got != `{"detail":"fine","ok":true}` {
		t.Errorf("check = %s", got)
	}
	if got := f.result("call.check", map[string]any{"id": "bad"}); got != `{"detail":"down","ok":false}` {
		t.Errorf("failing check = %s", got)
	}
	reply, notes = f.call("call.job", map[string]any{"id": "tick", "run": 7})
	if reply["error"] != nil || len(notes) != 1 || notes[0]["method"] != "job.log" {
		t.Fatalf("job = %v %v", reply, notes)
	}
	if b, _ := json.Marshal(notes[0]["params"]); string(b) != `{"msg":"ticked","run":7}` {
		t.Errorf("job.log = %s", b)
	}
	if msg, typ := errOf("call.configWillChange", map[string]any{"next": map[string]any{"greeting": "refuse"}, "prev": map[string]any{}}); msg != "no" || typ != "invalid_request" {
		t.Errorf("onConfig = %q %v", msg, typ)
	}
	if got := f.result("call.configWillChange", map[string]any{"next": map[string]any{}, "prev": map[string]any{}}); got != "null" {
		t.Errorf("onConfig ok = %s", got)
	}
	if got := f.result("call.mcpServer", map[string]any{"harness": "pi"}); got != `{"command":"x","id":"demo","transport":"stdio"}` {
		t.Errorf("mcpServer = %s", got)
	}
	if got := f.result("call.mcpServer", map[string]any{"harness": "claude"}); got != "null" {
		t.Errorf("mcpServer claude = %s", got)
	}
	if msg, _ := errOf("call.slot", map[string]any{}); msg != "unknown method call.slot" {
		t.Errorf("v1 has no slot: %q", msg)
	}

	// call.disable answers at once; the unload waits for onDisable, then the process ends.
	if got := f.result("call.disable", nil); got != "null" {
		t.Errorf("disable = %s", got)
	}
	<-disabled
	if got := f.result("unload", nil); got != `{"ok":true}` {
		t.Errorf("unload = %s", got)
	}
	select {
	case <-f.done:
		t.Fatal("unloaded while onDisable was still running")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if m := f.next(); m["method"] != "clearNotify" {
		t.Errorf("onDisable's write = %v", m)
	}
	select {
	case <-f.done:
	case <-time.After(5 * time.Second):
		t.Fatal("still serving after the unload")
	}
}

// A register that fails, or a job id the host would refuse, is the init error, with detail.
func TestInitErrors(t *testing.T) {
	f := start(t, func(h *Host) error { return errors.New("boom at register") })
	r, _ := f.call("init", initParams(`{}`))
	if e, _ := r["error"].(map[string]any); e == nil || e["message"] != "boom at register" {
		t.Errorf("init = %v", r)
	}
	f = start(t, func(h *Host) error {
		h.Job("Bad Id", "x", "* * * * *", func(context.Context, func(string)) error { return nil })
		return nil
	})
	r, _ = f.call("init", initParams(`{}`))
	e, _ := r["error"].(map[string]any)
	if msg, _ := e["message"].(string); !strings.Contains(msg, `job id "Bad Id" must match /^[a-z][a-z0-9_-]{0,63}$/`) || !strings.Contains(msg, "goroutine") {
		t.Errorf("init = %v", r)
	}
}

// The OnConfig hook refuses the extension's own writes too, and stdin closing ends Run.
func TestSetConfigRefusedAndEOF(t *testing.T) {
	var h *Host
	f := start(t, func(x *Host) error {
		h = x
		h.OnConfig(func(next, prev map[string]any) error {
			if prev["a"] != 1.0 || next["a"] != 2 {
				t.Errorf("next/prev = %v %v", next, prev)
			}
			return HTTPError("invalid_request", "refused")
		})
		return nil
	})
	f.result("init", initParams(`{"extensions":{"config":{"demo":{"a":1}}}}`))
	if err := h.SetConfig(map[string]any{"a": 2}); err == nil || err.Error() != "refused" {
		t.Errorf("SetConfig = %v", err)
	}
	if h.Config()["a"] != 1.0 {
		t.Error("a refused write reached the mirror")
	}
	f.in.Close()
	select {
	case <-f.done:
	case <-time.After(5 * time.Second):
		t.Fatal("EOF did not end Run")
	}
}
