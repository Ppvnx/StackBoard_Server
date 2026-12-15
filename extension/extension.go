// Package extension is the SDK for a StackBoard extension, which is written in Go. The extension is a
// program whose main calls Run; the host builds it on install (`"runtime": "go"` in its manifest),
// spawns it while it is enabled, and speaks newline-delimited JSON-RPC 2.0 over its stdin/stdout, both
// ways, strictly ordered on one channel:
//
//   - REGISTRATIONS (Route, Page, Check, Job, Tool, Slot, …) are kept here and announced to the host as
//     `reg` notifications; the host calls back `call.*`, each served on its own goroutine.
//   - Synchronous reads (Config, Settings) read a mirror the host pushes after every settings change.
//   - Writes the host owns (Notify, Badge, SetConfig, …) are notifications, processed by the host in
//     order — before the reply of the call that made them.
//   - What needs the host's answer (ProposeActionItems, Oneshot) is a request TO the host.
//
// stdout IS the protocol: Run points os.Stdout at stderr, which the host logs as `[ext:<id>] …`.
//
//	func main() {
//		extension.Run(func(h *extension.Host) error {
//			h.Route("GET", "hello", func(ctx context.Context, r extension.Request) (any, error) {
//				return map[string]string{"message": "hello from " + h.ID()}, nil
//			})
//			return nil
//		})
//	}
package extension

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
)

var idRE = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)

var httpCodes = []string{"invalid_request", "not_found", "conflict"}

// Request is one call of a route the extension registered.
type Request struct {
	Method, Path string
	Query        map[string]any
	Body         json.RawMessage
}

// ToolInput is one flat parameter of a Tool: Type is string | number | boolean | string[].
type ToolInput struct {
	Type        string `json:"type,omitempty"`
	Description string `json:"description,omitempty"`
	Required    bool   `json:"required,omitempty"`
}

// Notification is Notify's input. Type "" is "action_items". Once (a stable title prefix) makes it a
// standing fault: one unread row while it lasts. Fix is the action item a card-less one files —
// {title, detail?, link?, key?}, as JS passes it.
type Notification struct {
	Title, Type, Once string
	TaskID            *int64
	Fix               any
}

type httpError struct{ code, message string }

func (e *httpError) Error() string { return e.message }

// HTTPError is the error a route or OnConfig returns to answer in the v2 error shape: code is
// invalid_request (a 400), not_found or conflict. Any other code answers like a plain error (a 500).
func HTTPError(code, message string) error { return &httpError{code, message} }

type listener struct {
	fn func(name string, payload json.RawMessage)
}

type (
	routeFn = func(ctx context.Context, r Request) (any, error)
	pageFn  = func(ctx context.Context, query map[string]any) (any, error)
	checkFn = func(ctx context.Context) (any, error)
	jobFn   = func(ctx context.Context, log func(string)) error
	toolFn  = func(ctx context.Context, input map[string]any) (string, error)
	slotFn  = func(ctx context.Context, c SlotContext) (any, error)
)

// Host is the extension's handle on the board, handed to register.
type Host struct {
	id, dir, dbPath, apiBase string
	ctx                      context.Context

	wmu sync.Mutex // one line at a time on the protocol
	out io.Writer

	mu            sync.Mutex
	settings      json.RawMessage
	pages         map[string]pageFn
	routes        map[string]routeFn
	checks        map[string]checkFn
	jobs          map[string]jobFn
	tools         map[string]toolFn
	slots         map[string]slotFn
	listeners     map[string][]*listener
	cards         func(ctx context.Context, taskIDs []int64) (map[int64]Card, error)
	outbound      *OutboundBuffer
	onAcceptReply func(ctx context.Context, item map[string]any) (*int64, error)
	alerts        func(ctx context.Context) (any, error)
	onConfig      func(next, prev map[string]any) error
	onDisable     func(ctx context.Context)
	mcpServer     func(harness string) (any, error)
	nextID        int64
	waiting       map[int64]chan message // requests to the host, by id

	disabling sync.WaitGroup // a running OnDisable: the process outlives the unload until it returns
}

type wireError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    *struct {
		Type string `json:"type"`
	} `json:"data,omitempty"`
}

type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *wireError      `json:"error,omitempty"`
}

