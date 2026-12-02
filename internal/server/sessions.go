package server

import (
	"context"
	"encoding/json"

	"github.com/Ppvnx/StackBoard_Server/internal/github"
	"github.com/Ppvnx/StackBoard_Server/internal/handoff"
	"github.com/Ppvnx/StackBoard_Server/internal/harness/launch"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/pwlogin"
	"github.com/Ppvnx/StackBoard_Server/internal/remote"
	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// The PTY manager is constructed once (internal/terminal/host) and reached by the task and run
// routes through the small interfaces each defines. These adapters are the only glue: the
// signatures differ, the behaviour is the manager's.

// taskSessions is *pty.Manager as tasks.Sessions.
type taskSessions struct{ *pty.Manager }

func (a taskSessions) LiveRunIDForTask(taskID int64) (int64, bool) {
	id := a.Manager.LiveRunIDForTask(taskID)
	return id, id != 0
}

// Stop is a silent stop: the task routes never want the "stopped" notification.
func (a taskSessions) Stop(runID int64, hard bool) {
	a.Manager.Stop(runID, pty.StopOpts{Hard: hard, Silent: true})
}

// Write types into the composer without submitting (ptyManager.write, not from the user).
func (a taskSessions) Write(runID int64, text string) bool {
	return a.Manager.Write(runID, text, false)
}

// runSessions is *pty.Manager as runs.Sessions.
type runSessions struct{ *pty.Manager }

func (a runSessions) Stopping(runID int64) bool { return a.IsStopping(runID) }

func (a runSessions) LiveRunIDForTask(taskID int64) (int64, bool) {
	id := a.Manager.LiveRunIDForTask(taskID)
	return id, id != 0
}

func (a runSessions) Start(taskID int64, o runs.StartOpts) (int64, error) {
	return a.Manager.Start(taskID, pty.StartOpts{ResumeTitle: o.ResumeTitle, AutoTitle: o.AutoTitle, Role: o.Role})
}

func (a runSessions) Kill(runID int64, hard, silent bool) bool {
	return a.Manager.Stop(runID, pty.StopOpts{Hard: hard, Silent: silent})
}

func (a runSessions) Restart(runID int64) (int64, bool, error) {
	if !a.Alive(runID) {
		return 0, false, nil
	}
	n, err := a.Manager.Restart(runID, "")
	return n, true, err
}

func (a runSessions) Buffer(runID int64) runs.Buffer {
	a.EnsureSeeded(runID)
	return runs.Buffer(a.GetBufferState(runID))
}

// queueStore is the task row's message queue as pty.QueueStore.
type queueStore struct{ ts *tasks.Service }

func (q queueStore) QueuedMessages(taskID int64) []string {
	m, _ := q.ts.QueuedMessages(context.Background(), taskID)
	return m
}

func (q queueStore) RemoveQueuedMessage(taskID int64, index int) {
	_, _ = q.ts.RemoveQueued(context.Background(), taskID, index)
}

func (q queueStore) PrependQueuedMessages(taskID int64, msgs []string) {
	_, _ = q.ts.PrependQueued(context.Background(), taskID, msgs)
}

// startDeps are pty.Start's seams that the task model, the run store, the harness builders, the
// handoff and the ssh runtime answer. The hooks file and the spawn snapshot are set by New (they need
// the hooks writer); New also re-builds the managed harnesses with the Langfuse env and MCP resolver.
func startDeps(ts *tasks.Service, rs *runs.Store) pty.StartDeps {
	task := func(id int64) *tasks.Task {
		t, err := ts.Get(context.Background(), id)
		if err != nil {
			return nil
		}
		return t
	}
	return pty.StartDeps{
		CreateRun: func(taskID int64, resumes bool, role, spawn string) (int64, error) {
			r, err := rs.Create(taskID, runs.CreateOpts{ResumesConversation: resumes, Role: role, SpawnSettings: spawn})
			if err != nil {
				return 0, err
			}
			return r.ID, nil
		},
		McpServers: func(taskID int64) []pty.McpServer {
			t := task(taskID)
			if t == nil {
				return nil
			}
			servers, _ := ts.TaskMCPServers(context.Background(), t)
			out := make([]pty.McpServer, 0, len(servers))
			for _, s := range servers {
				var oauth json.RawMessage
				if s.OAuth != nil {
					oauth, _ = json.Marshal(s.OAuth)
				}
				out = append(out, ResolveMcp(ts.Settings.Get(), pty.McpServer{ID: s.ID, Transport: s.Transport, Command: s.Command,
					Args: s.Args, Env: s.Env, URL: s.URL, Headers: s.Headers, OAuth: oauth}))
			}
			return out
		},
		Extras: func(taskID int64) ([]string, []string) {
			t := task(taskID)
			if t == nil {
				return nil, nil
			}
			dirs, urls, _ := ts.TaskExtras(context.Background(), t)
			return dirs, urls
		},
		McpSignature: func(taskID int64) string {
			t := task(taskID)
			if t == nil {
				return ""
			}
			sig, _ := ts.MCPSignatureFor(context.Background(), t)
			return sig
		},
		Invalidate: ts.InvalidateCache,
		GHToken:    github.TokenForRemote,
		Harnesses:  launch.Managed(launch.Deps{}),
		Handoff:    handoff.Handoff,
		Remote:     remote.Deps{PlaywrightEnv: func() map[string]string { return pwlogin.Env(nil, nil) }}.Runtime(),
	}
}
