// Package flows is the Agent+Flow engine's runtime half — lib/flow_engine.ts, lib/flows.ts,
// lib/flow_state.ts, lib/flow_match.mjs, the flow-action runtime's `start_task`, and /api/v2/flows.
// The registry (types, builtin flows, the settings merge, the catalogs) is internal/agents'.
//
// EVERY agent run the fleet starts on its own is a flow: the bus listeners here (one per event,
// reading the live registry each fire), the polled triggers (slack.message — a sweep elsewhere calls
// RunForEvent with its per-channel cursor; schedule.fired — SweepScheduled, per-flow cursor, a first
// sighting stamps and fires nothing, the cursor stamped BEFORE the run), and the job-fired builtins
// through RunBuiltin. A run started by a CLICK is not a flow and must not become one.
//
// A flow is an ordered chain of steps. A step after the first may carry a gate read off the PREVIOUS
// step's output; a failed gate stops the chain (a decision, not a failure) unless the step is
// `optional`; a failed step stops it unless `optional`; a DISABLED agent step halts it even past
// `optional`, unless the step is a `skip_if_disabled` filter.
package flows

import (
	"context"
	"encoding/json"
	"log"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/cron"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// Values are a flow's string-typed fields (an event's, or a step's outputs).
type Values = map[string]string

// Step identifies the running step to an action (start_task keys its guard off it).
type Step struct{ FlowID, StepID string }

// ActionFunc is one builtin action's body: mapped inputs + the step's config in, ok + outputs out.
type ActionFunc func(ctx context.Context, inputs Values, config map[string]any, step Step) (ok bool, outputs Values)

var (
	actMu   sync.RWMutex
	actions = map[string]ActionFunc{}
)

// RegisterAction installs an action body (agent-driver registers wake_task, extract_transcript,
// judge_inputs, build_task_context, resolve_lane; the meeting copilot start_meeting_copilot). An
// action with no body is a no-op failure, as an unknown id is in TS.
func RegisterAction(id string, fn ActionFunc) {
	actMu.Lock()
	actions[id] = fn
	actMu.Unlock()
}

func action(id string) ActionFunc {
	actMu.RLock()
	defer actMu.RUnlock()
	return actions[id]
}

// Engine runs flows. Build one per process and Use it.
type Engine struct {
	Settings func() settings.Settings
	Bus      *bus.Bus
	Tasks    *tasks.Service
	State    *State
	// RunOneshotAgent is lib/oneshot_agent runOneshotAgent (mcp-oneshot): the agent's user_template
	// rendered from inputs, one model call, the declared outputs parsed (no outputs ⇒ the raw answer
	// as `text`). An error is a failed step. nil fails every oneshot step.
	RunOneshotAgent func(ctx context.Context, a agents.Agent, inputs Values, flowID string, taskID int64) (Values, error)
	// RunManagerSession is lib/auto_start runManagerSession (agent-driver): hand the rendered prompt
	// to the Manager pool, taking the notification over. nil fails every session step.
	RunManagerSession func(prompt string, notificationID int64, notificationTitle string, taskID int64) bool
	// MarkPrLastReviewHandled is lib/poller markPrLastReviewHandled (github): advance the review
	// dedup mark once the pr_review builtin completed.
	MarkPrLastReviewHandled func(prURL, through string)
}

var (
	defMu sync.RWMutex
	def   *Engine
)

// Use makes e the engine behind the package-level RunBuiltin / RunForEvent.
func Use(e *Engine) {
	defMu.Lock()
	def = e
	defMu.Unlock()
}

func current() *Engine {
	defMu.RLock()
	defer defMu.RUnlock()
	return def
}

// RunBuiltin is runBuiltinFlow on the process's engine: run a builtin flow (by its `builtin` tag)
// off-bus and answer its step outputs; nil when no engine, or the flow is missing or SWITCHED OFF.
// Callers treat nil as a failed call: fail safe, retry next pass.
func RunBuiltin(ctx context.Context, builtin string, taskID int64, values Values) map[string]Values {
	if e := current(); e != nil {
		return e.RunBuiltin(ctx, builtin, taskID, values)
	}
	return nil
}

// RunForEvent is runFlowsForEvent: every enabled flow bound to event — the OFF-BUS door for a
// trigger no bus event carries (the slack.message sweep).
func RunForEvent(ctx context.Context, event string, values Values, taskID int64) []Result {
	if e := current(); e != nil {
		return e.runMatching(ctx, event, taskID, values, "", "", 0)
	}
	return nil
}

func (e *Engine) agentSettings() *agents.Settings {
	if e.Settings == nil {
		return &agents.Settings{}
	}
	as, err := agents.ParseSettings(settings.Stringify(e.Settings().Doc(), ""))
	if err != nil {
		return &agents.Settings{}
	}
	return as
}

// Flows is the resolved registry (code builtins ⊕ settings.flows).
func (e *Engine) Flows() []agents.Flow { return agents.ResolveFlows(e.agentSettings()) }

func (e *Engine) agent(id string) *agents.Agent {
	for _, a := range agents.ResolveAgents(e.agentSettings()) {
		if a.ID == id {
			return &a
		}
	}
	return nil
}

func (e *Engine) builtinFlow(builtin string) *agents.Flow {
	for _, f := range e.Flows() {
		if f.Builtin == builtin {
			return &f
		}
	}
	for _, f := range agents.BuiltinFlows() {
		if f.Builtin == builtin {
			return &f
		}
	}
	return nil
}

// ── one run ───────────────────────────────────────────────────────────────

type flowCtx struct {
	event Values
	steps map[string]Values
	order []string // step ids in completion order (later outputs win on a key clash)
}

func (c *flowCtx) flat() Values {
	out := Values{}
	for k, v := range c.event {
		out[k] = v
	}
	for _, id := range c.order {
		for k, v := range c.steps[id] {
			out[k] = v
		}
	}
	return out
}

var placeholder = regexp.MustCompile(`\{([^{}]*)\}`)

// RenderTemplate is lib/auto_start renderTemplate: each `{key}` with a value is replaced; an unknown
// one stays verbatim. ponytail: one pass, so a value that itself contains `{other}` is not
// re-expanded the way TS's key-by-key replaceAll could; no template relies on that.
func RenderTemplate(tpl string, values Values) string {
	return placeholder.ReplaceAllStringFunc(tpl, func(m string) string {
		if v, ok := values[m[1:len(m)-1]]; ok {
			return v
		}
		return m
	})
}

var blankRuns = regexp.MustCompile(`\n{3,}`)

func tidy(s string) string { return strings.TrimSpace(blankRuns.ReplaceAllString(s, "\n\n")) }

// resolveSource is one mapping source: event.<f>, <stepId>.<k>, literal:<text>, template:<text>.
func resolveSource(expr string, c *flowCtx) string {
	if t, ok := strings.CutPrefix(expr, "literal:"); ok {
		return t
	}
	if t, ok := strings.CutPrefix(expr, "template:"); ok {
		return tidy(RenderTemplate(t, c.flat()))
	}
	scope, key, ok := strings.Cut(expr, ".")
	if !ok {
		return ""
	}
	if scope == "event" {
		return c.event[key]
	}
	return c.steps[scope][key]
}

type stepResult struct {
	ok, disabled bool
	output       Values
}

// Result is one flow's outcome on an event: ok = the chain COMPLETED.
type Result struct {
	ID string
	OK bool
}

func atoiOr(s string, fb int64) int64 {
	if n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64); err == nil {
		return n
	}
	return fb
}

