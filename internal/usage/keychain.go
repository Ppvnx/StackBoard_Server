package usage

import (
	"context"
	"os/exec"
	"runtime"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/notify"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// The keychain alert (KEYCHAIN_ALERT, lib/claude_oauth.ts), said the same way by the boot guard and
// builtin:keychain-health, so `once` holds it to one notification and one action item and the
// health job's recovery clears both.
//
// ponytail: `pkill -f pty-daemon`, not TS's `pty-daemon.mjs`: this host's daemon is
// `stackboard pty-daemon`, and the pattern still matches the TypeScript one.
const (
	keychainRelaunch = "stackboard stop && pkill -f pty-daemon && stackboard start"
	keychainOnce     = "StackBoard can't read your Claude login (keychain)"
)

func keychainAlert() notify.Opts {
	return notify.Opts{Category: "session_crashed", Once: keychainOnce,
		Title: keychainOnce + " — every new session will say \"Not logged in\". " +
			"Relaunch it from your logged-in Terminal: " + keychainRelaunch,
		FixTitle: "Relaunch StackBoard from your logged-in Terminal",
		Body: "StackBoard can't read your Claude login from the macOS keychain, so every new session starts " +
			"logged out. No in-app restart fixes it: the host has to be started from a Terminal where " +
			"`claude` is logged in. Run `" + keychainRelaunch + "` there. This closes on its own once the login is readable."}
}

// SessionsNeedStoredLogin is sessionsNeedStoredLogin: an unreadable stored login breaks sessions only
// when some claude-code provider has no credential of its own (a CLAUDE_CODE_OAUTH_TOKEN is promoted
// above the stored login; an API-key or Bedrock provider never reads it).
func SessionsNeedStoredLogin(st settings.Settings) bool {
	if !st.ExtensionEnabled("claude") {
		return false
	}
	var v view
	_ = st.Decode(&v)
	for _, p := range v.Providers {
		if p.Type == "claude-code" && api.JSTrim(p.Env["CLAUDE_CODE_OAUTH_TOKEN"]) == "" &&
			api.JSTrim(p.Env["ANTHROPIC_AUTH_TOKEN"]) == "" && api.JSTrim(p.Env["ANTHROPIC_API_KEY"]) == "" &&
			p.Env["CLAUDE_CODE_USE_BEDROCK"] != "1" {
			return true
		}
	}
	return false
}

// keychainReadable probes the exact keychain item claude reads (the secret discarded). The 10 s
// timeout is the failure being probed for: a locked keychain or a dead login session blocks.
var keychainReadable = func(ctx context.Context) bool {
	c, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return exec.CommandContext(c, "security", KeychainLoginArgs()...).Run() == nil
}

// KeychainGuard is the boot check (app/api/internal/restore): a host that cannot read the Claude
// login cannot hand it to the sessions it spawns, and no in-app restart fixes that — say so once.
func KeychainGuard(ctx context.Context, st settings.Settings) {
	if runtime.GOOS != "darwin" || ReadKeychainOAuthToken(ctx) != "" || !SessionsNeedStoredLogin(st) {
		return
	}
	notify.Create(ctx, keychainAlert())
}

// KeychainHealth is builtin:keychain-health: the "detached host outlived its GUI login session"
// failure, raised on the healthy→broken edge of the AUTH verdict (an unreadable login is fine while
// every claude-code provider carries its own credential) and cleared on recovery.
type KeychainHealth struct {
	Settings func() settings.Settings

	mu sync.Mutex
	ok *bool // nil = unknown (first probe)
}

// Run is the cron body.
func (k *KeychainHealth) Run(ctx context.Context, logf func(string)) error {
	if runtime.GOOS != "darwin" {
		logf("n/a (keychain auth is macOS-only)")
		return nil
	}
	readable := keychainReadable(ctx)
	ok := readable || !SessionsNeedStoredLogin(k.Settings())
	k.mu.Lock()
	prev := k.ok
	k.ok = &ok
	k.mu.Unlock()
	if ok {
		if readable {
			logf("keychain reachable — sessions can authenticate")
		} else {
			logf("keychain unreadable, but every claude-code provider carries its own credential — sessions unaffected")
		}
		notify.Create(ctx, notify.Opts{Category: "session_crashed", Once: keychainOnce, ClearOnce: true})
		return nil
	}
	logf("KEYCHAIN UNREADABLE — local sessions will fail to authenticate")
	if prev == nil || *prev {
		notify.Create(ctx, keychainAlert())
	}
	return nil
}
