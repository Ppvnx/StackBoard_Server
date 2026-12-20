// Package launch hands the codex, agy, pi, cursor and opencode backends to the PTY host: pty.StartDeps.Harnesses (a
// task's managed session) and the harness pieces of pty.Harness (chats and aux panes); the
// cross-harness handoff is handoff.Handoff (pty.StartDeps.Handoff). Every per-run value rides argv, the run's own
// config file or a workspace plugin — never a profile another session reads.
package launch

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"

	"github.com/Ppvnx/StackBoard_Server/internal/handoff"
	"github.com/Ppvnx/StackBoard_Server/internal/harness"
	"github.com/Ppvnx/StackBoard_Server/internal/harness/agy"
	"github.com/Ppvnx/StackBoard_Server/internal/harness/codex"
	"github.com/Ppvnx/StackBoard_Server/internal/harness/cursor"
	"github.com/Ppvnx/StackBoard_Server/internal/harness/opencode"
	"github.com/Ppvnx/StackBoard_Server/internal/harness/pi"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// Deps are the seams other subsystems answer. Every one is optional.
type Deps struct {
	// ResolveMcp is lib/tasks toResolvedMcpServer by Settings → MCP id (the colab bridge, the
	// Playwright login env, the extension gate). nil: a row's own fields, gated by its extension.
	ResolveMcp func(id string) (pty.McpServer, bool)
	// LangfuseEnv is lib/langfuse langfuseClaudeEnv — what pi's footer reads to show tracing. nil: none.
	LangfuseEnv func() map[string]string
}

// hooksDir is where the session's hook scripts live: what LauncherEnv exported, else the host's.
func hooksDir(env *pty.Env) string {
	if env != nil {
		if d, ok := env.Get("STACKBOARD_HOOKS_DIR"); ok && d != "" {
			return d
		}
	}
	return paths.HooksDir(paths.Root())
}

func hookBaseURL(env *pty.Env) string {
	v, _ := env.Get("HOOK_BASE_URL")
	return v
}

// DisabledHooks is settings.disabled_hooks (the Settings → Hooks ids switched off).
func DisabledHooks(s settings.Settings) []string {
	var out []string
	if arr, ok := s.Lookup("disabled_hooks").([]any); ok {
		for _, v := range arr {
			if id, ok := v.(string); ok {
				out = append(out, id)
			}
		}
	}
	return out
}

// settingsServers is every Settings → MCP server, resolved (settings.mcp.servers.map(toResolvedMcpServer)).
func (d Deps) settingsServers(s settings.Settings) []pty.McpServer {
	var doc struct {
		MCP struct {
			Servers []struct {
				ID        string            `json:"id"`
				Transport string            `json:"transport"`
				URL       string            `json:"url"`
				Command   string            `json:"command"`
				Args      []string          `json:"args"`
				Env       map[string]string `json:"env"`
				Headers   map[string]string `json:"headers"`
			} `json:"servers"`
		} `json:"mcp"`
	}
	_ = s.Decode(&doc)
	var out []pty.McpServer
	for _, r := range doc.MCP.Servers {
		if d.ResolveMcp != nil {
			if srv, ok := d.ResolveMcp(r.ID); ok {
				out = append(out, srv)
			}
			continue
		}
		if !s.ExtensionEnabled(r.ID) || (r.Transport == "http" && r.URL == "") || (r.Transport != "http" && r.Command == "") {
			continue
		}
		out = append(out, pty.McpServer{ID: r.ID, Transport: r.Transport, URL: r.URL, Command: r.Command,
			Args: r.Args, Env: r.Env, Headers: r.Headers})
	}
	return out
}