func (e *Engine) runStep(ctx context.Context, st agents.Step, c *flowCtx, flowID, stepID string, taskID int64, reason string, depth int) stepResult {
	inputs := Values{}
	for k, expr := range st.Mapping {
		inputs[k] = resolveSource(expr, c)
	}
	switch st.Ref.Kind {
	case "action":
		if _, ok := inputs["reason"]; !ok && reason != "" {
			inputs["reason"] = reason
		}
		fn := action(st.Ref.ActionID)
		if fn == nil {
			log.Printf(`[actions] unknown action "%s"`, st.Ref.ActionID)
			return stepResult{}
		}
		cfg := st.Config
		if cfg == nil {
			cfg = map[string]any{}
		}
		ok, out := fn(ctx, inputs, cfg, Step{FlowID: flowID, StepID: stepID})
		if out == nil {
			out = Values{}
		}
		return stepResult{ok: ok, output: out}

	case "agent":
		a := e.agent(st.Ref.AgentID)
		if a == nil {
			log.Printf(`[flows] agent "%s" not found`, st.Ref.AgentID)
			return stepResult{}
		}
		if !a.Enabled {
			return stepResult{disabled: true}
		}
		if a.Mode == "oneshot" {
			if e.RunOneshotAgent == nil {
				return stepResult{}
			}
			out, err := e.RunOneshotAgent(ctx, *a, inputs, flowID, atoiOr(inputs["task_id"], taskID))
			if err != nil {
				log.Printf("[flows] oneshot %s: %v", a.ID, err)
				return stepResult{}
			}
			if out == nil {
				out = Values{}
			}
			return stepResult{ok: true, output: out}
		}
		prompt := tidy(RenderTemplate(a.SystemPrompt, inputs))
		notif := atoiOr(inputs["notification_id"], -1)
		if notif < 0 {
			log.Printf("[flows] session agent %s: no notification id mapped", a.ID)
			return stepResult{}
		}
		ok := e.RunManagerSession != nil &&
			e.RunManagerSession(prompt, notif, inputs["notification_title"], atoiOr(inputs["task_id"], 0))
		return stepResult{ok: ok, output: Values{}}
	}

	// event: re-run the flows bound to ref.event (chaining); session.stopped is adapter-only.
	if st.Ref.Event == "session.stopped" {
		log.Printf("[flows] refusing to emit session.stopped (adapter-only)")
		return stepResult{}
	}
	if depth >= maxEventDepth {
		log.Printf("[flows] event-depth limit; not emitting %s", st.Ref.Event)
		return stepResult{}
	}
	emitTask := taskID
	if inputs["task_id"] != "" {
		emitTask = atoiOr(inputs["task_id"], 0)
	}
	e.runMatching(ctx, st.Ref.Event, emitTask, inputs, inputs["notification_type"], "", depth+1)
	return stepResult{ok: true, output: Values{}}
}

