package ext

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/ext/runner"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// The out-of-process runtime: one process per active installed extension — `node runner.mjs`, or a Go
// extension's own binary (the extension SDK, module extension/) — newline-delimited JSON-RPC 2.0 over
// its stdin/stdout, both directions on one ordered channel. stderr is the extension's log.
// Registrations arrive as `reg` notifications and are kept HERE (the wire and every reader asks this
// struct); the code they name is the process's.

// ToolInput is one flat parameter of an extension tool.
type ToolInput struct {
	Type        *string `json:"type,omitempty"`
	Description *string `json:"description,omitempty"`
	Required    *bool   `json:"required,omitempty"`
}

type toolReg struct {
	Name        string
	Description string
	Input       map[string]ToolInput
}

type checkReg struct{ ID, Label string }

type runtime struct {
	h       *Host
	id      string
	name    string // the manifest name (job names, slot errors)
	cmd     *exec.Cmd
	out     chan []byte   // lines to the runner's stdin, in order
	done    chan struct{} // closed once the process has exited
	logDone chan struct{} // closed once stderr is drained

	started time.Time

	mu        sync.Mutex
	nextID    int64
	pending   map[int64]chan rpcReply
	stopping  bool
	disabling bool     // call.disable was sent: the process may outlive its unload until onDisable settles
	stderr    []string // the last lines, for a crash's error
	pushed    *settings.Obj
	offBus    func()
	subs      map[string]bool
	jobLogs   map[int64]func(string)

	// what it registered
	pages       map[string]bool
	routes      map[string]bool
	tools       []toolReg
	checks      []checkReg
	slots       []string
	jobs        []string // cron keys
	presets     []json.RawMessage
	presetIDs   []string
	badges      map[string]int
	cards       bool
	outbound    bool
	acceptReply bool
	alerts      bool
	onDisable   bool
	onConfig    bool
	mcpServer   bool
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    *struct {
		Type string `json:"type"`
	} `json:"data,omitempty"`
}

