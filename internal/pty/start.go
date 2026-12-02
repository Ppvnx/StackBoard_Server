package pty

import (
	"strconv"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// The managed-run halves of lib/pty.ts start() that are this subsystem's: the session env and the
// Claude argv, in TS's order. The caller (the session start, which resolves the task, workspaces,
// launcher, MCP servers, extras and hooks file) feeds them into a LaunchSpec.

// ManagedEnvOpts are the per-task env inputs of a managed session.
type ManagedEnvOpts struct {
	// Orchestrator scopes the orchestrator-only MCP tools to this session (a project epic, or a
	// stage agent that needs them).
	Orchestrator bool
	// GHToken is the owner-matched account's token for the primary repo ("" = ambient gh auth).
	GHToken string
}

// ManagedEnv is a managed session's launch exports: the launcher env, the AskUserQuestion AFK
// timeout (0 = never auto-advance), the orchestrator flag and the pinned GH_TOKEN. Add the run id
// with RunEnv once the run exists.
func ManagedEnv(l agents.EffectiveLauncher, s settings.Settings, o ManagedEnvOpts) *Env {
	env := LauncherEnv(l, s)
	if o.Orchestrator {
		env.Set("STACKBOARD_ORCHESTRATOR", "1")
	}
	afk := "2147483647" // Node's max setTimeout: never auto-answer a question meant for a human
	if sec := Num(s, "token_saving", "afk_timeout_sec"); sec > 0 {
		afk = strconv.FormatFloat(sec*1000, 'f', -1, 64)
	}
	env.Set("CLAUDE_AFK_TIMEOUT_MS", afk)
	if o.GHToken != "" {
		env.Set("GH_TOKEN", o.GHToken)
	}
	return env
}

// RunEnv stamps the run id (every hook self-identifies the exact run) and the task's Langfuse tags.
func RunEnv(env *Env, runID int64, langfuseTags []string) {
	env.Set("STACKBOARD_RUN_ID", strconv.FormatInt(runID, 10))
	if len(langfuseTags) > 0 {
		env.Set("CC_LANGFUSE_TRACE_TAGS", strings.Join(langfuseTags, ","))
	}
}

// ClaudeStart is a managed Claude session's argv inputs.
type ClaudeStart struct {
	HooksFile          string      // --settings: the hooks file with the env-reset spliced in
	McpServers         []McpServer // the task's resolved servers + extras, deduped by id
	AppendSystemPrompt string      // a caller's prompt, appended to SystemPrompt in ONE flag
	PluginDirs         []string
	PluginURLs         []string
	AddDirs            []string
	// ResumeTitle is already resolved ("" = fresh): resume only what resolveLocalResume answered
	// "resume" for — an unknown title pops a picker.
	ResumeTitle string
}

// ClaudeArgs is the argv after the launcher command: [--remote-control] --settings F --mcp-config J
// [--append-system-prompt P] [--strict-mcp-config] [--plugin-dir d]* [--plugin-url u]* [--add-dir d]*
// [--resume T]. Two --settings would not merge and a second --append-system-prompt would override,
// so each goes once.
func ClaudeArgs(c ClaudeStart, s settings.Settings, env *Env) []string {
	args := RemoteControlArgs("claude", s, env)
	args = append(args, "--settings", c.HooksFile, "--mcp-config", McpServersToJSON(c.McpServers, "", "", ""))
	var parts []string
	if Bool(s, "mcp", "stackboard") {
		parts = append(parts, SystemPrompt)
	}
	if c.AppendSystemPrompt != "" {
		parts = append(parts, c.AppendSystemPrompt)
	}
	if len(parts) > 0 {
		args = append(args, "--append-system-prompt", strings.Join(parts, "\n\n"))
	}
	if Bool(s, "mcp", "strict") {
		args = append(args, "--strict-mcp-config")
	}
	for _, d := range c.PluginDirs {
		args = append(args, "--plugin-dir", d)
	}
	for _, u := range c.PluginURLs {
		args = append(args, "--plugin-url", u)
	}
	for _, d := range c.AddDirs {
		args = append(args, "--add-dir", d)
	}
	if c.ResumeTitle != "" {
		args = append(args, "--resume", c.ResumeTitle)
	}
	return args
}

// SpawnRows is a managed session's spawn height: the displayed 24 for a fullscreen TUI, else the tall
// grid (terminal.scrollback_rows || 24).
func SpawnRows(s settings.Settings, fullscreen bool) int {
	if !fullscreen {
		if n := int(Num(s, "terminal", "scrollback_rows")); n > 0 {
			return n
		}
	}
	return defaultRows
}
