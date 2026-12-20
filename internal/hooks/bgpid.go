package hooks

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/bgtasks"
	"github.com/Ppvnx/StackBoard_Server/internal/ledger"
)

// Codex and Cursor leave background work running past a turn, but their Stop carries no
// background_tasks list — and Codex starts no turn when a background terminal exits, so no Stop would
// ever settle it. For those two the host keeps the list by PID: a Stop is sent the rows whose process
// still lives (Cursor's, recorded from its postToolUse) plus, for Codex, the `<shell> -c` processes
// still under the run; SweepBackgroundPids ends a row when its process is gone and replays the
// run's parked Stop, as the wake turn Claude and agy take would have.

var shellCmd = regexp.MustCompile(`^(?:\S*/)?(?:ba|z|da|k)?sh -l?c (.+)$`)

// codexShells is every background terminal a Codex run left: a `<shell> -c <cmd>` under the run's
// PTY leader whose parent is not one too (a command's own subshell), minus the hooks' curls.
// ponytail: an MCP server the user launches through `sh -c` would read as one.
func codexShells(leader int, ps []ledger.PsRow) []bgtasks.Live {
	if leader <= 0 {
		return nil
	}
	byPid := map[int]ledger.PsRow{}
	for _, r := range ps {
		byPid[r.PID] = r
	}
	under := func(pid int) bool {
		for i := 0; i < 64 && pid > 1; i++ {
			if pid = byPid[pid].PPID; pid == leader {
				return true
			}
		}
		return false
	}
	var out []bgtasks.Live
	for _, r := range ps {
		m := shellCmd.FindStringSubmatch(r.Command)
		if m == nil || strings.Contains(m[1], "/api/agent-hooks/") || !under(r.PID) {
			continue
		}
		if parent := byPid[r.PPID]; parent.PID != leader && shellCmd.MatchString(parent.Command) {
			continue
		}
		out = append(out, bgtasks.Live{ID: fmt.Sprintf("codex-%d", r.PID), Type: "shell", Status: "running", Command: m[1], Pid: r.PID})
	}
	return out
}

// psRows is one process-table scan; none on Windows (no ps) or on any failure.
func psRows() []ledger.PsRow {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-ww", "-eo", "pid=,ppid=,rss=,time=,command=").Output()
	if err != nil {
		return nil
	}
	return ledger.ParsePs(string(out))
}

// pidBackground is a Codex or Cursor Stop's list: the rows already known whose process lives, plus
// (Codex) the shells still running under the run.
func (x *hook) pidBackground() []bgtasks.Live {
	live := []bgtasks.Live{}
	rows, _ := x.d.BgTasks.Running(x.task.ID)
	for _, r := range rows {
		if r.Pid != nil && ledger.PidAlive(int(*r.Pid)) {
			live = append(live, bgtasks.Live{ID: r.BgID, Type: deref(r.Type), Status: "running", Command: deref(r.Command),
				Description: deref(r.Description), Pid: int(*r.Pid)})
		}
	}
	if x.backend == "codex" && x.d.PTY != nil {
		for _, c := range codexShells(x.d.PTY.Pid(x.runID), psRows()) {
			if !slices.ContainsFunc(live, func(l bgtasks.Live) bool { return l.ID == c.ID }) {
				live = append(live, c)
			}
		}
	}
	return live
}

// rememberParked keeps the Stop a run parked on (it ended holding background work): the payload the
// sweep replays once that work is gone, so the judge and the ping read the turn that really ended.
func (x *hook) rememberParked(runID int64, parked bool, p *payload) {
	h := x.Sink
	h.mu.Lock()
	defer h.mu.Unlock()
	if !parked {
		delete(h.parked, runID)
		return
	}
	if b, err := json.Marshal(p.raw); err == nil {
		h.parked[runID] = b
	}
}

// SweepBackgroundPids settles, every 15 s, the rows whose process is gone, and on the NEXT tick — so a
// harness that wakes itself on an exit (Cursor) takes its own turn first — replays the parked Stop of
// a run left with no live background work.
func (h *Sink) SweepBackgroundPids(ctx context.Context) {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	var due []int64
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		for _, taskID := range due {
			h.replayIdleStop(ctx, taskID)
		}
		due = h.d.BgTasks.SettleDeadPids(ledger.PidAlive)
	}
}

func (h *Sink) replayIdleStop(ctx context.Context, taskID int64) {
	if h.d.PTY == nil || h.d.Queue == nil {
		return
	}
	runID := h.d.PTY.LiveRunIDForTask(taskID)
	if runID == 0 || !h.d.Queue.ParkedOnBgTask(runID) {
		return
	}
	rows, _ := h.d.BgTasks.Running(taskID)
	if slices.ContainsFunc(rows, func(t bgtasks.Task) bool { return t.Type == nil || *t.Type != "monitor" }) {
		return
	}
	h.log.write("event", "Stop", "taskId", taskID, "run", runID, "note", "replayed: its last background process exited")
	h.replayStop(ctx, runID)
}

// replayStop sends the run's parked Stop again with nothing left running: the idle Stop it never got.
func (h *Sink) replayStop(ctx context.Context, runID int64) {
	h.mu.Lock()
	body := h.parked[runID]
	h.mu.Unlock()
	p, ok := parsePayload(body)
	if !ok {
		p, _ = parsePayload([]byte("{}"))
	}
	p.set("background_tasks", []any{})
	p.set("hook_event_name", "Stop")
	b, _ := json.Marshal(p.raw)
	h.Handle(ctx, "Stop", url.Values{"run": {strconv.FormatInt(runID, 10)}}, b)
}