// maxEventDepth caps emit-event recursion so a cycle cannot run away.
const maxEventDepth = 4

type execResult struct {
	firstOK, ok bool
	steps       map[string]Values
}

// exec runs a flow's chain (execFlow).
func (e *Engine) exec(ctx context.Context, f agents.Flow, taskID int64, values Values, reason string, depth int) execResult {
	if reason == "" {
		reason = f.Name
	}
	c := &flowCtx{event: values, steps: map[string]Values{}}
	res := execResult{ok: true}
	prevID := ""
	for i, st := range f.Steps {
		stepID := st.ID
		if stepID == "" {
			stepID = "step" + strconv.Itoa(i)
		}
		if i > 0 && st.Gate != nil {
			v, has := c.steps[prevID][st.Gate.Key]
			var pass bool
			switch {
			case st.Gate.NotEquals != nil:
				pass = !has || v != *st.Gate.NotEquals // fail-OPEN on a missing key
			case st.Gate.Equals != nil:
				pass = has && v == *st.Gate.Equals
			default:
				pass = v != ""
			}
			if !pass {
				if st.Optional {
					continue
				}
				break
			}
		}
		r := e.runStep(ctx, st, c, f.ID, stepID, taskID, reason, depth)
		if i == 0 {
			res.firstOK = r.ok
		}
		if r.disabled {
			if st.SkipIfDisabled {
				continue
			}
			res.ok = false
			break
		}
		if !r.ok {
			if st.Optional {
				continue
			}
			res.ok = false
			break
		}
		c.steps[stepID] = r.output
		c.order = append(c.order, stepID)
		prevID = stepID
	}
	res.steps = c.steps
	return res
}

// RunResolved is runResolvedFlow: run THIS flow now, bypassing its event filtering and its enabled
// flag (the caller decided), answering every completed step's outputs.
func (e *Engine) RunResolved(ctx context.Context, f agents.Flow, taskID int64, values Values) (ok bool, steps map[string]Values) {
	r := e.exec(ctx, f, taskID, values, "", 0)
	return r.ok, r.steps
}

// RunBuiltin is runBuiltinFlow (see the package-level RunBuiltin).
func (e *Engine) RunBuiltin(ctx context.Context, builtin string, taskID int64, values Values) map[string]Values {
	f := e.builtinFlow(builtin)
	if f == nil || !f.Enabled {
		return nil
	}
	_, steps := e.RunResolved(ctx, *f, taskID, values)
	return steps
}

