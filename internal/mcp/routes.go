package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// The host's /api/mcp/* machine routes (app/api/mcp/*): what the MCP tools above POST to. Retained,
// not v2 — plain JSON, `{error}` with 400/404, and Next's bodiless 405 for a wrong method (the mux's
// method patterns + the server's fallback give it). A hook-ish route never sees the token gate's
// remote rules: remote SSH sessions reach it through `ssh -R`, from loopback.

// RouteDeps are what the routes call. Slack and Orchestrator are seams for their subsystems: nil leaves
// that route unregistered (a 404, which is also what TS answers for slack_post with Slack off).
type RouteDeps struct {
	Tasks *tasks.Service
	Runs  *runs.Store
	// Slack is slack-jira-people's half of POST /api/mcp/slack.
	Slack Slack
	// Orchestrator is orchestrator-flows' half of the nine stage routes.
	Orchestrator Orchestrator
}

// Slack is what POST /api/mcp/slack calls (lib/slack, lib/slack_activity, lib/slack_queue, extensions).
type Slack interface {
	// Available is extensionEnabled("slack") || setupPending("slack"); false answers a plain 404.
	Available() bool
	// LinkedConversations is linkedConversationsForKey(jiraKey), OLDEST first.
	LinkedConversations(ctx context.Context, jiraKey string) []SlackConversation
	// ChannelForRepo is channelForRepo(repoName) ("" = none configured).
	ChannelForRepo(repoName string) string
	// OpenIM is openImChannel(userID): the D… channel of a DM with a U…/W… user.
	OpenIM(ctx context.Context, userID string) (string, bool)
	// Enqueue is enqueueSlackSend: the row lands in the review buffer, never posts. fireAt is epoch
	// SECONDS (nil = approval-only).
	Enqueue(ctx context.Context, s SlackSend) (id int64, fireAt *int64, err error)
}

// SlackConversation is the slack_activity row slack_post may reply into.
type SlackConversation struct {
	Kind        string // "dm" | …
	Channel     string
	ChannelName string
	Author      string
	AuthorName  string
	Ts          string
	ThreadTs    string
	Permalink   string
}

// SlackSend is one queued Slack message.
type SlackSend struct {
	TaskID      *int64
	TaskKey     *string
	Channel     string
	ChannelName *string
	Text        string
	ThreadTs    *string
}

// Orchestrator is the orchestrator-flows functions the stage routes hand off to. A returned error is
// the route's 400 {error: err.Error()}; a result map is spread into {ok: true, …}.
type Orchestrator interface {
	// FinalizePRD is /api/mcp/prd past task resolution: the project check, the PRD write or roadmap
	// merge, discovery → planning on the first finalize, the contract, the ledger row, stopping the
	// epic's session (chaining the planner mid-mission) and suppressing auto-resume.
	FinalizePRD(ctx context.Context, taskID int64, prd string, deliverables, phases any) (path string, err error)
	// FinalizeDesign is /api/mcp/design past task resolution (the notification, the ledger row, the stop).
	FinalizeDesign(ctx context.Context, taskID int64, design string, assets []string) (path string, landed []string, err error)
	// CreateChildCard is createChildCard.
	CreateChildCard(ctx context.Context, taskID int64, c ChildCard) (ChildCardResult, error)
	// FinalizePlan is the finalize action past task resolution: the project and children checks,
	// finalizePlan, the stop, auto-resume suppression, dispatchProject and startReadyPhase. It answers
	// the route's message.
	FinalizePlan(ctx context.Context, taskID int64, spec string) (message string, err error)
	// FinishReviewRound is applyRoadmap (when phases is non-empty; its error does NOT end the round)
	// then finishReviewRound.
	FinishReviewRound(ctx context.Context, taskID int64, runID *int64, phases []any) (map[string]any, error)
	FinishPrReview(ctx context.Context, taskID int64, approved bool, summary string, runID *int64, skipVerification bool, reason, confidence string) map[string]any
	FinishVerification(ctx context.Context, taskID int64, passed bool, summary string, runID *int64, evidencePaths []string, confidence string) map[string]any
	FinishReportBlocked(ctx context.Context, taskID int64, b Blocker, runID *int64) map[string]any
	FinishActionResult(ctx context.Context, taskID int64, summary string, runID *int64) map[string]any
	FinishAudit(ctx context.Context, taskID int64, delivered bool, report string, runID *int64) map[string]any
}

// ChildCard is create_subtask's validated input.
type ChildCard struct {
	FeatureID, Title, Description, Verification string
	DependsOn, Delivers                         []string
	CardType                                    string // code | asset | action | human
	TasteGate                                   bool
}

