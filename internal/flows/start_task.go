package flows

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// Sessions is what start_task needs from the PTY host.
type Sessions struct {
	LiveRunIDForTask  func(taskID int64) int64 // 0 = none
	Start             func(taskID int64, o pty.StartOpts) (runID int64, err error)
	DeliverKickoffNow func(taskID, runID int64)
}

func cfgString(cfg map[string]any, key, fb string) string {
	switch v := cfg[key].(type) {
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(v)
	}
	return fb
}

// StartTask is the `start_task` action: create a board card (or reuse the `jira_key` config's),
// attach the configured repos, provision, move to In Progress and launch a session agent on it —
// the brief enqueued FIRST, then `/goal`. ONE live session per STEP (`flow_task:<flow>:<step>`), so
// a chatty channel cannot mint a card a minute. A spawn failure leaves the card (no rollback). The
// run's role is always `researcher` — one role for "a flow started this".
func (e *Engine) StartTask(sess Sessions) ActionFunc {
	return func(ctx context.Context, inputs Values, cfg map[string]any, step Step) (bool, Values) {
		agentID := strings.TrimSpace(cfgString(cfg, "agent_id", "researcher"))
		if agentID == "" {
			agentID = "researcher"
		}
		a := e.agent(agentID)
		if a == nil || a.Mode != "session" {
			log.Printf(`[actions] start_task: no session agent "%s"`, agentID)
			return false, nil
		}
		if !a.Enabled {
			log.Printf(`[actions] start_task: agent "%s" is disabled`, agentID)
			return false, nil
		}
		title, prompt := strings.TrimSpace(inputs["title"]), strings.TrimSpace(inputs["prompt"])
		if title == "" || prompt == "" {
			log.Printf("[actions] start_task: title and prompt are required")
			return false, nil
		}
		guard := "flow_task:" + step.FlowID + ":" + step.StepID
		if prev, _ := strconv.ParseInt(e.State.Get(ctx, guard), 10, 64); prev > 0 && sess.LiveRunIDForTask != nil && sess.LiveRunIDForTask(prev) != 0 {
			log.Printf("[actions] start_task: task %d still live, skipping", prev)
			return false, nil
		}
		var repoIDs []int64
		for _, x := range strings.Split(cfgString(cfg, "repo_ids", ""), ",") {
			if n, err := strconv.ParseFloat(strings.TrimSpace(x), 64); err == nil && n > 0 && n == float64(int64(n)) {
				repoIDs = append(repoIDs, int64(n))
			}
		}
		jiraKey := strings.TrimSpace(cfgString(cfg, "jira_key", ""))
		ts := e.Tasks
		var card *tasks.Task
		if jiraKey != "" {
			if ids, _ := ts.TaskIDsByJiraKey(ctx); ids[jiraKey] != 0 {
				card, _ = ts.Get(ctx, ids[jiraKey])
			}
		}
		if card == nil {
			var err error
			if card, err = ts.Create(ctx, tasks.CreateInput{Title: title, Description: prompt, RepoIDs: repoIDs, JiraKey: jiraKey}); err != nil {
				log.Printf("[actions] start_task: %v", err)
				return false, nil
			}
		}
		e.State.Set(ctx, guard, strconv.FormatInt(card.ID, 10))
		fail := func(err error) (bool, Values) {
			log.Printf("[actions] start_task: spawn failed on card %d: %v", card.ID, err)
			return false, Values{"task_id": strconv.FormatInt(card.ID, 10), "run_id": ""}
		}
		if ts.Worktrees != nil {
			if err := ts.Worktrees.Provision(ctx, card.ID); err != nil {
				return fail(err)
			}
		}
		if _, err := ts.Move(ctx, card.ID, "in_progress"); err != nil {
			return fail(err)
		}
		_, _ = ts.ClearQueued(ctx, card.ID) // a reused card's leftover would be THIS session's first prompt
		if _, err := ts.Enqueue(ctx, card.ID, prompt); err != nil {
			return fail(err)
		}
		if goal := strings.TrimSpace(inputs["goal"]); goal != "" {
			_, _ = ts.Enqueue(ctx, card.ID, "/goal "+goal)
		}
		if sess.Start == nil {
			return fail(fmt.Errorf("no session host"))
		}
		system := a.SystemPrompt
		if system != "" {
			system += "\n\n"
		}
		runID, err := sess.Start(card.ID, pty.StartOpts{
			AutoTitle: tasks.SessionTitleFor(card), AppendSystemPrompt: system + prompt,
			OrchestratorTools: true, ExtraMcpIDs: agents.AgentMcpIDs(a), LauncherName: a.LauncherName, Role: "researcher",
		})
		if err != nil {
			return fail(err)
		}
		if sess.DeliverKickoffNow != nil {
			sess.DeliverKickoffNow(card.ID, runID)
		}
		log.Printf("[actions] start_task: %s on card %d run %d (%s)", a.ID, card.ID, runID, step.FlowID)
		return true, Values{"task_id": strconv.FormatInt(card.ID, 10), "run_id": strconv.FormatInt(runID, 10)}
	}
}
