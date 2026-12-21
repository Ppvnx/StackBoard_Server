package hooks

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/autocompact"
	"github.com/Ppvnx/StackBoard_Server/internal/bgtasks"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/outbound"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/subagents"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

type fixture struct {
	t      *testing.T
	sink   *Sink
	db     *sql.DB
	ts     *tasks.Service
	rs     *runs.Store
	bus    *bus.Bus
	notes  []Notification
	solved [][]string
}

func newFixture(t *testing.T, settingsJSON string) *fixture {
	t.Helper()
	dir := t.TempDir()
	d, err := db.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	sp := filepath.Join(dir, "settings.json")
	_ = os.WriteFile(sp, []byte(settingsJSON), 0o644)
	st, err := settings.Open(sp, settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	b := bus.New()
	f := &fixture{t: t, db: d, bus: b, ts: &tasks.Service{DB: d, Bus: b, Settings: st}, rs: &runs.Store{DB: d}}
	f.sink = New(Deps{DB: d, Bus: b, Settings: st.Get, Tasks: f.ts, Runs: f.rs,
		PTY:       pty.New(pty.Deps{DB: d, Bus: b, Settings: st.Get}),
		BgTasks:   &bgtasks.Store{DB: d, Bus: b},
		Subagents: &subagents.Store{DB: d, Bus: b},
		Cache:     &autocompact.Cache{Bus: b},
		LogPath:   filepath.Join(dir, "hooks.jsonl"),
		Seams: Seams{
			PR: stubPR,
			Notify: func(n Notification) *NotificationRef {
				f.notes = append(f.notes, n)
				return &NotificationRef{ID: int64(len(f.notes)), Type: n.Type, Title: n.Title}
			},
			ResolveNotifications: func(_ int64, types []string) { f.solved = append(f.solved, types) },
		}})
	return f
}

// card is a task in column with a running run.
func (f *fixture) card(column string) (taskID, runID int64) {
	f.t.Helper()
	ctx := context.Background()
	tk, err := f.ts.Create(ctx, tasks.CreateInput{Title: "card"})
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.ts.Move(ctx, tk.ID, column); err != nil {
		f.t.Fatal(err)
	}
	r, err := f.rs.Create(tk.ID, runs.CreateOpts{})
	if err != nil {
		f.t.Fatal(err)
	}
	return tk.ID, r.ID
}

func (f *fixture) hook(event string, runID int64, body string) string {
	q := url.Values{}
	if runID != 0 {
		q.Set("run", fmt.Sprint(runID))
	}
	return string(f.sink.Handle(context.Background(), event, q, []byte(body)))
}

func (f *fixture) task(id int64) *tasks.Task {
	tk, _ := f.ts.Get(context.Background(), id)
	return tk
}

func (f *fixture) scalar(q string, args ...any) any {
	var v any
	if err := f.db.QueryRow(q, args...).Scan(&v); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
	return v
}

func TestResponsesAreTheGrepContract(t *testing.T) {
	f := newFixture(t, `{}`)
	if got := f.hook("PreToolUse", 0, `not json`); got != `{"ok":true,"decision":"allow"}` {
		t.Errorf("bad JSON on PreToolUse: %s", got)
	}
	if got := f.hook("Stop", 0, `{}`); got != `{"ok":true}` {
		t.Errorf("no task: %s", got)
	}
	if got := f.hook("PreToolUse", 424242, `{}`); got != `{"ok":true,"decision":"allow"}` {
		t.Errorf("unknown run: %s", got)
	}
	if got := string(denyJSON(`use <queue_pr_comment> & wait`)); got !=
		`{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"use <queue_pr_comment> & wait"}}` {
		t.Errorf("deny bytes: %s", got)
	}
	if got := string(blockJSON("StackBoard: x")); got != `{"decision":"block","reason":"StackBoard: x"}` {
		t.Errorf("block bytes: %s", got)
	}
}

// ?guard=1 answers the outbound guard and NEVER resolves a task from cwd.
func TestGuardNeverTouchesATask(t *testing.T) {
	f := newFixture(t, `{}`)
	f.sink.d.OutboundDeny = func(cmd, _ string) string {
		if strings.HasPrefix(cmd, "gh pr comment") {
			return "use queue_pr_comment"
		}
		return ""
	}
	q := url.Values{"guard": {"1"}}
	got := string(f.sink.Handle(context.Background(), "PreToolUse", q, []byte(`{"tool_name":"Bash","cwd":"/","tool_input":{"command":"gh pr comment 1 -b hi"}}`)))
	if got != string(denyJSON("use queue_pr_comment")) {
		t.Errorf("guard deny: %s", got)
	}
	if got := string(f.sink.Handle(context.Background(), "PreToolUse", q, []byte(`{"tool_name":"Bash","tool_input":{"command":"ls"}}`))); got != `{"ok":true}` {
		t.Errorf("guard allow carries no decision: %s", got)
	}
	// A non-Bash tool is asked of the Jira MCP deny, with the payload's cwd never read.
	f.sink.d.JiraMCPDeny = func(tool string) string {
		if tool == "mcp__jira__jira_create_issue" {
			return "use jira_propose"
		}
		return ""
	}
	if got := string(f.sink.Handle(context.Background(), "PreToolUse", q, []byte(`{"tool_name":"mcp__jira__jira_create_issue","cwd":"/"}`))); got != string(denyJSON("use jira_propose")) {
		t.Errorf("guard Jira MCP deny: %s", got)
	}
	if got := string(f.sink.Handle(context.Background(), "PostToolUse", q, []byte(`{"tool_name":"mcp__jira__jira_create_issue"}`))); got != `{"ok":true}` {
		t.Errorf("only PreToolUse is guarded: %s", got)
	}
}

// A BBot Chat's shell (?guard=1) may make the moves on the rows of the cards it claimed — approve
// included — judged by its Claude session id; any other session meets the guard as before.
func TestGuardOpensClaimedMoves(t *testing.T) {
	f := newFixture(t, `{}`)
	f.sink.d.OutboundDeny = func(cmd, _ string) string { return outbound.DirectPostDenyReason(cmd, nil) }
	f.sink.d.ClaimedMoves = func(_ context.Context, session string) []string {
		if session == "bbot-1" {
			return []string{"/api/v2/session-messages/10/approve"}
		}
		return nil
	}
	q := url.Values{"guard": {"1"}}
	body := func(session string) []byte {
		return []byte(`{"session_id":"` + session + `","tool_name":"Bash","tool_input":{"command":"stackboard api POST /api/v2/session-messages/10/approve"}}`)
	}
	if got := string(f.sink.Handle(context.Background(), "PreToolUse", q, body("bbot-1"))); got != `{"ok":true}` {
		t.Errorf("the claiming chat was refused its own row: %s", got)
	}
	if got := string(f.sink.Handle(context.Background(), "PreToolUse", q, body("other"))); !strings.Contains(got, "deny") {
		t.Errorf("another session approved a send: %s", got)
	}
}

// Typing into another session is denied to a TASK session only: BBot and the user's own chats come in
// on ?guard=1, and their sends are the user's word.
func TestInjectDenyIsTaskSessionsOnly(t *testing.T) {
	f := newFixture(t, `{}`)
	_, run := f.card("in_progress")
	asked := 0
	f.sink.d.InjectDeny = func(cmd string) string {
		asked++
		if strings.Contains(cmd, "task inject") {
			return "use message_session"
		}
		return ""
	}
	body := `{"tool_name":"Bash","cwd":"/","tool_input":{"command":"stackboard task inject 7 hi"}}`
	if got := f.hook("PreToolUse", run, body); got != string(denyJSON("use message_session")) {
		t.Errorf("task session inject: %s", got)
	}
	asked = 0
	if got := string(f.sink.Handle(context.Background(), "PreToolUse", url.Values{"guard": {"1"}}, []byte(body))); got != `{"ok":true}` || asked != 0 {
		t.Errorf("?guard=1 must not ask InjectDeny: %s (asked %d)", got, asked)
	}
}

// A task session's PreToolUse checks the Jira MCP deny (before the doc gate) and hands the Bash deny
// the payload's cwd.
func TestTaskSessionJiraMCPDenyAndCwd(t *testing.T) {
	f := newFixture(t, `{}`)
	_, run := f.card("in_progress")
	var gotCwd string
	f.sink.d.OutboundDeny = func(_, cwd string) string { gotCwd = cwd; return "" }
	f.sink.d.JiraMCPDeny = func(tool string) string {
		if strings.Contains(tool, "editJiraIssue") {
			return "use jira_propose"
		}
		return ""
	}
	if got := f.hook("PreToolUse", run, `{"tool_name":"mcp__claude_ai_Atlassian_MCP__editJiraIssue","tool_input":{}}`); got != string(denyJSON("use jira_propose")) {
		t.Errorf("task Jira MCP deny: %s", got)
	}
	f.hook("PreToolUse", run, `{"tool_name":"Bash","cwd":"/tmp/wt","tool_input":{"command":"python3 x.py"}}`)
	if gotCwd != "/tmp/wt" {
		t.Errorf("the Bash deny got cwd %q", gotCwd)
	}
}

func TestPermissionParkAndAnswer(t *testing.T) {
	f := newFixture(t, `{}`)
	task, run := f.card("in_progress")
	f.hook("Notification", run, `{"notification_type":"permission_prompt"}`)
	if c := f.task(task).ColumnID; c != "awaiting_feedback" {
		t.Fatalf("parked in %s", c)
	}
	if !f.ts.AwaitingPermission(run) {
		t.Error("the run is marked waiting on the dialog")
	}
	f.hook("PostToolUse", run, `{"tool_name":"Bash","tool_input":{"command":"ls"},"tool_response":{}}`)
	if c := f.task(task).ColumnID; c != "in_progress" {
		t.Errorf("the answer un-parks: %s", c)
	}
}

func TestPreCompactBlockIsCompact(t *testing.T) {
	f := newFixture(t, `{"token_saving":{"auto_compact":{"enabled":true}}}`)
	task, run := f.card("in_progress")
	_ = f.ts.SetMode(context.Background(), task, "auto_compact", "off")
	_, _ = f.db.Exec(`UPDATE agent_run SET last_activity_at = unixepoch() - 3600 WHERE id = ?`, run)
	got := f.hook("PreCompact", run, `{"trigger":"auto"}`)
	if got != `{"decision":"block","reason":"StackBoard: Auto-compact is off for this task"}` {
		t.Errorf("block: %s", got)
	}
	if v := f.scalar(`SELECT compacted_at FROM agent_run WHERE id = ?`, run); v != nil {
		t.Error("a blocked compaction records nothing")
	}
	_, _ = f.db.Exec(`UPDATE agent_run SET last_activity_at = unixepoch() WHERE id = ?`, run)
	if got := f.hook("PreCompact", run, `{"trigger":"auto"}`); got != `{"ok":true}` {
		t.Errorf("a context-full compaction is never blocked: %s", got)
	}
}

func TestPostCompactPingIsSilentForTheSweepsOwn(t *testing.T) {
	f := newFixture(t, `{}`)
	_, run := f.card("in_progress")
	compacted := 0
	f.bus.On(bus.RunCompacted, func(any) { compacted++ })
	_ = f.rs.MarkAutoCompactPending(run)
	f.hook("PostCompact", run, `{"trigger":"auto"}`)
	f.hook("PostCompact", run, `{"trigger":"manual"}`)
	var pings []string
	for _, n := range f.notes {
		if n.Type == "compacted" {
			pings = append(pings, n.Title)
		}
	}
	if len(pings) != 1 || compacted != 2 {
		t.Errorf("pings %v, run.compacted %d: the sweep's compaction stays silent, a manual one pings", pings, compacted)
	}
}

func TestPRBackstop(t *testing.T) {
	f := newFixture(t, `{}`)
	task, run := f.card("in_progress")
	post := func(cmd, out string, exit int) {
		f.hook("PostToolUse", run, fmt.Sprintf(`{"tool_name":"Bash","tool_input":{"command":%q},"tool_response":{"stdout":%q,"exit_code":%d}}`, cmd, out, exit))
	}
	post("gh pr list", "https://github.com/acme/app/pull/1", 0)
	post("gh pr create --fill", "https://github.com/acme/app/pull/2", 1)
	post("gh pr create --fill", "https://github.com/acme/app/pull/3\n", 0)
	prs, _ := f.ts.TaskPRs(context.Background(), task)
	var urls []string
	for _, p := range prs {
		urls = append(urls, p.URL)
	}
	if !slices.Equal(urls, []string{"https://github.com/acme/app/pull/3"}) {
		t.Errorf("owned PRs %v: a read and a failed create attach nothing", urls)
	}
}

func TestStopIdleBookkeeping(t *testing.T) {
	f := newFixture(t, `{}`)
	task, run := f.card("in_progress")
	_ = f.ts.SetMode(context.Background(), task, "judge", "off")
	idle := 0
	f.bus.On(bus.RunIdle, func(any) { idle++ })
	f.hook("Stop", run, `{"session_title":"my-title","background_tasks":[{"id":"w","type":"monitor","status":"running"}]}`)
	if idle != 1 || len(f.notes) != 1 || f.notes[0].Title != "Session my-title Stopped" || f.notes[0].RunID != run {
		t.Errorf("a monitor is not work: idle %d, notes %+v", idle, f.notes)
	}
	if c := f.task(task).ColumnID; c != "in_progress" {
		t.Errorf("an explicit-Off judge leaves the card in %s", c)
	}
	f.hook("Stop", run, `{"background_tasks":[{"id":"b","type":"shell","status":"running","command":"make test"}]}`)
	if idle != 1 || f.scalar(`SELECT bg_task_at IS NOT NULL FROM agent_run WHERE id = ?`, run) != int64(1) {
		t.Error("a live background task holds the run: no run.idle, bg_task_at stamped")
	}
}

func TestRateLimitStopFailureRereadsUsage(t *testing.T) {
	f := newFixture(t, `{}`)
	_, run := f.card("in_progress")
	n := 0
	f.sink.d.ForceUsageRefresh = func() { n++ }
	f.hook("StopFailure", run, `{"error":"server_error"}`)
	f.hook("StopFailure", run, `{"error":"rate_limit"}`)
	if n != 1 {
		t.Errorf("only a rate_limit StopFailure re-reads the seats: %d refreshes", n)
	}
}

func TestAgentState(t *testing.T) {
	f := newFixture(t, `{}`)
	task, run := f.card("in_progress")
	f.hook("AgentState", run, `{"state":"in_progress","reason":"x"}`)
	if c := f.task(task).ColumnID; c != "in_progress" {
		t.Fatalf("an invalid state moved the card to %s", c)
	}
	// Blocked is the user's lane (#4820): an old session's mark_blocked lands in Awaiting User Action.
	f.hook("AgentState", run, `{"state":"blocked","reason":"  needs a secret  "}`)
	tk := f.task(task)
	if tk.ColumnID != "awaiting_user_action" || deref(tk.JudgeLastSource) != "agent" || deref(tk.JudgeLastReason) != "needs a secret" {
		t.Errorf("blocked: %s %v %v", tk.ColumnID, deref(tk.JudgeLastSource), deref(tk.JudgeLastReason))
	}
	// A zero-human child parked on the user pings.
	child, crun := f.card("in_progress")
	_, _ = f.db.Exec(`UPDATE task SET orchestrator = '{"kind":"child"}' WHERE id = ?`, child)
	f.hook("AgentState", crun, `{"state":"awaiting_user_action","reason":"sudo"}`)
	last := f.notes[len(f.notes)-1]
	if last.Type != "auto_start" || !strings.HasSuffix(last.Title, " needs you: sudo") {
		t.Errorf("child escalation %+v", last)
	}
}

func TestUserPromptIsGatedForADispatcherOwnedStage(t *testing.T) {
	f := newFixture(t, `{}`)
	task, run := f.card("awaiting_feedback")
	f.hook("UserPromptSubmit", run, `{"prompt":"go on"}`)
	if c := f.task(task).ColumnID; c != "in_progress" {
		t.Errorf("a reply un-parks: %s", c)
	}
	if len(f.solved) != 1 || f.solved[0] != nil {
		t.Errorf("a typed reply reads every row, resolved %v", f.solved)
	}
	f.hook("UserPromptSubmit", run, `{"prompt":"<task-notification>done</task-notification>"}`)
	if len(f.solved) != 2 || !slices.Equal(f.solved[1], waitingTypes) {
		t.Errorf("a harness prompt resolves only the waiting rows, resolved %v", f.solved)
	}
	child, crun := f.card("pending_done")
	_, _ = f.db.Exec(`UPDATE task SET orchestrator = '{"kind":"child"}' WHERE id = ?`, child)
	f.hook("UserPromptSubmit", crun, `{"prompt":"check the background task"}`)
	if c := f.task(child).ColumnID; c != "pending_done" {
		t.Errorf("a child's gated stage moved to %s", c)
	}
}

func TestClearBundle(t *testing.T) {
	f := newFixture(t, `{}`)
	task, run := f.card("in_progress")
	ctx := context.Background()
	f.hook("UserPromptSubmit", run, `{"prompt":"build it"}`)
	_, _ = f.ts.SetPastebin(ctx, task, "scratch")
	f.hook("SessionStart", run, `{"source":"clear"}`)
	tk := f.task(task)
	if tk.ColumnID != "pending_done" || deref(tk.JudgeLastSource) != "auto" {
		t.Errorf("a /clear surfaces the card: %s by %s", tk.ColumnID, deref(tk.JudgeLastSource))
	}
	if tk.LastUserPrompt != nil || deref(tk.Pastebin) != "" {
		t.Errorf("the wiped conversation's prompt/pastebin survived: %v %v", tk.LastUserPrompt, tk.Pastebin)
	}
	if f.scalar(`SELECT cleared_at IS NOT NULL FROM agent_run WHERE id = ?`, run) != int64(1) {
		t.Error("the run is marked cleared")
	}
}

// A /clear typed into a harness whose hooks report none (agy, cursor) comes through the PTY seam and
// parks the card the same way: Pending Done, run marked cleared — the priority queue's "idle" row.
func TestTypedClearParksTheCardIdle(t *testing.T) {
	f := newFixture(t, `{}`)
	task, run := f.card("awaiting_user_action")
	f.sink.ConversationCleared(task, run)
	if c := f.task(task).ColumnID; c != "pending_done" {
		t.Errorf("a typed /clear left the card in %s", c)
	}
	if f.scalar(`SELECT cleared_at IS NOT NULL FROM agent_run WHERE id = ?`, run) != int64(1) {
		t.Error("the run is not marked cleared")
	}
}

// /stackboard_clear, typed or as the TUI submits the plugin's: blocked (the model never sees it), the
// card reset to Backlog with its work dropped; an orchestrator card is refused untouched.
func TestStackboardClearResetsTheCard(t *testing.T) {
	f := newFixture(t, `{}`)
	var reset []int64
	f.sink.d.ResetTask = func(id int64) { reset = append(reset, id) }
	for _, prompt := range []string{"/stackboard_clear", " /stackboard:stackboard_clear\n"} {
		task, run := f.card("in_progress")
		_, _ = f.db.Exec(`INSERT INTO task_document (task_id, url) VALUES (?, 'https://x/doc')`, task)
		out := f.hook("UserPromptSubmit", run, fmt.Sprintf(`{"prompt":%q}`, prompt))
		if !strings.Contains(out, `"decision":"block"`) {
			t.Fatalf("%q not blocked: %s", prompt, out)
		}
		if c := f.task(task).ColumnID; c != "backlog" {
			t.Errorf("%q left the card in %s", prompt, c)
		}
		if f.scalar(`SELECT COUNT(*) FROM task_document WHERE task_id = ?`, task) != int64(0) ||
			f.scalar(`SELECT COUNT(*) FROM user_prompt WHERE task_id = ?`, task) != int64(0) {
			t.Errorf("%q kept the card's work, or recorded itself as a prompt", prompt)
		}
		if !slices.Contains(reset, task) {
			t.Errorf("%q skipped the ResetTask seam", prompt)
		}
	}
	task, run := f.card("in_progress")
	if out := f.hook("UserPromptSubmit", run, `{"prompt":"/stackboard_clear please"}`); strings.Contains(out, "block") {
		t.Errorf("an ordinary prompt was blocked: %s", out)
	}
	_, _ = f.db.Exec(`UPDATE task SET orchestrator = '{"kind":"child"}' WHERE id = ?`, task)
	out := f.hook("UserPromptSubmit", run, `{"prompt":"/stackboard_clear"}`)
	if !strings.Contains(out, "orchestrator") || f.task(task).ColumnID != "in_progress" {
		t.Errorf("an orchestrator card: %s, %s", out, f.task(task).ColumnID)
	}
	// The PTY path (any harness): the same reset with no hook payload; a refusal lets the text through.
	if f.sink.ResetTask(task, run) {
		t.Error("the PTY path took an orchestrator card")
	}
	other, orun := f.card("in_review")
	if !f.sink.ResetTask(other, orun) || f.task(other).ColumnID != "backlog" ||
		f.scalar(`SELECT COUNT(*) FROM agent_run WHERE task_id = ?`, other) != int64(0) {
		t.Errorf("the PTY path did not reset the card: %s", f.task(other).ColumnID)
	}
}

// liveRuns reports runs as having a PTY up; the rest of tasks.Sessions is unused here.
type liveRuns struct {
	tasks.Sessions
	ids []int64
}

func (l liveRuns) LiveRunIDs() []int64 { return l.ids }

// A /clear typed mid-turn fires SessionEnd + SessionStart and never Stop: the wiped turn must not keep
// the run "working", or the priority queue reads the card as mid-turn and hides it until the heartbeat
// runs out.
func TestClearMidTurnEndsTheTurn(t *testing.T) {
	f := newFixture(t, `{}`)
	_, run := f.card("in_progress")
	f.ts.Sessions = liveRuns{ids: []int64{run}}
	f.hook("UserPromptSubmit", run, `{"prompt":"build it"}`)
	f.hook("PreToolUse", run, `{"tool_name":"Bash","tool_input":{"command":"ls"}}`)
	if !slices.Contains(f.ts.WorkingRunIDs(), run) {
		t.Fatal("a turn in flight is working")
	}
	f.hook("SessionEnd", run, `{"reason":"clear"}`)
	f.hook("SessionStart", run, `{"source":"clear"}`)
	if slices.Contains(f.ts.WorkingRunIDs(), run) {
		t.Error("a /clear left the run working")
	}
}

func TestSessionEndClearArchivesTheDyingTranscript(t *testing.T) {
	f := newFixture(t, `{}`)
	task, run := f.card("in_progress")
	key := "sb-1-card"
	_ = f.ts.SetClaudeSessionID(context.Background(), task, &key)
	dir := t.TempDir()
	sid := "0f0e8a1c-0000-4000-8000-000000000001"
	tp := filepath.Join(dir, sid+".jsonl")
	_ = os.WriteFile(tp, []byte(`{"type":"custom-title","customTitle":"sb-1-card","sessionId":"`+sid+`"}`+"\n"), 0o644)
	f.hook("SessionEnd", run, fmt.Sprintf(`{"reason":"clear","transcript_path":%q,"session_id":"other"}`, tp))
	if cur, _ := pty.CurrentTitleOf(tp); cur != "sb-1-card" {
		t.Errorf("a mismatched session id re-titled the file: %s", cur)
	}
	f.hook("SessionEnd", run, fmt.Sprintf(`{"reason":"clear","transcript_path":%q,"session_id":%q}`, tp, sid))
	if cur, _ := pty.CurrentTitleOf(tp); !strings.HasPrefix(cur, "sb-1-card-cleared-") {
		t.Errorf("the dying transcript keeps the title: %s", cur)
	}
}

// A /rename to a name other transcripts hold (in any case, however old): the renamed session keeps it.
func TestRenameArchivesOtherHoldersOfTheTitle(t *testing.T) {
	f := newFixture(t, `{}`)
	task, run := f.card("in_progress")
	dir := t.TempDir()
	write := func(uuid, title string, age time.Duration) string {
		p := filepath.Join(dir, uuid+".jsonl")
		_ = os.WriteFile(p, []byte(`{"type":"custom-title","customTitle":"`+title+`","sessionId":"`+uuid+`"}`+"\n"), 0o644)
		at := time.Now().Add(-age)
		_ = os.Chtimes(p, at, at)
		return p
	}
	old, other := write("old", "CrossMorph", 30*24*time.Hour), write("other", "u", 0)
	me := write("me", "crossmorph", 0)
	f.hook("UserPromptSubmit", run, fmt.Sprintf(`{"session_title":"crossmorph","transcript_path":%q,"session_id":"me","prompt":"hi"}`, me))
	if tk := f.task(task); deref(tk.ClaudeSessionID) != "crossmorph" {
		t.Fatalf("the rename is adopted: %v", tk.ClaudeSessionID)
	}
	for p, want := range map[string]string{me: "crossmorph", other: "u"} {
		if cur, _ := pty.CurrentTitleOf(p); cur != want {
			t.Errorf("%s re-titled to %s", filepath.Base(p), cur)
		}
	}
	if cur, _ := pty.CurrentTitleOf(old); !strings.HasPrefix(cur, "CrossMorph-cleared-") {
		t.Errorf("the older holder keeps the name: %s", cur)
	}
}

func TestGoalScan(t *testing.T) {
	dir := t.TempDir()
	write := func(lines ...string) string {
		p := filepath.Join(dir, fmt.Sprintf("%d.jsonl", time.Now().UnixNano()))
		_ = os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o644)
		return p
	}
	unmet := `{"type":"attachment","attachment":{"type":"goal_status","met":false}}`
	cases := []struct {
		name  string
		lines []string
		want  bool
	}{
		{"no goal", []string{`{"type":"user"}`}, false},
		{"unmet", []string{unmet, `{"type":"assistant"}`}, true},
		{"met", []string{unmet, `{"type":"attachment","attachment":{"type":"goal_status","met":true}}`}, false},
		{"failed", []string{`{"type":"attachment","attachment":{"type":"goal_status","met":false,"failed":true}}`}, false},
		{"cleared after", []string{unmet, `{"type":"system","content":"<local-command-stdout>Goal cleared: x"}`}, false},
		{"prose mention after", []string{unmet, `not json "type":"goal_status" in prose`}, true},
		{"top-level status", []string{`{"type":"goal_status","met":false}`}, true},
	}
	for _, c := range cases {
		if got := hasActiveUnmetGoal(write(c.lines...)); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
	if hasActiveUnmetGoal(filepath.Join(dir, "missing")) {
		t.Error("a missing transcript drives nothing")
	}
}

func TestGhRunURLs(t *testing.T) {
	got := ghRunURLs("gh run view 12345678 --job 87654321 -R acme/app --log", "/nonexistent", map[string]bool{})
	if !slices.Equal(got, []string{"https://github.com/acme/app/actions/runs/12345678"}) {
		t.Errorf("job id dropped, repo from -R: %v", got)
	}
	if got := ghRunURLs("gh run watch 12345678 -R acme/app", "/", map[string]bool{"12345678": true}); got != nil {
		t.Errorf("an id already recorded from the output: %v", got)
	}
	if got := ghRunURLs("gh pr view 12345678", "/", nil); got != nil {
		t.Errorf("not a gh run: %v", got)
	}
}

// Only Claude follows a compaction with SessionStart(compact): any other harness's PostCompact is
// where the run is marked compacted and its context reset — else the auto-compact sweep, reading an
// unmarked run still over the threshold, sends /compact again every idle window.
func TestPostCompactResetsANonClaudeRun(t *testing.T) {
	f := newFixture(t, `{"providers":[{"id":"g","label":"Antigravity","type":"agy","env":{}}],"launchers":[{"name":"g","provider":"g"}]}`)
	task, run := f.card("awaiting_user_action")
	_, _ = f.db.Exec(`UPDATE task SET last_launched_with = 'g' WHERE id = ?`, task)
	_, _ = f.db.Exec(`UPDATE agent_run SET context_tokens = 158000, last_activity_at = unixepoch() WHERE id = ?`, run)
	f.hook("PreCompact", run, `{"trigger":"manual","custom_instructions":""}`)
	f.hook("PostCompact", run, `{"trigger":"manual"}`)
	if f.scalar(`SELECT compacted_at IS NOT NULL AND context_tokens IS NULL AND last_activity_at IS NULL FROM agent_run WHERE id = ?`, run) != int64(1) {
		t.Error("an agy PostCompact marks the run compacted and resets its context")
	}
	if f.task(task).ColumnID != "awaiting_user_action" {
		t.Error("a compaction is not the user: the card stays parked")
	}
}

func TestCodexSessionMemory(t *testing.T) {
	s := New(Deps{})
	if s.rememberCodexSession(1, "a") != "" || s.rememberCodexSession(1, "b") != "a" || s.rememberCodexSession(0, "x") != "" {
		t.Error("the previous id per run")
	}
	for i := int64(2); i <= 1001; i++ {
		s.rememberCodexSession(i, "s")
	}
	if len(s.codexIDs) != 1000 || s.rememberCodexSession(1, "c") != "" {
		t.Errorf("capped at 1000, oldest first (%d)", len(s.codexIDs))
	}
}

// A Claude SessionStart teaches resume where Claude keeps the cwd's transcripts, whatever the guess.
func TestSessionStartTeachesThePoolDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	f := newFixture(t, `{}`)
	_, run := f.card("in_progress")
	real := filepath.Join(home, ".claude", "projects", "claude-named-it-this")
	f.hook("SessionStart", run, fmt.Sprintf(`{"source":"startup","cwd":"/work/drifted","transcript_path":%q}`, filepath.Join(real, "u-1.jsonl")))
	if got := pty.PoolDirForCwd("/work/drifted"); got != real {
		t.Fatalf("resume looks in %s, Claude writes to %s", got, real)
	}
}
