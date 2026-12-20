package agents

import (
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
)

// Settings is the slice of the normalised settings document this package reads. Build it with
// ParseSettings from what GET /api/v2/settings answers.
type Settings struct {
	Providers       []Provider        `json:"providers"`
	Launchers       []Launcher        `json:"launchers"`
	DefaultLauncher string            `json:"default_launcher"`
	LauncherRoles   map[string]string `json:"launcher_roles"`
	Extensions      struct {
		Disabled []string `json:"disabled"`
	} `json:"extensions"`
	MCP struct {
		Servers []struct {
			ID string `json:"id"`
		} `json:"servers"`
	} `json:"mcp"`
	// Agents and Flows are settings.agents / settings.flows (overrides + user entries), normalised.
	Agents []Agent `json:"-"`
	Flows  []Flow  `json:"-"`
}

// ParseSettings reads the settings document. agents/flows go through NormalizeAgents/NormalizeFlows
// (idempotent on an already-normalised document).
func ParseSettings(doc []byte) (*Settings, error) {
	var s Settings
	if err := json.Unmarshal(doc, &s); err != nil {
		return nil, err
	}
	var raw struct{ Agents, Flows any }
	if err := json.Unmarshal(doc, &raw); err != nil {
		return nil, err
	}
	s.Agents, s.Flows = NormalizeAgents(raw.Agents), NormalizeFlows(raw.Flows)
	return &s, nil
}

// ExtensionEnabled is THE extension predicate (lib/settings.ts extensionEnabled).
func (s *Settings) ExtensionEnabled(id string) bool {
	for _, d := range s.Extensions.Disabled {
		if d == id {
			return false
		}
	}
	return true
}

// Provider is a tier-1 credential + execution type (only the fields resolution reads).
type Provider struct {
	ID            string            `json:"id"`
	Type          string            `json:"type"` // claude-code | codex | agy | pi | anthropic-api | openai-api
	Env           map[string]string `json:"env"`
	ResetLocalEnv bool              `json:"reset_local_env,omitempty"`
}

// Launcher is a launcher as STORED (settings.launchers[]). A non-empty Waterfall makes it an ALIAS with
// no provider of its own. Pointers keep a field that was sent ("" / false) apart from one that was not.
type Launcher struct {
	Name      string   `json:"name"`
	Provider  string   `json:"provider,omitempty"`
	Cmd       *string  `json:"cmd,omitempty"`
	Model     *string  `json:"model,omitempty"`
	JudgeOnly *bool    `json:"judge_only,omitempty"`
	Waterfall []string `json:"waterfall,omitzero"`
}

// EffectiveLauncher is a launcher joined with its provider — what the spawn, judge and one-shot paths
// consume. For CLI types Cmd has the model composed in; for API types Model is the id POSTed.
type EffectiveLauncher struct {
	Name          string            `json:"name"`
	Provider      string            `json:"provider"`
	Type          string            `json:"type"`
	Cmd           string            `json:"cmd"`
	Model         string            `json:"model"`
	Env           map[string]string `json:"env"`
	ResetLocalEnv bool              `json:"reset_local_env"`
	JudgeOnly     bool              `json:"judge_only,omitempty"`
}

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}

// IsCliProviderType: the execution types that spawn a PTY session.
func IsCliProviderType(t string) bool {
	return t == "claude-code" || t == "codex" || t == "agy" || t == "pi" || t == "cursor" || t == "opencode"
}

// LauncherKind maps an execution type to its CLI backend (harness): claude | codex | agy | pi | cursor | opencode.
func LauncherKind(t string) string {
	switch t {
	case "agy", "pi", "cursor", "opencode":
		return t
	case "codex", "openai-api":
		return "codex"
	}
	return "claude"
}

// HarnessEnabled: each harness is a bundled extension named for its kind.
func (s *Settings) HarnessEnabled(kind string) bool { return s.ExtensionEnabled(kind) }

// ResolveProvider finds a provider by id, falling back to the first.
func (s *Settings) ResolveProvider(id string) Provider {
	for _, p := range s.Providers {
		if id != "" && p.ID == id {
			return p
		}
	}
	if len(s.Providers) > 0 {
		return s.Providers[0]
	}
	return Provider{}
}