// Managed are the non-Claude managed launches, keyed by launcher kind (pty.StartDeps.Harnesses).
func Managed(d Deps) map[string]pty.ManagedHarness {
	return map[string]pty.ManagedHarness{
		"codex": {
			SessionExists: func(_, id string) bool { return codex.SessionExists(id) },
			Args: func(r pty.HarnessRun) ([]string, error) {
				pre, err := codex.WriteProfile(r.Settings, r.McpServers, codex.Session{RunID: r.RunID,
					HookBaseURL: hookBaseURL(r.Exports), Cwd: r.Cwd, PluginDirs: r.PluginDirs, SystemPrompt: r.SystemPrompt})
				if err != nil {
					return nil, err
				}
				return append(pre, codex.LaunchArgs(r.AddDirs, r.Resume)...), nil
			},
		},
		"agy": {
			SessionExists: func(_, id string) bool { return agy.SessionExists(id) },
			Prepare:       agy.EnsureWorkspaceTrust,
			Args: func(r pty.HarnessRun) ([]string, error) {
				// The task's servers + skills go in a workspace plugin; what earlier versions merged
				// into the GLOBAL agy config comes out.
				agy.CleanGlobalMcp(d.settingsServers(r.Settings))
				agy.WriteWorkspaceConfig(r.Cwd, agy.Config{SystemPrompt: r.SystemPrompt, PluginDirs: r.PluginDirs,
					McpServers: r.McpServers, DisabledHooks: DisabledHooks(r.Settings),
					Fullscreen: r.Fullscreen, TerminalSandbox: pty.Bool(r.Settings, "agy", "terminal_sandbox")})
				// agy's transcript cannot hold the carried history, so it is kept beside the DB for
				// agy's own next handoff.
				if carried, ok := r.Carried.([]handoff.Message); ok {
					handoff.SaveCarry(r.RunID, carried)
				}
				return agy.LaunchArgs(r.AddDirs, r.Resume, filepath.Join(r.Cwd, ".agents", "settings.json")), nil
			},
		},
		"cursor": {
			SessionExists: cursor.SessionExists,
			Args: func(r pty.HarnessRun) ([]string, error) {
				if carried, ok := r.Carried.([]handoff.Message); ok {
					// The carried history arrives in the prompt, which cursor's transcript never holds, so
					// it is kept beside the DB for cursor's own next handoff.
					handoff.SaveCarry(r.RunID, carried)
				}
				// Grok Build (what cursor-agent is since Cursor's switch): Claude-format hooks, servers
				// and skills in the worktree's .grok/, the prompt as --rules.
				if cursor.IsGrok(r.Cmd) {
					if err := cursor.WriteGrokWorkspace(r.Cwd, cursor.Run{RunID: r.RunID, HookBaseURL: hookBaseURL(r.Exports),
						McpServers: r.McpServers, PluginDirs: r.PluginDirs}, DisabledHooks(r.Settings)); err != nil {
						return nil, err
					}
					for _, kv := range cursor.GrokEnv {
						r.Exports.Set(kv[0], kv[1])
					}
					return cursor.GrokLaunchArgs(r.AddDirs, r.Resume, r.SystemPrompt), nil
				}
				// The hooks are the worktree's (cursor-agent fires stop only from a project or user
				// hooks file); the servers, skills and prompt are the run's own plugin.
				if err := cursor.WriteWorkspaceHooks(r.Cwd, DisabledHooks(r.Settings)); err != nil {
					log.Printf("[cursor] failed to write .cursor/hooks.json in %s: %v", r.Cwd, err)
				}
				plugin, prompt, err := cursor.WriteRun(cursor.Run{RunID: r.RunID, HookBaseURL: hookBaseURL(r.Exports),
					McpServers: r.McpServers, PluginDirs: r.PluginDirs, SystemPrompt: r.SystemPrompt})
				if err != nil {
					return nil, err
				}
				if prompt != "" {
					r.Exports.Set("STACKBOARD_CURSOR_PROMPT", prompt)
				}
				return cursor.LaunchArgs(plugin, r.AddDirs, r.Resume), nil
			},
		},
		"opencode": {
			SessionExists: opencode.SessionExists,
			Args: func(r pty.HarnessRun) ([]string, error) {
				// One config opencode merges over the user's: the plugin (hooks), servers, skills, prompt.
				cfg, plugin, err := opencode.WriteRun(opencode.Run{RunID: r.RunID, Resume: r.Resume,
					HookBaseURL: hookBaseURL(r.Exports), PluginFile: opencode.PluginPath(hooksDir(r.Exports)),
					McpServers: r.McpServers, PluginDirs: r.PluginDirs, AddDirs: r.AddDirs, SystemPrompt: r.SystemPrompt,
					DisabledHooks: DisabledHooks(r.Settings), Title: r.Title})
				if err != nil {
					return nil, err
				}
				r.Exports.Set("OPENCODE_CONFIG", cfg)
				r.Exports.Set("STACKBOARD_OPENCODE_CONFIG", plugin)
				// The carried history rides the system prompt, which opencode's session never stores, so it
				// is kept beside the DB for opencode's own next handoff.
				if carried, ok := r.Carried.([]handoff.Message); ok {
					handoff.SaveCarry(r.RunID, carried)
				}
				return opencode.LaunchArgs(r.Resume), nil
			},
		},
		"pi": {
			SessionExists: pi.SessionExists,
			Args: func(r pty.HarnessRun) ([]string, error) {
				// The extension reads this: the run, the hook URL, the MCP servers to register for THIS
				// session only, and the switched-off hooks.
				cfg, err := pi.WriteRunConfig(r.RunID, pi.RunConfig{HookBaseURL: hookBaseURL(r.Exports),
					McpServers: r.McpServers, DisabledHooks: DisabledHooks(r.Settings), AddDirs: r.AddDirs, Title: r.Title})
				if err != nil {
					return nil, err
				}
				r.Exports.Set("STACKBOARD_PI_CONFIG", cfg)
				if d.LangfuseEnv != nil {
					lf := d.LangfuseEnv()
					keys := make([]string, 0, len(lf))
					for k := range lf {
						keys = append(keys, k)
					}
					sort.Strings(keys)
					for _, k := range keys {
						r.Exports.Set(k, lf[k])
					}
				}
				prompt := ""
				if r.SystemPrompt != "" {
					if prompt, err = pi.WritePromptFile(strconv.FormatInt(r.RunID, 10), r.SystemPrompt); err != nil {
						return nil, err
					}
				}
				// pi discovers SKILL.md dirs recursively: a plugin's skills/ when it has one.
				skills := slices.Clone(r.PluginDirs)
				for i, p := range skills {
					if harness.Exists(filepath.Join(p, "skills")) {
						skills[i] = filepath.Join(p, "skills")
					}
				}
				return pi.LaunchArgs(r.Resume, pi.ExtensionPath(hooksDir(r.Exports)), prompt, skills), nil
			},
		},
	}
}