// Run serves the host until it unloads the extension (after a running OnDisable returns) or closes
// stdin. main calls it; register is called once, on the host's `init`, and an error it returns (or a
// panic) is the load error shown on the extension's card.
func Run(register func(h *Host) error) {
	proto := os.Stdout
	os.Stdout = os.Stderr // a stray fmt.Println must not corrupt the protocol
	serve(os.Stdin, proto, register)
}

func serve(in io.Reader, out io.Writer, register func(h *Host) error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := &Host{ctx: ctx, out: out, settings: json.RawMessage(`{}`), pages: map[string]pageFn{},
		routes: map[string]routeFn{}, checks: map[string]checkFn{}, jobs: map[string]jobFn{},
		tools: map[string]toolFn{}, slots: map[string]slotFn{}, listeners: map[string][]*listener{},
		waiting: map[int64]chan message{}}
	r := bufio.NewReader(in)
	for {
		line, err := r.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var m message
			if jerr := json.Unmarshal(line, &m); jerr != nil {
				h.Logf("extension: unreadable message from the host")
			} else if h.handle(m, register) {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// handle takes one message off the wire; true = unloaded. Notifications and init run here, in stream
// order; every other call on its own goroutine (a slow route never holds up the stream).
func (h *Host) handle(m message, register func(h *Host) error) bool {
	switch {
	case m.Method == "": // the host's answer to one of our requests
		h.answered(m)
	case len(m.ID) == 0 || string(m.ID) == "null":
		h.notified(m.Method, m.Params)
	case m.Method == "init":
		h.reply(m.ID, true, func() (any, error) { return h.init(m.Params, register) })
	case m.Method == "unload":
		h.reply(m.ID, false, func() (any, error) { return map[string]bool{"ok": true}, nil })
		h.disabling.Wait()
		return true
	default:
		go h.reply(m.ID, false, func() (any, error) { return h.call(m.Method, m.Params) })
	}
	return false
}

func (h *Host) init(params json.RawMessage, register func(h *Host) error) (any, error) {
	var p struct {
		ID       string          `json:"id"`
		Dir      string          `json:"dir"`
		APIBase  string          `json:"apiBase"`
		DBPath   string          `json:"dbPath"`
		Settings json.RawMessage `json:"settings"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	h.id, h.dir, h.apiBase, h.dbPath = p.ID, p.Dir, p.APIBase, p.DBPath
	if len(p.Settings) > 0 && string(p.Settings) != "null" {
		h.mu.Lock()
		h.settings = p.Settings
		h.mu.Unlock()
	}
	if err := register(h); err != nil {
		return nil, err
	}
	return map[string]bool{"ok": true}, nil
}

// try runs fn with a panic answered as its error — what a JS throw is. stack: the panic's stack too
// (init's error carries the detail).
func try[T any](stack bool, fn func() (T, error)) (v T, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
			if stack {
				err = fmt.Errorf("%w\n%s", err, debug.Stack())
			}
		}
	}()
	return fn()
}

func (h *Host) reply(id json.RawMessage, stack bool, fn func() (any, error)) {
	res, err := try(stack, fn)
	var result json.RawMessage
	if err == nil {
		if result, err = json.Marshal(res); err != nil {
			err = fmt.Errorf("the answer is not JSON: %w", err)
		}
	}
	if err != nil {
		e := &wireError{Code: -32000, Message: err.Error()}
		var he *httpError
		if errors.As(err, &he) && slices.Contains(httpCodes, he.code) {
			e.Data = &struct {
				Type string `json:"type"`
			}{he.code}
		}
		h.send(message{ID: id, Error: e})
		return
	}
	h.send(message{ID: id, Result: result})
}

func (h *Host) send(m message) {
	m.JSONRPC = "2.0"
	b, err := json.Marshal(m)
	if err != nil {
		h.Logf("extension: dropped %s: %v", m.Method, err)
		return
	}
	h.wmu.Lock()
	defer h.wmu.Unlock()
	_, _ = h.out.Write(append(b, '\n'))
}

func (h *Host) notify(method string, params any) {
	b, err := json.Marshal(params)
	if err != nil {
		h.Logf("extension: dropped %s: %v", method, err)
		return
	}
	h.send(message{Method: method, Params: b})
}

func (h *Host) reg(kind string, fields map[string]any) {
	fields["kind"] = kind
	h.notify("reg", fields)
}

// notified handles a host notification, in stream order: a settings push before a call is seen
// before it, and a listener runs before whatever the host sends next.
func (h *Host) notified(method string, params json.RawMessage) {
	switch method {
	case "settings":
		if len(params) == 0 || string(params) == "null" {
			params = json.RawMessage(`{}`)
		}
		h.mu.Lock()
		h.settings = params
		h.mu.Unlock()
	case "event":
		var p struct {
			Name    string          `json:"name"`
			Payload json.RawMessage `json:"payload"`
		}
		_ = json.Unmarshal(params, &p)
		h.mu.Lock()
		var fns []*listener
		for _, key := range []string{p.Name, "*"} {
			fns = append(fns, h.listeners[key]...)
		}
		h.mu.Unlock()
		for _, l := range fns {
			if _, err := try(false, func() (any, error) { l.fn(p.Name, p.Payload); return nil, nil }); err != nil {
				h.Logf("listener for %s threw: %v", p.Name, err)
			}
		}
	}
}

// call serves one `call.*` from the host.
func (h *Host) call(method string, params json.RawMessage) (any, error) {
	var p struct {
		PageID  string          `json:"pageId"`
		Query   map[string]any  `json:"query"`
		Method  string          `json:"method"`
		Path    string          `json:"path"`
		Body    json.RawMessage `json:"body"`
		Name    string          `json:"name"`
		Input   map[string]any  `json:"input"`
		ID      json.RawMessage `json:"id"` // a check's or job's name; an outbound row's number
		Run     json.RawMessage `json:"run"`
		Next    map[string]any  `json:"next"`
		Prev    map[string]any  `json:"prev"`
		Harness string          `json:"harness"`
		Slot    string          `json:"slot"`
		Ctx     json.RawMessage `json:"ctx"`
		TaskIDs []int64         `json:"taskIds"`
		Item    map[string]any  `json:"item"`
	}
	if err := json.Unmarshal(params, &p); err != nil && len(params) > 0 {
		return nil, err
	}
	if p.Query == nil {
		p.Query = map[string]any{}
	}
	var id string
	var row int64
	_ = json.Unmarshal(p.ID, &id)
	_ = json.Unmarshal(p.ID, &row)
	ctx := h.ctx
	h.mu.Lock()
	page, route, check, job, tool, slot := h.pages[p.PageID], h.routes[p.Method+" "+p.Path], h.checks[id], h.jobs[id], h.tools[p.Name], h.slots[p.Slot]
	cards, outbound, acceptReply, alerts := h.cards, h.outbound, h.onAcceptReply, h.alerts
	onConfig, onDisable, mcpServer := h.onConfig, h.onDisable, h.mcpServer
	h.mu.Unlock()
	switch method {
	case "call.page":
		if page == nil {
			return nil, fmt.Errorf("page %s is not registered", p.PageID)
		}
		return page(ctx, p.Query)
	case "call.route":
		if route == nil {
			return nil, HTTPError("not_found", fmt.Sprintf("%s %s/routes/%s", p.Method, h.id, p.Path))
		}
		return route(ctx, Request{Method: p.Method, Path: p.Path, Query: p.Query, Body: p.Body})
	case "call.tool":
		if tool == nil {
			return nil, HTTPError("not_found", "tool "+h.id+"/"+p.Name)
		}
		if p.Input == nil {
			p.Input = map[string]any{}
		}
		var call ToolCall
		_ = json.Unmarshal(p.Ctx, &call)
		ctx = context.WithValue(ctx, toolCallKey{}, call)
		text, err := try(false, func() (string, error) { return tool(ctx, p.Input) })
		if err != nil {
			return map[string]any{"content": err.Error(), "is_error": true}, nil
		}
		return map[string]any{"content": text, "is_error": false}, nil
	case "call.check":
		res, err := try(false, func() (any, error) {
			if check == nil {
				return nil, fmt.Errorf("check %s is not registered", id)
			}
			return check(ctx)
		})
		if err != nil {
			return map[string]any{"ok": false, "detail": err.Error()}, nil
		}
		return res, nil
	case "call.job":
		if job == nil {
			return nil, fmt.Errorf("job %s is not registered", id)
		}
		return nil, job(ctx, func(msg string) { h.notify("job.log", map[string]any{"run": p.Run, "msg": msg}) })
	case "call.disable":
		// Not awaited by the host: an uninstall can take a minute. The unload that follows waits for it.
		if onDisable != nil {
			h.disabling.Add(1)
			go func() {
				defer h.disabling.Done()
				if _, err := try(false, func() (any, error) { onDisable(ctx); return nil, nil }); err != nil {
					h.Logf("onDisable threw: %v", err)
				}
			}()
		}
		return nil, nil
	case "call.configWillChange":
		if onConfig == nil {
			return nil, nil
		}
		return nil, onConfig(orEmpty(p.Next), orEmpty(p.Prev))
	case "call.mcpServer":
		if mcpServer == nil {
			return nil, nil
		}
		return mcpServer(p.Harness)
	case "call.slot":
		if slot == nil {
			return nil, fmt.Errorf("slot %s is not registered", p.Slot)
		}
		var c SlotContext
		_ = json.Unmarshal(p.Ctx, &c)
		if c.Query == nil {
			c.Query = map[string]any{}
		}
		return slot(ctx, c)
	case "call.cards":
		if cards == nil {
			return nil, errors.New("cards are not registered")
		}
		pills, err := cards(ctx, p.TaskIDs)
		if pills == nil {
			pills = map[int64]Card{}
		}
		return pills, err
	case "call.outbound.list", "call.outbound.approve", "call.outbound.cancel":
		if outbound == nil {
			return nil, errors.New("outbound is not registered")
		}
		switch method {
		case "call.outbound.list":
			return outbound.List(ctx)
		case "call.outbound.approve":
			return nil, outbound.Approve(ctx, row)
		}
		return nil, outbound.Cancel(ctx, row)
	case "call.acceptReply":
		if acceptReply == nil {
			return nil, errors.New("onAcceptReply is not registered")
		}
		return acceptReply(ctx, orEmpty(p.Item))
	case "call.alerts":
		if alerts == nil {
			return nil, errors.New("alerts are not registered")
		}
		return alerts(ctx)
	}
	return nil, fmt.Errorf("unknown method %s", method)
}

// answered hands the host's answer to the request waiting on its id.
func (h *Host) answered(m message) {
	var id int64
	if json.Unmarshal(m.ID, &id) != nil {
		return
	}
	h.mu.Lock()
	ch := h.waiting[id]
	delete(h.waiting, id)
	h.mu.Unlock()
	if ch != nil {
		ch <- m
	}
}

// request asks the host and decodes its answer into out (nil = ignored). The answer is read on the
// protocol's read loop, so never call it from register or an On listener: from a route, a job, a slot,
// any goroutine.
func (h *Host) request(ctx context.Context, method string, params, out any) error {
	b, err := json.Marshal(params)
	if err != nil {
		return err
	}
	ch := make(chan message, 1)
	h.mu.Lock()
	h.nextID++
	id := h.nextID
	h.waiting[id] = ch
	h.mu.Unlock()
	idText, _ := json.Marshal(id)
	h.send(message{ID: idText, Method: method, Params: b})
	select {
	case m := <-ch:
		if m.Error != nil {
			if m.Error.Data != nil && m.Error.Data.Type != "" {
				return &httpError{m.Error.Data.Type, m.Error.Message}
			}
			return errors.New(m.Error.Message)
		}
		if out == nil || len(m.Result) == 0 {
			return nil
		}
		return json.Unmarshal(m.Result, out)
	case <-ctx.Done():
	case <-h.ctx.Done():
	}
	h.mu.Lock()
	delete(h.waiting, id)
	h.mu.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return errors.New("the host unloaded the extension")
}

func orEmpty(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

// ── the host API ────────────────────────────────────────────────────────

// ID is the manifest id.
func (h *Host) ID() string { return h.id }

// Dir is the extension's directory (its git clone).
func (h *Host) Dir() string { return h.dir }

// DBPath is the board's SQLite file. Prefix your own tables `ext_<id>_`.
func (h *Host) DBPath() string { return h.dbPath }

// Logf writes one line to the host's log as `[ext:<id>] …`.
func (h *Host) Logf(format string, args ...any) {
	fmt.Fprintln(os.Stderr, strings.TrimRight(fmt.Sprintf(format, args...), "\n"))
}

// Settings is the whole settings document, read-only by convention (a fresh copy on every call).
func (h *Host) Settings() map[string]any {
	h.mu.Lock()
	raw := h.settings
	h.mu.Unlock()
	var s map[string]any
	_ = json.Unmarshal(raw, &s)
	if s == nil {
		s = map[string]any{}
	}
	return s
}

// own is settings.extensions.config[id] inside s, {} when unset.
func own(s map[string]any, id string) map[string]any {
	exts, _ := s["extensions"].(map[string]any)
	all, _ := exts["config"].(map[string]any)
	cfg, _ := all[id].(map[string]any)
	return orEmpty(cfg)
}

// Config is the extension's settings, settings.extensions.config.<id> — the user's Save is visible on
// the next read. A copy: changing it changes nothing; SetConfig does.
func (h *Host) Config() map[string]any { return own(h.Settings(), h.id) }

func merged(prev, patch map[string]any) map[string]any {
	next := make(map[string]any, len(prev)+len(patch))
	for k, v := range prev {
		next[k] = v
	}
	for k, v := range patch {
		if v == nil {
			delete(next, k)
		} else {
			next[k] = v
		}
	}
	return next
}

// SetConfig writes the extension's settings one level deep (a nil value deletes the key). The
// OnConfig hook runs first, for the extension's own writes too, and its error refuses the write.
func (h *Host) SetConfig(patch map[string]any) error {
	h.mu.Lock()
	onConfig := h.onConfig
	h.mu.Unlock()
	if onConfig != nil {
		prev := h.Config()
		if err := onConfig(merged(prev, patch), prev); err != nil {
			return err
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	var s map[string]any
	_ = json.Unmarshal(h.settings, &s)
	if s == nil {
		s = map[string]any{}
	}
	exts, _ := s["extensions"].(map[string]any)
	if exts == nil {
		exts = map[string]any{}
		s["extensions"] = exts
	}
	all, _ := exts["config"].(map[string]any)
	if all == nil {
		all = map[string]any{}
		exts["config"] = all
	}
	all[h.id] = merged(own(s, h.id), patch)
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	h.settings = raw
	h.notify("setConfig", map[string]any{"patch": patch}) // under mu: the mirror and the host see writes in one order
	return nil
}

// Changed tells the clients the extension's pages changed: every mounted one refetches.
func (h *Host) Changed() { h.notify("changed", map[string]any{}) }

// On subscribes fn to a bus event ("*" = every event) and returns its unsubscribe. A listener runs on
// the protocol's read loop, in stream order: hand slow work to a goroutine.
func (h *Host) On(event string, fn func(name string, payload json.RawMessage)) (off func()) {
	l := &listener{fn}
	h.mu.Lock()
	first := len(h.listeners[event]) == 0
	h.listeners[event] = append(h.listeners[event], l)
	h.mu.Unlock()
	if first {
		h.notify("subscribe", map[string]any{"name": event})
	}
	return func() {
		h.mu.Lock()
		before := len(h.listeners[event])
		h.listeners[event] = slices.DeleteFunc(h.listeners[event], func(x *listener) bool { return x == l })
		last := before > 0 && len(h.listeners[event]) == 0
		if last {
			delete(h.listeners, event)
		}
		h.mu.Unlock()
		if last {
			h.notify("unsubscribe", map[string]any{"name": event})
		}
	}
}

// API calls the host's own HTTP API (`/api/v2/…`), JSON both ways: body (nil = none) is marshalled,
// the answer is decoded into out (nil = ignored). A non-2xx answer is an error.
func (h *Host) API(ctx context.Context, method, path string, body, out any) error {
	if method == "" {
		method = "GET"
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, h.apiBase+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	text, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		if len(text) > 300 {
			text = text[:300]
		}
		return fmt.Errorf("%s %s → %d: %s", method, path, res.StatusCode, text)
	}
	if out == nil || len(bytes.TrimSpace(text)) == 0 {
		return nil
	}
	return json.Unmarshal(text, out)
}

// Route serves `/api/v2/extensions/<id>/routes/<path>` for method. A nil result answers {}; an
// HTTPError answers in the v2 error shape.
func (h *Host) Route(method, path string, fn func(ctx context.Context, r Request) (any, error)) {
	key := method + " " + strings.TrimLeft(path, "/")
	h.mu.Lock()
	h.routes[key] = fn
	h.mu.Unlock()
	h.reg("route", map[string]any{"key": key})
}

// Page renders a page the manifest declares: render returns its blocks.
func (h *Host) Page(id string, render func(ctx context.Context, query map[string]any) (any, error)) {
	h.mu.Lock()
	h.pages[id] = render
	h.mu.Unlock()
	h.reg("page", map[string]any{"id": id})
}

// Check is a probe on the Status page, as `<ext id>:<id>`. run returns the row ({ok, detail, hint?});
// an error answers {ok: false, detail: err.Error()}.
func (h *Host) Check(id, label string, run func(ctx context.Context) (any, error)) {
	h.mu.Lock()
	h.checks[id] = run
	h.mu.Unlock()
	h.reg("check", map[string]any{"id": id, "label": label})
}

// Job is a cron job (5 fields, or 6 with leading seconds), listed as `ext:<ext id>:<id>`; log writes
// a line to the run's log. An id that is not [a-z][a-z0-9_-]{0,63} panics (register's error).
func (h *Host) Job(id, name, schedule string, run func(ctx context.Context, log func(string)) error) {
	if !idRE.MatchString(id) {
		panic(fmt.Sprintf("job id %q must match /%s/", id, idRE))
	}
	h.mu.Lock()
	h.jobs[id] = run
	h.mu.Unlock()
	h.reg("job", map[string]any{"id": id, "name": name, "schedule": schedule})
}

// Tool is an MCP tool every agent session gets; handler returns the text the agent reads, and an
// error is answered to the agent as an error result. ToolCallOf(ctx) is the calling session.
func (h *Host) Tool(name, description string, input map[string]ToolInput, handler func(ctx context.Context, input map[string]any) (string, error)) {
	if input == nil {
		input = map[string]ToolInput{}
	}
	h.mu.Lock()
	h.tools[name] = handler
	h.mu.Unlock()
	h.reg("tool", map[string]any{"name": name, "description": description, "input": input})
}

// ToolCall is the session a Tool call came from: its run (nil outside a task run) and cwd.
type ToolCall struct {
	RunID *int64  `json:"runId"`
	Cwd   *string `json:"cwd"`
}

type toolCallKey struct{}

// ToolCallOf is the session a Tool handler's ctx carries.
func ToolCallOf(ctx context.Context) ToolCall {
	c, _ := ctx.Value(toolCallKey{}).(ToolCall)
	return c
}

// Notify files a notification in the hub.
func (h *Host) Notify(n Notification) {
	if n.Type == "" {
		n.Type = "action_items"
	}
	p := map[string]any{"title": n.Title, "type": n.Type, "taskId": n.TaskID}
	if n.Once != "" {
		p["once"] = n.Once
	}
	if n.Fix != nil {
		p["fix"] = n.Fix
	}
	h.notify("notify", p)
}

// ClearNotify ends a standing fault: every unread typ row whose title starts with once is read.
func (h *Host) ClearNotify(typ, once string) {
	h.notify("clearNotify", map[string]any{"type": typ, "once": once})
}

// Preset is a setup preset the setup assistant offers while the extension is on.
func (h *Host) Preset(preset any) { h.reg("preset", map[string]any{"preset": preset}) }

// OnDisable runs when the user switches the extension off or uninstalls it — never on an update or a
// reload. Not awaited by the host; the process stays up until it returns.
func (h *Host) OnDisable(fn func(ctx context.Context)) {
	h.mu.Lock()
	h.onDisable = fn
	h.mu.Unlock()
	h.reg("onDisable", map[string]any{})
}

// OnConfig runs before a Save of the extension's settings (and before its own SetConfig) is stored:
// an error refuses it — return HTTPError("invalid_request", …) for a 400.
func (h *Host) OnConfig(fn func(next, prev map[string]any) error) {
	h.mu.Lock()
	h.onConfig = fn
	h.mu.Unlock()
	h.reg("onConfig", map[string]any{})
}

// MCPServer hands every session of a harness (claude, codex, agy, pi, cursor, opencode) an MCP server while the
// extension is on: {id, transport: "stdio", command, args, env?} or {id, transport: "http", url,
// headers?}. A nil result is none for that harness.
func (h *Host) MCPServer(fn func(harness string) (any, error)) {
	h.mu.Lock()
	h.mcpServer = fn
	h.mu.Unlock()
	h.reg("mcpServer", map[string]any{})
}

// SlotContext is what a Slot render gets: the task the page shows (nil when none) and its query.
type SlotContext struct {
	TaskID *int64         `json:"task_id"`
	Query  map[string]any `json:"query"`
}

// Slot fills a host contribution point with blocks — "task" is the task page's, rendered for each task
// it shows.
func (h *Host) Slot(slot string, render func(ctx context.Context, c SlotContext) (any, error)) {
	h.mu.Lock()
	h.slots[slot] = render
	h.mu.Unlock()
	h.reg("slot", map[string]any{"slot": slot})
}

// Card is one board-card pill: Badge is its text ("" draws none), Tooltip its hover text.
type Card struct {
	Badge   string `json:"badge"`
	Tooltip string `json:"tooltip,omitempty"`
}

// Cards marks board cards: ONE call for the whole board's task ids, answered as the pills by task id
// (a task left out gets none).
func (h *Host) Cards(render func(ctx context.Context, taskIDs []int64) (map[int64]Card, error)) {
	h.mu.Lock()
	h.cards = render
	h.mu.Unlock()
	h.reg("cards", map[string]any{})
}

// Badge sets the count on one of the extension's pages in the nav; 0 clears it.
func (h *Host) Badge(pageID string, count int) {
	h.notify("badge", map[string]any{"pageId": pageID, "count": count})
}

// OutboundRow is one row of an extension's review buffer. Times are epoch SECONDS.
type OutboundRow struct {
	ID        int64   `json:"id"`
	TaskID    *int64  `json:"task_id"`
	Action    string  `json:"action"`
	Target    string  `json:"target"`
	Body      string  `json:"body"`
	Status    string  `json:"status"` // pending | sent | cancelled | failed
	FireAt    *int64  `json:"fire_at"`
	Error     *string `json:"error"`
	CreatedAt int64   `json:"created_at"`
}

// OutboundBuffer is a review buffer of the extension's own: its pending rows list beside the host's on
// the Approvals tab and the Focus queue, and the user's decision comes back to Approve or Cancel.
type OutboundBuffer struct {
	List    func(ctx context.Context) ([]OutboundRow, error)
	Approve func(ctx context.Context, id int64) error
	Cancel  func(ctx context.Context, id int64) error
}

// Outbound registers the extension's review buffer.
func (h *Host) Outbound(b OutboundBuffer) {
	h.mu.Lock()
	h.outbound = &b
	h.mu.Unlock()
	h.reg("outbound", map[string]any{})
}

// ProposeActionItems files items ([{kind: "reply" | "other", title, detail}]) on the Action Items
// queue under source_ref `<id>:<ref>`, link its button, and answers the rows filed — a title the ref
// already carries is not filed twice. Not from register or an On listener (see request).
func (h *Host) ProposeActionItems(ctx context.Context, ref string, link *string, items any) ([]map[string]any, error) {
	var rows []map[string]any
	err := h.request(ctx, "proposeActionItems", struct {
		Ref   string  `json:"ref"`
		Link  *string `json:"link"`
		Items any     `json:"items"`
	}{ref, link, items}, &rows)
	return rows, err
}

// OnAcceptReply runs when the user Accepts one of the extension's "reply" action items: fn drafts the
// reply and answers the task it opened, or nil for none.
func (h *Host) OnAcceptReply(fn func(ctx context.Context, item map[string]any) (*int64, error)) {
	h.mu.Lock()
	h.onAcceptReply = fn
	h.mu.Unlock()
	h.reg("onAcceptReply", map[string]any{})
}

// Alerts is an alert source on Monitoring › Alerts: list answers the firing alerts, [{id, title,
// severity, summary, labels, annotations, started_at (epoch ms), url}]; the host stamps the source,
// drops a row with no id and coerces the rest to the wire shape.
func (h *Host) Alerts(list func(ctx context.Context) (any, error)) {
	h.mu.Lock()
	h.alerts = list
	h.mu.Unlock()
	h.reg("alerts", map[string]any{})
}

// OneShot is one headless model call on settings.launcher_roles[Role] (oneshot_easy when ""), filed as
// agent `ext:<id>:<Name>`.
type OneShot struct {
	Name      string `json:"name"`
	System    string `json:"system"`
	User      string `json:"user"`
	Role      string `json:"role,omitempty"`
	MaxTokens int    `json:"maxTokens,omitempty"`
	TimeoutMs int    `json:"timeoutMs,omitempty"`
	TaskID    *int64 `json:"taskId,omitempty"`
}

// Oneshot runs q and answers the model's text; a host with no model for the role, or a failed call,
// is the error. Not from register or an On listener (see request).
func (h *Host) Oneshot(ctx context.Context, q OneShot) (string, error) {
	var r struct {
		Text  string  `json:"text"`
		Error *string `json:"error"`
	}
	if err := h.request(ctx, "oneshot", q, &r); err != nil {
		return "", err
	}
	if r.Error != nil {
		return "", errors.New(*r.Error)
	}
	return r.Text, nil
}