// passes is passesConditions.
func (e *Engine) passes(ctx context.Context, f agents.Flow, taskID int64, values Values, notifType string) bool {
	if f.Builtin == "manager_notifications" {
		if notifType == "session_stopped" || e.Tasks == nil {
			return false
		}
		var t *tasks.Task
		if taskID != 0 {
			if t, _ = e.Tasks.Get(ctx, taskID); t == nil {
				return false
			}
		}
		if !e.Tasks.ManagerHandlesNotification(ctx, t, notifType) {
			return false
		}
	}
	c := f.Conditions
	if c == nil {
		return true
	}
	if len(c.NotificationTypes) > 0 && (notifType == "" || !slices.Contains(c.NotificationTypes, notifType)) {
		return false
	}
	if len(c.RepoIDs) > 0 {
		if taskID == 0 || e.Tasks == nil {
			return false
		}
		repo, _ := e.Tasks.PrimaryRepoID(ctx, taskID)
		if repo == nil || !slices.Contains(c.RepoIDs, float64(*repo)) {
			return false
		}
	}
	return MatchesSlackMessage(c, values)
}

// runMatching runs every enabled flow bound to event that admits this fire.
func (e *Engine) runMatching(ctx context.Context, event string, taskID int64, values Values, notifType, reason string, depth int) []Result {
	var out []Result
	for _, f := range e.Flows() {
		if !f.Enabled || f.Event != event || !e.passes(ctx, f, taskID, values, notifType) {
			continue
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("[flows] %s (%s) failed: %v", f.ID, event, r)
					out = append(out, Result{f.ID, false})
				}
			}()
			r := e.exec(ctx, f, taskID, values, reason, depth)
			out = append(out, Result{f.ID, r.ok})
		}()
	}
	return out
}

// SweepScheduled is sweepScheduledFlows — builtin:flow-schedules, every minute: fire each due
// schedule.fired flow against its own cadence and cursor. Every decision is logged.
func (e *Engine) SweepScheduled(ctx context.Context, logf func(string)) error {
	now := time.Now().Unix()
	var due []agents.Flow
	for _, f := range e.Flows() {
		if f.Enabled && f.Event == "schedule.fired" {
			due = append(due, f)
		}
	}
	if len(due) == 0 {
		logf("no scheduled flows")
		return nil
	}
	for _, f := range due {
		tag := "flow " + f.ID + " (" + f.Name + ")"
		cadence := ""
		if f.Conditions != nil {
			cadence = strings.TrimSpace(f.Conditions.Cadence)
		}
		if cadence == "" {
			logf(tag + ": no cadence set")
			continue
		}
		key := "schedule:" + f.ID
		last, _ := strconv.ParseFloat(e.State.Get(ctx, key), 64)
		if last <= 0 {
			e.State.Set(ctx, key, strconv.FormatInt(now, 10))
			logf(tag + ": cursor initialized (" + cadence + ")")
			continue
		}
		l := int64(last)
		ok, err := cron.Due(cadence, &l, now)
		if err != nil || !ok {
			logf(tag + ": not due (" + cadence + ")")
			continue
		}
		e.State.Set(ctx, key, strconv.FormatInt(now, 10))
		func() {
			defer func() {
				if r := recover(); r != nil {
					logf(tag + ": error — " + toString(r))
				}
			}()
			r := e.exec(ctx, f, 0, Values{"cadence": cadence, "fired_at": strconv.FormatInt(now, 10)}, "", 0)
			if r.firstOK {
				logf(tag + ": fired — ok")
			} else {
				logf(tag + ": fired — first step did not run")
			}
		}()
	}
	return nil
}