// ChildCardResult is createChildCard's answer.
type ChildCardResult struct {
	JiraKey    string   `json:"jiraKey"`
	FeatureID  string   `json:"featureId"`
	Unresolved []string `json:"unresolved"`
}

// Blocker is report_blocked's validated input ("" = absent).
type Blocker struct {
	Type, Label, PrURL, Probe, Question string
}

// RegisterRoutes mounts the /api/mcp/* routes whose deps are present.
func RegisterRoutes(mux *http.ServeMux, d RouteDeps) {
	rt := &routes{d}
	mux.HandleFunc("GET /api/mcp/pastebin", rt.pastebinGet)
	mux.HandleFunc("POST /api/mcp/pastebin", rt.pastebinPost)
	if d.Slack != nil {
		mux.HandleFunc("POST /api/mcp/slack", rt.slack)
	}
	if d.Orchestrator != nil {
		mux.HandleFunc("POST /api/mcp/prd", rt.prd)
		mux.HandleFunc("POST /api/mcp/design", rt.design)
		mux.HandleFunc("POST /api/mcp/plan", rt.plan)
		mux.HandleFunc("POST /api/mcp/review-round", rt.reviewRound)
		mux.HandleFunc("POST /api/mcp/pr-review", rt.prReview)
		mux.HandleFunc("POST /api/mcp/verify", rt.verify)
		mux.HandleFunc("POST /api/mcp/blocked", rt.blocked)
		mux.HandleFunc("POST /api/mcp/action-result", rt.actionResult)
		mux.HandleFunc("POST /api/mcp/audit", rt.audit)
	}
}

type routes struct{ RouteDeps }

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, _ := marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(b)
}

func fail(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

func notFound(w http.ResponseWriter) { fail(w, http.StatusNotFound, "task not found") }

// readBody is `await req.json().catch(() => ({}))`: a body that is not a JSON object reads as {}.
func readBody(r *http.Request) map[string]any {
	b, _ := io.ReadAll(r.Body)
	var m map[string]any
	if json.Unmarshal(b, &m) != nil || m == nil {
		return map[string]any{}
	}
	return m
}

var allDigits = regexp.MustCompile(`^\d+$`)

// runParam is ?run= when it is all digits.
func runParam(r *http.Request) *int64 {
	s := r.URL.Query().Get("run")
	if !allDigits.MatchString(s) {
		return nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return nil
	}
	return &n
}

func (rt *routes) task(ctx context.Context, id int64) *tasks.Task {
	t, _ := rt.Tasks.Get(ctx, id)
	return t
}

func (rt *routes) byCwd(ctx context.Context, cwd string) *tasks.Task {
	if cwd == "" {
		return nil
	}
	t, _ := rt.Tasks.GetByCwd(ctx, cwd)
	return t
}

// resolveA is the pastebin/prd/design/plan/slack resolution: a ?run= naming an existing run wins (its
// task, even when that is gone — no fallback then); else the body's cwd, else the query's.
func (rt *routes) resolveA(r *http.Request, body map[string]any) *tasks.Task {
	ctx := r.Context()
	if id := runParam(r); id != nil {
		if run, _ := rt.Runs.Get(*id); run != nil {
			return rt.task(ctx, run.TaskID)
		}
	}
	cwd, ok := body["cwd"].(string)
	if _, present := body["cwd"]; !present || body["cwd"] == nil {
		cwd, ok = r.URL.Query().Get("cwd"), true
	}
	if !ok {
		return nil
	}
	return rt.byCwd(ctx, cwd)
}

// resolveB is the action-result/audit/blocked/pr-review/verify resolution: the run's task, else the
// BODY's cwd only.
func (rt *routes) resolveB(r *http.Request, body map[string]any) *tasks.Task {
	ctx := r.Context()
	if id := runParam(r); id != nil {
		if run, _ := rt.Runs.Get(*id); run != nil {
			if t := rt.task(ctx, run.TaskID); t != nil {
				return t
			}
		}
	}
	cwd, _ := body["cwd"].(string)
	return rt.byCwd(ctx, cwd)
}

func trimmed(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

// strs keeps the non-blank strings of an array (anything else → none).
func strs(v any) []string {
	out := []string{}
	arr, _ := v.([]any)
	for _, e := range arr {
		if s, ok := e.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out
}

func okWith(r map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range r {
		out[k] = v
	}
	out["ok"] = true
	return out
}

// ── pastebin (read_from / write_to_stack_clipboard) ─────────────────────────

func (rt *routes) pastebinGet(w http.ResponseWriter, r *http.Request) {
	t := rt.resolveA(r, map[string]any{})
	if t == nil {
		notFound(w)
		return
	}
	content, err := rt.Tasks.Pastebin(r.Context(), t.ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"content": content})
}

func (rt *routes) pastebinPost(w http.ResponseWriter, r *http.Request) {
	body := readBody(r)
	t := rt.resolveA(r, body)
	if t == nil {
		notFound(w)
		return
	}
	content, ok := body["content"].(string)
	if !ok {
		fail(w, http.StatusBadRequest, "content (string) required")
		return
	}
	stored, err := rt.Tasks.SetPastebin(context.WithoutCancel(r.Context()), t.ID, content)
	if err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "content": stored})
}

