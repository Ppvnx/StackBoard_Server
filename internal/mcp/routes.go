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

// RouteDeps are what the routes call. Slack is slack-jira-people's seam: nil leaves POST /api/mcp/slack
// unregistered (a 404, which is also what TS answers for slack_post with Slack off). The nine
// orchestrator stage routes (prd, design, plan, review-round, pr-review, verify, blocked, action-result,
// audit) are internal/orchestrator's own.
type RouteDeps struct {
	Tasks *tasks.Service
	Runs  *runs.Store
	// Slack is slack-jira-people's half of POST /api/mcp/slack.
	Slack Slack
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

// RegisterRoutes mounts the /api/mcp/* routes whose deps are present.
func RegisterRoutes(mux *http.ServeMux, d RouteDeps) {
	rt := &routes{d}
	mux.HandleFunc("GET /api/mcp/pastebin", rt.pastebinGet)
	mux.HandleFunc("POST /api/mcp/pastebin", rt.pastebinPost)
	if d.Slack != nil {
		mux.HandleFunc("POST /api/mcp/slack", rt.slack)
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

func trimmed(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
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