type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      *int64          `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcReply struct {
	result json.RawMessage
	err    error
}

var errGone = errors.New("the extension's process is not running")

// runnerPath writes the embedded runner beside the database once (content-addressed, so two hosts or
// two versions never share a half-written file) and returns it.
func runnerPath() (string, error) {
	sum := sha256.Sum256(runner.Source)
	dir := filepath.Join(filepath.Dir(paths.DB()), "ext-runner")
	path := filepath.Join(dir, "runner-"+hex.EncodeToString(sum[:6])+".mjs")
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	if err := os.WriteFile(tmp, runner.Source, 0o644); err != nil {
		return "", err
	}
	return path, os.Rename(tmp, path)
}

func (h *Host) node() string {
	if h.d.Node != "" {
		return h.d.Node
	}
	if n := os.Getenv("STACKBOARD_NODE"); n != "" {
		return n
	}
	return "node"
}

// command is the process for rec: its built binary for a Go extension (built now when missing), else
// node on the runner.
func (h *Host) command(rec *record) (*exec.Cmd, error) {
	if rec.m.Runtime == "go" {
		bin := goBin(rec.m.ID)
		if _, err := os.Stat(bin); err != nil {
			if err := goBuild(context.Background(), rec.dir, rec.m.Main, bin); err != nil {
				return nil, err
			}
		}
		return exec.Command(bin), nil
	}
	script, err := runnerPath()
	if err != nil {
		return nil, err
	}
	return exec.Command(h.node(), "--disable-warning=ExperimentalWarning", script), nil
}

// start spawns the extension's process for rec and runs `init` (load main, call register). An error
// carries the stack register threw; the process is gone by then.
func (h *Host) start(rec *record) (*runtime, error) {
	cmd, err := h.command(rec)
	if err != nil {
		return nil, err
	}
	cmd.Env = os.Environ()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("could not start the extension's process: %w", err)
	}
	rt := &runtime{h: h, id: rec.m.ID, name: rec.m.Name, cmd: cmd, out: make(chan []byte, 1024),
		done: make(chan struct{}), logDone: make(chan struct{}), pending: map[int64]chan rpcReply{}, subs: map[string]bool{},
		jobLogs: map[int64]func(string){}, pages: map[string]bool{}, routes: map[string]bool{}, badges: map[string]int{}}
	go rt.writeLoop(stdin)
	go rt.logLoop(stderr)
	go rt.readLoop(stdout)
	go rt.settingsLoop()

	base := h.d.APIBase
	if base == "" {
		base = os.Getenv("STACKBOARD_HOOK_URL")
	}
	if base == "" {
		base = "http://127.0.0.1:8442"
	}
	s := h.settings()
	rt.pushed = s.Doc()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	_, err = rt.call(ctx, "init", map[string]any{"id": rec.m.ID, "dir": rec.dir, "main": rec.m.Main,
		"apiBase": base, "dbPath": paths.DB(), "settings": json.RawMessage(settings.Stringify(s.Doc(), ""))})
	if err != nil {
		if errors.Is(err, errGone) { // died before answering: what it printed is the reason
			<-rt.done
			rt.mu.Lock()
			err = fmt.Errorf("the extension's process exited:\n%s", strings.Join(rt.stderr, "\n"))
			rt.mu.Unlock()
		}
		rt.stop(false)
		h.dropJobs(rt) // a job register made before it threw
		return nil, err
	}
	return rt, nil
}

func (rt *runtime) writeLoop(w io.WriteCloser) {
	defer w.Close()
	for {
		select {
		case line, ok := <-rt.out:
			if !ok {
				return
			}
			if _, err := w.Write(line); err != nil {
				return
			}
		case <-rt.done:
			return
		}
	}
}

func (rt *runtime) logLoop(r io.Reader) {
	defer close(rt.logDone)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		log.Printf("[ext:%s] %s", rt.id, line)
		rt.mu.Lock()
		rt.stderr = append(rt.stderr, line)
		if len(rt.stderr) > 20 {
			rt.stderr = rt.stderr[len(rt.stderr)-20:]
		}
		rt.mu.Unlock()
	}
}

// settingsLoop keeps the runner's settings mirror current for code that reads config() off a timer;
// every call and event also pushes first.
func (rt *runtime) settingsLoop() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			rt.syncSettings(false)
		case <-rt.done:
			return
		}
	}
}

// syncSettings pushes the settings document when it changed since the last push. block=false drops a
// push the queue cannot take (the next one carries the same state).
func (rt *runtime) syncSettings(block bool) {
	doc := rt.h.settings().Doc()
	rt.mu.Lock()
	same := doc == rt.pushed
	if !same {
		rt.pushed = doc
	}
	rt.mu.Unlock()
	if same {
		return
	}
	line := encode(message{Method: "settings", Params: settings.Stringify(doc, "")})
	if block {
		select {
		case rt.out <- line:
		case <-rt.done:
		}
		return
	}
	select {
	case rt.out <- line:
	default:
		rt.mu.Lock()
		rt.pushed = nil // retry on the next tick
		rt.mu.Unlock()
	}
}

func encode(m message) []byte {
	m.JSONRPC = "2.0"
	b, _ := json.Marshal(m)
	return append(b, '\n')
}

func raw(v any) json.RawMessage {
	if v == nil {
		return nil
	}
	if r, ok := v.(json.RawMessage); ok {
		return r
	}
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage("null")
	}
	return b
}

// call sends one request and waits for its reply. A typed extension error (host.httpError) comes back
// as an *api.Error with its code; anything else as a plain error (the v2 internal).
func (rt *runtime) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if method != "init" {
		rt.syncSettings(true)
	}
	ch := make(chan rpcReply, 1)
	rt.mu.Lock()
	rt.nextID++
	id := rt.nextID
	rt.pending[id] = ch
	rt.mu.Unlock()
	defer func() {
		rt.mu.Lock()
		delete(rt.pending, id)
		rt.mu.Unlock()
	}()
	select {
	case rt.out <- encode(message{ID: &id, Method: method, Params: raw(params)}):
	case <-rt.done:
		return nil, errGone
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case r := <-ch:
		return r.result, r.err
	case <-rt.done:
		return nil, errGone
	case <-ctx.Done():
		return nil, fmt.Errorf("the extension did not answer %s in time", method)
	}
}

// callInto is call + decode of the result into dst.
func (rt *runtime) callInto(ctx context.Context, method string, params, dst any) error {
	res, err := rt.call(ctx, method, params)
	if err != nil || dst == nil || len(res) == 0 {
		return err
	}
	return json.Unmarshal(res, dst)
}

// tell sends a notification without waiting (an event: never block the bus on a slow runner).
func (rt *runtime) tell(method string, params any) {
	select {
	case rt.out <- encode(message{Method: method, Params: raw(params)}):
	default:
		log.Printf("[ext:%s] dropped %s: the extension is not reading", rt.id, method)
	}
}

func (rt *runtime) readLoop(r io.Reader) {
	br := bufio.NewReader(r)
	for {
		line, err := br.ReadBytes('\n')
		if len(strings.TrimSpace(string(line))) > 0 {
			var m message
			if jerr := json.Unmarshal(line, &m); jerr != nil {
				log.Printf("[ext:%s] unreadable runner message: %v", rt.id, jerr)
			} else {
				rt.dispatch(m)
			}
		}
		if err != nil {
			break
		}
	}
	select { // Wait closes the pipes: drain stderr first (a crash's last words), unless a child holds it
	case <-rt.logDone:
	case <-time.After(time.Second):
	}
	_ = rt.cmd.Wait()
	rt.mu.Lock()
	stopping := rt.stopping
	tail := strings.Join(rt.stderr, "\n")
	off := rt.offBus
	rt.offBus = nil
	rt.mu.Unlock()
	if off != nil {
		off()
	}
	close(rt.done)
	if !stopping {
		rt.h.crashed(rt, tail)
	}
}

func (rt *runtime) dispatch(m message) {
	if m.Method == "" { // a reply to one of our requests
		if m.ID == nil {
			return
		}
		rt.mu.Lock()
		ch := rt.pending[*m.ID]
		rt.mu.Unlock()
		if ch == nil {
			return
		}
		if m.Error != nil {
			var err error = errors.New(m.Error.Message)
			if m.Error.Data != nil && m.Error.Data.Type != "" {
				err = &api.Error{Code: api.Code(m.Error.Data.Type), Message: m.Error.Message}
			}
			ch <- rpcReply{err: err}
		} else {
			ch <- rpcReply{result: m.Result}
		}
		return
	}
	if m.ID != nil { // a request from the extension: may take a while, never holds up the stream
		id := *m.ID
		go func() {
			res, err := rt.h.serve(rt, m.Method, m.Params)
			reply := message{ID: &id}
			if err != nil {
				reply.Error = &rpcError{Code: -32000, Message: err.Error()}
			} else {
				reply.Result = raw(res)
				if reply.Result == nil {
					reply.Result = json.RawMessage("null")
				}
			}
			select {
			case rt.out <- encode(reply):
			case <-rt.done:
			}
		}()
		return
	}
	// A notification, handled IN ORDER: a notify or a badge a route made lands before its reply.
	rt.h.notified(rt, m.Method, m.Params)
}

// stop unloads: the cleanup register returned runs (graceful), then the process is killed.
func (rt *runtime) stop(graceful bool) {
	rt.mu.Lock()
	if rt.stopping {
		rt.mu.Unlock()
		<-rt.done
		return
	}
	rt.stopping = true
	rt.mu.Unlock()
	if !graceful {
		_ = rt.cmd.Process.Kill()
		<-rt.done
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	_, _ = rt.call(ctx, "unload", nil)
	cancel()
	rt.mu.Lock()
	disabling := rt.disabling
	rt.mu.Unlock()
	if disabling { // not awaited (TS runOnDisable): the switch returns, the process finishes on its own
		go rt.reap(2 * time.Minute)
		return
	}
	rt.reap(2 * time.Second)
}

// reap waits up to grace for the process to exit, then kills it.
func (rt *runtime) reap(grace time.Duration) {
	select {
	case <-rt.done:
	case <-time.After(grace):
		_ = rt.cmd.Process.Kill()
		<-rt.done
	}
}

// disable runs host.onDisable (switch-off and uninstall only), fire-and-forget, before the unload.
func (rt *runtime) disable(ctx context.Context) {
	rt.mu.Lock()
	has := rt.onDisable
	rt.disabling = has
	rt.mu.Unlock()
	if has {
		_, _ = rt.call(ctx, "call.disable", nil)
	}
}

// notified handles a runner notification (in stream order).
func (h *Host) notified(rt *runtime, method string, params json.RawMessage) {
	var p map[string]json.RawMessage
	_ = json.Unmarshal(params, &p)
	s := func(k string) string {
		var v string
		_ = json.Unmarshal(p[k], &v)
		return v
	}
	switch method {
	case "reg":
		h.register(rt, s("kind"), p)
	case "badge":
		var count float64
		_ = json.Unmarshal(p["count"], &count)
		next := 0
		if !math.IsNaN(count) && !math.IsInf(count, 0) && count > 0 {
			next = int(math.Floor(count))
		}
		page := s("pageId")
		rt.mu.Lock()
		changed := rt.badges[page] != next
		if next == 0 {
			delete(rt.badges, page)
		} else {
			rt.badges[page] = next
		}
		rt.mu.Unlock()
		if changed { // only a CHANGE reaches the clients
			h.changed(rt.id)
		}
	case "changed":
		h.changed(rt.id)
	case "notify":
		if h.d.Notify == nil {
			return
		}
		n := Notification{Type: s("type"), Title: s("title"), Once: s("once"), Ext: rt.id}
		if n.Type == "" {
			n.Type = "action_items"
		}
		var task *float64
		_ = json.Unmarshal(p["taskId"], &task)
		if task != nil {
			t := int64(*task)
			n.TaskID = &t
		}
		var fix *Fix
		_ = json.Unmarshal(p["fix"], &fix)
		n.Fix = fix
		h.d.Notify(n)
	case "clearNotify":
		if h.d.ClearNotify != nil {
			h.d.ClearNotify(s("type"), s("once"))
		}
	case "subscribe", "unsubscribe":
		name := s("name")
		rt.mu.Lock()
		if method == "subscribe" {
			rt.subs[name] = true
		} else {
			delete(rt.subs, name)
		}
		install := method == "subscribe" && rt.offBus == nil && !rt.stopping
		rt.mu.Unlock()
		if install {
			off := h.d.Bus.OnAny(func(event string, payload any) { rt.forward(event, payload) })
			rt.mu.Lock()
			rt.offBus = off
			rt.mu.Unlock()
		}
	case "job.log":
		var run int64
		_ = json.Unmarshal(p["run"], &run)
		rt.mu.Lock()
		logf := rt.jobLogs[run]
		rt.mu.Unlock()
		if logf != nil {
			logf(s("msg"))
		}
	case "setConfig":
		var patch json.RawMessage = p["patch"]
		if err := h.setConfig(rt.id, patch, false); err != nil {
			log.Printf("[ext:%s] setConfig: %v", rt.id, err)
		}
	}
}

// forward hands a bus event to a runner that subscribed to it (or to everything).
func (rt *runtime) forward(event string, payload any) {
	rt.mu.Lock()
	want := rt.subs[event] || rt.subs["*"]
	rt.mu.Unlock()
	if !want {
		return
	}
	rt.syncSettings(false)
	rt.tell("event", map[string]any{"name": event, "payload": payload})
}

// register records one `reg` notification.
func (h *Host) register(rt *runtime, kind string, p map[string]json.RawMessage) {
	str := func(k string) string {
		var v string
		_ = json.Unmarshal(p[k], &v)
		return v
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.stopping {
		return
	}
	switch kind {
	case "page":
		rt.pages[str("id")] = true
	case "route":
		rt.routes[str("key")] = true
	case "tool":
		t := toolReg{Name: str("name"), Description: str("description"), Input: map[string]ToolInput{}}
		_ = json.Unmarshal(p["input"], &t.Input)
		if t.Input == nil {
			t.Input = map[string]ToolInput{}
		}
		for i, x := range rt.tools {
			if x.Name == t.Name {
				rt.tools[i] = t
				return
			}
		}
		rt.tools = append(rt.tools, t)
	case "check":
		c := checkReg{ID: str("id"), Label: str("label")}
		for i, x := range rt.checks {
			if x.ID == c.ID {
				rt.checks[i] = c
				return
			}
		}
		rt.checks = append(rt.checks, c)
	case "slot":
		if slot := str("slot"); !slices.Contains(rt.slots, slot) {
			rt.slots = append(rt.slots, slot)
		}
	case "job":
		jobID := str("id")
		key := "ext:" + rt.id + ":" + jobID
		if !slices.Contains(rt.jobs, key) {
			rt.jobs = append(rt.jobs, key)
		}
		if h.d.Jobs != nil {
			h.d.Jobs.Register(key, rt.name+": "+str("name"), str("schedule"), h.jobRunner(rt.id, jobID))
		}
	case "preset":
		var head struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(p["preset"], &head)
		for i, id := range rt.presetIDs {
			if id == head.ID {
				rt.presets[i] = p["preset"]
				return
			}
		}
		rt.presetIDs = append(rt.presetIDs, head.ID)
		rt.presets = append(rt.presets, p["preset"])
	case "cards":
		rt.cards = true
	case "outbound":
		rt.outbound = true
	case "onAcceptReply":
		rt.acceptReply = true
	case "alerts":
		rt.alerts = true
	case "onDisable":
		rt.onDisable = true
	case "onConfig":
		rt.onConfig = true
	case "mcpServer":
		rt.mcpServer = true
	}
}

// jobRunner is the cron body of `ext:<id>:<job>`: whichever process is live for id runs it, its
// log lines streamed back as `job.log`.
func (h *Host) jobRunner(id, jobID string) func(ctx context.Context, logf func(string)) error {
	return func(ctx context.Context, logf func(string)) error {
		rt := h.liveRT(id)
		if rt == nil {
			return errGone
		}
		rt.mu.Lock()
		rt.nextID++
		run := rt.nextID
		rt.jobLogs[run] = logf
		rt.mu.Unlock()
		defer func() {
			rt.mu.Lock()
			delete(rt.jobLogs, run)
			rt.mu.Unlock()
		}()
		_, err := rt.call(ctx, "call.job", map[string]any{"id": jobID, "run": run})
		return err
	}
}

// serve answers a request FROM the extension.
func (h *Host) serve(rt *runtime, method string, params json.RawMessage) (any, error) {
	ctx := context.Background()
	switch method {
	case "proposeActionItems":
		var p struct {
			Ref   string          `json:"ref"`
			Link  *string         `json:"link"`
			Items json.RawMessage `json:"items"`
		}
		_ = json.Unmarshal(params, &p)
		if h.d.ProposeActionItems == nil {
			return nil, errors.New("action items are not available on this host")
		}
		return h.d.ProposeActionItems(ctx, rt.id+":"+p.Ref, p.Link, p.Items)
	case "oneshot":
		var p struct {
			Name      string  `json:"name"`
			System    string  `json:"system"`
			User      string  `json:"user"`
			Role      string  `json:"role"`
			MaxTokens float64 `json:"maxTokens"`
			TimeoutMs float64 `json:"timeoutMs"`
			TaskID    *int64  `json:"taskId"`
		}
		_ = json.Unmarshal(params, &p)
		if p.Role == "" {
			p.Role = "oneshot_easy"
		}
		if h.d.OneShot == nil {
			return map[string]string{"error": "no one-shot model on this host"}, nil
		}
		q := OneShot{AgentID: "ext:" + rt.id + ":" + p.Name, Role: p.Role, System: p.System, User: p.User,
			MaxTokens: int(p.MaxTokens), TimeoutMs: int(p.TimeoutMs)}
		if p.TaskID != nil {
			q.TaskID = *p.TaskID
		}
		text, err := h.d.OneShot(ctx, q)
		if err != nil {
			return map[string]string{"error": err.Error()}, nil
		}
		return map[string]string{"text": text}, nil
	}
	return nil, fmt.Errorf("unknown method %s", method)
}

func (h *Host) changed(id string) {
	h.d.Bus.Emit(bus.ExtensionChanged, bus.ExtensionChangedPayload{ID: id})
}
