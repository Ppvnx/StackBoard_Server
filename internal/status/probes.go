// Package status is the Status probes (lib/status_checks.ts + status_flip.mjs) behind GET
// /api/v2/status: is each credential and binary actually usable. A plain read NEVER probes (probing
// would put `gh api` and `aws sts` in the path of every client poll); `?refresh=` names probes, per-probe
// in-flight coalesced, and the answer is the whole cached round. status.changed fires only on a flip.
package status

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/harness/pi"
	"github.com/Ppvnx/StackBoard_Server/internal/notify"
	"github.com/Ppvnx/StackBoard_Server/internal/oneshot"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/platform"
)

// probeTimeout is how long a network probe (and the MCP spawn) gets.
const probeTimeout = 8 * time.Second

// Check is one probe's verdict. Label is the TS label (the client words it from ID).
type Check struct {
	ID, Label string
	OK        bool
	Detail    string
	Hint      string // "" = null
}

// Probe runs one check.
type Probe func(ctx context.Context) Check

// run is execFile with a timeout: stdout, or an error whose message reads like Node's
// ("Command failed: <cmd>\n<stderr>", or the spawn failure naming a missing binary).
func run(ctx context.Context, timeout time.Duration, env []string, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	if env != nil {
		cmd.Env = env
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err == nil {
		return stdout.String(), nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) || ctx.Err() != nil {
		return stdout.String(), fmt.Errorf("Command failed: %s %s\n%s", name, strings.Join(args, " "), stderr.String())
	}
	return "", fmt.Errorf("spawn %s ENOENT: %v", name, err)
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

var (
	missingRE = regexp.MustCompile(`(?i)ENOENT|not found`)
	gh401RE   = regexp.MustCompile(`(?i)401|Requires authentication`)
	expiredRE = regexp.MustCompile(`(?i)ExpiredToken|expired|SSO session`)
	cliMissRE = regexp.MustCompile(`(?i)ENOENT|not found|command not found|code 127`)
	effortRE  = regexp.MustCompile(`--effort\s+(\S+)`)
	apiKeyRE  = regexp.MustCompile(`missing\b.*API_KEY`)
)

func (s *Service) jira(ctx context.Context) Check {
	c := Check{ID: "jira", Label: "Jira"}
	str := func(k string) string { v, _ := s.settings().Lookup("jira", k).(string); return v }
	host, email, token := str("host"), str("email"), str("api_token")
	if host == "" || email == "" || token == "" {
		c.Detail, c.Hint = "not configured", "Set host, email, api_token in Settings."
		return c
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(host, "/")+"/rest/api/3/myself", nil)
	req.Header.Set("authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(email+":"+token)))
	req.Header.Set("accept", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		c.Detail = err.Error()
		return c
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		c.Detail, c.Hint = fmt.Sprintf("HTTP %d", res.StatusCode), "API token may be expired — regenerate at id.atlassian.com."
		return c
	}
	var me struct{ DisplayName, EmailAddress *string }
	if err := json.NewDecoder(res.Body).Decode(&me); err != nil {
		c.Detail = err.Error()
		return c
	}
	who := email
	if me.DisplayName != nil {
		who = *me.DisplayName
	} else if me.EmailAddress != nil {
		who = *me.EmailAddress
	}
	c.OK, c.Detail = true, "auth ok as "+who
	return c
}

func (s *Service) gh(ctx context.Context) Check {
	c := Check{ID: "gh", Label: "GitHub CLI"}
	out, err := run(ctx, 5*time.Second, nil, "gh", "api", "rate_limit", "--jq", `"\(.rate.remaining)/\(.rate.limit)"`)
	if err == nil {
		c.OK, c.Detail = true, "authenticated · "+strings.TrimSpace(out)+" API requests left"
		return c
	}
	msg := err.Error()
	missing := missingRE.MatchString(msg)
	switch {
	case missing:
		c.Detail = "`gh` not on PATH"
	case gh401RE.MatchString(msg):
		c.Detail = "token rejected (401)"
	default:
		c.Detail = "not authenticated"
	}
	c.Hint = "Run `gh auth login`."
	if missing {
		c.Hint = "Install with `brew install gh`."
	}
	return c
}

// SlackAuthTestURL is auth.test (a var for tests). The probe is a raw, unpaced request, as in TS.
var SlackAuthTestURL = "https://slack.com/api/auth.test"

func (s *Service) slack(ctx context.Context) Check {
	c := Check{ID: "slack", Label: "Slack"}
	token, _ := s.settings().Lookup("slack", "user_token").(string)
	if token = strings.TrimSpace(token); token == "" {
		c.Detail, c.Hint = "no user token", "Add a user token (xoxp-) in Settings."
		return c
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, SlackAuthTestURL, nil)
	req.Header.Set("authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		c.Detail = err.Error()
		return c
	}
	defer res.Body.Close()
	var j struct {
		OK         bool
		User, Team string
		Error      *string
	}
	if err := json.NewDecoder(res.Body).Decode(&j); err != nil {
		c.Detail = err.Error()
		return c
	}
	if !j.OK {
		e := "unknown"
		if j.Error != nil {
			e = *j.Error
		}
		c.Detail = "slack: " + e
		if e == "invalid_auth" {
			c.Hint = "Token rejected — re-issue user token."
		}
		return c
	}
	c.OK, c.Detail = true, "auth ok as "+j.User+"@"+j.Team
	return c
}

var (
	awsHeader  = regexp.MustCompile(`^\[(.+)\]$`)
	awsProfile = regexp.MustCompile(`^profile\s+(.+)$`)
	awsSSO     = regexp.MustCompile(`^(sso_start_url|sso_session)\s*=`)
)

// firstSsoProfile is the first SSO-shaped profile in an ~/.aws/config, [default] included; "" = none.
func firstSsoProfile(text string) string {
	section := ""
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if h := awsHeader.FindStringSubmatch(line); h != nil {
			name := strings.TrimSpace(h[1])
			section = ""
			if name == "default" {
				section = "default"
			} else if p := awsProfile.FindStringSubmatch(name); p != nil {
				section = strings.TrimSpace(p[1])
			}
			continue
		}
		if section != "" && awsSSO.MatchString(line) {
			return section
		}
	}
	return ""
}

func (s *Service) aws(ctx context.Context) Check {
	c := Check{ID: "aws", Label: "AWS"}
	profile := s.agents().ResolveLauncher("").Env["AWS_PROFILE"]
	if profile == "" {
		if b, err := os.ReadFile(filepath.Join(paths.Home(), ".aws", "config")); err == nil {
			profile = firstSsoProfile(string(b))
		}
	}
	args := []string{"sts", "get-caller-identity", "--output", "json"}
	if profile != "" {
		args = append(args, "--profile", profile)
	}
	shown := profile
	if shown == "" {
		shown = "default"
	}
	out, err := run(ctx, 8*time.Second, nil, "aws", args...)
	if err == nil {
		var id struct{ Account, Arn *string }
		if jerr := json.Unmarshal([]byte(out), &id); jerr != nil {
			err = jerr
		} else {
			who := "ok"
			if id.Arn != nil {
				who = *id.Arn
			} else if id.Account != nil {
				who = *id.Account
			}
			c.OK, c.Detail = true, shown+" → "+who
			return c
		}
	}
	msg := err.Error()
	missing, expired := missingRE.MatchString(msg), expiredRE.MatchString(msg)
	switch {
	case missing:
		c.Detail = "`aws` not on PATH"
	case expired:
		c.Detail = "credentials expired"
	default:
		c.Detail = clip(msg, 200)
	}
	switch {
	case expired:
		p := profile
		if p == "" {
			p = "<profile>"
		}
		c.Hint = "Run `aws sso login --profile " + p + "`."
	case missing:
		c.Hint = "Install AWS CLI."
	}
	return c
}

// harnessCmd is the cmd a harness spawns: the default launcher's when it IS this harness, else its first
// (non-waterfall) launcher's, else the bare CLI name.
func (s *Service) harnessCmd(kind string) string {
	as := s.agents()
	names := []string{as.DefaultLauncher}
	for _, l := range as.Launchers {
		if len(l.Waterfall) == 0 {
			names = append(names, l.Name)
		}
	}
	for _, n := range names {
		eff := as.ResolveLauncher(n)
		if agents.IsCliProviderType(eff.Type) && agents.LauncherKind(eff.Type) == kind && strings.TrimSpace(eff.Cmd) != "" {
			return strings.TrimSpace(eff.Cmd)
		}
	}
	return kind
}

func firstWord(s string) string {
	if f := strings.Fields(s); len(f) > 0 {
		return f[0]
	}
	return ""
}

func (s *Service) claude(ctx context.Context) Check {
	c := Check{ID: "claude", Label: "Claude CLI"}
	claudeCmd := s.harnessCmd("claude")
	cmd := firstWord(claudeCmd)
	if cmd == "" {
		cmd = "claude"
	}
	out, err := run(ctx, 5*time.Second, nil, cmd, "--version")
	if err != nil {
		msg := err.Error()
		if missingRE.MatchString(msg) {
			c.Detail = "`" + cmd + "` not on PATH"
			c.Hint = "Install Claude Code (claude.com/claude-code), or switch the Claude harness off in " +
				"Extensions if you run sessions on another one."
		} else {
			c.Detail = clip(msg, 200)
		}
		return c
	}
	version := clip(strings.TrimSpace(out), 120)
	if m := effortRE.FindStringSubmatch(claudeCmd); m != nil {
		level := m[1]
		if _, perr := run(ctx, 5*time.Second, nil, cmd, "--effort", "__probe__"); perr != nil {
			msg := perr.Error()
			lvl, rerr := regexp.Compile(`(?i)\b` + level + `\b`)
			if strings.Contains(strings.ToLower(msg), "effort") && rerr == nil && !lvl.MatchString(msg) {
				c.Detail = version + " — --effort " + level + " not supported"
				c.Hint = "This build rejects --effort " + level + " — change the launcher cmd in Settings to one of the levels it lists."
				return c
			}
		}
	}
	c.OK, c.Detail = true, version
	return c
}

var harnessLabel = map[string]string{"codex": "Codex CLI", "agy": "Antigravity CLI", "pi": "Pi CLI", "cursor": "Cursor Agent CLI", "opencode": "OpenCode CLI"}

func environ() map[string]string {
	m := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	return m
}

// runCli runs `<bin> <args>` through the user's LOGIN shell: a host launched from the .app has
// launchd's PATH, without ~/.local/bin where pi and agy install.
func runCli(ctx context.Context, bin, args string) (string, error) {
	name, argv := platform.LoginShellRun(runtime.GOOS, agents.ShellQuoteArg(bin)+" "+args, environ())
	out, err := run(ctx, 10*time.Second, nil, name, argv...)
	return strings.TrimSpace(out), err
}

func (s *Service) harnessCli(kind string) Probe {
	return func(ctx context.Context) Check {
		label := harnessLabel[kind]
		c := Check{ID: kind, Label: label}
		bin := firstWord(s.harnessCmd(kind))
		out, err := runCli(ctx, bin, "--version")
		if err != nil {
			msg := err.Error()
			if cliMissRE.MatchString(msg) {
				c.Detail = "`" + bin + "` not on PATH"
				c.Hint = "Install " + label + ", or switch its extension off on the Extensions page."
				switch kind {
				case "pi":
					c.Hint = "Install it from pi.dev (curl -fsSL https://pi.dev/install.sh | sh), or switch the Pi extension off."
				case "cursor":
					c.Hint = "Install it from cursor.com/cli (curl https://cursor.com/install -fsS | bash), or switch the Cursor extension off."
				case "opencode":
					c.Hint = "Install it from opencode.ai (curl -fsSL https://opencode.ai/install | bash), or switch the OpenCode extension off."
				}
			} else {
				c.Detail = clip(msg, 200)
			}
			return c
		}
		version := clip(strings.SplitN(out, "\n", 2)[0], 120)
		if kind == "codex" {
			if _, err := runCli(ctx, bin, "login status"); err != nil {
				c.Detail, c.Hint = version+" — not signed in", "Run `codex login`."
				return c
			}
		}
		if kind == "cursor" {
			// `whoami` exits 0 signed out too; only its "Logged in" line says otherwise. Not `status`:
			// Grok Build (what cursor-agent runs now) has no such subcommand and sends it as a prompt.
			if out, err := runCli(ctx, bin, "whoami"); err != nil || !strings.Contains(out, "Logged in") {
				c.Detail, c.Hint = version+" — not signed in", "Run `cursor-agent login`."
				return c
			}
		}
		if kind == "pi" && !s.piHasCredential() {
			c.Detail = version + " — not signed in to any provider"
			c.Hint = "Run `pi auth login <provider>` (or `pi auth login <provider> --api-key`)."
			return c
		}
		c.OK, c.Detail = true, version
		return c
	}
}

var apiKeyVar = regexp.MustCompile(`_API_KEY$`)

// piHasCredential: pi's auth file holds one, a custom provider in its models.json carries an apiKey, or a
// pi provider's env has an *_API_KEY.
func (s *Service) piHasCredential() bool {
	read := func(name string) any {
		b, err := os.ReadFile(filepath.Join(pi.AgentDir(), name))
		if err != nil {
			return nil
		}
		var v any
		if json.Unmarshal(b, &v) != nil {
			return nil
		}
		return v
	}
	if auth, ok := read("auth.json").(map[string]any); ok && len(auth) > 0 {
		return true
	}
	if models, ok := read("models.json").(map[string]any); ok {
		if providers, ok := models["providers"].(map[string]any); ok {
			for _, p := range providers {
				if pm, ok := p.(map[string]any); ok {
					if k, ok := pm["apiKey"].(string); ok && strings.TrimSpace(k) != "" {
						return true
					}
				}
			}
		}
	}
	for _, p := range s.agents().Providers {
		if p.Type != "pi" {
			continue
		}
		for k, v := range p.Env {
			if apiKeyVar.MatchString(k) && strings.TrimSpace(v) != "" {
				return true
			}
		}
	}
	return false
}

func (s *Service) git(ctx context.Context) Check {
	c := Check{ID: "git", Label: "Git"}
	out, err := run(ctx, 3*time.Second, nil, "git", "--version")
	if err != nil {
		c.Detail, c.Hint = "`git` not on PATH", clip(err.Error(), 120)
		return c
	}
	c.OK, c.Detail = true, strings.TrimSpace(out)
	return c
}

// oneshot reads the run log rather than making a call: a live probe would bill a real model on every
// refresh, and "nothing has answered since Saturday" is what a dropped VPN looks like.
func (s *Service) oneshot(ctx context.Context) Check {
	c := Check{ID: "oneshot", Label: "Agent LLM"}
	st, _ := oneshot.FailureStreak(ctx, s.DB)
	if st.Failures < notify.OneshotFailThreshold {
		c.OK, c.Detail = true, "last call ok"
		if st.Failures > 0 {
			c.Detail = fmt.Sprintf("last %d call(s) failed", st.Failures)
		}
		return c
	}
	since := ""
	if st.Since != nil && *st.Since != 0 {
		since = " since " + time.Unix(*st.Since, 0).Format("1/2/2006, 3:04:05 PM")
	}
	agent := "null"
	if st.AgentID != nil {
		agent = *st.AgentID
	}
	reason := "no reason recorded"
	if st.Reason != nil {
		reason = *st.Reason
	}
	c.Detail = fmt.Sprintf("%d consecutive failures%s — %s: %s", st.Failures, since, agent, clipUTF16(reason, 160))
	c.Hint = "Every one-shot agent dials one gateway. Check the provider has an API key and that its " +
		"ANTHROPIC_BASE_URL in Settings resolves — a `fetch failed` that comes back in " +
		"milliseconds is DNS, which is usually the VPN being down."
	if st.Reason != nil && apiKeyRE.MatchString(*st.Reason) {
		c.Hint = "No API key: the one-shot agents (judge, triage, proposers) need one even when sessions " +
			"run on a Claude subscription. Add it to the API provider in Settings → Launchers."
	}
	return c
}

func clipUTF16(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

// stackboardMcp spawns the session MCP server with stdin closed: the stdio transport exits 0 on EOF, so
// a non-zero exit is the server failing to load and stderr is why.
func (s *Service) stackboardMcp(ctx context.Context) Check {
	c := Check{ID: "stackboard-mcp", Label: "StackBoard MCP"}
	exe := s.Exe
	if exe == "" {
		exe, _ = os.Executable()
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "mcp", "agent-state")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		c.OK, c.Detail = true, "server starts — sessions get mark_*, pr, slack_post"
		return c
	}
	codeText, msg := "-1", stderr.String() // a spawn failure: Node's child 'error' event
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		codeText = "null" // killed by a signal (the 8 s bound): Node reports a null code
		if ee.ProcessState.Exited() {
			codeText = fmt.Sprint(ee.ExitCode())
		}
	} else {
		msg = err.Error()
	}
	var lines []string
	stack := regexp.MustCompile(`^\s+at `)
	for _, l := range strings.Split(msg, "\n") {
		if strings.TrimSpace(l) != "" && !stack.MatchString(l) {
			lines = append(lines, l)
		}
	}
	if len(lines) > 4 {
		lines = lines[:4]
	}
	c.Detail = "server exits " + codeText + " — every session loses its StackBoard tools"
	c.Hint = clip(strings.Join(lines, " "), 300)
	return c
}

// computerUse asks open-computer-use (BBot's computer use) whether macOS has granted it Accessibility
// and Screen Recording. `doctor --json` only reads — plain `doctor` would open its setup window.
func (s *Service) computerUse(ctx context.Context) Check {
	c := Check{ID: "open-computer-use", Label: "Open Computer Use"}
	setup := "`npx -y " + agents.OpenComputerUse + " doctor`"
	out, err := runCli(ctx, "npx", "-y "+agents.OpenComputerUse+" doctor --json")
	if err != nil {
		c.Detail, c.Hint = clip(err.Error(), 200), "BBot's computer use runs it through npx — install Node.js."
		return c
	}
	lines := strings.Split(out, "\n")
	var d struct {
		AllGranted bool     `json:"allGranted"`
		Missing    []string `json:"missingPermissions"`
	}
	if json.Unmarshal([]byte(lines[len(lines)-1]), &d) != nil {
		c.Detail = clip(out, 200)
		return c
	}
	if d.AllGranted {
		c.OK, c.Detail = true, "Accessibility and Screen Recording granted"
		return c
	}
	c.Detail = "missing " + strings.Join(d.Missing, ", ")
	c.Hint = "Run " + setup + " on this Mac and turn on Accessibility and Screen Recording for Open Computer Use " +
		"(System Settings ▸ Privacy & Security)."
	return c
}
