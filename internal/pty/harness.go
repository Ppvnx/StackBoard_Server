package pty

import (
	"crypto/rand"
	"fmt"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// Harness is what the unmanaged families (chats, aux panes) need from agent-driver's harness
// builders and hook-config writers. Every field is optional: nil means that piece is skipped, and a
// pane still launches (without hooks, or without resume on that harness).
type Harness struct {
	// HooksConfig writes the generated --settings file for a pane family ("chat" | "aux") — the
	// statusline plus that family's activity hooks, with the launcher's env-reset spliced in — and
	// returns its path (lib/hooks.ts resolve{Chat,Aux}HooksConfigPath).
	HooksConfig func(family string, l agents.EffectiveLauncher, s settings.Settings) string
	// ResolveLocalResume overrides the resume decision ("resume" when title — a name or a uuid —
	// resolves to a transcript in cwd's pool); nil → ResolveLocalResume (resume.go).
	ResolveLocalResume func(cwd, title string) string
	// ResolveMcp turns a Settings → MCP id into a launchable server (lib/tasks.ts toResolvedMcpServer).
	ResolveMcp func(id string) (McpServer, bool)

	AgySessionExists func(id string) bool
	EnsureAgyTrust   func(dirs []string)
	PiSessionExists  func(cwd, id string) bool
	// PiGuardConfig writes the guard-only pi extension config for a pane and returns its path.
	PiGuardConfig func(name, hookBaseURL, activityScope string, events []string) string
	// PiLaunchArgs is pi's argv for a session id (lib/pi.ts piLaunchArgs with the extension path).
	PiLaunchArgs func(sessionID string) []string
	// CodexPaneArgs writes a Codex pane's profile for its family ("chat" | "aux") and returns the argv.
	CodexPaneArgs func(pane string, s settings.Settings) []string
	// OpencodeGuard writes a pane's guard-only opencode config (key: chat-3, aux-12), exports its
	// paths, and returns the argv — reopening resume when opencode still has it, and whether it did.
	OpencodeGuard func(key, activityScope string, events []string, resume string, exports *Env) ([]string, bool)
}

// LocalResume answers "resume" | "fresh" for title in cwd's pool.
func (h *Harness) LocalResume(cwd, title string) string {
	if h != nil && h.ResolveLocalResume != nil {
		return h.ResolveLocalResume(cwd, title)
	}
	return ResolveLocalResume(cwd, title)
}

// NewUUID is crypto.randomUUID.
func NewUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
