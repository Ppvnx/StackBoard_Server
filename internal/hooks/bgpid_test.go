package hooks

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/ledger"
)

// A Codex background terminal is a `<shell> -c` under the run's leader — not a hook's curl, not a
// command's own subshell, not anything under another root.
func TestCodexShells(t *testing.T) {
	ps := []ledger.PsRow{
		{PID: 100, PPID: 1, Command: "/bin/sh -c codex -p stackboard"}, // the launcher: the leader itself
		{PID: 101, PPID: 100, Command: "codex -p stackboard"},
		{PID: 102, PPID: 101, Command: "/bin/zsh -c sleep 22"},
		{PID: 103, PPID: 101, Command: "/bin/zsh -lc curl -s http://localhost:8442/api/agent-hooks/Stop?run=7 -d @-"},
		{PID: 104, PPID: 102, Command: "sh -c inner"},
		{PID: 105, PPID: 101, Command: "node mcp.js"},
		{PID: 200, PPID: 1, Command: "/bin/zsh -c elsewhere"},
	}
	got := codexShells(100, ps)
	if len(got) != 1 || got[0].ID != "codex-102" || got[0].Command != "sleep 22" || got[0].Pid != 102 {
		t.Errorf("shells %+v", got)
	}
	if codexShells(0, ps) != nil {
		t.Error("no leader, no shells")
	}
}

// Codex/Cursor: a row carrying a pid holds the run until its process dies; then the parked Stop is
// replayed with nothing running — run.idle and the ping, as Claude's wake turn would give.
func TestPidRowSettlesAndReplaysTheIdleStop(t *testing.T) {
	f := newFixture(t, `{}`)
	task, run := f.card("in_progress")
	_ = f.ts.SetMode(context.Background(), task, "judge", "off")
	idle := 0
	f.bus.On(bus.RunIdle, func(any) { idle++ })

	f.hook("Stop", run, `{"session_title":"cx","last_assistant_message":"deploying","background_tasks":[{"id":"codex-4242","type":"shell","status":"running","command":"make deploy","pid":4242}]}`)
	if idle != 0 || f.scalar(`SELECT pid FROM background_task WHERE bg_id = 'codex-4242'`) != int64(4242) {
		t.Fatalf("parked: idle %d", idle)
	}
	bg := f.sink.d.BgTasks
	if got := bg.SettleDeadPids(func(int) bool { return true }); len(got) != 0 {
		t.Errorf("a live pid settles nothing: %v", got)
	}
	if got := bg.SettleDeadPids(func(pid int) bool { return pid != 4242 }); len(got) != 1 || got[0] != task {
		t.Errorf("settled %v", got)
	}
	f.sink.replayStop(context.Background(), run)
	if idle != 1 || len(f.notes) != 1 || f.notes[0].Title != "Session cx Stopped" {
		t.Errorf("replayed Stop: idle %d, notes %+v", idle, f.notes)
	}
	if f.scalar(`SELECT bg_task_at IS NULL FROM agent_run WHERE id = ?`, run) != int64(1) {
		t.Error("the run is no longer parked")
	}
}

// Cursor's is_background Shell answers {shell_id, pid}: Claude's background start, pid included.
func TestCursorBackgroundShell(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	srv, got := recorder(t, "{}", 200)
	env := map[string]string{"HOOK_BASE_URL": srv.URL, "STACKBOARD_RUN_ID": "42"}
	runCursor(t, env, `{"tool_name":"Shell","tool_input":{"command":"npm run dev","is_background":true},"tool_output":"{\"shell_id\":7,\"pid\":4242}"}`, "postToolUse")
	r := got()
	if len(r) != 1 || !strings.Contains(r[0], `"tool_input":{"command":"npm run dev","run_in_background":true}`) ||
		!strings.Contains(r[0], `"tool_response":{"backgroundTaskId":"cursor-7","pid":4242,"content":"","stdout":""}`) {
		t.Errorf("posted %q", r)
	}
}

// A Cursor (or Codex) Stop carries no list: the host builds it from the rows whose process lives.
func TestCursorStopListIsBuiltFromLivePids(t *testing.T) {
	f := newFixture(t, `{"providers":[{"id":"cu","label":"Cursor","type":"cursor","env":{}}],"launchers":[{"name":"cu","provider":"cu"}]}`)
	task, run := f.card("in_progress")
	_ = f.ts.SetMode(context.Background(), task, "judge", "off")
	start := func(id string, pid int) {
		f.hook("PostToolUse", run, fmt.Sprintf(`{"tool_name":"Bash","tool_input":{"command":"npm run dev","run_in_background":true},"tool_response":{"backgroundTaskId":%q,"pid":%d}}`, id, pid))
	}
	start("cursor-1", os.Getpid()) // alive: this test
	start("cursor-2", 1<<22+7)     // no such process
	f.hook("Stop", run, `{"session_title":"cu"}`)
	if f.scalar(`SELECT bg_task_at IS NOT NULL FROM agent_run WHERE id = ?`, run) != int64(1) || len(f.notes) != 0 {
		t.Errorf("a live pid parks the run: notes %+v", f.notes)
	}
	if s := f.scalar(`SELECT group_concat(bg_id || ':' || status) FROM background_task`); s != "cursor-1:running,cursor-2:completed" {
		t.Errorf("rows %v", s)
	}
}
