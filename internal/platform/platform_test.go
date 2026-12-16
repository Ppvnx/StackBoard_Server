package platform

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// Goldens from lib/platform/binaries.mjs.
func TestProbesMatchTS(t *testing.T) {
	want := `WT='/a b/.stackboard/worktrees/x'; scan(){ if [ -d /proc ]; then for d in /proc/[0-9]*; do c=$(readlink "$d/cwd" 2>/dev/null)||continue; case "$c" in "$WT"|"$WT"/*) echo "${d#/proc/}";; esac; done; else lsof -t -a -d cwd +D "$WT" 2>/dev/null; fi; }; p=$(scan|tr "\n" " "); [ -n "$p" ]&&{ kill -TERM $p 2>/dev/null; sleep 2; kill -KILL $p 2>/dev/null; }; exit 0`
	if got := WorktreeSweepScript(ShellQuote("/a b/.stackboard/worktrees/x")); got != want {
		t.Errorf("sweep script:\n got %s\nwant %s", got, want)
	}
	eq := func(name string, got, want any) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %v want %v", name, got, want)
		}
	}
	eq("port", PortListenerProbe("darwin", 8442), Probe{"lsof", []string{"-ti", ":8442", "-sTCP:LISTEN"}})
	eq("portw", PortListenerProbe("windows", 8442), Probe{"powershell.exe", []string{"-NoProfile", "-NonInteractive", "-Command",
		"(Get-NetTCPConnection -LocalPort 8442 -State Listen -ErrorAction SilentlyContinue).OwningProcess"}})
	eq("any", AnyListenerProbe("darwin"), Probe{"lsof", []string{"-ti", "TCP", "-sTCP:LISTEN"}})
	eq("anyw", AnyListenerProbe("windows").Args[3], "(Get-NetTCPConnection -State Listen -ErrorAction SilentlyContinue).OwningProcess")
	sh, args := LoginShell("darwin", map[string]string{})
	eq("ls", []any{sh, args}, []any{"/bin/zsh", []string{"-l"}})
	sh, args = LoginShell("windows", map[string]string{"SHELL": "/bin/bash"})
	eq("lsw", []any{sh, args}, []any{"powershell.exe", []string{"-NoLogo"}})
	sh, args = LoginShellRun("darwin", "echo hi", map[string]string{"SHELL": "/bin/bash"})
	eq("lsr", []any{sh, args}, []any{"/bin/bash", []string{"-lc", "echo hi"}})
	sh, args = LoginShellRun("windows", "echo hi", nil)
	eq("lsrw", []any{sh, args}, []any{"powershell.exe", []string{"-NoLogo", "-NonInteractive", "-Command", "echo hi"}})
	eq("pids", ParsePids("12\n12 7\nx -3\n"), []int{12, 7})
	eq("holderw", FileHolderProbe("windows", "/x"), (*Probe)(nil))
	eq("pgid", *ProcessGroupProbe("darwin", []int{3, 4}), Probe{"ps", []string{"-o", "pgid=", "-p", "3,4"}})
	eq("login", LoginSessionProbe("linux"), (*Probe)(nil))
}

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{"": "''", "abc-1.2/x:y=z@w,v+u": "abc-1.2/x:y=z@w,v+u", "a b": "'a b'", "it's": `'it'\''s'`} {
		if got := ShellQuote(in); got != want {
			t.Errorf("ShellQuote(%q) = %q want %q", in, got, want)
		}
	}
}

func TestStripClaudeNesting(t *testing.T) {
	env := map[string]string{"CLAUDECODE": "1", "CLAUDE_JOB_DIR": "/j", "AWS_PROFILE": "", "AWS_REGION": "us", "PATH": "/bin"}
	StripClaudeNesting(env)
	if !reflect.DeepEqual(env, map[string]string{"AWS_REGION": "us", "PATH": "/bin"}) {
		t.Fatalf("got %v", env)
	}
}

func TestLoginSessionAnswer(t *testing.T) {
	for out, ok := range map[string]bool{"tester\n": true, "502\n": false, "": false} {
		if LoginSessionAnswerOk(out) != ok {
			t.Errorf("%q", out)
		}
	}
}

func TestSamePath(t *testing.T) {
	if !SamePath("windows", `C:\Users\X\proj`, `c:/users/x/proj/`) || SamePath("darwin", "/A", "/a") {
		t.Fatal("SamePath")
	}
}

// A failed login-shell probe is retried (not cached), a banner is skipped, and the merge keeps the
// host's own order first, adding only what it lacks.
func TestWithLoginPath(t *testing.T) {
	sh := filepath.Join(t.TempDir(), "sh")
	t.Setenv("SHELL", sh)
	loginPath, loginPathTried = "", time.Time{}
	t.Cleanup(func() { loginPath, loginPathTried = "", time.Time{} })

	_ = os.WriteFile(sh, []byte("#!/bin/sh\nexit 1\n"), 0o755)
	if got := WithLoginPath("darwin", "/usr/bin:/bin"); got != "/usr/bin:/bin" {
		t.Fatalf("failed probe: %s", got)
	}
	_ = os.WriteFile(sh, []byte("#!/bin/sh\necho welcome\nprintf %s /nvm/bin:/usr/bin\n"), 0o755)
	if got := WithLoginPath("darwin", "/usr/bin:/bin"); got != "/usr/bin:/bin" {
		t.Fatalf("retried inside the minute: %s", got)
	}
	loginPathTried = time.Time{}
	if got := WithLoginPath("darwin", "/usr/bin:/bin"); got != "/usr/bin:/bin:/nvm/bin" {
		t.Fatalf("merged: %s", got)
	}
	if got := WithLoginPath("windows", `C:\x`); got != `C:\x` {
		t.Fatalf("windows: %s", got)
	}
}