// ── slack (slack_post) ──────────────────────────────────────────────────────

var bareID = regexp.MustCompile(`^[CDGUW][A-Z0-9]{6,}$`)
var userID = regexp.MustCompile(`^[UW][A-Z0-9]{6,}$`)

func matchesChannel(req string, c SlackConversation) bool {
	r := strings.ToLower(strings.TrimPrefix(req, "#"))
	return r == strings.ToLower(c.Channel) || r == strings.ToLower(c.ChannelName)
}

func describeConversation(c SlackConversation) string {
	where := c.Channel
	switch {
	case c.Kind == "dm":
		where = "DM with " + firstOf(c.AuthorName, c.Author, "user")
	case c.ChannelName != "":
		where = "#" + c.ChannelName
	}
	link := ""
	if c.Permalink != "" {
		link = " " + c.Permalink
	}
	return fmt.Sprintf("%s (thread_ts %s%s)", where, firstOf(c.ThreadTs, c.Ts), link)
}

func firstOf(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

// slack: a task linked to Slack conversations may ONLY reply into them (thread_ts → channel → the
// OLDEST); otherwise the channel is the agent's, else the task's repo channel. A U…/W… user id is opened
// as a DM. The message is QUEUED behind the review buffer, never posted from here.
func (rt *routes) slack(w http.ResponseWriter, r *http.Request) {
	if !rt.Slack.Available() { // a session started before Slack was switched off
		w.Header().Set("Content-Type", "text/plain;charset=UTF-8")
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, "Not Found")
		return
	}
	ctx := r.Context()
	body := readBody(r)
	text, _ := body["text"].(string)
	if strings.TrimSpace(text) == "" {
		fail(w, http.StatusBadRequest, "text (non-empty string) required")
		return
	}
	t := rt.resolveA(r, body)
	repoName := ""
	if t != nil && len(t.Workspaces) > 0 {
		repoName = t.Workspaces[0].RepoName
		for _, ws := range t.Workspaces {
			if ws.IsPrimary {
				repoName = ws.RepoName
				break
			}
		}
	}
	explicit := trimmed(body["channel"])
	reqThread := trimmed(body["thread_ts"])

	var channel string
	var threadTs, channelName *string
	var linked []SlackConversation
	if t != nil {
		linked = rt.Slack.LinkedConversations(ctx, t.JiraKey)
	}
	if len(linked) > 0 {
		var target *SlackConversation
		for i := range linked {
			c := &linked[i]
			if (reqThread != "" && firstOf(c.ThreadTs, c.Ts) == reqThread) ||
				(reqThread == "" && explicit != "" && matchesChannel(explicit, *c)) {
				target = c
				break
			}
		}
		if reqThread == "" && explicit == "" {
			target = &linked[0]
		}
		if target == nil {
			want := fmt.Sprintf("channel %q", explicit)
			if reqThread != "" {
				want = fmt.Sprintf("thread_ts %q", reqThread)
			}
			all := make([]string, len(linked))
			for i, c := range linked {
				all[i] = describeConversation(c)
			}
			fail(w, http.StatusBadRequest, "this task is linked to Slack — slack_post can only reply to a linked thread, "+
				"and "+want+" isn't one. Reply to one of: "+strings.Join(all, "; ")+". "+
				"Omit channel and thread_ts to default to the oldest ("+describeConversation(linked[0])+").")
			return
		}
		channel = target.Channel
		if target.ThreadTs != "" {
			threadTs = &target.ThreadTs
		}
		name := target.ChannelName
		if target.Kind == "dm" {
			name = firstOf(target.AuthorName, target.Author)
		}
		if name != "" {
			channelName = &name
		}
	} else {
		channel = explicit
		if channel == "" {
			channel = rt.Slack.ChannelForRepo(repoName)
		}
		if !bareID.MatchString(channel) && channel != "" {
			n := strings.TrimPrefix(channel, "#")
			channelName = &n
		}
		if channel == "" {
			fail(w, http.StatusBadRequest, "no channel given and no slack channel configured (set default_channel or a repo override)")
			return
		}
		if userID.MatchString(channel) {
			if im, ok := rt.Slack.OpenIM(ctx, channel); ok {
				channel = im
			}
		}
		if reqThread != "" {
			threadTs = &reqThread
		}
	}
	send := SlackSend{Channel: channel, ChannelName: channelName, Text: text, ThreadTs: threadTs}
	if t != nil {
		id, key := t.ID, t.JiraKey
		send.TaskID, send.TaskKey = &id, &key
	}
	id, fireAt, err := rt.Slack.Enqueue(context.WithoutCancel(ctx), send)
	if err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "queued": true, "id": id, "channel": channel, "fireAt": fireAt})
}

