// Package ssh is the remote-host half of lib/ssh.ts that internal/git does not already carry: the
// login-shell runner, the tail read the judge uses, the preflight probe and the one-time key and
// tool installs behind /api/v2/ssh-hosts, and the supervised reverse tunnel that lets an agent on
// the remote reach this host. Every call is BatchMode over the ControlMaster connection
// (git.SSHOpts), so a fleet of agents never trips sshd's MaxStartups and a host that would prompt
// fails fast with the ssh-copy-id hint (git.RunRemote).
package ssh

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/git"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
)

// LocalPort is the port the remote tunnels back to — HOOK_BASE_URL's default (PORT, else 8442).
func LocalPort() int {
	p, err := strconv.Atoi(strings.TrimSpace(os.Getenv("PORT")))
	if err != nil || p <= 0 {
		return 8442
	}
	return p
}

// LoginShellWrap runs command under the remote user's LOGIN shell, so PATH matches their
// interactive one — claude is often only on a profile-set PATH, and seeding silently failed without.
func LoginShellWrap(command string) string { return `exec "$SHELL" -lc ` + git.ShellQuote(command) }

// RunRemoteLogin is git.RunRemote through the login shell.
func RunRemoteLogin(host, command string, timeout time.Duration) (string, error) {
	return git.RunRemote(host, LoginShellWrap(command), timeout)
}

// ReadRemoteFileTail is the last maxBytes of a remote file, or false on any failure. When the file is
// larger the first line is partial — the line parsers skip it. Keep maxBytes under 16 MB.
func ReadRemoteFileTail(host, path string, maxBytes int) (string, bool) {
	out, err := git.RunRemote(host, "tail -c "+strconv.Itoa(maxBytes)+" "+git.ShellQuote(path), 20*time.Second)
	return out, err == nil
}

// RuntimeDir is where the agent-runtime bundle lives on host.
func RuntimeDir(host string) (string, error) {
	home, err := git.RemoteHome(host)
	if err != nil {
		return "", err
	}
	return home + "/.stackboard/agent-runtime", nil
}

// ── preflight ────────────────────────────────────────────────────────────────

// Preflight is one probe of a host.
type Preflight struct {
	OK    bool
	Home  string            // "" when unreachable
	Tools map[string]string // tool → resolved path ("" = missing)
	Error string
	// NeedsKey: the failure looks like a missing/untrusted key (set only when the host was not reached).
	NeedsKey *bool
	// Missing are required tools not found; nil when the host was not reached.
	Missing []string
}

// Wire is the sshHostSchema body.
func (p Preflight) Wire() map[string]any {
	m := map[string]any{"ok": p.OK, "tools": p.Tools}
	if p.Home != "" {
		m["home"] = p.Home
	}
	if p.Error != "" {
		m["error"] = p.Error
	}
	if p.NeedsKey != nil {
		m["needs_key"] = *p.NeedsKey
	}
	if p.Missing != nil {
		m["missing"] = p.Missing
	}
	return m
}

var (
	authFailure = regexp.MustCompile(`(?i)key not installed|permission denied|publickey|password|authentication failed`)
	toolLine    = regexp.MustCompile(`^TOOL:([^:]+):(.*)$`)
	probed      = []string{"claude", "node", "git", "bash", "curl", "tar", "jq", "gh"}
	// required: jq (the statusline) is recommended only; gh is required because the agent workflow
	// ends in `gh pr create` on this host.
	required = []string{"claude", "node", "git", "bash", "curl", "tar", "gh"}
)

// RunPreflight verifies host is reachable and carries the binaries a remote agent needs, in ONE
// login-shell round trip (the launch uses the same wrap, so this predicts whether it finds claude).
// Marker-delimited lines, so a profile banner cannot shift the parse.
func RunPreflight(host string) Preflight {
	tools := map[string]string{}
	fail := func(err error) Preflight {
		k := authFailure.MatchString(err.Error())
		return Preflight{Tools: tools, Error: err.Error(), NeedsKey: &k}
	}
	home, err := git.RemoteHome(host)
	if err != nil {
		return fail(err)
	}
	cmds := make([]string, len(probed))
	for i, t := range probed {
		cmds[i] = fmt.Sprintf(`printf "TOOL:%%s:%%s\n" %s "$(command -v %s 2>/dev/null)"`, t, t)
	}
	out, err := RunRemoteLogin(host, strings.Join(cmds, "; "), 0)
	if err != nil {
		return fail(err)
	}
	for _, line := range strings.Split(out, "\n") {
		if m := toolLine.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			tools[m[1]] = strings.TrimSpace(m[2])
		}
	}
	missing := []string{}
	for _, t := range required {
		if tools[t] == "" {
			missing = append(missing, t)
		}
	}
	if len(missing) > 0 {
		return Preflight{Home: home, Tools: tools, Missing: missing, Error: "remote is missing required tool(s): " + strings.Join(missing, ", ")}
	}
	return Preflight{OK: true, Home: home, Tools: tools, Missing: missing}
}

