package hooks

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Codex runs Claude's own commands: the guard fails closed and prints its deny, a block is grepped
// back, Stop retries through a host bounce — a fire-and-forget curl did none of that.
func TestCodexCommandIsClaudes(t *testing.T) {
	task, _ := settingsObj(Base(FamilyTask))
	if got := CodexCommand(task, "PreToolUse", "Bash", "/a b/sb"); got != `'/a b/sb' 'hook' 'post' '$HOOK_BASE_URL/api/agent-hooks/PreToolUse?run=$STACKBOARD_RUN_ID'` {
		t.Errorf("PreToolUse %s", got)
	}
	if got := CodexCommand(task, "UserPromptSubmit", "", "x"); !strings.Contains(got, `| grep -F '"decision":"block"'`) {
		t.Errorf("UserPromptSubmit %s", got)
	}
	if got := CodexCommand(task, "Stop", "", "x"); !strings.HasPrefix(got, "p=$(cat); n=0; until") {
		t.Errorf("Stop %s", got)
	}
	if got := CodexCommand(task, "PermissionRequest", "", "x"); !strings.Contains(got, "/api/agent-hooks/PermissionRequest?run=") {
		t.Errorf("PermissionRequest %s", got)
	}
	if got := CodexCommand(task, "Interrupt", "", "x"); !strings.HasPrefix(got, "p=$(cat); n=0; until") || !strings.Contains(got, "/api/agent-hooks/Interrupt?run=") {
		t.Errorf("Interrupt %s", got)
	}
	if got := CodexCommand(task, "PreToolUse", "NoSuchTool", "x"); got != "" {
		t.Errorf("no Claude group: %q", got)
	}
}

func TestCodexContextTokens(t *testing.T) {
	f := filepath.Join(t.TempDir(), "rollout.jsonl")
	_ = os.WriteFile(f, []byte(`{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"total_tokens":9000,"reasoning_output_tokens":0}}}}
{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":18857,"output_tokens":541,"reasoning_output_tokens":500,"total_tokens":19398}}}}
{"type":"response_item","payload":{"type":"message"}}
`), 0o644)
	if n, ok := codexContextTokens(f); !ok || n != 18898 {
		t.Errorf("got %v %v", n, ok)
	}
	if _, ok := codexContextTokens(""); ok {
		t.Error("no rollout, no count")
	}
}

const codexSettings = `{"providers":[{"id":"cx","label":"Codex","type":"codex","env":{}}],"launchers":[{"name":"cx","provider":"cx"}]}`

func TestCodexStopRecordsContextAndPermissionParks(t *testing.T) {
	f := newFixture(t, codexSettings)
	task, run := f.card("in_progress")
	_, _ = f.db.Exec(`UPDATE task SET last_launched_with = 'cx' WHERE id = ?`, task)
	_ = f.ts.SetMode(context.Background(), task, "judge", "off")
	rollout := filepath.Join(t.TempDir(), "rollout.jsonl")
	_ = os.WriteFile(rollout, []byte(`{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"total_tokens":120000}}}}`+"\n"), 0o644)

	f.hook("PermissionRequest", run, `{"tool_name":"Bash"}`)
	if c := f.task(task).ColumnID; c != "awaiting_feedback" {
		t.Errorf("a Codex permission request parks the card: %s", c)
	}
	f.hook("PreToolUse", run, `{"tool_name":"Bash","tool_input":{"command":"ls"}}`)
	if c := f.task(task).ColumnID; c != "in_progress" {
		t.Errorf("answering it un-parks the card: %s", c)
	}
	f.hook("Stop", run, `{"transcript_path":"`+rollout+`"}`)
	if v := f.scalar(`SELECT context_tokens FROM agent_run WHERE id = ?`, run); v != int64(120000) {
		t.Errorf("Codex's context from its rollout: %v", v)
	}
}

func TestASubagentsPromptIsNotTheUsers(t *testing.T) {
	f := newFixture(t, codexSettings)
	task, run := f.card("awaiting_user_action")
	f.hook("UserPromptSubmit", run, `{"prompt":"look at x","agent_id":"a1","agent_type":"worker"}`)
	if c := f.task(task).ColumnID; c != "awaiting_user_action" {
		t.Errorf("a subagent's prompt moved the card: %s", c)
	}
}

// A non-Claude resume key is a conversation UUID, not a name: the pings carry the task's title.
func TestNonClaudePingsNameTheTask(t *testing.T) {
	f := newFixture(t, codexSettings)
	task, run := f.card("in_progress")
	_, _ = f.db.Exec(`UPDATE task SET last_launched_with = 'cx', claude_session_id = '01a27d49-3838-7e41-8415-6ad70e50ac83' WHERE id = ?`, task)
	_ = f.ts.SetMode(context.Background(), task, "judge", "off")
	f.hook("Stop", run, `{}`)
	for _, n := range f.notes {
		if strings.Contains(n.Title, "01a27d49") {
			t.Errorf("ping named by UUID: %s", n.Title)
		}
	}
	if len(f.notes) == 0 {
		t.Fatal("no ping to check")
	}
}

