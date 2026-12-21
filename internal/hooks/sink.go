package hooks

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/autocompact"
	"github.com/Ppvnx/StackBoard_Server/internal/bgtasks"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/outbound"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/repos"
	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/spawn"
	"github.com/Ppvnx/StackBoard_Server/internal/subagents"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// Notification is a hub row the sink files (createNotification).
type Notification struct {
	TaskID int64
	RunID  int64 // 0 = none
	Type   string
	Title  string
}

// NotificationRef is the row createNotification filed, handed to the judge flow (session_stopped).
type NotificationRef struct {
	ID          int64
	Type, Title string
}

// StopFlow is runSessionStopFlow's entry context: the Judge → lane chain (orchestrator-flows).
type StopFlow struct {
	TaskID                int64
	Cwd                   string
	Launcher              string // claude | codex | agy | pi
	TranscriptPath        string
	RemoteHost            string // the primary workspace's ssh host: the judge reads the transcript there
	HasLiveBackgroundTask bool
	ReadyNotif            *NotificationRef // nil: none filed
	Log                   func(kv ...any)
}

// Trace is one finished turn to send to Langfuse for a harness with no Langfuse hook of its own.
type Trace struct {
	Backend                        string // agy | pi | codex | cursor
	SessionID, TranscriptPath, Cwd string
	Model                          string
	TaskID                         int64
}

// Seams are the sink's calls into subsystems ported elsewhere. Every one is optional: nil skips that
// side effect, exactly as if the subsystem had nothing to do.
type Seams struct {
	// OutboundDeny is directPostDenyReason(cmd, guardedNow(), cwd) (github-outbound's outbound guard):
	// the deny reason for a direct PR comment / Slack post / mail send / Jira write — the scripts the
	// command runs from cwd included — "" to let it run.
	OutboundDeny func(command, cwd string) string
	// InjectDeny is outbound.InjectDenyReasonFor: a TASK session typing into another session, the way
	// around message_session's approval. Task sessions only — `?guard=1` (BBot, chats, aux panes) never
	// asks it. "" lets it run.
	InjectDeny func(command string) string
	// ClaimedMoves is claim.Service.Moves: the API paths the BBot Chat on a Claude session may write on
	// the rows of the cards it claimed — approve and merge included, which the guard otherwise refuses
	// every agent. `?guard=1` only (where chats come in); nil = none.
	ClaimedMoves func(ctx context.Context, session string) []string
	// JiraMCPDeny is jiraMcpDenyReason(tool, guardedNow()): a Jira MCP tool that writes is the same door
	// as a curl to the REST API. "" lets it run.
	JiraMCPDeny func(toolName string) string
	// PR is the PR classifier (the PostToolUse backstop attach). nil: no backstop.
	PR *PRActions
	// Notify is createNotification; nil result = nothing filed (deduped, off).
	Notify func(Notification) *NotificationRef
	// ResolveNotifications is resolveTaskNotifications(taskID, types); nil types reads every unread
	// row of the task (a prompt the user typed).
	ResolveNotifications func(taskID int64, types []string)
	// OnColumnChange is the Jira mirror (lib/jira onColumnChange), called after every move; why is the
	// blocked reason posted as a comment.
	OnColumnChange func(taskID int64, column, why string)
	// TurnEdge is lib/priority noteTurnEdge (a priority refetch).
	TurnEdge func(t *tasks.Task)
	// SessionStopFlow is lib/flows runSessionStopFlow. Awaited, as TS does, with no task lock held.
	SessionStopFlow func(ctx context.Context, f StopFlow)
	// ForceUsageRefresh re-reads every seat NOW (a forced refreshUsageSnapshot), on a rate_limit StopFailure.
	ForceUsageRefresh func()
	// The orchestrator's dispatch (lib/orchestrator_dispatch).
	NoteTurnSucceeded      func(runID int64)
	RecoverFromStopFailure func(taskID, runID int64, errClass string)
	AdvanceIdleWorker      func(taskID, runID int64)
	LaunchReviewer         func(taskID int64)
	// The Meet copilot (lib/meet).
	IsMeetingCopilot     func(taskID int64) bool
	OnMeetingCopilotStop func(taskID int64)
	// ResetTask is /stackboard_clear's reach beyond the sink: the task's aux panes removed and its
	// unread notifications read (badge and push follow), before tasks.Reset drops the rows.
	ResetTask func(taskID int64)
	// github: applyPrLabel, retargetChildPr (fire-and-forget).
	ApplyPRLabel    func(prURL, label string)
	RetargetChildPR func(prURL, repoPath, branch, base string)
	// TraceTurns is the host-side Langfuse send for agy, pi, codex, opencode and cursor (deferred, never throws).
	TraceTurns func(Trace)
}

// Deps is what the sink reads and writes directly: the Wave-2 stores it drives.
type Deps struct {
	DB        *sql.DB
	Bus       *bus.Bus
	Settings  func() settings.Settings
	Tasks     *tasks.Service
	Runs      *runs.Store
	Repos     *repos.Store
	PTY       *pty.Manager
	Queue     *pty.Queue // nil: no message queue
	BgTasks   *bgtasks.Store
	Subagents *subagents.Store
	Cache     *autocompact.Cache
	// LogPath is hooks.jsonl (rotated to .1 past 8 MB). "" = no log.
	LogPath string
	Seams
}

// Sink is POST /api/agent-hooks/{event}.
type Sink struct {
	d   Deps
	log hookLog

	mu         sync.Mutex
	taskLocks  map[int64]*sync.Mutex
	codexIDs   map[int64]string
	codexOrder []int64
	parked     map[int64][]byte // run → the Stop it parked on (bgpid.go)
}

// New returns the sink.
func New(d Deps) *Sink {
	if d.Bus == nil {
		d.Bus = bus.Default
	}
	return &Sink{d: d, log: hookLog{path: d.LogPath}, taskLocks: map[int64]*sync.Mutex{}, codexIDs: map[int64]string{},
		parked: map[int64][]byte{}}
}

// Register mounts POST /api/agent-hooks/{event}. It always answers 200: a hook never fails a turn.
func (h *Sink) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/agent-hooks/{event}", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		// curl gives up after 10 s, but the work goes on (the judge finishes, lanes still move):
		// nothing here may hang off the request's cancellation.
		out := h.Handle(context.WithoutCancel(r.Context()), r.PathValue("event"), r.URL.Query(), body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(out)
	})
}

// ── responses: a grep contract, so compact and exact ─────────────────────────

func okResponse(event string) []byte {
	if event == "PreToolUse" {
		return []byte(`{"ok":true,"decision":"allow"}`)
	}
	return []byte(`{"ok":true}`)
}

var okOnly = []byte(`{"ok":true}`)

// denyJSON is preToolUseDeny(reason): Claude Code's PreToolUse deny. The hook command relays stdout
// only when it contains hookSpecificOutput.
func denyJSON(reason string) []byte {
	type out struct {
		HookEventName            string `json:"hookEventName"`
		PermissionDecision       string `json:"permissionDecision"`
		PermissionDecisionReason string `json:"permissionDecisionReason"`
	}
	b, _ := marshalJS(struct {
		HookSpecificOutput out `json:"hookSpecificOutput"`
	}{out{"PreToolUse", "deny", reason}})
	return b
}

// blockJSON is the PreCompact block; the hook relays it only on the literal `"decision":"block"`.
func blockJSON(reason string) []byte {
	b, _ := marshalJS(struct {
		Decision string `json:"decision"`
		Reason   string `json:"reason"`
	}{"block", reason})
	return b
}

// ── state ───────────────────────────────────────────────────────────────────