// Unmanaged fills the harness pieces of pty.Harness that chats and aux panes use. The hooks file
// (HooksConfig), resume decision and MCP resolver belong to other subsystems and are left as given.
func Unmanaged(h *pty.Harness) *pty.Harness {
	if h == nil {
		h = &pty.Harness{}
	}
	h.AgySessionExists = agy.SessionExists
	h.EnsureAgyTrust = agy.EnsureWorkspaceTrust
	h.PiSessionExists = pi.SessionExists
	h.CodexPaneArgs = codex.PaneArgs
	h.PiGuardConfig = func(name, hookBaseURL, scope string, events []string, mcp []pty.McpServer) string {
		p, err := pi.WriteGuardConfig(name, pi.GuardConfig{HookBaseURL: hookBaseURL, ActivityScope: scope + "&harness=pi",
			ActivityEvents: events, McpServers: mcp})
		if err != nil {
			log.Printf("[pi] guard config for %s not written: %v", name, err)
		}
		return p
	}
	h.PiLaunchArgs = func(sessionID string) []string {
		return pi.LaunchArgs(sessionID, pi.ExtensionPath(hooksDir(nil)), "", nil)
	}
	h.CodexSessionExists = codex.SessionExists
	h.AgentArgs = agentArgs
	h.OpencodeGuard = func(key, scope string, events []string, resume string, a pty.AgentChat, exports *pty.Env) ([]string, bool) {
		if !opencode.SessionExists("", resume) {
			resume = ""
		}
		cfg, plugin, err := opencode.WriteRun(opencode.Run{Key: key, Resume: resume, HookBaseURL: hookBaseURL(exports),
			PluginFile: opencode.PluginPath(hooksDir(exports)), SystemPrompt: a.Prompt, McpServers: a.Mcp, ActivityScope: scope, ActivityEvents: events})
		if err != nil {
			log.Printf("[opencode] guard config for %s not written: %v", key, err)
		} else {
			exports.Set("OPENCODE_CONFIG", cfg)
			exports.Set("STACKBOARD_OPENCODE_CONFIG", plugin)
		}
		return opencode.LaunchArgs(resume), resume != ""
	}
	return h
}

// agentArgs is pty.Harness.AgentArgs: an agent chat's prompt and servers on each harness's own channel.
// cwd is the agent's own folder (chat.agentChatCwd), never a repo, so a workspace file there is its alone.
func agentArgs(kind, key, cwd, cmd string, a pty.AgentChat, s settings.Settings) ([]string, error) {
	switch kind {
	case "codex":
		base, _ := os.ReadFile(filepath.Join(codex.Home(), "config.toml"))
		args := codex.McpOverrides(a.Mcp, string(base), false)
		if a.Prompt != "" {
			args = append(args, "-c", "developer_instructions="+codex.TomlStr(a.Prompt))
		}
		return args, nil
	case "pi": // its servers ride PiGuardConfig
		if a.Prompt == "" {
			return nil, nil
		}
		f, err := pi.WritePromptFile(key, a.Prompt)
		if err != nil {
			return nil, err
		}
		return []string{"--append-system-prompt", f}, nil
	case "cursor":
		// cursor-agent hands a prompt over only through a run's hooks; Grok Build takes it as --rules,
		// its servers from the folder's .grok/.
		if !cursor.IsGrok(cmd) {
			return nil, errors.New("cursor-agent takes a system prompt only in a task — point the launcher at Grok Build")
		}
		if err := cursor.WriteGrokWorkspace(cwd, cursor.Run{McpServers: a.Mcp}, DisabledHooks(s)); err != nil {
			return nil, err
		}
		if a.Prompt == "" {
			return nil, nil
		}
		return []string{"--rules", a.Prompt}, nil
	case "agy":
		// Its SessionStart hook injects .agents/system_prompt.txt (hooks.Agy); the servers are the folder's plugin.
		agy.WriteWorkspaceConfig(cwd, agy.Config{SystemPrompt: a.Prompt, McpServers: a.Mcp, DisabledHooks: DisabledHooks(s),
			Fullscreen: pty.Bool(s, "agy", "fullscreen"), TerminalSandbox: pty.Bool(s, "agy", "terminal_sandbox")})
		return []string{"--settings", filepath.Join(cwd, ".agents", "settings.json")}, nil
	}
	return nil, fmt.Errorf("the %s harness cannot take an agent's prompt", kind)
}