// ── one-time installs ────────────────────────────────────────────────────────

// Outcome is an install's {ok, error?}.
type Outcome struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

func runErr(err error, stderr []byte) string {
	if s := strings.TrimSpace(string(stderr)); s != "" {
		return s
	}
	return err.Error()
}

// InstallKey is a one-time ssh-copy-id driven from the UI: append a local public key (ed25519
// preferred) to the host's authorized_keys, authenticating with the password ONCE through a
// transient SSH_ASKPASS helper (a 0600 file + a 0700 script, both deleted at once). The password is
// never stored. Verified with a key-based preflight.
func InstallKey(host, password string) Outcome {
	sshHome := filepath.Join(paths.Home(), ".ssh")
	ents, err := os.ReadDir(sshHome)
	if err != nil {
		return Outcome{Error: "could not read ~/.ssh public key"}
	}
	var pubs []string
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".pub") {
			pubs = append(pubs, e.Name())
		}
	}
	chosen := ""
	for _, p := range []string{"id_ed25519.pub", "id_rsa.pub", "id_ecdsa.pub"} {
		if slices.Contains(pubs, p) {
			chosen = p
			break
		}
	}
	if chosen == "" && len(pubs) > 0 {
		chosen = pubs[0]
	}
	if chosen == "" {
		return Outcome{Error: "no local public key (~/.ssh/*.pub) — run `ssh-keygen` first"}
	}
	b, err := os.ReadFile(filepath.Join(sshHome, chosen))
	if err != nil {
		return Outcome{Error: "could not read ~/.ssh public key"}
	}
	pub := strings.TrimSpace(string(b))
	if pub == "" {
		return Outcome{Error: "local public key is empty"}
	}

	dir, err := os.MkdirTemp("", "sb-askpass-")
	if err != nil {
		return Outcome{Error: err.Error()}
	}
	defer os.RemoveAll(dir)
	pw, helper := filepath.Join(dir, "pw"), filepath.Join(dir, "askpass.sh")
	if err := os.WriteFile(pw, []byte(password), 0o600); err != nil {
		return Outcome{Error: err.Error()}
	}
	if err := os.WriteFile(helper, []byte("#!/bin/sh\ncat "+git.ShellQuote(pw)+"\n"), 0o700); err != nil {
		return Outcome{Error: err.Error()}
	}
	_ = os.Chmod(helper, 0o700)
	// Idempotent append: only when the key is not there yet.
	remote := "umask 077; mkdir -p ~/.ssh && { grep -qxF " + git.ShellQuote(pub) + " ~/.ssh/authorized_keys 2>/dev/null || echo " +
		git.ShellQuote(pub) + " >> ~/.ssh/authorized_keys; }"
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ssh", "-o", "StrictHostKeyChecking=accept-new", "-o", "ConnectTimeout=10",
		"-o", "PubkeyAuthentication=no", "-o", "PreferredAuthentications=password,keyboard-interactive",
		"-o", "NumberOfPasswordPrompts=1", host, remote)
	display := os.Getenv("DISPLAY")
	if display == "" {
		display = ":0"
	}
	cmd.Env = append(os.Environ(), "SSH_ASKPASS="+helper, "SSH_ASKPASS_REQUIRE=force", "DISPLAY="+display)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := runErr(err, []byte(stderr.String()))
		if authFailure.MatchString(msg) {
			msg += " — wrong password?"
		}
		return Outcome{Error: msg}
	}
	if pf := RunPreflight(host); !pf.OK {
		if pf.Error == "" {
			pf.Error = "installed key but still can't connect"
		}
		return Outcome{Error: pf.Error}
	}
	return Outcome{OK: true}
}

const notOnPath = `installed to ~/.local/bin but not on the login PATH — add ` + "`" + `export PATH="$HOME/.local/bin:$PATH"` + "`" +
	` to your remote profile (.profile/.zprofile), then Test again`