func toString(v any) string {
	if err, ok := v.(error); ok {
		return err.Error()
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func str(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// Install subscribes the engine to the bus (installFlowEngine): ONE listener per event, reading the
// live registry each fire, each run in the background (a listener never blocks the bus).
func (e *Engine) Install(context.Context) (stop func()) {
	b := e.Bus
	if b == nil {
		b = bus.Default
	}
	ctx := context.Background()
	offs := []func(){
		b.On(bus.CIFailedOnPR, func(p any) {
			ev, ok := p.(bus.CIFailedOnPRPayload)
			if !ok {
				return
			}
			go e.runMatching(ctx, "ci.failed_on_pr", ev.TaskID, Values{"task_id": itoa(ev.TaskID), "run_url": ev.RunURL,
				"workflow_name": str(ev.WorkflowName), "pr_url": str(ev.PRURL), "jira_key": ev.JiraKey}, "", "CI failed", 0)
		}),
		b.On(bus.PRReviewReceived, func(p any) {
			ev, ok := p.(bus.PRReviewReceivedPayload)
			if !ok {
				return
			}
			reason := "new PR feedback"
			if ev.Reviewers != "" {
				reason = "new PR feedback from " + ev.Reviewers
			}
			go func() {
				res := e.runMatching(ctx, "pr.review_received", ev.TaskID, Values{"task_id": itoa(ev.TaskID), "pr_url": ev.PRURL,
					"jira_key": ev.JiraKey, "reviewers": ev.Reviewers, "feedback": ev.Feedback}, "", reason, 0)
				// Only the pr_review BUILTIN completing (a triage gate stop included) advances the mark.
				for _, r := range res {
					if r.ID == "pr_review" && r.OK && e.MarkPrLastReviewHandled != nil {
						e.MarkPrLastReviewHandled(ev.PRURL, ev.HandledThrough)
					}
				}
			}()
		}),
		b.On(bus.PRMergeBlocked, func(p any) {
			ev, ok := p.(bus.PRMergeBlockedPayload)
			if !ok {
				return
			}
			reason := "branch is behind base and blocking the merge"
			if ev.Reason == "conflicts" {
				reason = "branch has merge conflicts"
			}
			go e.runMatching(ctx, "pr.merge_blocked", ev.TaskID, Values{"task_id": itoa(ev.TaskID), "pr_url": ev.PRURL,
				"jira_key": ev.JiraKey, "reason": reason}, "", reason, 0)
		}),
		b.On(bus.PRMerged, func(p any) {
			ev, ok := p.(bus.PRMergedPayload)
			if !ok {
				return
			}
			go e.runMatching(ctx, "pr.merged", ev.TaskID, Values{"task_id": itoa(ev.TaskID), "pr_url": ev.URL, "pr_title": str(ev.Title)}, "", "", 0)
		}),
		b.On(bus.NotificationCreated, func(p any) {
			ev, ok := p.(bus.NotificationCreatedPayload)
			if !ok {
				return
			}
			var task int64
			taskStr := ""
			if ev.TaskID != nil {
				task, taskStr = *ev.TaskID, itoa(*ev.TaskID)
			}
			go e.runMatching(ctx, "notification.created", task, Values{"notification_id": itoa(ev.ID),
				"notification_type": ev.Type, "notification_title": ev.Title, "task_id": taskStr}, ev.Type, "", 0)
		}),
	}
	log.Printf("[flows] engine installed")
	return func() {
		for _, off := range offs {
			off()
		}
	}
}

// SessionStop is everything the Stop hook hands the session_stop chain (SessionStopCtx).
type SessionStop struct {
	TaskID                int64
	Cwd                   string // "" ⇒ no transcript ⇒ the lane is surfaced to the user
	Launcher              string
	TranscriptPath        string
	RemoteHost            string
	ManagerWantsStop      bool
	HasLiveBackgroundTask bool
	// The session_stopped notification the Manager triages; zero when muted.
	NotificationID    int64
	NotificationType  string
	NotificationTitle string
	Log               func(entry map[string]any)
}

// RunSessionStop is runSessionStopFlow: marshal the Stop hook's context into session.stopped's
// fields, run the session_stop flow off-bus, log the transition it drove. The caller has gated on
// Stop && !goal-driving && judge on && in_progress.
func (e *Engine) RunSessionStop(ctx context.Context, s SessionStop) {
	f := e.builtinFlow("session_stop")
	if f == nil {
		return
	}
	notifID := ""
	if s.NotificationID != 0 {
		notifID = itoa(s.NotificationID)
	}
	_, steps := e.RunResolved(ctx, *f, s.TaskID, Values{
		"task_id": itoa(s.TaskID), "cwd": s.Cwd, "launcher": s.Launcher, "transcript_path": s.TranscriptPath,
		"remote_host": s.RemoteHost, "manager_enabled": strconv.FormatBool(s.ManagerWantsStop),
		"has_live_background_task": strconv.FormatBool(s.HasLiveBackgroundTask),
		"notification_id":          notifID, "notification_type": s.NotificationType, "notification_title": s.NotificationTitle,
	})
	if s.Log == nil {
		return
	}
	why := steps["judge"]["reason"]
	if why == "" {
		why = steps["extract"]["error"]
	}
	s.Log(map[string]any{"event": "Stop", "taskId": s.TaskID, "transition": "in_progress → " + steps["lane"]["final_column"], "judgeReason": why})
	if steps["lane"]["hands_to_manager"] == "true" {
		s.Log(map[string]any{"event": "Stop", "taskId": s.TaskID, "note": "judge: manager-resolvable → emit judge.manager_resolvable"})
	}
}
