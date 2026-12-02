//go:build conformance

package conformance_test

// Background tasks: the two hook halves that record them, and the two v2 routes that serve them.
//
// Claude Code has no hook for background work, so this feature is assembled out of two signals that
// are each half a lifecycle — `PostToolUse` on a `run_in_background` Bash (the start, and the only one
// that arrives mid-turn) and the `Stop` payload's `background_tasks` list (the live set, whose ABSENCE
// is the only completion signal there is). The assertions below are mostly about that seam: that a
// start is visible before any Stop, that a Stop with a shorter list finishes what it dropped, and that
// a Stop with NO list at all (an older Claude Code, or Codex) finishes nothing.
//
// The log path is the other measured thing. The resolver scans the session dirs under the project slug
// rather than deriving the session segment, because a resumed or `/clear`ed session adopts the previous
// one's output root — so the test builds a tree whose session dir is named for an id the caller never
// passes, which is exactly the case a derivation gets wrong.
//
// (The bg-task-check nudge's fence is internal/autocompact/sweep.go — no Go test; the Auto Start
// gate's carve-out for a run parked on a background task is internal/autostart's TestIsAutoStartBusy.)

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"syscall"
	"testing"
	"time"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

func TestBackgroundTasks(t *testing.T) {
	fixture := SeedFixture(t, "Background tasks fixture", "")
	task := fixture.Task.Get("id").Int()

	// Claude Code's real per-uid temp root — the thing the resolver derives. Lay down
	// <root>/<slug(cwd)>/<session>/tasks/<bg>.output for a cwd that belongs to this run alone.
	// `b-subagent` gets no file on purpose — a subagent writes no `.output` and must still record.
	tmp, err := filepath.EvalSymlinks("/tmp")
	if err != nil {
		t.Fatal(err)
	}
	hookCwd := filepath.Join(os.TempDir(), Uniq("sb-bgtask-"))
	slugDir := filepath.Join(tmp, fmt.Sprintf("claude-%d", os.Getuid()), regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(hookCwd, "-"))
	tasksDir := filepath.Join(slugDir, "adopted-from-an-earlier-session", "tasks")
	if err := os.MkdirAll(tasksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(slugDir) })
	for bg, content := range map[string]string{"b-build": "compiling…\n", "b-suite": "1 passing\n"} {
		_ = os.WriteFile(filepath.Join(tasksDir, bg+".output"), []byte(content), 0o644)
	}

	hook := func(t *testing.T, event string, body J) Res {
		t.Helper()
		body["cwd"] = hookCwd
		return Do(t, "POST", fmt.Sprintf("/api/agent-hooks/%s?run=%d", event, fixture.RunID), body)
	}
	bgStart := func(t *testing.T, bg, command string) {
		hook(t, "PostToolUse", J{"tool_name": "Bash", "tool_input": J{"command": command, "run_in_background": true}, "tool_response": J{"backgroundTaskId": bg}})
	}
	stop := func(t *testing.T, tasks ...J) Res {
		return hook(t, "Stop", J{"stop_hook_active": false, "background_tasks": tasks})
	}
	list := func(t *testing.T) V {
		return Get(t, fmt.Sprintf("/api/v2/tasks/%d/background-tasks", task)).Get("items")
	}
	byID := func(t *testing.T, bg string) V {
		return list(t).Find(func(r V) bool { return r.Get("bg_id").Str() == bg })
	}
	terminate := func(t *testing.T, bg string) Res {
		return Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/background-tasks/terminate", task), J{"bg_id": bg})
	}
	watch := J{"id": "b-watch", "type": "monitor", "status": "running", "description": "live updates for artifact https://claude.ai/code/artifact/x"}

	t.Run("recording from the hooks", func(t *testing.T) {
		t.Run("records a backgrounded Bash the moment it starts, before any Stop", func(t *testing.T) {
			res := hook(t, "PostToolUse", J{
				"tool_name":     "Bash",
				"tool_input":    J{"command": "npm run build", "description": "Build", "run_in_background": true},
				"tool_response": J{"stdout": "", "stderr": "", "backgroundTaskId": "b-build"},
			})
			Eq(t, res.Status, 200)
			row := byID(t, "b-build")
			True(t, !row.Null(), "a started background task must be visible with no Stop in between")
			Eq(t, row.Get("command"), "npm run build")
			Eq(t, row.Get("description"), "Build")
			Eq(t, row.Get("status"), "running")
			Eq(t, row.Get("finished"), false)
			Eq(t, row.Get("has_log"), true, "its .output file was on disk at start")
		})

		t.Run("ignores a foreground Bash", func(t *testing.T) {
			hook(t, "PostToolUse", J{"tool_name": "Bash", "tool_input": J{"command": "ls", "run_in_background": false}, "tool_response": J{"stdout": "a\nb\n"}})
			Eq(t, list(t).Len(), 1, "only the backgrounded command is a background task")
		})

		t.Run("adopts a task that Stop reports but PostToolUse never did", func(t *testing.T) {
			// Auto-backgrounded on timeout, or a subagent — neither passes through the Bash
			// tool_response, so Stop's list is where they first appear.
			res := stop(t,
				J{"id": "b-build", "type": "shell", "status": "running", "command": "npm run build", "description": "Build"},
				J{"id": "b-suite", "type": "shell", "status": "running", "command": "npm test", "description": "Suite"},
				J{"id": "b-subagent", "type": "subagent", "status": "running", "description": "Explore"})
			Eq(t, res.Status, 200)
			var ids []string
			for _, r := range list(t).Arr() {
				ids = append(ids, r.Get("bg_id").Str())
			}
			sort.Strings(ids)
			Eq(t, ids, []string{"b-build", "b-subagent", "b-suite"})
			sub := byID(t, "b-subagent")
			Eq(t, sub.Get("type"), "subagent")
			Eq(t, sub.Get("has_log"), false, "a subagent writes no .output file")
		})

		t.Run("finishes what a later Stop's list no longer carries", func(t *testing.T) {
			stop(t, J{"id": "b-suite", "type": "shell", "status": "running", "command": "npm test"})
			Eq(t, byID(t, "b-build").Get("finished"), true, "dropped from the list ⇒ done")
			Eq(t, byID(t, "b-subagent").Get("finished"), true)
			Eq(t, byID(t, "b-suite").Get("finished"), false, "still in flight")
		})

		t.Run("treats a Stop with no background_tasks field as no news, not as silence", func(t *testing.T) {
			// A Codex session, or a Claude Code too old to send it. Reading the absence as an empty list
			// would mark every in-flight task complete.
			hook(t, "Stop", J{"stop_hook_active": false})
			Eq(t, byID(t, "b-suite").Get("finished"), false, "b-suite must still be running")
		})

		t.Run("keeps a terminal status the list reports itself", func(t *testing.T) {
			stop(t, J{"id": "b-suite", "type": "shell", "status": "killed", "command": "npm test"})
			row := byID(t, "b-suite")
			Eq(t, row.Get("status"), "killed")
			Eq(t, row.Get("finished"), true)
		})

		t.Run("refuses to resolve a log for an id that is a path", func(t *testing.T) {
			// The id names a file under a directory built by joining, so a traversal must die at the id,
			// not at the filesystem.
			bgStart(t, "../../../../etc/passwd", "cat /etc/passwd")
			row := byID(t, "../../../../etc/passwd")
			True(t, !row.Null(), "the row is still recorded — it is the LOG that must not resolve")
			Eq(t, row.Get("has_log"), false)
		})

		t.Run("settles a task the moment its <task-notification> comes back, with no Stop", func(t *testing.T) {
			// SB-263: two deploys exited 0 mid-turn, the turn then ended on a usage limit (StopFailure,
			// no list), and the rows read `running` for hours.
			for _, bg := range []string{"b-deploy", "b-other"} {
				bgStart(t, bg, "deploy "+bg)
			}
			res := hook(t, "UserPromptSubmit", J{"prompt": "<task-notification>\n<task-id>b-deploy</task-id>\n<status>completed</status>\n" +
				"<summary>Background command \"Deploy\" completed (exit code 0)</summary>\n</task-notification>"})
			Eq(t, res.Status, 200)
			Eq(t, byID(t, "b-deploy").Get("finished"), true, "its notification said completed")
			Eq(t, byID(t, "b-other").Get("finished"), false, "a task the prompt did not name is untouched")
		})
	})

	t.Run("terminating", func(t *testing.T) {
		t.Run("kills the process group writing the log, and says it signalled", func(t *testing.T) {
			// A stand-in for Claude Code's own background shell: its own process group, holding the
			// task's `.output` file open for writing — the ONLY handle the terminate path has, since no
			// pid is ever reported to a hook.
			out, err := os.OpenFile(filepath.Join(tasksDir, "b-live.output"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
			if err != nil {
				t.Fatal(err)
			}
			holder := exec.Command("/bin/sh", "-c", "while :; do echo tick; sleep 1; done")
			holder.Stdout, holder.Stderr = out, out
			holder.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := holder.Start(); err != nil {
				t.Fatal(err)
			}
			out.Close()
			exited := make(chan struct{})
			go func() { _ = holder.Wait(); close(exited) }()
			t.Cleanup(func() { _ = syscall.Kill(-holder.Process.Pid, syscall.SIGKILL) })

			bgStart(t, "b-live", "sleep forever")
			Eq(t, byID(t, "b-live").Get("has_log"), true, "the holder's file must be found")

			res := terminate(t, "b-live")
			Eq(t, res.Status, 200)
			Eq(t, res.JSON.Get("outcome"), "signalled")
			Eq(t, res.JSON.Get("task", "status"), "killed")
			Eq(t, res.JSON.Get("task", "finished"), true)

			// The point of the feature: the process is actually gone.
			select {
			case <-exited:
			case <-time.After(2 * time.Second):
				t.Fatal("SIGTERM must have reached the group")
			}
			Eq(t, byID(t, "b-live").Get("status"), "killed")
		})

		t.Run("settles a task nothing is writing any more as already finished", func(t *testing.T) {
			// `b-suite`'s file exists but no process holds it — the state of a command that exited
			// between the page rendering and the button being pressed. Not a failure, not a kill.
			stop(t, J{"id": "b-suite", "type": "shell", "status": "running"})
			Eq(t, byID(t, "b-suite").Get("finished"), false, "precondition: running")
			res := terminate(t, "b-suite")
			Eq(t, res.Status, 200)
			Eq(t, res.JSON.Get("outcome"), "already_finished")
			Eq(t, res.JSON.Get("task", "status"), "completed")
		})

		t.Run("refuses a task that wrote no log, and 404s an unknown id", func(t *testing.T) {
			// A RUNNING subagent: `b-subagent` was finished by an earlier Stop, and a finished task
			// settles before the no-log check is ever reached.
			stop(t, J{"id": "b-sub2", "type": "subagent", "status": "running", "description": "Explore"})
			Eq(t, byID(t, "b-sub2").Get("has_log"), false, "precondition: no log")
			Eq(t, terminate(t, "b-sub2").Status, 400, "there is no process to find without a log")
			Eq(t, terminate(t, "nope").Status, 404)
		})
	})

	t.Run("the log route", func(t *testing.T) {
		t.Run("serves the output file of a recorded task", func(t *testing.T) {
			log := Get(t, fmt.Sprintf("/api/v2/tasks/%d/background-tasks/log?bg=b-build", task))
			Eq(t, log.Get("bg_id"), "b-build")
			Eq(t, log.Get("content"), "compiling…\n")
			Eq(t, log.Get("truncated"), false)
			True(t, log.Get("size").Num() > 0)
		})

		t.Run("404s a task that has no log, and one that does not exist", func(t *testing.T) {
			Eq(t, Do(t, "GET", fmt.Sprintf("/api/v2/tasks/%d/background-tasks/log?bg=b-subagent", task), nil).Status, 404)
			Eq(t, Do(t, "GET", fmt.Sprintf("/api/v2/tasks/%d/background-tasks/log?bg=nope", task), nil).Status, 404)
		})

		t.Run("400s without a bg id", func(t *testing.T) {
			Eq(t, Do(t, "GET", fmt.Sprintf("/api/v2/tasks/%d/background-tasks/log", task), nil).Status, 400)
		})
	})

	t.Run("what running means", func(t *testing.T) {
		t.Run("serves a monitor Claude Code lists as running as `watching`", func(t *testing.T) {
			// An artifact's live-updates watch is listed `running` for the whole life of the session.
			// It is armed, not executing.
			res := stop(t, watch, J{"id": "b-sub2", "type": "subagent", "status": "running", "description": "Explore"})
			Eq(t, res.Status, 200)
			w := byID(t, "b-watch")
			Eq(t, w.Get("status"), "watching")
			Eq(t, w.Get("finished"), false)
			Eq(t, byID(t, "b-sub2").Get("status"), "running", "a subagent is real work")
		})

		t.Run("does not hold the run 'working' for a watch alone — the agent is idle", func(t *testing.T) {
			// The ready ping is what a Stop with no live work produces. A watch is not live work: before
			// this, every artifact-publishing session was held "working" for good and the Token-Saving
			// sweep nudged it to check a background task that did not exist.
			stopped := func() int {
				return len(Get(t, fmt.Sprintf("/api/v2/notifications?task_id=%d&limit=500", task)).Get("items").Filter(func(n V) bool {
					return n.Get("type").Str() == "session_stopped"
				}))
			}
			before := stopped()
			// A title of its own, or the hub's 30 s same-title dedup eats the row.
			res := hook(t, "Stop", J{"stop_hook_active": false, "session_title": "watch-only", "background_tasks": A{watch}})
			Eq(t, res.Status, 200)
			Eq(t, stopped(), before+1, "a watch alone is an idle agent: it gets its ready ping")
		})

		t.Run("settles every open row when the session ends — no Stop follows an exit", func(t *testing.T) {
			Status(t, Do(t, "POST", fmt.Sprintf("/api/v2/runs/%d/stop", fixture.RunID), J{}), 200)
			Until(t, "the watch to die with its session", 10*time.Second, func() bool {
				return byID(t, "b-watch").Get("finished").Bool()
			})
			Eq(t, byID(t, "b-sub2").Get("finished"), true)
		})
	})
}
