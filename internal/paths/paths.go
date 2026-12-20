// Package paths resolves every location the host reads or writes on disk, and is the ONLY place
// $HOME is read. It mirrors the TypeScript host's lib/paths.mjs plus the path defaults scattered
// through its modules (db.ts, settings.ts, git.ts, extensions.ts, meet.ts, pty_daemon.ts, …).
//
// Every ~/.stackboard path keeps its STACKBOARD_* override, read at call time: the test harness sets
// all of them, and a path resolved from $HOME instead touches the developer's live board (a test host
// that resolved the worktree root from $HOME once deleted live checkouts). An empty override counts
// as unset, so no path ever resolves to "".
//
// Three things live BESIDE THE DATABASE rather than under ~/.stackboard: the process ledger, the auth
// tokens and the session hardlinks. A bundle host and a checkout host resolve different writable
// roots yet share one database, and the processes that duel are exactly the ones sharing it; the
// harness's temp STACKBOARD_DB isolates all three by the same rule.
package paths

import (
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
)

// Home is the user's home directory ($HOME, %USERPROFILE% on Windows, else the account database).
func Home() string {
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		return h
	}
	if u, err := user.Current(); err == nil {
		return u.HomeDir
	}
	return ""
}

// Dir is ~/.stackboard.
func Dir() string { return filepath.Join(Home(), ".stackboard") }

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// DB is the board's SQLite file: STACKBOARD_DB, else ~/.stackboard/db.sqlite.
func DB() string { return env("STACKBOARD_DB", filepath.Join(Dir(), "db.sqlite")) }

// Settings is settings.json: STACKBOARD_SETTINGS, else ~/.stackboard/settings.json.
func Settings() string { return env("STACKBOARD_SETTINGS", filepath.Join(Dir(), "settings.json")) }

// Worktrees is the root task worktrees are created under (and garbage-collected from).
func Worktrees() string { return env("STACKBOARD_WORKTREES", filepath.Join(Dir(), "worktrees")) }

// Extensions is where installed extensions are cloned.
func Extensions() string { return env("STACKBOARD_EXTENSIONS", filepath.Join(Dir(), "extensions")) }

// MeetDir holds the Meet copilot's per-meeting state.
func MeetDir() string { return env("STACKBOARD_MEET_DIR", filepath.Join(Dir(), "meet")) }

// FCMServiceAccount is the default notifications.fcm_service_account path.
func FCMServiceAccount() string {
	return env("STACKBOARD_FCM", filepath.Join(Dir(), "fcm-service-account.json"))
}

// ClaudeProjects is Claude Code's transcript root, read for costs.
func ClaudeProjects() string {
	return env("STACKBOARD_CLAUDE_PROJECTS", filepath.Join(Home(), ".claude", "projects"))
}

// Extras is where a Toolbox extra of group "skills" or "plugins" is cloned. Resolved from $HOME, NOT
// beside the DB — as in TS, so the harness does not isolate it.
func Extras(group string) string { return filepath.Join(Dir(), group) }

// besideDB is a file or directory next to the database.
func besideDB(name string) string { return filepath.Join(filepath.Dir(DB()), name) }

// Processes is the process ledger directory: STACKBOARD_PROCESSES, else processes/ beside the DB.
func Processes() string { return env("STACKBOARD_PROCESSES", besideDB("processes")) }

// AuthTokens is auth-tokens.json beside the DB — the tokens a client off this machine must present.
func AuthTokens() string { return besideDB("auth-tokens.json") }

// SeatUsage is each subscription seat's last good usage reading, kept across restarts for waterfall failover.
func SeatUsage() string { return besideDB("seat-usage.json") }

// Bin holds the session hardlinks ("StackBoard Sessions"), beside the DB.
func Bin() string { return besideDB("bin") }

// GrafanaBrowser is the headless sign-in browser's profile, beside the DB.
func GrafanaBrowser() string { return besideDB("grafana-browser") }

// PlaywrightState is the shared agent-browser login state: STACKBOARD_PLAYWRIGHT_STATE, else beside the DB.
func PlaywrightState() string {
	return env("STACKBOARD_PLAYWRIGHT_STATE", besideDB("playwright-storage-state.json"))
}

// IsBundle reports whether root is an installed host bundle (it has the bundler's bundle.json).
func IsBundle(root string) bool {
	_, err := os.Stat(filepath.Join(root, "bundle.json"))
	return err == nil
}

// writableRoot is where a host rooted at root may write: ~/.stackboard for a bundle (a code-signed
// .app must never be written into), the tree itself for a checkout.
func writableRoot(root string) string {
	if IsBundle(root) {
		return Dir()
	}
	return root
}

// Logs is the server log directory: STACKBOARD_LOGS, else <writable root>/logs.
func Logs(root string) string {
	return env("STACKBOARD_LOGS", filepath.Join(writableRoot(root), "logs"))
}

// Certs is the LAN TLS cert directory: STACKBOARD_CERTS, else <writable root>/certs.
func Certs(root string) string {
	return env("STACKBOARD_CERTS", filepath.Join(writableRoot(root), "certs"))
}

// HooksDir holds the hook scripts sessions run: STACKBOARD_HOOKS_DIR, else <root>/hooks.
func HooksDir(root string) string { return env("STACKBOARD_HOOKS_DIR", filepath.Join(root, "hooks")) }

// PtySock is the PTY daemon's address: STACKBOARD_PTY_SOCK, else DaemonSocket for this platform.
func PtySock() string { return env("STACKBOARD_PTY_SOCK", DaemonSocket(runtime.GOOS, Home())) }

// PipePrefix starts every Windows named-pipe address.
const PipePrefix = `\\.\pipe\`

// DaemonSocket is the PTY daemon's default address on goos: a unix socket under ~/.stackboard, or on
// Windows a named pipe per user (named after the home directory's last segment). Pure, so both
// branches are testable anywhere.
func DaemonSocket(goos, home string) string {
	if goos != "windows" {
		return filepath.Join(home, ".stackboard", "pty-daemon.sock")
	}
	base := strings.TrimRight(home, `/\`)
	if len(base) >= 2 && base[1] == ':' { // a drive letter is not a segment (path.win32.basename)
		base = base[2:]
	}
	if i := strings.LastIndexAny(base, `/\`); i >= 0 {
		base = base[i+1:]
	}
	if base == "" {
		base = "default"
	}
	return PipePrefix + "stackboard-pty-daemon-" + base
}

// IsFilesystemSocket reports whether a daemon address is a socket file (needs mkdir/unlink prep)
// rather than a named pipe.
func IsFilesystemSocket(addr string) bool { return !strings.HasPrefix(addr, PipePrefix) }

// Root is the tree this binary serves from — what the ledger's host row names and what Logs and Certs
// sniff for a bundle: the executable's directory, or the bundle root when the executable sits in a
// bundle's bin/ (bin/StackBoard Server beside bundle.json).
func Root() string {
	exe, err := os.Executable()
	if err != nil {
		wd, _ := os.Getwd()
		return wd
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	dir := filepath.Dir(exe)
	if parent := filepath.Dir(dir); IsBundle(parent) {
		return parent
	}
	return dir
}