// ── the orchestrator stage routes ───────────────────────────────────────────

func (rt *routes) prd(w http.ResponseWriter, r *http.Request) {
	body := readBody(r)
	t := rt.resolveA(r, body)
	if t == nil {
		notFound(w)
		return
	}
	prd, _ := body["prd"].(string)
	path, err := rt.Orchestrator.FinalizePRD(context.WithoutCancel(r.Context()), t.ID, prd, body["deliverables"], body["phases"])
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": path})
}

func (rt *routes) design(w http.ResponseWriter, r *http.Request) {
	body := readBody(r)
	t := rt.resolveA(r, body)
	if t == nil {
		notFound(w)
		return
	}
	design, _ := body["design"].(string)
	path, landed, err := rt.Orchestrator.FinalizeDesign(context.WithoutCancel(r.Context()), t.ID, design, strs(body["assets"]))
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	if landed == nil {
		landed = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": path, "assets": landed})
}

func (rt *routes) plan(w http.ResponseWriter, r *http.Request) {
	body := readBody(r)
	t := rt.resolveA(r, body)
	if t == nil {
		notFound(w)
		return
	}
	ctx := context.WithoutCancel(r.Context())
	switch body["action"] {
	case "create_subtask":
		c := ChildCard{FeatureID: trimmed(body["feature_id"]), Title: trimmed(body["title"]),
			Description: trimmed(body["description"]), Verification: trimmed(body["verification"]),
			DependsOn: strs(body["depends_on"]), Delivers: strs(body["delivers"]), CardType: "code",
			TasteGate: body["taste_gate"] == true}
		if c.FeatureID == "" || c.Title == "" {
			fail(w, http.StatusBadRequest, "create_subtask needs a feature_id and a title")
			return
		}
		if ct, _ := body["card_type"].(string); ct == "asset" || ct == "action" || ct == "human" {
			c.CardType = ct
		}
		res, err := rt.Orchestrator.CreateChildCard(ctx, t.ID, c)
		if err != nil {
			fail(w, http.StatusBadRequest, err.Error())
			return
		}
		msg := fmt.Sprintf("Created card %s (%s).", res.JiraKey, res.FeatureID)
		if len(res.Unresolved) > 0 {
			msg += " Could not resolve dependencies " + strings.Join(res.Unresolved, ", ") + " — create those cards first, then this one."
		}
		if res.Unresolved == nil {
			res.Unresolved = []string{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "jiraKey": res.JiraKey, "featureId": res.FeatureID,
			"unresolved": res.Unresolved, "message": msg})
	case "finalize":
		msg, err := rt.Orchestrator.FinalizePlan(ctx, t.ID, trimmed(body["spec"]))
		if err != nil {
			fail(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg})
	default:
		fail(w, http.StatusBadRequest, "unknown action: "+jsUndef(body["action"]))
	}
}

// reviewRound resolves {taskId, runId} its own way: an existing run gives both; else the cwd's task,
// with ?run= carried even when no such run exists.
func (rt *routes) reviewRound(w http.ResponseWriter, r *http.Request) {
	body := readBody(r)
	ctx := r.Context()
	runID := runParam(r)
	var taskID int64
	found := false
	if runID != nil {
		if run, _ := rt.Runs.Get(*runID); run != nil {
			taskID, found = run.TaskID, true
		}
	}
	if !found {
		cwd, ok := body["cwd"].(string)
		if _, present := body["cwd"]; !present || body["cwd"] == nil {
			cwd, ok = r.URL.Query().Get("cwd"), true
		}
		if t := rt.byCwd(ctx, cwd); ok && t != nil {
			taskID, found = t.ID, true
		}
	}
	if !found || rt.task(ctx, taskID) == nil {
		notFound(w)
		return
	}
	phases, _ := body["phases"].([]any)
	res, err := rt.Orchestrator.FinishReviewRound(context.WithoutCancel(ctx), taskID, runID, phases)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, okWith(res))
}