// lockTask serializes one task's hooks: Node ran each hook's synchronous sections atomically, and two
// hooks of one run interleave (parallel tools). ponytail: one mutex per task, never freed — a handful
// of bytes per task ever hooked; sweep them if that ever matters.
func (h *Sink) lockTask(taskID int64) func() {
	h.mu.Lock()
	m := h.taskLocks[taskID]
	if m == nil {
		m = &sync.Mutex{}
		h.taskLocks[taskID] = m
	}
	h.mu.Unlock()
	m.Lock()
	var once sync.Once
	return func() { once.Do(m.Unlock) }
}

// rememberCodexSession keeps the last Codex session id per run (capped at 1000) and returns the
// previous one ("" = none): Codex /clear starts a new session id inside the same run.
func (h *Sink) rememberCodexSession(runID int64, sessionID string) string {
	if runID == 0 || sessionID == "" {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	prev, had := h.codexIDs[runID]
	if !had {
		h.codexOrder = append(h.codexOrder, runID)
	}
	h.codexIDs[runID] = sessionID
	if len(h.codexOrder) > 1000 {
		delete(h.codexIDs, h.codexOrder[0])
		h.codexOrder = h.codexOrder[1:]
	}
	return prev
}

// agentStates are the columns a mark_* MCP tool may put a task in. Never `blocked`: that lane is the
// USER's — its reason is posted on the Jira ticket, and an agent's would be an unapproved comment (#4820).
var agentStates = []string{"awaiting_user_action", "awaiting_feedback", "in_review", "in_testing", "pending_done", "obsolete"}

// waitingTypes are the "agent is waiting on you" rows a user act resolves.
var waitingTypes = []string{"session_stopped", "ask_user_question", "compacted", "session_crashed"}

var (
	numericRun = regexp.MustCompile(`^\d+$`)
	prURLRe    = regexp.MustCompile(`https?://github\.com/[^/\s]+/[^/\s]+/pull/\d+`)
	runURLRe   = regexp.MustCompile(`https?://github\.com/[^/\s]+/[^/\s]+/actions/runs/\d+`)
	runIDRe    = regexp.MustCompile(`/runs/(\d+)`)
)

// ── the handler ─────────────────────────────────────────────────────────────

// hook is one request's working state.
type hook struct {
	*Sink
	ctx     context.Context
	event   string
	p       *payload
	task    *tasks.Task
	runID   int64 // 0 = no run
	hookRun *runs.Run
	backend string
}

// Handle runs one hook event and returns the response bytes. The order is the TS route's, step for
// step: later steps read state earlier ones wrote.
func (h *Sink) Handle(ctx context.Context, event string, q url.Values, body []byte) []byte {
	p, ok := parsePayload(body)
	if !ok {
		return okResponse(event)
	}
	normalizeAgy(p)
	// Codex's Escape fires Interrupt instead of Stop: an aborted Stop, as pi's — idle, nothing to judge.
	if event == "Interrupt" {
		event = "Stop"
		p.set("aborted", true)
	}

	toolName := p.str("tool_name")
	toolInput := object(p.raw["tool_input"])
	command, _ := strOf(toolInput["command"])

	// `?guard=1`: a non-task session (aux, chat) wants only the outbound guard. Never fall
	// through to the cwd lookup — a chat in a repo root would resolve to a task and move it.
	// Codex's own memory-consolidation agent is one too: it runs with the session's env (so its
	// hooks post to the run) but none of it is the session's — its prompt, turn or resume key.
	if q.Has("guard") || codexMemoryAgent(p.str("cwd")) {
		reason := ""
		switch {
		case event != "PreToolUse":
		case toolName == "Bash":
			if h.d.OutboundDeny != nil {
				cmd := command
				if h.d.ClaimedMoves != nil {
					cmd = outbound.Except(cmd, h.d.ClaimedMoves(ctx, p.str("session_id")))
				}
				reason = h.d.OutboundDeny(cmd, p.str("cwd"))
			}
		case h.d.JiraMCPDeny != nil:
			reason = h.d.JiraMCPDeny(toolName)
		}
		if reason != "" {
			return denyJSON(reason)
		}
		return okOnly
	}

	// Route by the run stamped into the hook URL at spawn; cwd is the legacy fallback (ambiguous when
	// tasks share a repo root).
	cwd := p.str("cwd")
	var stamped int64
	var stampedRun *runs.Run
	if v := q.Get("run"); numericRun.MatchString(v) {
		stamped, _ = strconv.ParseInt(v, 10, 64)
		stampedRun, _ = h.d.Runs.Get(stamped)
	}
	x := &hook{Sink: h, ctx: ctx, event: event, p: p}
	if stampedRun != nil {
		x.task, _ = h.d.Tasks.Get(ctx, stampedRun.TaskID)
		x.runID = stampedRun.ID
	} else if cwd != "" {
		x.task, _ = h.d.Tasks.GetByCwd(ctx, cwd)
		if x.task != nil {
			x.runID = h.d.PTY.LiveRunIDForTask(x.task.ID)
		}
	}
	run := any(nil)
	if stamped != 0 {
		run = stamped
	}
	h.log.write("event", event, "tool", optStr(toolName), "cwd", optStr(cwd), "run", run, "payloadKeys", p.keys)
	if x.task == nil {
		h.log.write("event", event, "tool", optStr(toolName), "cwd", optStr(cwd), "run", run, "miss", "no task")
		return okResponse(event)
	}
	unlock := h.lockTask(x.task.ID)
	defer unlock()
	x.reload() // what a hook we waited on wrote
	h.log.write("event", event, "tool", optStr(toolName), "cwd", optStr(cwd), "run", optID(x.runID), "taskId", x.task.ID, "column", x.task.ColumnID)
	return x.run(toolName, toolInput, command, cwd, unlock)
}

// codexMemoryAgent: a hook from $CODEX_HOME/memories, where Codex runs its memory agent.
func codexMemoryAgent(cwd string) bool {
	home := strings.TrimSpace(os.Getenv("CODEX_HOME"))
	if home == "" {
		home = filepath.Join(paths.Home(), ".codex")
	}
	return cwd != "" && filepath.Clean(cwd) == filepath.Join(home, "memories")
}

func optStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func optID(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

// normalizeAgy maps the Antigravity CLI's field names onto Claude's.
func normalizeAgy(p *payload) {
	if c := p.str("conversationId"); c != "" && p.str("session_id") == "" {
		p.set("session_id", c)
	}
	if t := p.str("transcriptPath"); t != "" && p.str("transcript_path") == "" {
		p.set("transcript_path", t)
	}
	if p.str("cwd") == "" {
		var ws []any
		if json.Unmarshal(p.raw["workspacePaths"], &ws) == nil && len(ws) > 0 {
			p.set("cwd", ws[0])
		}
	}
	if u := p.str("lastUserInput"); u != "" && p.str("prompt") == "" {
		p.set("prompt", u)
	}
	call := object(p.raw["toolCall"])
	if call == nil || p.str("tool_name") != "" {
		return
	}
	name, _ := strOf(call["name"])
	args := object(call["args"])
	switch name {
	case "run_command":
		cmd, _ := strOf(args["CommandLine"])
		p.set("tool_name", "Bash")
		in := map[string]any{"command": cmd}
		if bg, _ := strOf(object(p.raw["tool_response"])["backgroundTaskId"]); bg != "" { // the hook saw it go async
			in["run_in_background"] = true
		}
		p.set("tool_input", in)
	case "ask_question":
		p.set("tool_name", "AskUserQuestion")
		in := map[string]any{}
		if q, ok := args["questions"]; ok {
			in["questions"] = claudeQuestions(q)
		}
		p.set("tool_input", in)
	default:
		if _, ok := call["name"]; ok {
			p.raw["tool_name"] = call["name"]
			if !slices.Contains(p.keys, "tool_name") {
				p.keys = append(p.keys, "tool_name")
			}
		}
	}
}

// claudeQuestions is a question tool's `questions` in Claude's AskUserQuestion shape, every question
// with a multiSelect (the client crashes without one) and options [{label}]. agy's ask_question sends
// them JSON-encoded once more, each `{question, options: ["text"], is_multi_select}`; Grok's
// AskQuestion `{prompt, options: [{id, label}], allow_multiple}`, its own `{question, options: [{label}],
// multi_select}`. Anything that does not parse is passed through as it came.
func claudeQuestions(raw json.RawMessage) any {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		raw = json.RawMessage(s)
	}
	var qs []map[string]any
	if json.Unmarshal(raw, &qs) != nil {
		return raw
	}
	multiKeys := []string{"is_multi_select", "multi_select", "allow_multiple", "allowMultiple"}
	out := make([]map[string]any, 0, len(qs))
	for _, q := range qs {
		c := map[string]any{}
		for k, v := range q {
			if k != "options" && k != "prompt" && !slices.Contains(multiKeys, k) {
				c[k] = v
			}
		}
		if _, ok := c["question"]; !ok {
			if p, ok := q["prompt"]; ok {
				c["question"] = p
			}
		}
		multi := false
		for _, k := range append(multiKeys, "multiSelect") {
			if m, ok := q[k].(bool); ok {
				multi = m
			}
		}
		c["multiSelect"] = multi
		opts := []map[string]any{}
		if arr, ok := q["options"].([]any); ok {
			for _, o := range arr {
				switch v := o.(type) {
				case string:
					opts = append(opts, map[string]any{"label": v})
				case map[string]any:
					if _, ok := v["label"]; !ok && v["text"] != nil {
						v["label"] = v["text"]
					}
					opts = append(opts, v)
				}
			}
		}
		c["options"] = opts
		out = append(out, c)
	}
	return out
}

// bgEntry is one Stop background_tasks[] entry.
type bgEntry struct {
	id, typ, status, command, description string
	hasCommand                            bool // `command ?? description`: an absent command falls through, "" does not
	pid                                   int  // Codex's and Cursor's (bgpid.go)
}

// background is payload.background_tasks: ok false when the field is absent or not an array —
// ABSENT IS NOT EMPTY (Codex, an older Claude Code).
func background(p *payload) ([]bgEntry, bool) {
	var arr []map[string]json.RawMessage
	raw := p.raw["background_tasks"]
	if len(raw) == 0 || raw[0] != '[' || json.Unmarshal(raw, &arr) != nil {
		return nil, false
	}
	out := make([]bgEntry, 0, len(arr))
	for _, m := range arr {
		e := bgEntry{}
		e.id, _ = strOf(m["id"])
		e.typ, _ = strOf(m["type"])
		e.status, _ = strOf(m["status"])
		e.command, _ = strOf(m["command"])
		e.description, _ = strOf(m["description"])
		e.hasCommand = len(m["command"]) > 0 && string(m["command"]) != "null"
		_ = json.Unmarshal(m["pid"], &e.pid)
		out = append(out, e)
	}
	return out, true
}

// dropBgBefore drops a background_tasks entry whose started_at (agy's, read off a transcript that a
// resume reopens) predates this run: agy's exit killed it and wrote no end. Claude's carry none.
func dropBgBefore(p *payload, since int64) {
	var arr []map[string]json.RawMessage
	if json.Unmarshal(p.raw["background_tasks"], &arr) != nil || arr == nil {
		return
	}
	kept := []map[string]json.RawMessage{}
	for _, e := range arr {
		var at float64
		if json.Unmarshal(e["started_at"], &at) == nil && int64(at) < since {
			continue
		}
		kept = append(kept, e)
	}
	if len(kept) < len(arr) {
		p.set("background_tasks", kept)
	}
}

func terminalBg(status string) bool {
	return status == "completed" || status == "killed" || status == "failed"
}

// hasLiveBackgroundTask: any non-terminal entry that is real work — a `monitor` is armed for the
// session's whole life and is not.
func hasLiveBackgroundTask(p *payload) bool {
	bg, _ := background(p)
	for _, t := range bg {
		if !terminalBg(t.status) && t.typ != "monitor" {
			return true
		}
	}
	return false
}

func bgTestingRunning(p *payload, res []*regexp.Regexp) bool {
	bg, _ := background(p)
	for _, t := range bg {
		if terminalBg(t.status) {
			continue
		}
		cmd := t.command
		if !t.hasCommand {
			cmd = t.description
		}
		if anyMatch(cmd, res) {
			return true
		}
	}
	return false
}

// compileRegexes compiles user patterns case-insensitively; an invalid one (RE2 refuses lookaround
// and backreferences a JS regex has) is skipped, as TS skips an invalid one.
func compileRegexes(patterns []string) []*regexp.Regexp {
	var out []*regexp.Regexp
	for _, p := range patterns {
		if re, err := regexp.Compile("(?i)" + p); err == nil {
			out = append(out, re)
		}
	}
	return out
}

func anyMatch(text string, res []*regexp.Regexp) bool {
	for _, re := range res {
		if re.MatchString(text) {
			return true
		}
	}
	return false
}

// bashOutput is the Bash tool_response's text: stdout, stderr, output, content (each when a string).
func bashOutput(resp map[string]json.RawMessage) string {
	var parts []string
	for _, k := range []string{"stdout", "stderr", "output", "content"} {
		if s, ok := strOf(resp[k]); ok {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "\n")
}

// bashFailed: a numeric exit_code that is not 0, else is_error === true.
func bashFailed(resp map[string]json.RawMessage) bool {
	if resp == nil {
		return false
	}
	var code any
	if json.Unmarshal(resp["exit_code"], &code) == nil {
		if n, ok := code.(float64); ok {
			return n != 0
		}
	}
	return string(resp["is_error"]) == "true"
}

func (x *hook) settings() settings.Settings { return x.d.Settings() }

// transition is moveTask + the Jira mirror (fire-and-forget).
func (x *hook) transition(column, why string) {
	if _, err := x.d.Tasks.Move(x.ctx, x.task.ID, column); err != nil {
		log.Printf("[agent-hooks] move task %d → %s: %v", x.task.ID, column, err)
	}
	if x.d.OnColumnChange != nil {
		go x.d.OnColumnChange(x.task.ID, column, why)
	}
}

// autoTransition is a deterministic hook-rule move, recorded as source "auto" (the "Auto:" badge).
func (x *hook) autoTransition(column, reason string) {
	_ = x.d.Tasks.RecordVerdict(x.ctx, x.task.ID, column, reason, "auto")
	x.transition(column, "")
}

func (x *hook) reload() {
	if t, _ := x.d.Tasks.Get(x.ctx, x.task.ID); t != nil {
		x.task = t
	}
}

func (x *hook) notify(typ, title string, withRun bool) *NotificationRef {
	if x.d.Notify == nil {
		return nil
	}
	n := Notification{TaskID: x.task.ID, Type: typ, Title: title}
	if withRun {
		n.RunID = x.runID
	}
	return x.d.Notify(n)
}

func (x *hook) resolve(types []string) {
	if x.d.ResolveNotifications != nil {
		x.d.ResolveNotifications(x.task.ID, types)
	}
}

func (x *hook) copilot() bool { return x.d.IsMeetingCopilot != nil && x.d.IsMeetingCopilot(x.task.ID) }

// sessionName is the display name the per-turn pings carry.
func (x *hook) sessionName() string {
	if t := jsTrim(x.p.str("session_title")); t != "" {
		return t
	}
	// Only Claude's resume key is a title; every other harness's is a conversation UUID.
	if x.backend == "claude" && x.task.ClaudeSessionID != nil && *x.task.ClaudeSessionID != "" {
		return *x.task.ClaudeSessionID
	}
	if x.backend != "claude" && x.backend != "" {
		if t := tasks.SessionTitleFor(x.task); t != "" {
			return t
		}
	}
	if x.task.JiraKey != "" {
		return x.task.JiraKey
	}
	return "Session"
}

func (x *hook) claudeSessionID() string {
	if x.task.ClaudeSessionID == nil {
		return ""
	}
	return *x.task.ClaudeSessionID
}

func (x *hook) resolveBackend() string {
	as, err := agents.ParseSettings(settings.Stringify(x.settings().Doc(), ""))
	if err != nil {
		return "claude"
	}
	name := ""
	if x.task.LastLaunchedWith != nil {
		name = *x.task.LastLaunchedWith
	} else if x.task.LauncherName != nil {
		name = *x.task.LauncherName
	}
	return agents.LauncherKind(as.ResolveLauncher(name).Type)
}

var lifecycle = map[string]bool{"SessionStart": true, "SessionEnd": true, "PreCompact": true, "PostCompact": true}

func (x *hook) run(toolName string, toolInput map[string]json.RawMessage, command, cwd string, unlock func()) []byte {
	ctx, p, event, task := x.ctx, x.p, x.event, x.task

	// A subagent's start/stop records it and nothing else: it is not the session's turn. Only a TYPED
	// agent is one the session spawned (Claude Code's internal ones send a typeless SubagentStop).
	// Codex stamps a subagent's own prompt with its agent_id: that is not the user typing.
	if event == "UserPromptSubmit" && p.str("agent_id") != "" {
		return okOnly
	}
	if event == "SubagentStart" || event == "SubagentStop" {
		id, typ := p.str("agent_id"), p.str("agent_type")
		path := p.str("agent_transcript_path")
		// Claude's SubagentStart names no transcript: it is derived from the parent's. Codex's is only on
		// its SubagentStop (a rollout of its own); an explicit "" keeps what was recorded.
		if !p.has("agent_transcript_path") && x.resolveBackend() == "claude" {
			path = subagents.TranscriptPath(p.str("transcript_path"), id)
		}
		if id != "" && typ != "" {
			x.d.Subagents.Record(task.ID, id, typ, event == "SubagentStop", path)
		} else if id != "" && event == "SubagentStop" { // a typeless stop ends only one already recorded (agy's wake)
			if a, _ := x.d.Subagents.Get(task.ID, id); a != nil {
				x.d.Subagents.Record(task.ID, id, "", true, path)
			}
		}
		return okOnly
	}

	// /stackboard_clear that got past the PTY (Claude's TUI submits a Tab-completed one itself):
	// blocked before anything records it as a prompt, so the model never sees it.
	if event == "UserPromptSubmit" && pty.IsStackboardClear(p.str("prompt")) {
		msg, _ := x.resetTask()
		return blockJSON(msg)
	}

	x.backend = x.resolveBackend()
	backend := x.backend

	// agy, pi, codex, opencode and cursor have no Langfuse hook: the host sends their finished turns, off the response.
	if (event == "Stop" || event == "SessionEnd") && backend != "claude" && x.d.TraceTurns != nil {
		go x.d.TraceTurns(Trace{Backend: backend, SessionID: p.str("session_id"), TranscriptPath: p.str("transcript_path"),
			Cwd: cwd, Model: p.str("modelName"), TaskID: task.ID})
	}

	// The resume key: Claude's session title, the others' session id.
	var resumeKey string
	if backend != "claude" {
		if p.has("session_id") && string(p.raw["session_id"]) != "null" {
			resumeKey = jsTrim(p.str("session_id"))
		} else {
			resumeKey = jsTrim(p.str("conversationId"))
		}
	} else {
		resumeKey = jsTrim(p.str("session_title"))
	}
	idCleared := false
	if backend == "codex" && event == "SessionStart" {
		prior := x.rememberCodexSession(x.runID, resumeKey)
		// Codex names its clear (source "clear", handled with Claude's); a fork or a resume into another
		// thread changes the id too and is not one. Only a Codex sending no source is read off the id.
		idCleared = !p.has("source") && prior != "" && resumeKey != "" && resumeKey != prior
	}
	if x.runID != 0 { // the stamped run (or the live one), read under the task lock
		x.hookRun, _ = x.d.Runs.Get(x.runID)
	}
	hookRun := x.hookRun
	if hookRun != nil {
		dropBgBefore(p, hookRun.StartedAt)
	}
	sessionID := p.str("session_id")
	// agy fires SessionStart only when a conversation STARTS (a resume fires none), so one on a run
	// already in another conversation is a /clear or /new — one picked off the slash menu too, which
	// the PTY never sees typed. Once: a typed /clear already marked the run.
	if backend == "agy" && event == "SessionStart" && hookRun != nil && hookRun.ClearedAt == nil && sessionID != "" &&
		deref(hookRun.ClaudeSessionID) != "" && deref(hookRun.ClaudeSessionID) != sessionID {
		idCleared = true
	}
	// A /clear mark rides into a resume on the assumption it reopens the empty stub; a resume that
	// lands on ANOTHER conversation has history.
	if event == "SessionStart" && p.str("source") == "resume" && hookRun != nil && hookRun.ClearedAt != nil && sessionID != "" {
		if cleared, _ := x.d.Runs.ClearedSessionID(*hookRun); sessionID != cleared {
			_ = x.d.Runs.ClearResetMarkers(hookRun.ID)
		}
	}
	if hookRun != nil && sessionID != "" && (hookRun.ClaudeSessionID == nil || *hookRun.ClaudeSessionID != sessionID) {
		_ = x.d.Runs.SetClaudeSessionID(hookRun.ID, sessionID)
	}
	role := ""
	if hookRun != nil {
		role = hookRun.RoleOr()
	}
	if resumeKey != "" && resumeKey != x.claudeSessionID() && !runs.IsTransientRole(role) {
		key := resumeKey
		_ = x.d.Tasks.SetClaudeSessionID(ctx, task.ID, &key)
		// A /rename (or a first title): this session is the latest holder, so the name is its alone.
		if backend == "claude" {
			x.sweepTitles(resumeKey)
		}
	}

	// Codex's and Cursor's Stop carries no list: the host keeps it by pid (bgpid.go).
	if event == "Stop" && x.runID != 0 && !p.has("background_tasks") && (backend == "codex" || backend == "cursor") {
		p.set("background_tasks", x.pidBackground())
	}
	liveBg := hasLiveBackgroundTask(p)
	isChild := spawn.IsOrchestratorChild(task.Orchestrator)

	// The working heartbeat: every non-lifecycle hook is the agent mid-turn; Stop/StopFailure end it
	// unless a live background task holds it.
	if x.runID != 0 && !lifecycle[event] {
		turnEnded := event == "Stop" || event == "StopFailure"
		stillWorking := !turnEnded || liveBg
		// A subagent's tool hook while the session is parked on a background task is that background
		// work (a Workflow's agents fire hundreds), not the session's turn.
		bgSubagentHook := p.str("agent_id") != "" && x.d.Queue != nil && x.d.Queue.ParkedOnBgTask(x.runID)
		wasParked := x.d.Tasks.AwaitingPermission(x.runID) // first: MarkRunWorking clears it
		turnEdge := x.d.Tasks.MarkRunWorking(ctx, x.runID, stillWorking)
		// Codex asks through its own PermissionRequest event; Claude through a Notification.
		permission := event == "PermissionRequest" || event == "Notification" && p.str("notification_type") == "permission_prompt"
		if permission {
			x.d.Tasks.MarkRunAwaitingPermission(x.runID)
		}
		// ponytail: the marker is per RUN, so a parallel subagent's hook un-parks early.
		if dispatcherOwned := isChild || (hookRun != nil && hookRun.Role != nil); !dispatcherOwned {
			if permission && task.ColumnID == "in_progress" {
				x.autoTransition("awaiting_feedback", "permission prompt")
				x.reload()
			} else if wasParked && !permission && event != "Notification" && task.ColumnID == "awaiting_feedback" {
				x.log.write("event", event, "taskId", task.ID, "transition", "awaiting_feedback → in_progress (permission answered)")
				x.transition("in_progress", "")
				x.reload()
			}
			task = x.task
		}
		if !bgSubagentHook {
			_ = x.d.Runs.Touch(x.runID)
			if x.d.Cache != nil {
				x.d.Cache.MarkActive(x.runID, task.ID)
			}
		}
		if turnEdge && x.d.TurnEdge != nil {
			x.d.TurnEdge(task)
		}
	}

	// A user abort (an Escape in pi, Codex or agy): the run is idle already; nothing to judge or announce.
	if event == "Stop" && p.isTrue("aborted") {
		return okOnly
	}

	if event == "Stop" && x.runID != 0 {
		_ = x.d.Runs.SetBgTask(x.runID, liveBg)
		x.rememberParked(x.runID, liveBg, p)
		if backend == "claude" {
			if ttl := autocompact.LastCacheTTL(p.str("transcript_path")); ttl != "" {
				_ = x.d.Runs.SetCacheTTL(x.runID, ttl)
			}
		}
		if backend == "codex" {
			if n, ok := codexContextTokens(p.str("transcript_path")); ok && x.d.Runs.SetContextTokens(x.runID, n) == nil && x.d.Cache != nil {
				x.d.Cache.NudgeRunMeta(x.runID, task.ID)
			}
		}
		if x.d.NoteTurnSucceeded != nil {
			x.d.NoteTurnSucceeded(x.runID)
		}
	}

	// StopFailure fires INSTEAD of Stop on an API error: the orchestrator retries or escalates.
	if event == "StopFailure" && x.runID != 0 {
		x.log.write("event", event, "taskId", task.ID, "error", optStr(p.str("error")), "detail", optStr(p.str("error_details")))
		errClass := "unknown"
		if p.has("error") {
			if e := jsTrim(p.str("error")); e != "" {
				errClass = e
			}
		}
		// A usage limit: re-read the seats now, so a waterfall fails over on this turn rather than on a
		// cron reading up to ~20 min stale (the 10-min cron plus the 10-min per-token cache).
		if errClass == "rate_limit" && x.d.ForceUsageRefresh != nil {
			x.d.ForceUsageRefresh()
		}
		if x.d.RecoverFromStopFailure != nil {
			x.d.RecoverFromStopFailure(task.ID, x.runID, errClass)
		}
		// Anyone else's dead turn is the user's move, as an idle Stop is — and nothing else says so:
		// StopFailure carries no background_tasks list, so a long-lived background shell (a dev server, a
		// headless Chrome) reads to the queue as a wait and to the stuck-bg sweep as nothing, for good.
		if r, _ := x.d.Runs.Get(x.runID); !isChild && (r == nil || r.Role == nil) {
			x.notify("session_crashed", "Session "+x.sessionName()+" Stopped — API error ("+errClass+")", true)
		}
	}

	// A /goal (or the meeting copilot) keeps the session working across turns: its Stops are not
	// "waiting on you" — no ping, no judge, no in_testing revert.
	goalDriving := event == "Stop" && (x.copilot() || hasActiveUnmetGoal(p.str("transcript_path")))
	if event == "Stop" && x.copilot() && x.d.OnMeetingCopilotStop != nil {
		x.d.OnMeetingCopilotStop(task.ID)
	}

	// Orchestrator sessions (a child card, or any run with a role) never see the judge.
	isOrchSession := isChild
	if !isOrchSession && x.runID != 0 {
		if r, _ := x.d.Runs.Get(x.runID); r != nil && r.Role != nil {
			isOrchSession = true
		}
	}

	// The idle Stop: run.idle, and the per-turn "ready" ping (none for a zero-human child card).
	var readyNotif *NotificationRef
	if event == "Stop" && !liveBg && !goalDriving {
		if x.runID != 0 {
			x.d.Bus.Emit(bus.RunIdle, bus.RunRef{RunID: x.runID, TaskID: task.ID})
		}
		if !isChild {
			readyNotif = x.notify("session_stopped", "Session "+x.sessionName()+" Stopped", true)
		}
	}

	s := x.settings()
	reviews := compileRegexes(asStrings(s.Lookup("detect", "review_command_patterns")))
	testings := compileRegexes(asStrings(s.Lookup("detect", "testing_command_patterns")))

	if event == "PreToolUse" && toolName == "Bash" {
		// The audit trail: every Bash command, minus the whitelisted read-only noise.
		if logCmd, ok := FilterCommandForLog(command, asStrings(s.Lookup("tool_logging", "command_whitelist"))); ok {
			session := jsTrim(p.str("session_title"))
			if session == "" {
				session = x.claudeSessionID()
			}
			if session == "" {
				session = task.JiraKey
			}
			tc := tasks.ToolCall{TaskID: &task.ID, Session: &session, Tool: "Bash", Command: &logCmd}
			if x.runID != 0 {
				tc.RunID = &x.runID
			}
			if p.has("cwd") {
				tc.Cwd = &cwd
			}
			x.d.Tasks.RecordToolCall(ctx, tc)
		}
		// Agent-authored PR comments, Slack posts and mail go through the review queues.
		if x.d.OutboundDeny != nil {
			if reason := x.d.OutboundDeny(command, cwd); reason != "" {
				return denyJSON(reason)
			}
		}
		if x.d.InjectDeny != nil {
			if reason := x.d.InjectDeny(command); reason != "" {
				return denyJSON(reason)
			}
		}
		// PR creation → In Review / a test command → In Testing, at INTENT (before it runs).
		if anyMatch(command, reviews) && task.ColumnID != "in_review" {
			x.autoTransition("in_review", "pr command: "+slice16(command, 60))
		} else if anyMatch(command, testings) && task.ColumnID != "in_testing" {
			x.autoTransition("in_testing", "testing starting: "+slice16(command, 60))
		}
	}

	// A write to a document the user has not switched to "write" (Bash curl or a doc-surface MCP tool).
	if event == "PreToolUse" {
		// A Jira MCP tool that writes (`createJiraIssue`, `editJiraIssue`, …) — the same door as a curl
		// to the REST API, so the same deny.
		if x.d.JiraMCPDeny != nil {
			if deny := x.d.JiraMCPDeny(toolName); deny != "" {
				return denyJSON(deny)
			}
		}
		if deny, _ := x.d.Tasks.DocWriteDenyReason(ctx, task.ID, toolName, p.raw["tool_input"], cwd); deny != "" {
			return denyJSON(deny)
		}
	}

	if event == "PreToolUse" && toolName == "AskUserQuestion" {
		// The question is persisted BEFORE the notification, so whatever the notification wakes reads it.
		if q, ok := toolInput["questions"]; x.runID != 0 && ok && truthy(q) {
			_ = x.d.Runs.SetPendingQuestion(x.runID, jsonText(p.raw["tool_input"]))
		}
		x.notify("ask_user_question", "Session "+x.sessionName()+" Asked A Question", true)
		if task.ColumnID == "in_progress" {
			log.Printf("[agent-hooks] task %d → awaiting_feedback", task.ID)
			x.autoTransition("awaiting_feedback", "AskUserQuestion invoked")
		}
	}

	// A stage its DISPATCHER owns: no "the user acted" signal below may move an orchestrator child.
	stageGated := isChild && slices.Contains([]string{"in_review", "pending_done", "awaiting_user_action", "awaiting_feedback"}, task.ColumnID)

	if event == "UserPromptSubmit" {
		prompt := p.strp("prompt")
		x.d.BgTasks.SettleFromPrompt(task.ID, deref(prompt))
		// A programmatic kickoff is not the user: display only, no typed-by-the-user side effect.
		if x.runID != 0 && x.d.Queue != nil && x.d.Queue.ConsumeKickoffPrompt(x.runID, deref(prompt)) {
			_, _ = x.d.Tasks.RecordUserPrompt(ctx, task.ID, prompt, true)
			x.log.write("event", event, "taskId", task.ID, "transition", "programmatic kickoff — skipped")
			return okOnly
		}
		counted, _ := x.d.Tasks.RecordUserPrompt(ctx, task.ID, prompt, false)
		if counted && x.runID != 0 {
			_ = x.d.Runs.ClearBgWait(x.runID)
		}
		if x.runID != 0 {
			_ = x.d.Runs.ClearResetMarkers(x.runID)
			_ = x.d.Runs.ClearPendingQuestion(x.runID)
		}
		if counted {
			x.resolve(nil) // the user replied: every unread row of the card has been seen
		} else {
			x.resolve(waitingTypes)
		}
		if task.ColumnID != "in_progress" && !stageGated && !x.copilot() {
			x.log.write("event", event, "taskId", task.ID, "transition", task.ColumnID+" → in_progress")
			x.transition("in_progress", "")
		}
	}

	// The AskUserQuestion answer: un-park at once (the same gate a typed reply gets).
	if event == "PostToolUse" && toolName == "AskUserQuestion" {
		x.resolve(waitingTypes)
		if x.runID != 0 {
			_ = x.d.Runs.ClearPendingQuestion(x.runID)
		}
		if task.ColumnID != "in_progress" && !stageGated && !x.copilot() {
			x.log.write("event", event, "taskId", task.ID, "transition", task.ColumnID+" → in_progress")
			x.transition("in_progress", "")
		}
	}

	resp := object(p.raw["tool_response"])

	// The documents this call CHANGED: the url off its input plus its own response (reads are not
	// recorded). One classifier with the PreToolUse deny.
	if event == "PostToolUse" && tasks.IsDocWrite(toolName, p.raw["tool_input"]) {
		input := jsonText(p.raw["tool_input"])
		answer := bashOutput(resp)
		if answer == "" {
			answer = jsonText(p.raw["tool_response"])
		}
		for _, u := range tasks.WrittenDocURLs(toolName, input, answer) {
			_, _ = x.d.Tasks.RecordDocument(ctx, task.ID, u)
		}
	}

	if event == "PostToolUse" && toolName == "Bash" {
		x.postBash(command, cwd, toolInput, resp, testings)
	}

	// Stop's list is the only place a background task's COMPLETION is observable.
	if bg, isArray := background(p); event == "Stop" && isArray {
		live := make([]bgtasks.Live, 0, len(bg))
		for _, e := range bg {
			live = append(live, bgtasks.Live{ID: e.id, Type: e.typ, Status: e.status, Command: e.command, Description: e.description, Pid: e.pid})
		}
		x.d.BgTasks.Reconcile(task.ID, live, cwd)
	}

	// In Testing holds across turns while a background test runs, or while the agent pinned it.
	if event == "Stop" && task.ColumnID == "in_testing" && !goalDriving {
		agentPinned := deref(task.JudgeLastSource) == "agent" && deref(task.JudgeLastColumn) == "in_testing"
		switch {
		case agentPinned:
			x.log.write("event", event, "taskId", task.ID, "note", "agent self-declared in_testing, holding lane")
		case !bgTestingRunning(p, testings):
			x.log.write("event", event, "taskId", task.ID, "transition", "in_testing → in_progress")
			x.autoTransition("in_progress", "testing done → in_progress")
		default:
			x.log.write("event", event, "taskId", task.ID, "note", "testing bg still running, holding in_testing")
		}
	}

	// A bounced worker's finish line: the ONLY flow edge a fix-forward push has.
	if event == "Stop" && isChild && x.runID != 0 && !liveBg && !goalDriving && x.d.AdvanceIdleWorker != nil {
		x.d.AdvanceIdleWorker(task.ID, x.runID)
	}

	// The judge, on an idle in_progress Stop. It never lands on in_progress or done.
	idleStop := event == "Stop" && !goalDriving && !isOrchSession && !liveBg
	if idleStop && x.d.Tasks.JudgeEnabledFor(ctx, task) && task.ColumnID == "in_progress" {
		if x.d.SessionStopFlow != nil {
			remote := ""
			if len(task.Workspaces) > 0 && task.Workspaces[0].RepoSSHHost != nil {
				remote = *task.Workspaces[0].RepoSSHHost
			}
			unlock() // up to ~2 × 30 s: the next hook's curl (--max-time 10) must not wait on it
			x.d.SessionStopFlow(ctx, StopFlow{TaskID: task.ID, Cwd: cwd, Launcher: backend, TranscriptPath: p.str("transcript_path"),
				RemoteHost: remote, HasLiveBackgroundTask: liveBg, ReadyNotif: readyNotif,
				Log: x.log.write})
		}
	} else if idleStop && task.ColumnID == "in_progress" && tasks.DecodeMode(task.JudgeEnabled) == "default" {
		// The board has the Judge off: the same sink as a judge that could not classify (surfaceStop).
		// A task whose Judge is explicitly Off is left alone (the epic, the keeper).
		x.log.write("event", event, "taskId", task.ID, "transition", "in_progress → awaiting_user_action", "note", "judge off")
		x.autoTransition("awaiting_user_action", "session stopped (judge off)")
	}

	if event == "AgentState" {
		x.agentState(isChild)
	}

	if event == "PreCompact" {
		if hookRun != nil && backend == "claude" && autocompact.IsClaudeIdleCompaction(hookRun.LastActivityAt, p.str("trigger")) {
			if block := autocompact.IdleCompactBlockReason(x.d.DB, s, role, tasks.AutoCompactEnabledFor(task)); block != "" {
				x.log.write("event", event, "taskId", task.ID, "note", "blocked Claude's idle compaction: "+block)
				return blockJSON("StackBoard: " + block)
			}
			if notify, _ := s.Lookup("token_saving", "auto_compact", "notification").(bool); !notify {
				_ = x.d.Runs.MarkAutoCompactPending(hookRun.ID)
			}
		}
		x.resolve([]string{"session_stopped", "ask_user_question", "session_crashed"})
		if x.runID != 0 {
			_ = x.d.Runs.MarkCompacted(x.runID)
		}
		if x.d.Queue != nil {
			x.d.Queue.Reconcile(task.ID)
		}
	}

	// PostCompact, not SessionStart, announces a finished compaction (Claude Code compacts in place).
	if event == "PostCompact" && x.runID != 0 {
		// Only Claude follows a compaction with SessionStart(compact), where the reset lands
		// (lifecycleTail): every other harness's ends here, so the context and the mark are reset here.
		if x.backend != "claude" {
			_ = x.d.Runs.ResetContext(x.runID)
			_ = x.d.Runs.MarkCompacted(x.runID)
			if x.d.Cache != nil {
				x.d.Cache.NudgeRunMeta(x.runID, task.ID)
			}
		}
		if consumed, _ := x.d.Runs.ConsumeAutoCompactPending(x.runID); !consumed {
			x.notify("compacted", "Session "+x.sessionName()+" Compacted", true)
		}
		x.d.Bus.Emit(bus.RunCompacted, bus.RunRef{RunID: x.runID, TaskID: task.ID})
	}

	x.lifecycleTail(s, idCleared)
	return okResponse(event)
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// truthy is JS truthiness of a raw JSON value.
func truthy(raw json.RawMessage) bool {
	switch string(raw) {
	case "", "null", "false", "0", `""`:
		return false
	}
	return true
}

// postBash is PostToolUse:Bash — the background-task start, the PR backstop, the CI runs and the
// In Testing exit.
func (x *hook) postBash(command, cwd string, toolInput, resp map[string]json.RawMessage, testings []*regexp.Regexp) {
	ctx, task := x.ctx, x.task
	isTesting := anyMatch(command, testings)
	failed := bashFailed(resp)
	out := bashOutput(resp)
	ranInBackground := string(toolInput["run_in_background"]) == "true"

	// Tracked from HERE, not Stop: a 40-minute build would be invisible for its whole first turn.
	if bgID, _ := strOf(resp["backgroundTaskId"]); ranInBackground && bgID != "" {
		desc, _ := strOf(toolInput["description"])
		pid := 0 // Cursor's: what SettleDeadPids ends it by — never a remote machine's
		if len(task.Workspaces) == 0 || task.Workspaces[0].RepoSSHHost == nil {
			_ = json.Unmarshal(resp["pid"], &pid)
		}
		x.d.BgTasks.RecordStart(task.ID, bgID, command, desc, cwd, pid)
	}

	// The BACKSTOP behind the PreToolUse deny: the same classifier decides owned vs tracked, and reads
	// (`gh pr list`) never match.
	var role *string
	if x.runID != 0 {
		if r, _ := x.d.Runs.Get(x.runID); r != nil {
			role = r.Role
		}
	}
	action := ""
	if pr := x.d.PR; !failed && pr != nil && pr.BashAction != nil {
		action = pr.BashAction(command)
	}
	if action != "" {
		if matches := prURLRe.FindAllString(out, -1); len(matches) > 0 {
			intent := "tracked"
			if x.d.PR.Attach != nil {
				intent = x.d.PR.Attach(action)
			}
			newPR := false
			for _, u := range matches {
				if ok, _ := x.d.Tasks.AttachPR(ctx, task.ID, u, intent, role); ok && intent == "owned" {
					newPR = true
				}
			}
			if action == "create" {
				if label, _ := x.d.Tasks.EpicLabelFor(ctx, task.JiraParentKey); label != "" && x.d.ApplyPRLabel != nil {
					for _, u := range matches {
						go x.d.ApplyPRLabel(u, label)
					}
				}
				if branch, _ := x.d.Tasks.IntegrationBranchFor(ctx, task.JiraParentKey); branch != "" && x.d.RetargetChildPR != nil {
					if repo := x.primaryRepo(); repo != nil {
						for _, u := range matches {
							go x.d.RetargetChildPR(u, repo.Path, branch, repo.DefaultBase)
						}
					}
				}
			}
			if newPR && x.d.LaunchReviewer != nil {
				x.d.LaunchReviewer(task.ID)
			}
		}
	}

	// Any actions-run URL in the output; then `gh run <id>` rebuilt from argv (even on failure:
	// `gh run watch --exit-status` exits non-zero on a red run).
	seen := map[string]bool{}
	if !failed {
		for _, u := range runURLRe.FindAllString(out, -1) {
			_ = x.d.Tasks.RecordWorkflowRun(ctx, task.ID, u)
			if m := runIDRe.FindStringSubmatch(u); m != nil {
				seen[m[1]] = true
			}
		}
	}
	if cwd != "" {
		for _, u := range ghRunURLs(command, cwd, seen) {
			_ = x.d.Tasks.RecordWorkflowRun(ctx, task.ID, u)
		}
	}

	// A foreground test command finished → back to In Progress (mid-turn; the Stop judges the rest).
	if isTesting && !ranInBackground && task.ColumnID == "in_testing" {
		x.autoTransition("in_progress", "testing ok → in_progress")
	}
}

func (x *hook) primaryRepo() *repos.Repo {
	if x.d.Repos == nil || len(x.task.Workspaces) == 0 {
		return nil
	}
	ws := x.task.Workspaces[0]
	for _, w := range x.task.Workspaces {
		if w.IsPrimary {
			ws = w
			break
		}
	}
	r, _ := x.d.Repos.Get(ws.RepoID)
	return r
}

// agentState is the AgentState sink for the mark_* MCP tools: {cwd, state, reason}.
func (x *hook) agentState(isChild bool) {
	ctx, task, p := x.ctx, x.task, x.p
	requested := jsTrim(p.str("state"))
	// A session started before `mark_blocked` was withdrawn still has the tool: its call lands in the
	// lane the user can act on, with no Jira comment. ponytail: drop once no session predates 2026-11-26.
	if requested == "blocked" {
		requested = "awaiting_user_action"
	}
	reason := jsTrim(p.str("reason"))
	if reason == "" {
		reason = "no reason given"
	}
	if !slices.Contains(agentStates, requested) {
		x.log.write("event", x.event, "taskId", task.ID, "miss", "invalid state", "state", p.strp("state"))
		return
	}
	// The agent cannot declare "done" while a human review is pending.
	target, why := requested, reason
	if requested == "pending_done" {
		if open, _ := x.d.Tasks.HasOpenTrackedPR(ctx, task.ID); open {
			target, why = "in_review", reason+" (overridden: open PR tracked)"
		}
	}
	if task.ColumnID == target {
		_ = x.d.Tasks.RecordVerdict(ctx, task.ID, target, why, "agent")
		return
	}
	override := any(nil)
	if target != requested {
		override = "open-pr → in_review"
	}
	x.log.write("event", x.event, "taskId", task.ID, "transition", task.ColumnID+" → "+target, "reason", reason, "override", override)
	_ = x.d.Tasks.RecordVerdict(ctx, task.ID, target, why, "agent")
	// Every agent lane mirrors to Jira as a bare status change; only `blocked` (the user's) carries a
	// comment (jira.OnColumnChange).
	x.transition(target, jsTrim(p.str("reason")))
	// A zero-human child parked on the user would halt the cascade silently: ping.
	if isChild && target == "awaiting_user_action" {
		x.notify("auto_start", task.JiraKey+" needs you: "+slice16(reason, 200), false)
	}
}

// lifecycleTail is the conversation-reset bookkeeping and the SessionStart/SessionEnd rename work.
func (x *hook) lifecycleTail(s settings.Settings, idCleared bool) {
	task, p, event, runID := x.task, x.p, x.event, x.runID
	source := p.str("source")
	resetSource := ""
	switch {
	case event == "SessionStart" && (source == "clear" || source == "compact"):
		resetSource = source
	case idCleared:
		resetSource = "clear"
	}
	// A /clear on a run spawned under since-changed settings (or another build) respawns it: the
	// conversation is empty anyway.
	restartOnClear := false
	if resetSource == "clear" && runID != 0 {
		if r, _ := x.d.Runs.Get(runID); r != nil {
			restartOnClear = spawn.RestartOnClear(r.SpawnSettings, s, x.backend)
		}
	}
	clearedTitle := ""
	if event == "SessionStart" && x.backend == "claude" && source == "clear" {
		clearedTitle = x.claudeSessionID()
	}

	if resetSource != "" {
		x.resolve(waitingTypes)
		if runID != 0 {
			_ = x.d.Runs.ResetContext(runID)
			if x.d.Cache != nil {
				x.d.Cache.MarkActive(runID, task.ID)
				x.d.Cache.NudgeRunMeta(runID, task.ID)
			}
			if resetSource == "compact" {
				_ = x.d.Runs.MarkCompacted(runID)
				x.d.Bus.Emit(bus.RunCompacted, bus.RunRef{RunID: runID, TaskID: task.ID})
			} else {
				if idCleared {
					note := x.backend + " session_id changed, treating as clear"
					if event == typedClearEvent {
						note = "/clear typed at the terminal"
					}
					x.log.write("event", event, "taskId", task.ID, "note", note)
				}
				x.clearConversation()
			}
			x.d.Bus.Emit(bus.RunLifecycle, bus.RunLifecyclePayload{RunID: runID, TaskID: task.ID, Status: "running"})
			if x.d.Queue != nil {
				x.d.Queue.Reconcile(task.ID)
			}
			if restartOnClear {
				x.log.write("event", event, "taskId", task.ID, "note", "spawn settings or host build changed — restarting on /clear")
				// FRESH under the title, never --resume: the stub inherits the title. The respawn IS the
				// cleared conversation, so it carries the mark.
				go func() {
					if next, err := x.d.PTY.Restart(runID, clearedTitle); err == nil && next != 0 {
						_ = x.d.Runs.MarkCleared(next)
					}
				}()
			}
		}
	}

	// First start: the auto-rename pty.start deferred until the TUI is provably up.
	if event == "SessionStart" && source == "startup" && runID != 0 {
		if title := x.d.PTY.TakePendingAutoRename(runID); title != "" {
			x.d.PTY.RenameAfterSettle(runID, title, 2500*time.Millisecond)
		}
	}
	// A fresh or resumed TUI may have swallowed the client's resize during boot: re-assert it.
	if event == "SessionStart" && (source == "startup" || source == "resume") && runID != 0 {
		x.d.PTY.Rerender(runID)
	}
	// Claude says where it keeps this cwd's transcripts (launched there, so cwd is still the launch
	// dir): the next resume looks there, whatever git.EncodeCwd guesses. A remote one's are not ours.
	if event == "SessionStart" && x.backend == "claude" && (source == "startup" || source == "resume") &&
		(len(task.Workspaces) == 0 || task.Workspaces[0].RepoSSHHost == nil) {
		pty.LearnPoolDir(p.str("cwd"), dirOf(p.str("transcript_path")))
	}

	// A Claude /clear drops the customTitle: re-/rename once the new TUI settles (Codex is anchored on
	// its banner instead), and archive any OTHER transcript still holding the title.
	if clearedTitle != "" {
		if runID != 0 && !restartOnClear {
			x.d.PTY.RenameAfterSettle(runID, clearedTitle, 2500*time.Millisecond)
		}
		x.sweepTitles(clearedTitle)
	}

	// SessionEnd:clear engages the rename fence before the new TUI can take a keystroke.
	if event == "SessionEnd" && p.str("reason") == "clear" && x.backend == "claude" && x.claudeSessionID() != "" && runID != 0 {
		x.d.PTY.FenceForClearReinject(runID)
	}

	// SessionEnd:clear re-titles the dying transcript, so `--resume <title>` resolves to one file.
	if event == "SessionEnd" && p.str("reason") == "clear" {
		x.archiveClearedTranscript()
	}
}

// typedClearEvent is the hook log's event for a /clear the PTY saw typed (ConversationCleared).
const typedClearEvent = "typed_clear"

// ConversationCleared is a /clear (or /new) typed into a harness that reports no clear through its
// hooks in time — agy, cursor and opencode (pty.Deps.ConversationCleared): the same reset as Claude's
// SessionStart:clear or a Codex session_id change, so the card parks idle in Pending Done.
func (h *Sink) ConversationCleared(taskID, runID int64) {
	ctx := context.Background()
	unlock := h.lockTask(taskID)
	defer unlock()
	t, _ := h.d.Tasks.Get(ctx, taskID)
	if t == nil {
		return
	}
	// Once: agy's SessionStart for the new conversation may have reported it first.
	if r, _ := h.d.Runs.Get(runID); r != nil && r.ClearedAt != nil {
		return
	}
	x := &hook{Sink: h, ctx: ctx, event: typedClearEvent, p: &payload{}, task: t, runID: runID}
	x.backend = x.resolveBackend()
	x.lifecycleTail(x.settings(), true)
}

// ResetTask is /stackboard_clear caught at the PTY (pty.Deps.ClearTask) — typed or sent into ANY
// harness's session — run under the task lock like a hook. False when the card refuses it.
func (h *Sink) ResetTask(taskID, runID int64) bool {
	ctx := context.Background()
	unlock := h.lockTask(taskID)
	defer unlock()
	t, _ := h.d.Tasks.Get(ctx, taskID)
	if t == nil {
		return false
	}
	x := &hook{Sink: h, ctx: ctx, event: "stackboard_clear", task: t, runID: runID}
	_, ok := x.resetTask()
	return ok
}

// resetTask is /stackboard_clear: the card as if deleted and created anew — its aux panes
// gone, everything its sessions made dropped (tasks.Reset), back in Backlog, and a FRESH session under
// the task's title, on whatever harness it runs. The worktree stays: uncommitted work is not the
// board's to drop. It reads no hook payload (the PTY path has none).
func (x *hook) resetTask() (msg string, ok bool) {
	task, runID := x.task, x.runID
	if task.Orchestrator != nil && *task.Orchestrator != "" {
		return "/stackboard_clear is not available on an orchestrator card: its dispatcher owns the card.", false
	}
	// Claude resumes by title (claude_session_id holds it); the others by an id the fresh session mints.
	claude := x.resolveBackend() == "claude"
	title := tasks.SessionTitleFor(task)
	if claude && x.claudeSessionID() != "" {
		title = x.claudeSessionID()
	}
	pool := ""
	if claude && runID != 0 && x.d.PTY != nil && (len(task.Workspaces) == 0 || task.Workspaces[0].RepoSSHHost == nil) {
		if cwd := x.d.PTY.Cwd(runID); cwd != "" {
			pool = pty.PoolDirForCwd(cwd)
		}
	}
	if x.d.ResetTask != nil {
		x.d.ResetTask(task.ID)
	}
	x.transition("backlog", "")
	if err := x.d.Tasks.Reset(x.ctx, task.ID); err != nil {
		x.log.write("event", x.event, "taskId", task.ID, "miss", "reset failed", "err", err.Error())
		return "/stackboard_clear failed: " + err.Error(), false
	}
	x.log.write("event", x.event, "taskId", task.ID, "note", "/stackboard_clear — task reset")
	if runID != 0 && x.d.PTY != nil {
		go func() {
			if _, err := x.d.PTY.Restart(runID, title); err != nil {
				log.Printf("[agent-hooks] /stackboard_clear task %d: restart: %v", task.ID, err)
			}
			// The old TUI is gone: archive every transcript still holding the title (a keep no file
			// matches), so the fresh session's /rename owns it rather than losing it to the old talk.
			// ponytail: a remote task's pool is on its host and is not swept.
			if pool != "" {
				pty.SweepTitles(pool, title, "-")
			}
		}()
	}
	return "Task cleared: a fresh session is starting.", true
}

// clearConversation is a /clear's cleanup bundle: everything scoped to the wiped conversation, and
// the lane move that surfaces the card for verification.
func (x *hook) clearConversation() {
	ctx, task, runID := x.ctx, x.task, x.runID
	_ = x.d.Runs.MarkCleared(runID)
	// A /clear typed mid-turn sends no Stop: the wiped turn is over, or the card reads mid-turn
	// (off the priority queue) until the working heartbeat runs out.
	x.d.Tasks.MarkRunWorking(ctx, runID, false)
	_ = x.d.Tasks.ClearLastUserPrompt(ctx, task.ID)
	_, _ = x.d.Tasks.ClearUserPromptsForTask(ctx, task.ID)
	_, _ = x.d.Tasks.ClearQueued(ctx, task.ID)
	_ = x.d.Tasks.ClearVerdict(ctx, task.ID)
	_, _ = x.d.Tasks.SetPastebin(ctx, task.ID, "")
	if !spawn.IsOrchestratorChild(task.Orchestrator) &&
		slices.Contains([]string{"in_progress", "in_testing", "awaiting_feedback", "awaiting_user_action"}, task.ColumnID) {
		target := "pending_done"
		if open, _ := x.d.Tasks.HasOpenTrackedPR(ctx, task.ID); open {
			target = "in_review"
		}
		x.autoTransition(target, "conversation cleared (/clear)")
	}
}

// SurfaceStop is lib/actions surfaceStop: park the card in awaiting_user_action with the verdict
// recorded (source "judge" | "auto") and mirror the move to Jira. pty.Deps.ParkStuck is this with
// source "auto".
func (h *Sink) SurfaceStop(taskID int64, reason, source string) {
	ctx := context.Background()
	_ = h.d.Tasks.RecordVerdict(ctx, taskID, "awaiting_user_action", reason, source)
	if _, err := h.d.Tasks.Move(ctx, taskID, "awaiting_user_action"); err != nil {
		log.Printf("[agent-hooks] park task %d: %v", taskID, err)
	}
	if h.d.OnColumnChange != nil {
		go h.d.OnColumnChange(taskID, "awaiting_user_action", "")
	}
}
