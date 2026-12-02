package paths

import (
	"os"
	"path/filepath"
	"testing"
)

// Expected values were produced by the TypeScript host's lib/platform/daemon_socket.mjs.
func TestDaemonSocket(t *testing.T) {
	for _, c := range []struct{ home, want string }{
		{`C:\Users\alice`, `\\.\pipe\stackboard-pty-daemon-alice`},
		{`C:\Users\alice\`, `\\.\pipe\stackboard-pty-daemon-alice`},
		{`C:/Users/bob`, `\\.\pipe\stackboard-pty-daemon-bob`},
		{`/home/carol`, `\\.\pipe\stackboard-pty-daemon-carol`},
		{`C:\`, `\\.\pipe\stackboard-pty-daemon-default`},
		{``, `\\.\pipe\stackboard-pty-daemon-default`},
		{`D:\x\y z`, `\\.\pipe\stackboard-pty-daemon-y z`},
	} {
		if got := DaemonSocket("windows", c.home); got != c.want {
			t.Errorf("DaemonSocket(windows, %q) = %q, want %q", c.home, got, c.want)
		}
	}
	if got := DaemonSocket("darwin", "/Users/x"); got != filepath.Join("/Users/x", ".stackboard", "pty-daemon.sock") {
		t.Errorf("darwin: %q", got)
	}
	if IsFilesystemSocket(DaemonSocket("windows", "x")) || !IsFilesystemSocket(DaemonSocket("linux", "/x")) {
		t.Error("IsFilesystemSocket")
	}
}

func TestOverridesAndBesideDB(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, k := range []string{"STACKBOARD_DB", "STACKBOARD_SETTINGS", "STACKBOARD_WORKTREES", "STACKBOARD_EXTENSIONS",
		"STACKBOARD_LOGS", "STACKBOARD_CERTS", "STACKBOARD_PROCESSES", "STACKBOARD_PTY_SOCK", "STACKBOARD_MEET_DIR",
		"STACKBOARD_FCM", "STACKBOARD_CLAUDE_PROJECTS", "STACKBOARD_PLAYWRIGHT_STATE", "STACKBOARD_HOOKS_DIR"} {
		t.Setenv(k, "")
	}
	sb := filepath.Join(home, ".stackboard")
	eq := func(name, got, want string) {
		t.Helper()
		if got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	eq("DB", DB(), filepath.Join(sb, "db.sqlite"))
	eq("Settings", Settings(), filepath.Join(sb, "settings.json"))
	eq("Worktrees", Worktrees(), filepath.Join(sb, "worktrees"))
	eq("Extensions", Extensions(), filepath.Join(sb, "extensions"))
	eq("Processes", Processes(), filepath.Join(sb, "processes"))
	eq("ClaudeProjects", ClaudeProjects(), filepath.Join(home, ".claude", "projects"))

	// Beside the DATABASE, whatever STACKBOARD_DB names (lib/paths.mjs).
	t.Setenv("STACKBOARD_DB", "/tmp/t/db.sqlite")
	eq("Processes", Processes(), "/tmp/t/processes")
	eq("AuthTokens", AuthTokens(), "/tmp/t/auth-tokens.json")
	eq("Bin", Bin(), "/tmp/t/bin")
	eq("PlaywrightState", PlaywrightState(), "/tmp/t/playwright-storage-state.json")
	t.Setenv("STACKBOARD_PROCESSES", "/p")
	eq("Processes override", Processes(), "/p")
	t.Setenv("STACKBOARD_WORKTREES", "/w")
	eq("Worktrees override", Worktrees(), "/w")
	t.Setenv("STACKBOARD_PTY_SOCK", "/s.sock")
	eq("PtySock override", PtySock(), "/s.sock")
}

// A checkout writes logs/ and certs/ into its own tree; a bundle (bundle.json at its root) into
// ~/.stackboard, so a code-signed .app is never written into.
func TestLogsCertsBundleSniff(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("STACKBOARD_LOGS", "")
	t.Setenv("STACKBOARD_CERTS", "")
	root := t.TempDir()
	if got := Logs(root); got != filepath.Join(root, "logs") {
		t.Errorf("checkout logs: %q", got)
	}
	if err := os.WriteFile(filepath.Join(root, "bundle.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := Logs(root); got != filepath.Join(home, ".stackboard", "logs") {
		t.Errorf("bundle logs: %q", got)
	}
	if got := Certs(root); got != filepath.Join(home, ".stackboard", "certs") {
		t.Errorf("bundle certs: %q", got)
	}
	t.Setenv("STACKBOARD_LOGS", "/l")
	t.Setenv("STACKBOARD_CERTS", "/c")
	if Logs(root) != "/l" || Certs(root) != "/c" {
		t.Error("overrides beat the bundle sniff")
	}
}