func (rt *routes) prReview(w http.ResponseWriter, r *http.Request) {
	body := readBody(r)
	t := rt.resolveB(r, body)
	if t == nil {
		notFound(w)
		return
	}
	approved, ok := body["approved"].(bool)
	if !ok {
		fail(w, http.StatusBadRequest, "report_pr_review needs a boolean `approved`")
		return
	}
	// "conflict" (an unresolvable merge collision) and "blocked" (good code, a required approval) take
	// their own paths; anything else is the normal capped one.
	reason := ""
	if s, _ := body["reason"].(string); s == "conflict" || s == "blocked" {
		reason = s
	}
	confidence, _ := body["confidence"].(string)
	writeJSON(w, http.StatusOK, okWith(rt.Orchestrator.FinishPrReview(context.WithoutCancel(r.Context()), t.ID, approved,
		trimmed(body["summary"]), runParam(r), body["skip_verification"] == true, reason, confidence)))
}

func (rt *routes) verify(w http.ResponseWriter, r *http.Request) {
	body := readBody(r)
	t := rt.resolveB(r, body)
	if t == nil {
		notFound(w)
		return
	}
	passed, ok := body["passed"].(bool)
	if !ok {
		fail(w, http.StatusBadRequest, "report_verification needs a boolean `passed`")
		return
	}
	var evidence []string // nil = not an array
	if arr, isArr := body["evidence_paths"].([]any); isArr {
		evidence = []string{}
		for _, e := range arr {
			if s, ok := e.(string); ok && s != "" {
				evidence = append(evidence, s)
			}
		}
	}
	confidence, _ := body["confidence"].(string)
	writeJSON(w, http.StatusOK, okWith(rt.Orchestrator.FinishVerification(context.WithoutCancel(r.Context()), t.ID, passed,
		trimmed(body["summary"]), runParam(r), evidence, confidence)))
}

func (rt *routes) blocked(w http.ResponseWriter, r *http.Request) {
	body := readBody(r)
	t := rt.resolveB(r, body)
	if t == nil {
		notFound(w)
		return
	}
	typ, _ := body["type"].(string)
	if typ != "external_pr" && typ != "external_condition" && typ != "decision" {
		typ = ""
	}
	label := trimmed(body["label"])
	if typ == "" || label == "" {
		fail(w, http.StatusBadRequest, "report_blocked needs a `type` (external_pr | external_condition | decision) and a `label`")
		return
	}
	if _, ok := body["pr_url"].(string); typ == "external_pr" && !ok {
		fail(w, http.StatusBadRequest, "an external_pr blocker needs `pr_url` (the PR the monitor should watch)")
		return
	}
	if _, ok := body["question"].(string); typ == "decision" && !ok {
		fail(w, http.StatusBadRequest, "a decision blocker needs `question` (what the user must decide)")
		return
	}
	b := Blocker{Type: typ, Label: label, PrURL: trimmed(body["pr_url"]), Probe: trimmed(body["probe"]), Question: trimmed(body["question"])}
	writeJSON(w, http.StatusOK, okWith(rt.Orchestrator.FinishReportBlocked(context.WithoutCancel(r.Context()), t.ID, b, runParam(r))))
}

func (rt *routes) actionResult(w http.ResponseWriter, r *http.Request) {
	body := readBody(r)
	t := rt.resolveB(r, body)
	if t == nil {
		notFound(w)
		return
	}
	summary := trimmed(body["summary"])
	if summary == "" {
		fail(w, http.StatusBadRequest, "report_action_result needs a `summary` (what you did + what you observed)")
		return
	}
	writeJSON(w, http.StatusOK, okWith(rt.Orchestrator.FinishActionResult(context.WithoutCancel(r.Context()), t.ID, summary, runParam(r))))
}

func (rt *routes) audit(w http.ResponseWriter, r *http.Request) {
	body := readBody(r)
	t := rt.resolveB(r, body)
	if t == nil {
		notFound(w)
		return
	}
	delivered, ok := body["delivered"].(bool)
	if !ok {
		fail(w, http.StatusBadRequest, "finish_audit needs a boolean `delivered`")
		return
	}
	writeJSON(w, http.StatusOK, okWith(rt.Orchestrator.FinishAudit(context.WithoutCancel(r.Context()), t.ID, delivered,
		trimmed(body["report"]), runParam(r))))
}