func (s *Settings) launcher(name string) *Launcher {
	if name == "" {
		return nil
	}
	for i := range s.Launchers {
		if s.Launchers[i].Name == name {
			return &s.Launchers[i]
		}
	}
	return nil
}

// LauncherExecType is a stored launcher's execution type, via its provider.
func (s *Settings) LauncherExecType(l Launcher) string { return s.ResolveProvider(l.Provider).Type }

// IsGeminiApiProvider: an OpenAI-compatible provider pointed at Google's Gemini API.
func IsGeminiApiProvider(p Provider) bool {
	if p.Type != "openai-api" {
		return false
	}
	u, err := url.Parse(p.Env["OPENAI_BASE_URL"])
	return err == nil && u.Scheme != "" && strings.EqualFold(u.Hostname(), "generativelanguage.googleapis.com")
}

// ProviderExtension is the bundled extension whose switch a provider's launchers follow ("" = none): a
// CLI type is its harness, a Gemini API provider is google-ai-studio's.
func ProviderExtension(p Provider) string {
	if IsCliProviderType(p.Type) {
		return LauncherKind(p.Type)
	}
	if IsGeminiApiProvider(p) {
		return "google-ai-studio"
	}
	return ""
}

// WaterfallMembers are the ordered members of a waterfall launcher (missing and nested ones skipped).
func (s *Settings) WaterfallMembers(l Launcher) []Launcher {
	var out []Launcher
	for _, n := range l.Waterfall {
		if m := s.launcher(n); m != nil && len(m.Waterfall) == 0 {
			out = append(out, *m)
		}
	}
	return out
}

// LauncherEnabled is false when the extension owning the launcher's provider is off: nothing may run on
// it. A waterfall alias is on while any member is (and when none resolves at all).
func (s *Settings) LauncherEnabled(l Launcher) bool {
	if len(l.Waterfall) > 0 {
		members := s.WaterfallMembers(l)
		if len(members) == 0 {
			return true
		}
		for _, m := range members {
			if s.LauncherEnabled(m) {
				return true
			}
		}
		return false
	}
	owner := ProviderExtension(s.ResolveProvider(l.Provider))
	return owner == "" || s.ExtensionEnabled(owner)
}

// IsInteractiveLauncher: can back an interactive session — CLI type, extension on, not judge_only. A
// waterfall is interactive iff its first enabled member is.
func (s *Settings) IsInteractiveLauncher(l Launcher) bool {
	if deref(l.JudgeOnly) {
		return false
	}
	target := l
	for _, m := range s.WaterfallMembers(l) {
		if s.LauncherEnabled(m) {
			target = m
			break
		}
	}
	return IsCliProviderType(s.LauncherExecType(target)) && s.LauncherEnabled(target)
}

// SeatUsage reports a Claude subscription seat's bucket utilizations (bucket id → 0–100) from the usage
// snapshot; ok=false when the snapshot has not READ that seat (no snapshot yet, a failed read). The usage
// subsystem implements it and installs it with SetSeatUsage.
type SeatUsage func(seatID string) (buckets map[string]float64, ok bool)

var seatUsage atomic.Pointer[SeatUsage]

// SetSeatUsage installs the usage snapshot reader waterfall resolution consults (nil uninstalls it).
func SetSeatUsage(fn SeatUsage) {
	if fn == nil {
		seatUsage.Store(nil)
		return
	}
	seatUsage.Store(&fn)
}

// sessionExhaustedAt: a seat is treated as exhausted at 95, not 100 — the cap engages before the reading
// says so (endpoint rounding, and a reading up to ~20 min stale). ponytail: a constant, not a setting.
const sessionExhaustedAt = 95

// seatHasBudget: only a positive reading of a full window fails over. An unread seat is IGNORANCE, never
// exhaustion. Either the 5-hour `session` or the all-models `weekly` bucket exhausts it; scoped weeklies
// are per-model and not counted.
func seatHasBudget(seatID string) bool {
	fn := seatUsage.Load()
	if fn == nil {
		return true
	}
	buckets, ok := (*fn)(seatID)
	if !ok {
		return true
	}
	return buckets["session"] < sessionExhaustedAt && buckets["weekly"] < sessionExhaustedAt
}

