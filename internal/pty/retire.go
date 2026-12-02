package pty

import (
	"database/sql"
	"fmt"
	"log"
	"slices"
	"strings"
)

// RetireRun / RetireTask are the fields RetireResumeTitle reads.
type RetireRun struct {
	Role            string
	ClaudeSessionID string
}

type RetireTask struct {
	Archived             bool
	Orchestrator         string
	AutoResumeSuppressed bool
	ColumnID             string
	ClaudeSessionID      string
}

// RetireResumeTitle is lib/retire_resume.mjs: which of the runs a daemon retire dropped come back on
// their own — the ONE exception to "the server never resumes a conversation by itself". An ordinary
// (role absent or worker) run of a non-archived, non-orchestrator, not-parked task in a working
// column; the title is the task's session id, else the run's. "" leaves it stopped.
func RetireResumeTitle(run *RetireRun, task *RetireTask, workingColumns []string) string {
	if run == nil || task == nil || task.Archived {
		return ""
	}
	if task.Orchestrator != "" || task.AutoResumeSuppressed {
		return ""
	}
	if run.Role != "" && run.Role != "worker" {
		return ""
	}
	if !slices.Contains(workingColumns, task.ColumnID) {
		return ""
	}
	if task.ClaudeSessionID != "" {
		return task.ClaudeSessionID
	}
	return run.ClaudeSessionID
}

// ResumeRetired brings back the ordinary working sessions a daemon retire dropped, once the
// replacement daemon is connected, and files ONE notification with the outcome.
func (m *Manager) ResumeRetired(runIDs []int64) {
	var back []string
	left := 0
	for _, runID := range runIDs {
		var taskID int64
		var role, runCSID sql.NullString
		err := m.d.DB.QueryRow(`SELECT task_id, role, claude_session_id FROM agent_run WHERE id = ?`, runID).Scan(&taskID, &role, &runCSID)
		if err != nil {
			left++
			continue
		}
		var t RetireTask
		var orch, csid, key sql.NullString
		var archived, suppressed sql.NullInt64
		err = m.d.DB.QueryRow(`SELECT archived, orchestrator, auto_resume_suppressed, column_id, claude_session_id, jira_key
         FROM task WHERE id = ?`, taskID).Scan(&archived, &orch, &suppressed, &t.ColumnID, &csid, &key)
		if err != nil {
			left++
			continue
		}
		t.Archived, t.Orchestrator, t.AutoResumeSuppressed, t.ClaudeSessionID = archived.Int64 != 0, orch.String, suppressed.Int64 != 0, csid.String
		title := RetireResumeTitle(&RetireRun{role.String, runCSID.String}, &t, WorkingColumns)
		if title == "" || m.d.Relaunch == nil {
			left++
			continue
		}
		if _, err := m.d.Relaunch(taskID, title, ""); err != nil {
			left++
			log.Printf("[pty] retire-resume of task %d failed: %v", taskID, err)
			continue
		}
		name := key.String
		if name == "" {
			name = fmt.Sprintf("#%d", taskID)
		}
		back = append(back, name)
	}
	list := ""
	if len(back) > 0 {
		list = " (" + strings.Join(back, ", ") + ")"
	}
	m.notify(nil, nil, "session_crashed", fmt.Sprintf("PTY daemon retired — its macOS login session had ended, so its sessions "+
		"could no longer resolve users, DNS or the keychain. Resumed %d working session(s)%s; %d left stopped.", len(back), list, left))
}