// A Codex subagent's transcript is its own rollout, named only by SubagentStop: its start records
// none rather than a Claude path that is never there.
func TestCodexSubagentTranscript(t *testing.T) {
	f := newFixture(t, codexSettings)
	task, run := f.card("in_progress")
	_, _ = f.db.Exec(`UPDATE task SET last_launched_with = 'cx' WHERE id = ?`, task)
	f.hook("SubagentStart", run, `{"agent_id":"t-2","agent_type":"worker","transcript_path":"/c/rollout-p.jsonl"}`)
	if v := f.scalar(`SELECT transcript_path IS NULL FROM subagent WHERE task_id = ?`, task); v != int64(1) {
		t.Errorf("a derived Claude path for a Codex subagent")
	}
	f.hook("SubagentStop", run, `{"agent_id":"t-2","agent_type":"worker","agent_transcript_path":"/c/rollout-t-2.jsonl"}`)
	if v := f.scalar(`SELECT status || ' ' || transcript_path FROM subagent WHERE task_id = ?`, task); v != "completed /c/rollout-t-2.jsonl" {
		t.Errorf("subagent row %v", v)
	}
}

// Codex names its clear: a fork or a resume into another thread changes the id and is not one; only
// a Codex sending no source is read off the id change.
func TestCodexClearIsItsSource(t *testing.T) {
	f := newFixture(t, codexSettings)
	start := func(body string) string {
		task, run := f.card("in_progress")
		_, _ = f.db.Exec(`UPDATE task SET last_launched_with = 'cx' WHERE id = ?`, task)
		f.hook("SessionStart", run, `{"session_id":"a","source":"startup"}`)
		f.hook("SessionStart", run, body)
		return f.task(task).ColumnID
	}
	for body, want := range map[string]string{
		`{"session_id":"b","source":"fork"}`:   "in_progress",
		`{"session_id":"b","source":"resume"}`: "in_progress",
		`{"session_id":"b","source":"clear"}`:  "pending_done",
		`{"session_id":"b"}`:                   "pending_done",
	} {
		if got := start(body); got != want {
			t.Errorf("%s: %s, want %s", body, got, want)
		}
	}
}

// An Escape fires Codex's Interrupt and no Stop: it ends the turn as an aborted Stop — idle at once,
// no judge, no "Stopped" ping — instead of reading "working" until the heartbeat lapses.
func TestCodexInterruptEndsTheTurn(t *testing.T) {
	f := newFixture(t, codexSettings)
	task, run := f.card("in_progress")
	_, _ = f.db.Exec(`UPDATE task SET last_launched_with = 'cx' WHERE id = ?`, task)
	f.ts.Sessions = liveRuns{ids: []int64{run}}
	f.hook("UserPromptSubmit", run, `{"prompt":"build it"}`)
	if !slices.Contains(f.ts.WorkingRunIDs(), run) {
		t.Fatal("a turn in flight is working")
	}
	f.hook("Interrupt", run, `{"session_id":"a","turn_id":"t"}`)
	if slices.Contains(f.ts.WorkingRunIDs(), run) || len(f.notes) != 0 || f.task(task).ColumnID != "in_progress" {
		t.Errorf("an Escape: working %v, pings %v, column %s", slices.Contains(f.ts.WorkingRunIDs(), run), f.notes, f.task(task).ColumnID)
	}
}

// Codex's memory agent runs with the session's env from $CODEX_HOME/memories: its prompt is not the
// user's, its id not the resume key — only the guard applies to it.
func TestCodexMemoryAgentIsNotTheSession(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	f := newFixture(t, codexSettings)
	task, run := f.card("awaiting_user_action")
	_, _ = f.db.Exec(`UPDATE task SET last_launched_with = 'cx', claude_session_id = 'mine' WHERE id = ?`, task)
	mem := filepath.Join(home, "memories")
	f.hook("UserPromptSubmit", run, `{"session_id":"mem","cwd":"`+mem+`","transcript_path":null,"prompt":"## Memory Writing Agent"}`)
	f.hook("Stop", run, `{"session_id":"mem","cwd":"`+mem+`"}`)
	if tk := f.task(task); tk.ColumnID != "awaiting_user_action" || deref(tk.ClaudeSessionID) != "mine" || tk.LastUserPrompt != nil || len(f.notes) != 0 {
		t.Errorf("the memory agent moved the card: %s %s %v %v", tk.ColumnID, deref(tk.ClaudeSessionID), tk.LastUserPrompt, f.notes)
	}
}