// launcherSeatID is the subscription seat a launcher's usage lands on, "" when it draws on none (a valid
// waterfall tail). The CREDENTIAL decides: an OAuth-token provider is `provider:<id>`, an API-keyed one is
// seatless whatever CLI it drives, a keychain one is `default`. An agy provider is its own Google login
// (usage reads each one under its env), so it is `provider:<id>` too — `provider:<id>:claude-gpt` for a
// Claude or GPT model, which spends agy's separate Claude/GPT quota.
func (s *Settings) launcherSeatID(l Launcher) string {
	p := s.ResolveProvider(l.Provider)
	switch {
	case p.Type == "anthropic-api" || p.Type == "openai-api":
		return ""
	case p.Env["CLAUDE_CODE_OAUTH_TOKEN"] != "":
		return "provider:" + p.ID
	case p.Env["ANTHROPIC_API_KEY"] != "" || p.Env["ANTHROPIC_AUTH_TOKEN"] != "":
		return ""
	case p.Type == "agy":
		if agyClaudeGPT.MatchString(deref(l.Model)) {
			return "provider:" + p.ID + ":claude-gpt"
		}
		return "provider:" + p.ID
	case p.Type == "codex" || p.Type == "pi" || p.Type == "cursor" || p.Type == "opencode":
		return ""
	}
	return "default"
}

// WaterfallMember is the member a waterfall launcher currently points at: the first enabled member whose
// seat has budget, else the LAST enabled member. nil when name is not a waterfall (or none resolves).
// Nothing is written when a seat runs out, so the alias comes back when the window resets.
func (s *Settings) WaterfallMember(name string) *Launcher {
	l := s.launcher(name)
	if l == nil {
		return nil
	}
	var members []Launcher
	for _, m := range s.WaterfallMembers(*l) {
		if s.LauncherEnabled(m) {
			members = append(members, m)
		}
	}
	if len(members) == 0 {
		return nil
	}
	for _, m := range members {
		if seat := s.launcherSeatID(m); seat == "" || seatHasBudget(seat) {
			return &m
		}
	}
	return &members[len(members)-1]
}

// ResolveLauncher resolves a launcher by name (falling back to default_launcher, then the first) through
// any waterfall alias, joined with its provider.
func (s *Settings) ResolveLauncher(name string) EffectiveLauncher {
	picked := s.launcher(name)
	if picked == nil {
		picked = s.launcher(s.DefaultLauncher)
	}
	if picked == nil && len(s.Launchers) > 0 {
		picked = &s.Launchers[0]
	}
	if picked == nil {
		picked = &Launcher{}
	}
	stored := s.WaterfallMember(picked.Name)
	if stored == nil {
		stored = picked
	}
	p := s.ResolveProvider(stored.Provider)
	cmd := deref(stored.Cmd)
	if IsCliProviderType(p.Type) {
		cmd = ApplyCliModel(cmd, p.Type, deref(stored.Model))
	}
	env := make(map[string]string, len(p.Env))
	for k, v := range p.Env {
		env[k] = v
	}
	provider := stored.Provider
	if provider == "" { // a waterfall with no resolvable member: report the provider it resolved to
		provider = p.ID
	}
	return EffectiveLauncher{Name: stored.Name, Provider: provider, Type: p.Type, Cmd: cmd, Model: deref(stored.Model),
		Env: env, ResetLocalEnv: p.ResetLocalEnv, JudgeOnly: deref(stored.JudgeOnly)}
}