// landedButHidden answers why a just-installed tool is still missing from the login PATH.
func landedButHidden(host, tool string) string {
	if _, err := git.RunRemote(host, `test -x "$HOME/.local/bin/`+tool+`"`, 15*time.Second); err == nil {
		return notOnPath
	}
	return "install ran but `" + tool + "` isn't resolvable — check the remote install output"
}

// InstallClaude runs the official installer over the (key-based) connection, through the login
// shell. Auth is separate — this only puts the binary in place.
func InstallClaude(host string) Outcome {
	if _, err := RunRemoteLogin(host, "curl -fsSL https://claude.ai/install.sh | bash", 300*time.Second); err != nil {
		return Outcome{Error: "claude install failed: " + err.Error()}
	}
	if pf := RunPreflight(host); !slices.Contains(pf.Missing, "claude") {
		return Outcome{OK: true}
	}
	return Outcome{Error: landedButHidden(host, "claude")}
}

// ghScript unpacks the latest gh release into ~/.local/bin (no sudo).
// ponytail: Linux amd64/arm64 only — a macOS remote should `brew install gh` (the error says so).
var ghScript = strings.Join([]string{
	"set -e",
	`case "$(uname -s)" in Linux) os=linux;; *) echo "unsupported OS $(uname -s) — install gh manually (brew install gh)" >&2; exit 7;; esac`,
	`case "$(uname -m)" in x86_64) arch=amd64;; aarch64|arm64) arch=arm64;; *) echo "unsupported arch $(uname -m)" >&2; exit 7;; esac`,
	`ver=$(curl -fsSL https://api.github.com/repos/cli/cli/releases/latest | grep -m1 '"tag_name"' | cut -d'"' -f4)`,
	`[ -n "$ver" ]`,
	`mkdir -p "$HOME/.local/bin"`,
	`curl -fsSL "https://github.com/cli/cli/releases/download/${ver}/gh_${ver#v}_${os}_${arch}.tar.gz" | tar -xzf - -C "$HOME/.local/bin" --strip-components=2 "gh_${ver#v}_${os}_${arch}/bin/gh"`,
}, "\n")

// InstallGh installs the GitHub CLI, then best-effort copies this machine's gh auth over (`gh auth
// token` piped to `gh auth login --with-token`, never written to disk). authed is false when the
// local gh is missing or signed out — the binary is still in place.
func InstallGh(host string) (o Outcome, authed bool) {
	if _, err := git.RunRemote(host, ghScript, 120*time.Second); err != nil {
		return Outcome{Error: "gh install failed: " + err.Error()}, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	tok, err := exec.CommandContext(ctx, "gh", "auth", "token").Output()
	cancel()
	if t := strings.TrimSpace(string(tok)); err == nil && t != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		cmd := exec.CommandContext(ctx, "ssh", append(git.SSHOpts(), host, `"$HOME/.local/bin/gh" auth login --with-token`)...)
		cmd.Stdin = strings.NewReader(t)
		authed = cmd.Run() == nil
		cancel()
	}
	if pf := RunPreflight(host); !slices.Contains(pf.Missing, "gh") {
		return Outcome{OK: true}, authed
	}
	return Outcome{Error: landedButHidden(host, "gh")}, authed
}

// ToolInstall is the sshToolInstallSchema body.
type ToolInstall struct {
	OK        bool     `json:"ok"`
	Error     string   `json:"error,omitempty"`
	Installed []string `json:"installed"`
	Notes     string   `json:"notes,omitempty"`
}

// InstallTools installs every missing installable tool (claude, gh), stopping at the first failure;
// installed reports what landed, notes the follow-up (gh auth).
func InstallTools(host string) ToolInstall {
	missing := RunPreflight(host).Missing
	out := ToolInstall{Installed: []string{}}
	if slices.Contains(missing, "claude") {
		if r := InstallClaude(host); !r.OK {
			return ToolInstall{Error: r.Error, Installed: out.Installed}
		}
		out.Installed = append(out.Installed, "claude")
	}
	if slices.Contains(missing, "gh") {
		r, authed := InstallGh(host)
		if !r.OK {
			return ToolInstall{Error: r.Error, Installed: out.Installed}
		}
		out.Installed = append(out.Installed, "gh")
		if !authed {
			out.Notes = "gh installed but not authenticated — run `gh auth login` on the host"
		}
	}
	if len(out.Installed) == 0 {
		out.Notes = "nothing to install"
	}
	out.OK = true
	return out
}

// exitCode is a finished command's exit status (-1 when it did not exit normally).
func exitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	if err == nil {
		return 0
	}
	return -1
}
