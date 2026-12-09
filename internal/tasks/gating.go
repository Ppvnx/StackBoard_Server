package tasks

import (
	"context"
	"database/sql"
	"math"
	"slices"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// The per-task Judge / Manager / Auto-compact gating (lib/tasks.ts): a per-task On/Off wins; Default
// follows the agent's master switch AND the flow carrying the matching builtin tag being on for the
// task (its repoIds allowlist admitting the task's primary repo).

func resolvedFlow(as *agents.Settings, builtin string) *agents.Flow {
	for _, f := range agents.ResolveFlows(as) {
		if f.Builtin == builtin {
			return &f
		}
	}
	return nil
}

func agentEnabled(as *agents.Settings, builtin string) bool {
	for _, a := range agents.ResolveAgents(as) {
		if a.Builtin == builtin {
			return a.Enabled
		}
	}
	return true
}

func (s *Service) repoIDsAdmit(ctx context.Context, c *agents.Conditions, taskID int64) bool {
	if c == nil || len(c.RepoIDs) == 0 {
		return true
	}
	repo, err := s.PrimaryRepoID(ctx, taskID)
	return err == nil && repoAdmits(c, repo)
}

func repoAdmits(c *agents.Conditions, repo *int64) bool {
	return c == nil || len(c.RepoIDs) == 0 || (repo != nil && slices.Contains(c.RepoIDs, float64(*repo)))
}

// defaultOn is what a task's Default mode resolves to for agent (judge|manager) whose session flow is
// flow, given the task's primary repo: the agent's master switch AND the flow on and admitting it.
func defaultOn(as *agents.Settings, agent, flow string, repo *int64) bool {
	f := resolvedFlow(as, flow)
	return agentEnabled(as, agent) && f != nil && f.Enabled && repoAdmits(f.Conditions, repo)
}

// primaryRepo is the task's primary repo for defaultOn, nil when it has none (or the read fails, which
// a repo-filtered flow then refuses, as before).
func (s *Service) primaryRepo(ctx context.Context, taskID int64) *int64 {
	repo, _ := s.PrimaryRepoID(ctx, taskID)
	return repo
}

// JudgeEnabledFor is judgeEnabledFor.
func (s *Service) JudgeEnabledFor(ctx context.Context, t *Task) bool {
	switch DecodeMode(t.JudgeEnabled) {
	case "on":
		return true
	case "off":
		return false
	}
	return defaultOn(s.agentSettings(), "judge", "session_stop", s.primaryRepo(ctx, t.ID))
}

// ManagerHandlesSessionStop is managerHandlesSessionStop.
func (s *Service) ManagerHandlesSessionStop(ctx context.Context, t *Task) bool {
	switch DecodeMode(t.ManagerEnabled) {
	case "on":
		return true
	case "off":
		return false
	}
	return defaultOn(s.agentSettings(), "manager", "manager_session_handoff", s.primaryRepo(ctx, t.ID))
}

// ManagerHandlesNotification is managerHandlesNotification: auto_start never; per-task On/Off win;
// Default needs the Manager on and the manager_notifications flow enabled, admitting the task (a
// task-less notification only when no allowlist is set) and listing the type.
func (s *Service) ManagerHandlesNotification(ctx context.Context, t *Task, typ string) bool {
	if typ == "auto_start" {
		return false
	}
	if t != nil {
		switch DecodeMode(t.ManagerEnabled) {
		case "on":
			return true
		case "off":
			return false
		}
	}
	as := s.agentSettings()
	if !agentEnabled(as, "manager") {
		return false
	}
	f := resolvedFlow(as, "manager_notifications")
	if f == nil || !f.Enabled {
		return false
	}
	admits := f.Conditions == nil || len(f.Conditions.RepoIDs) == 0
	if t != nil {
		admits = s.repoIDsAdmit(ctx, f.Conditions, t.ID)
	}
	return admits && f.Conditions != nil && slices.Contains(f.Conditions.NotificationTypes, typ)
}

// AutoCompactJobOn is the Auto-compact master switch: the builtin:auto-compact cron job, seeded from
// token_saving.auto_compact.enabled until its row exists — what a task's Default resolves to.
func AutoCompactJobOn(db *sql.DB, st settings.Settings) bool {
	var enabled int64
	if err := db.QueryRow(`SELECT enabled FROM cron_job WHERE key = 'builtin:auto-compact'`).Scan(&enabled); err == nil {
		return enabled == 1
	}
	on, _ := st.Lookup("token_saving", "auto_compact", "enabled").(bool)
	return on
}

// AutoCompactEnabledFor: only an explicit Off excludes a task (the cron job is the master switch).
func AutoCompactEnabledFor(t *Task) bool { return DecodeMode(t.AutoCompactEnabled) != "off" }

// ContextCaps is managerContextCaps: the manager_notifications flow's `context` step config, with
// the code defaults.
type ContextCaps struct {
	TranscriptTailChars, DescriptionMaxChars, ScratchpadMaxChars float64
}

func (s *Service) ManagerContextCaps() ContextCaps {
	caps := ContextCaps{6000, 2000, 1500}
	f := resolvedFlow(s.agentSettings(), "manager_notifications")
	if f == nil {
		return caps
	}
	for _, st := range f.Steps {
		if st.ID != "context" {
			continue
		}
		num := func(k string, dst *float64) {
			if v, ok := st.Config[k].(float64); ok && !math.IsInf(v, 0) && !math.IsNaN(v) {
				*dst = v
			}
		}
		num("transcript_tail_chars", &caps.TranscriptTailChars)
		num("description_max_chars", &caps.DescriptionMaxChars)
		num("scratchpad_max_chars", &caps.ScratchpadMaxChars)
		break
	}
	return caps
}

// SessionDisplayName is sessionDisplayName: the stored resume key for a Claude session; other
// harnesses store a bare UUID there, so their name is re-derived.
func (s *Service) SessionDisplayName(t *Task) string {
	if t == nil {
		return "Session"
	}
	name := ""
	if t.LastLaunchedWith != nil {
		name = *t.LastLaunchedWith
	} else if t.LauncherName != nil {
		name = *t.LauncherName
	}
	kind := agents.LauncherKind(s.agentSettings().ResolveLauncher(name).Type)
	if t.ClaudeSessionID != nil {
		if key := jsTrim(*t.ClaudeSessionID); key != "" && kind == "claude" {
			return key
		}
	}
	if title := SessionTitleFor(t); title != "" {
		return title
	}
	if t.JiraKey != "" {
		return t.JiraKey
	}
	return "Session"
}