// ResolveOneshotLauncher resolves for a ONE-SHOT call: when the named launcher is missing or CLI-typed it
// falls back to the FIRST API-typed enabled launcher — never default_launcher (a CLI one-shot cold-boots
// `claude -p` and hangs past any budget). With no API launcher it returns the CLI one.
func (s *Settings) ResolveOneshotLauncher(name string) EffectiveLauncher {
	isAPI := func(l Launcher) bool {
		t := s.LauncherExecType(l)
		return (t == "anthropic-api" || t == "openai-api") && s.LauncherEnabled(l)
	}
	named := s.launcher(name)
	var picked *Launcher
	if named != nil && isAPI(*named) {
		picked = named
	} else {
		for i := range s.Launchers {
			if isAPI(s.Launchers[i]) {
				picked = &s.Launchers[i]
				break
			}
		}
	}
	if picked != nil {
		return s.ResolveLauncher(picked.Name)
	}
	if named != nil && !s.LauncherEnabled(*named) { // a switched-off launcher never runs, even as the fallback
		name = ""
	}
	return s.ResolveLauncher(name)
}

// ErrNoHarness: nothing an interactive spawn could return runs on a switched-on harness.
var ErrNoHarness = errors.New("no agent harness is switched on — a session needs Claude Code, Codex, Antigravity, Pi, Cursor or OpenCode (Extensions)")

// ResolveInteractiveLauncher resolves for an INTERACTIVE spawn: an API-typed or switched-off result falls
// back to the first interactive launcher (else the default); ErrNoHarness when that cannot run either.
func (s *Settings) ResolveInteractiveLauncher(name string) (EffectiveLauncher, error) {
	l := s.ResolveLauncher(name)
	if IsCliProviderType(l.Type) && s.HarnessEnabled(LauncherKind(l.Type)) {
		return l, nil
	}
	next := s.DefaultLauncher
	for _, c := range s.Launchers {
		if s.IsInteractiveLauncher(c) {
			next = c.Name
			break
		}
	}
	fb := s.ResolveLauncher(next)
	if s.LauncherEnabled(Launcher{Provider: fb.Provider}) && s.HarnessEnabled(LauncherKind(fb.Type)) {
		return fb, nil
	}
	return EffectiveLauncher{}, ErrNoHarness
}

var (
	safeArg    = regexp.MustCompile(`^[A-Za-z0-9_\-./:=@,+]+$`)
	agyEffort  = regexp.MustCompile(`(?:^|\s)--effort(?:\s+|=)\S+`)
	codexModel = regexp.MustCompile(`((?:^|\s)-m)(?:\s+|=)(?:'[^']*'|"[^"]*"|\S+)`)
	// agyClaudeGPT: an agy model on the Claude/GPT quota (`claude-opus-5-5-high`).
	agyClaudeGPT = regexp.MustCompile(`(?i)^(claude|gpt)`)
	claudeModel  = regexp.MustCompile(`(--model)(?:\s+|=)(?:'[^']*'|"[^"]*"|\S+)`)
)

// ShellQuoteArg single-quotes a string for a shell command (lib/cli_model.mjs).
func ShellQuoteArg(s string) string {
	if s == "" {
		return "''"
	}
	stripped := s
	if len(s) >= 2 && ((s[0] == '\'' && s[len(s)-1] == '\'') || (s[0] == '"' && s[len(s)-1] == '"')) {
		stripped = s[1 : len(s)-1]
	} else if s == "'" || s == `"` {
		stripped = ""
	}
	if safeArg.MatchString(stripped) {
		return stripped
	}
	return "'" + strings.ReplaceAll(stripped, "'", `'\''`) + "'"
}

// ApplyCliModel composes a CLI launcher's model into its command as `--model <id>` (codex: `-m <id>`),
// replacing an existing one; agy drops `--effort` (its effort is in the model tier).
func ApplyCliModel(cmd, typ, model string) string {
	if model == "" {
		return cmd
	}
	if typ == "agy" {
		cmd = strings.TrimSpace(agyEffort.ReplaceAllString(cmd, ""))
	}
	flag, re := "--model", claudeModel
	if typ == "codex" {
		flag, re = "-m", codexModel
	}
	quoted := ShellQuoteArg(model)
	if m := re.FindStringSubmatchIndex(cmd); m != nil {
		return cmd[:m[0]] + cmd[m[2]:m[3]] + " " + quoted + cmd[m[1]:]
	}
	parts := strings.Fields(cmd)
	if len(parts) == 0 {
		return flag + " " + quoted
	}
	return strings.Join(append([]string{parts[0], flag, quoted}, parts[1:]...), " ")
}
