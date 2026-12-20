package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"runtime"
	"strings"
	"time"
)

// The guided onboarding: a preset, the API key, the agent harnesses, identity + repo, then each token
// (how to get it + a live check). A thin client over the running host's API.

// checkLabels: v2 drops a check's `label` (the wording is the client's), so the ones setup prints live here.
var checkLabels = map[string]string{
	"git": "Git", "claude": "Claude CLI", "codex": "Codex CLI", "agy": "Antigravity CLI", "pi": "Pi CLI", "cursor": "Cursor Agent CLI", "opencode": "OpenCode CLI",
	"gh": "GitHub CLI", "jira": "Jira", "slack": "Slack", "aws": "AWS", "open-computer-use": "Open Computer Use",
}

func checkLabel(id string) string {
	if l, ok := checkLabels[id]; ok {
		return l
	}
	return id
}

// harnessIDs are the six harnesses — each a bundled extension AND a status probe of the same id.
var harnessIDs = []string{"claude", "codex", "agy", "pi", "cursor", "opencode"}

func findByID(list []any, id string) any {
	for _, e := range list {
		if get(e, "id") == id {
			return e
		}
	}
	return nil
}

// extensionOn: absent or anything but enabled:false is on (the opt-out default).
func extensionOn(exts []any, id string) bool {
	v, ok := get(findByID(exts, id), "enabled").(bool)
	return !ok || v
}

// harnessesReady are the harnesses that can run a session: extension on AND its probe passing.
func harnessesReady(exts, checks []any) []string {
	var out []string
	for _, id := range harnessIDs {
		if extensionOn(exts, id) && get(findByID(checks, id), "ok") == true {
			out = append(out, id)
		}
	}
	return out
}

// launcherHarness is the harness a launcher runs on (lib/settings.ts launcherKind over its provider's
// type; a waterfall alias read through its first member); "" for a headless API launcher.
func launcherHarness(settings any, name any) string {
	ls := items(get(settings, "launchers"))
	var l any
	for _, x := range ls {
		if sameValue(get(x, "name"), name) {
			l = x
			break
		}
	}
	if w := items(get(l, "waterfall")); len(w) > 0 {
		first := w[0]
		l = nil
		for _, x := range ls {
			if sameValue(get(x, "name"), first) {
				l = x
				break
			}
		}
	}
	var typ any
	if l != nil {
		for _, p := range items(get(settings, "providers")) {
			if sameValue(get(p, "id"), get(l, "provider")) {
				typ = get(p, "type")
				break
			}
		}
	}
	switch typ {
	case "claude-code":
		return "claude"
	case "codex", "openai-api":
		return "codex"
	case "agy":
		return "agy"
	case "pi":
		return "pi"
	case "cursor":
		return "cursor"
	case "opencode":
		return "opencode"
	}
	return ""
}

type repoint struct {
	from, to string
	patch    *Obj
}

// harnessRepoint: when the default launcher's harness is not among the working ones but another is,
// the patch moving the default (and an interactive role on the same dead harness) to the first
// launcher that can run. Passing the harness check and then failing every task start is the trap it
// closes; a default whose harness works is never touched.
func harnessRepoint(settings any, ready []string) *repoint {
	from := launcherHarness(settings, get(settings, "default_launcher"))
	if from == "" || contains(ready, from) || len(ready) == 0 {
		return nil
	}
	to := ""
	for _, l := range items(get(settings, "launchers")) {
		if !truthy(get(l, "judge_only")) && contains(ready, launcherHarness(settings, get(l, "name"))) {
			to = jsStr(get(l, "name"))
			break
		}
	}
	if to == "" {
		return nil
	}
	patch := obj("default_launcher", to)
	roles := obj()
	if r, ok := get(settings, "launcher_roles").(*Obj); ok {
		roles = r.Clone()
	}
	moved := false
	for _, k := range []string{"interactive_medium", "interactive_hard"} {
		if v := roles.Get(k); truthy(v) && launcherHarness(settings, v) == from {
			roles.Set(k, to)
			moved = true
		}
	}
	if moved {
		patch.Set("launcher_roles", roles)
	}
	return &repoint{from, to, patch}
}

type envUpdate struct{ id, key, value string }

func hostOf(u string) string {
	p, err := url.Parse(u)
	if err != nil || p.Scheme == "" {
		return ""
	}
	return p.Host
}

// apiKeyFanOut is where one API key goes: every provider that declares ANTHROPIC_API_KEY, and an
// OpenAI-typed provider only when its base URL is the SAME host as one of those (a gateway serving
// both routes off one key) — so api.openai.com never receives an Anthropic key.
func apiKeyFanOut(providers []any, key string) []envUpdate {
	anthropicHosts := map[string]bool{}
	for _, p := range providers {
		env, _ := get(p, "env").(*Obj)
		if env.Has("ANTHROPIC_API_KEY") {
			if h := hostOf(jsStr(or(env.Get("ANTHROPIC_BASE_URL"), ""))); h != "" {
				anthropicHosts[h] = true
			}
		}
	}
	var out []envUpdate
	for _, p := range providers {
		env, _ := get(p, "env").(*Obj)
		id := jsStr(get(p, "id"))
		if env.Has("ANTHROPIC_API_KEY") {
			out = append(out, envUpdate{id, "ANTHROPIC_API_KEY", key})
		}
		if env.Has("OPENAI_API_KEY") && anthropicHosts[hostOf(jsStr(or(env.Get("OPENAI_BASE_URL"), "")))] {
			out = append(out, envUpdate{id, "OPENAI_API_KEY", key})
		}
	}
	return out
}

// setProviderEnv patches provider env keys. The settings write replaces the providers array
// wholesale, so all of them are sent.
func (c *cli) setProviderEnv(updates []envUpdate) {
	var providers []any
	for _, p := range items(get(c.api("GET", "/api/v2/settings", nil), "providers")) {
		var ups []envUpdate
		for _, u := range updates {
			if sameValue(get(p, "id"), u.id) {
				ups = append(ups, u)
			}
		}
		if len(ups) == 0 {
			providers = append(providers, p)
			continue
		}
		env := obj()
		if e, ok := get(p, "env").(*Obj); ok {
			env = e.Clone()
		}
		for _, u := range ups {
			env.Set(u.key, u.value)
		}
		np := p.(*Obj).Clone()
		np.Set("env", env)
		providers = append(providers, np)
	}
	c.api("PATCH", "/api/v2/settings", obj("providers", orEmpty(providers)))
}

// freshChecks are the Status probes, run now (bypassing the 30 s cache), labelled.
func (c *cli) freshChecks() []any {
	var out []any
	for _, ch := range items(get(c.apiSoft("GET", "/api/v2/status?refresh=1", nil).data, "items")) {
		o := ch.(*Obj).Clone()
		o.Set("label", checkLabel(jsStr(get(ch, "id"))))
		out = append(out, o)
	}
	return out
}

func (c *cli) printCheck(checks []any, id string) {
	ch := findByID(checks, id)
	if ch == nil {
		return
	}
	if truthy(get(ch, "ok")) {
		c.log(c.green("  ✓ " + jsStr(getU(ch, "label")) + ": " + jsStr(getU(ch, "detail"))))
		return
	}
	hint := ""
	if h := get(ch, "hint"); truthy(h) {
		hint = c.dim(" — " + jsStr(h))
	}
	c.log(c.yellow("  ✗ "+jsStr(getU(ch, "label"))+": "+jsStr(getU(ch, "detail"))) + hint)
}

// shOut is a command's trimmed stdout, "" on any failure.
func shOut(name string, args ...string) string {
	out, err := exec.Command(name, args...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

var nonAlnum = regexp.MustCompile(`(?i)[^a-z0-9]`)

// deriveIdentity: defaults from `gh` and git, so nobody is stuck with someone else's handle.
func deriveIdentity() (email, branchPrefix string) {
	var u struct{ Login, Email, Name string }
	if s := shOut("gh", "api", "user"); s != "" {
		_ = json.Unmarshal([]byte(s), &u)
	}
	email = u.Email
	if email == "" {
		email = shOut("git", "config", "--global", "user.email")
	}
	who := u.Login
	if who == "" {
		who = u.Name
	}
	return email, strings.ToLower(nonAlnum.ReplaceAllString(who, ""))
}

// openURL opens url in the user's browser, best-effort (lib/platform/client_app.mjs browserOpenArgv).
func openURL(u string) {
	argv := []string{"xdg-open", u}
	switch runtime.GOOS {
	case "darwin":
		argv = []string{"open", u}
	case "windows":
		argv = []string{"cmd", "/c", "start", "", u}
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	detach(cmd)
	if cmd.Start() == nil {
		_ = cmd.Process.Release()
	}
}

func (c *cli) testJira(creds *Obj) (bool, string) {
	r := c.apiSoft("POST", "/api/v2/jira/connection-test", creds)
	if !r.ok {
		return false, jsStr(or(get(r.data, "error"), "connection failed"))
	}
	return true, jsStr(or(get(r.data, "name"), ""))
}

func (c *cli) testSlack(token string) (ok bool, user, team, errMsg string) {
	r := c.apiSoft("POST", "/api/v2/slack/connection-test", obj("user_token", token))
	if !r.ok {
		return false, "", "", jsStr(or(get(r.data, "error"), "rejected"))
	}
	return true, jsStr(getU(r.data, "user_name")), jsStr(getU(r.data, "team_name")), ""
}

// connectSlackBrowser drives the browser OAuth flow: open /slack/start (which stashes the nonce and
// bounces to the broker), then poll settings until /slack/connected has saved a fresh user token.
func (c *cli) connectSlackBrowser(prev string) bool {
	u := c.base + "/slack/start"
	c.log(c.dim("   Opening your browser to authorize Slack — approve it, then return here."))
	c.log("   " + c.cyan(u))
	openURL(u)
	c.write(c.dim("   Waiting for Slack… (Ctrl-C to skip) "))
	for deadline := time.Now().Add(120 * time.Second); time.Now().Before(deadline); {
		sleep(2 * time.Second)
		r := c.apiSoft("GET", "/api/v2/settings", nil)
		tok := ""
		if r.ok {
			tok = jsStr(or(get(r.data, "slack", "user_token"), ""))
		}
		if tok != "" && tok != prev {
			if ok, user, team, _ := c.testSlack(tok); ok {
				c.log("\n" + c.green("   ✓ Slack: connected as "+user+"@"+team) + c.dim(" — saved"))
			} else {
				c.log("\n" + c.green("   ✓ Slack: token saved") + c.dim(" (couldn't verify auth)"))
			}
			return true
		}
		c.write(c.dim("."))
	}
	c.log("\n" + c.yellow("   ✗ Timed out waiting for Slack — paste a token instead, or retry from Settings."))
	return false
}

type verified struct {
	ok             bool
	err, name      string
	active         bool
	budget         string
	providers      int
	hasName, hasPr bool
}

// verifyBifrostVk: the gateway's quota endpoint is self-service (the key authenticates itself), so a
// 200 proves the key works.
func verifyBifrostVk(base, vk string) verified {
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" {
		return verified{err: "bad base URL: " + base}
	}
	u.Path, u.RawQuery = "/api/governance/virtual-keys/quota", ""
	req, _ := http.NewRequest("GET", u.String(), nil)
	req.Header.Set("x-bf-vk", vk)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return verified{err: "fetch failed"}
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		if res.StatusCode == 401 {
			return verified{err: "rejected (401) — wrong or inactive key"}
		}
		return verified{err: "HTTP " + itoa(res.StatusCode)}
	}
	var j any
	if err := json.NewDecoder(res.Body).Decode(&j); err != nil {
		return verified{err: err.Error()}
	}
	m, _ := j.(map[string]any)
	v := verified{ok: true, name: "(unnamed)", active: m["is_active"] != false, hasName: true}
	if s, ok := m["virtual_key_name"].(string); ok && s != "" {
		v.name = s
	}
	if bs, ok := m["budgets"].([]any); ok {
		for _, b := range bs {
			bm, ok := b.(map[string]any)
			if !ok {
				continue
			}
			usage, _ := bm["current_usage"].(float64)
			limit := "?"
			if l, ok := bm["max_limit"]; ok && l != nil {
				limit = fmt.Sprint(l)
			}
			v.budget = fmt.Sprintf("$%.2f / $%s", usage, limit)
			if d, ok := bm["reset_duration"].(string); ok && d != "" {
				v.budget += " per " + d
			}
			break
		}
	}
	if pc, ok := m["provider_configs"].([]any); ok {
		v.providers = len(pc)
	}
	return v
}

// verifyAnthropicKey: GET /v1/models is the cheapest authenticated read the API has.
func verifyAnthropicKey(base, key string) verified {
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" {
		return verified{err: "bad base URL: " + base}
	}
	u.Path, u.RawQuery = strings.TrimRight(u.Path, "/")+"/v1/models", ""
	req, _ := http.NewRequest("GET", u.String(), nil)
	req.Header.Set("x-api-key", key)
	req.Header.Set("anthropic-version", "2023-06-01")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return verified{err: "fetch failed"}
	}
	res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		if res.StatusCode == 401 {
			return verified{err: "rejected (401) — wrong or revoked key"}
		}
		return verified{err: "HTTP " + itoa(res.StatusCode)}
	}
	return verified{ok: true, active: true}
}

var bifrostRe = regexp.MustCompile(`(?i)bifrost`)

func (c *cli) cmdSetup() {
	// It needs the server — rather than send the user off to `start` first, bring it up and continue.
	if !c.serverUp() {
		c.log(c.dim("StackBoard isn't running — starting it first …"))
		c.cmdStart()
		if !c.serverUp() {
			c.fail("couldn't reach StackBoard at " + c.base + " after starting it")
		}
		c.log("")
	}
	// Ctrl-C stops the wizard, never fast-forwards it on defaults.
	sig, done := make(chan os.Signal, 1), make(chan struct{})
	signal.Notify(sig, os.Interrupt)
	defer func() { signal.Stop(sig); close(done) }()
	go func() {
		select {
		case <-sig:
			c.log(c.dim("\n  setup cancelled."))
			os.Exit(130)
		case <-done:
		}
	}()

	field := func(label, current string, secret bool, def string) string {
		fallback := current
		if fallback == "" {
			fallback = def
		}
		var shown string
		switch {
		case secret && current != "":
			shown = c.dim("(set)")
		case secret && def != "":
			shown = c.dim("(suggest " + def + ")")
		case secret:
			shown = c.dim("(unset)")
		case fallback != "":
			shown = c.dim(fallback)
		default:
			shown = c.dim("(unset)")
		}
		if ans := strings.TrimSpace(c.ask(c.bold(label) + " " + shown + ": ")); ans != "" {
			return ans
		}
		return fallback
	}
	yes := func(q string, defYes bool) bool {
		hint := "[y/N]"
		if defYes {
			hint = "[Y/n]"
		}
		ans := strings.ToLower(strings.TrimSpace(c.ask(q + " " + c.dim(hint) + " ")))
		if ans == "" {
			return defYes
		}
		return ans == "y" || ans == "yes"
	}
	str := func(v any) string { return jsStr(or(v, "")) }

	settings := c.api("GET", "/api/v2/settings", nil)
	c.log(c.bold("StackBoard setup"))
	c.log(c.dim("Walks the preset, identity, defaults, and each credential (how to get it + a live check)."))
	c.log(c.dim("Blank keeps the shown value; Ctrl-C stops anytime.\n"))

	idEmail, idPrefix := deriveIdentity()

	// ── 0) preset — the defaults are generic; a team's are a preset the host MERGES in.
	c.log(c.bold("0) Preset") + c.dim("  — whose defaults this install starts from"))
	presetItems := items(get(c.api("GET", "/api/v2/setup/presets", nil), "items"))
	activeIdx := 0
	for i, p := range presetItems {
		mark := ""
		if truthy(get(p, "applied")) {
			mark = c.green(" ✓")
		}
		c.log("   " + c.bold(itoa(i+1)) + ") " + jsStr(getU(p, "label")) + mark + " " + c.dim("— "+jsStr(getU(p, "description"))))
	}
	for i, p := range presetItems {
		if truthy(get(p, "applied")) {
			activeIdx = i
			break
		}
	}
	pick := strings.TrimSpace(c.ask("   Preset " + c.dim("["+itoa(activeIdx+1)+"]") + ": "))
	var chosen any
	idx := activeIdx + 1
	if n := jsNumber(pick); truthy(n) {
		idx = int(n)
	}
	if idx >= 1 && idx <= len(presetItems) {
		chosen = presetItems[idx-1]
	} else if activeIdx < len(presetItems) {
		chosen = presetItems[activeIdx]
	}
	if chosen != nil && !truthy(get(chosen, "applied")) {
		settings = c.api("POST", "/api/v2/setup/presets/"+encodeURIComponent(jsStr(get(chosen, "id")))+"/apply", nil)
		c.log(c.green("   ✓ " + jsStr(getU(chosen, "label")) + " applied"))
	} else if chosen != nil {
		c.log(c.dim("   " + jsStr(getU(chosen, "label")) + " (unchanged)"))
	}
	hints := get(chosen, "hints")
	j, _ := get(settings, "jira").(*Obj)
	if j == nil {
		j = obj()
	}

	// The credential comes FIRST of the real steps: a board with no credential cannot spawn a single
	// agent. And the posture is said out loud — the same disclosure the client shows.
	c.log(c.yellow("\nEvery launcher runs with permissions bypassed") + c.dim("  — `--dangerously-skip-permissions`"))
	c.log(c.dim("  Agents here work unattended, so a per-tool approval prompt would just park the\n") +
		c.dim("  session until you came back — and an auto-classifier answering those prompts for\n") +
		c.dim("  you adds latency and burns tokens on every call. The guardrails are around the\n") +
		c.dim("  session instead:\n") +
		c.dim("    · isolated — each task works in its own git worktree, never your checkout\n") +
		c.dim("    · logged   — the full terminal is recorded, every command hooked into its run\n") +
		c.dim("    · held     — PR comments and reviews, Slack messages, Jira updates and email\n") +
		c.dim("                 all queue for YOUR approval; an agent cannot send one directly"))

	// ── 1) the API key (whatever the preset calls it)
	keyLabel := jsStr(or(get(hints, "api_key_label"), "Anthropic API key"))
	c.log(c.bold("\n1) "+keyLabel) + c.dim("  — the judge, triage and the api-* launchers"))
	if h := get(hints, "api_key_help"); truthy(h) {
		c.log(c.dim("   " + jsStr(h)))
	}
	if h := get(hints, "api_key_url"); truthy(h) {
		c.log(c.dim("   Get one → " + jsStr(h)))
	}
	providers := items(get(settings, "providers"))
	var apiProvider any
	for _, p := range providers {
		if get(p, "type") == "anthropic-api" {
			apiProvider = p
			break
		}
	}
	if apiProvider == nil {
		apiProvider = findByID(providers, "claude-api")
	}
	apiBase := jsStr(or(get(apiProvider, "env", "ANTHROPIC_BASE_URL"), "https://api.anthropic.com"))
	curVk := str(get(apiProvider, "env", "ANTHROPIC_API_KEY"))
	if vk := field("  "+keyLabel, curVk, true, ""); vk != "" && vk != curVk {
		var v verified
		if bifrostRe.MatchString(apiBase) {
			v = verifyBifrostVk(apiBase, vk)
		} else {
			v = verifyAnthropicKey(apiBase, vk)
		}
		if v.ok {
			name := "key accepted"
			if v.hasName && v.name != "" {
				name = `"` + v.name + `"`
			}
			line := c.green("   ✓ " + name)
			if !v.active {
				line += c.yellow(" (inactive)")
			}
			if v.budget != "" {
				line += c.dim(" · " + v.budget)
			}
			if v.providers > 0 {
				line += c.dim(" · " + itoa(v.providers) + " providers")
			}
			c.log(line)
			updates := apiKeyFanOut(providers, vk)
			c.setProviderEnv(updates)
			var ids []string
			for _, u := range updates {
				if !contains(ids, u.id) {
					ids = append(ids, u.id)
				}
			}
			c.log(c.dim("   saved to " + strings.Join(ids, ", ")))
		} else {
			c.log(c.yellow("   ✗ "+v.err) + c.dim(" — not saved"))
		}
	} else if vk != "" {
		c.log(c.dim("   (unchanged)"))
	}

	// ── 2) Personal Claude seat (OAuth)
	c.log(c.bold("\n2) Personal Claude seat") + c.dim("  — backs the default anthropic-opus launcher + Morning Warm"))
	if yes("   Capture an OAuth token now (runs `claude setup-token`)?", false) {
		start := c.apiSoft("POST", "/api/v2/launchers/setup-token", obj("action", "start"))
		if !start.ok || !truthy(get(start.data, "url")) {
			c.log(c.yellow("   ✗ couldn't start: " + jsStr(or(get(start.data, "error"), "no auth URL"))))
		} else {
			c.log(c.dim("   Opening the auth URL — sign in, then paste the code it shows:"))
			c.log("   " + c.cyan(get(start.data, "url")))
			openURL(jsStr(get(start.data, "url")))
			session := getU(start.data, "session_id")
			if code := strings.TrimSpace(c.ask("   Authorization code: ")); code == "" {
				c.apiSoft("POST", "/api/v2/launchers/setup-token", obj("action", "cancel", "session_id", session))
				c.log(c.dim("   skipped"))
			} else {
				sub := c.apiSoft("POST", "/api/v2/launchers/setup-token", obj("action", "submit", "session_id", session, "code", code))
				if sub.ok && truthy(get(sub.data, "token")) {
					c.setProviderEnv([]envUpdate{{"claude-sub", "CLAUDE_CODE_OAUTH_TOKEN", jsStr(get(sub.data, "token"))}})
					c.log(c.green("   ✓ Claude seat: token captured + saved to the claude-sub provider"))
				} else {
					c.log(c.yellow("   ✗ " + jsStr(or(get(sub.data, "error"), "token capture failed"))))
				}
			}
		}
	}

	// ── 2b) harnesses — the one step setup will not pass without: a board where none is on and passing
	// its probe cannot spawn a single agent, so this loops until one is (the app's wizard gates on it too).
	c.log(c.bold("\n2b) Harnesses") + c.dim("  — the agent CLIs sessions run on; at least ONE must be on and working"))
	var ready []string
	var harnessChecks []any
	for {
		exts := items(get(c.api("GET", "/api/v2/extensions", nil), "items"))
		st := c.apiSoft("GET", "/api/v2/status?refresh="+strings.Join(harnessIDs, ","), nil)
		harnessChecks = items(get(st.data, "items"))
		ready = harnessesReady(exts, harnessChecks)
		for i, hid := range harnessIDs {
			ch := findByID(harnessChecks, hid)
			name := itoa(i+1) + ") " + checkLabels[hid]
			switch {
			case !extensionOn(exts, hid):
				c.log(c.dim("   " + name + ": off"))
			case truthy(get(ch, "ok")):
				c.log(c.green("   " + name + ": ✓ " + jsStr(getU(ch, "detail"))))
			default:
				detail := "not checked"
				if d := get(ch, "detail"); d != nil {
					detail = jsStr(d)
				}
				hint := ""
				if h := get(ch, "hint"); truthy(h) {
					hint = c.dim(" — " + jsStr(h))
				}
				c.log(c.yellow("   "+name+": ✗ "+detail) + hint)
			}
		}
		prompt := "   Switch one on/off by number, Enter to continue: "
		if len(ready) == 0 {
			prompt = "   No harness works yet — install or sign in to one, switch by number, Enter to re-check, q to stop: "
		}
		ans := strings.ToLower(strings.TrimSpace(c.ask(prompt)))
		if ans == "" {
			if len(ready) > 0 {
				break
			}
			continue
		}
		if ans == "q" {
			c.log(c.dim("   setup stopped: no harness works, so no agent session can run yet. Re-run when one does."))
			c.exitWith(1) // non-zero so install.sh says "Setup didn't finish", not "ready"
		}
		if n := jsNumber(ans); n == float64(int(n)) && n >= 1 && int(n) <= len(harnessIDs) {
			hid := harnessIDs[int(n)-1]
			c.api("PATCH", "/api/v2/extensions/"+hid, obj("enabled", !extensionOn(exts, hid)))
		}
	}
	// A Codex-only machine passes the loop with the default still on Claude — then every start fails.
	if rp := harnessRepoint(c.api("GET", "/api/v2/settings", nil), ready); rp != nil {
		c.api("PATCH", "/api/v2/settings", rp.patch)
		ch := findByID(harnessChecks, rp.from)
		why := "switched off"
		if !truthy(get(ch, "ok")) {
			why = jsStr(or(get(ch, "detail"), "not working"))
		}
		c.log(c.yellow("   default launcher → " + rp.to + ": " + rp.from + " — " + why))
	}

	// ── 3) identity & repo
	c.log(c.bold("\n3) Identity & repo"))
	parentDir := field("Repo parent dir", str(get(settings, "parent_dir")), false, "")
	branchPrefix := field("Branch prefix", str(get(settings, "branch_prefix")), false, idPrefix)

	// The preset's own checkouts: one prompt per repo and nothing happens unless it is answered — a
	// clone is minutes of someone's network. parent_dir first: the host resolves each path against it.
	if presetRepos := items(get(chosen, "repos")); len(presetRepos) > 0 {
		c.api("PATCH", "/api/v2/settings", obj("parent_dir", parentDir))
		rows := presetRepos
		fresh := c.apiSoft("GET", "/api/v2/setup/presets", nil)
		if r := items(get(findByID(items(get(fresh.data, "items")), jsStr(get(chosen, "id"))), "repos")); r != nil {
			rows = r
		}
		c.log(c.dim("\n   " + jsStr(getU(chosen, "label")) + " repositories:"))
		for _, r := range rows {
			status := get(r, "status")
			name := jsStr(getU(r, "name"))
			if status == "registered" && truthy(get(r, "tinted")) {
				c.log(c.green("   ✓ "+name) + c.dim(" "+jsStr(getU(r, "path"))))
				continue
			}
			verb := "Tint"
			switch status {
			case "missing":
				verb = "Clone"
			case "on_disk":
				verb = "Register"
			}
			if !yes("   "+verb+" "+c.bold(name)+" "+c.dim(getU(r, "path"))+"?", false) {
				continue
			}
			link := ""
			if status == "missing" {
				link = strings.TrimSpace(field("    …or link an existing checkout (blank = clone)", "", false, ""))
			}
			doing := strings.ToLower(verb) + "ing"
			if link != "" {
				doing = "linking"
			}
			c.log(c.dim("   " + doing + " " + name + " …"))
			body := obj("name", getU(r, "name"))
			if link != "" {
				body.Set("path", link)
			}
			res := c.apiSoft("POST", "/api/v2/setup/presets/"+jsStr(get(chosen, "id"))+"/repos", body)
			if res.ok {
				c.log(c.green("   ✓ " + name + " → " + jsStr(getU(res.data, "path"))))
			} else {
				c.log(c.yellow("   ✗ " + name + ": " + jsStr(or(get(res.data, "error"), "failed"))))
			}
		}
	}

	// ── 4) GitHub CLI (ambient login)
	c.log(c.bold("\n4) GitHub CLI") + c.dim("  — PR/CI state, via your `gh` login"))
	checks := c.freshChecks()
	c.printCheck(checks, "gh")
	if !truthy(get(findByID(checks, "gh"), "ok")) {
		c.log(c.dim("   Fix: run ") + c.bold("gh auth login") + c.dim(" in your terminal, then re-run setup."))
	}

	// A switched-off extension's step is not asked at all — as if it did not exist.
	extsNow := items(get(c.api("GET", "/api/v2/extensions", nil), "items"))
	extOn := func(id string) bool { return extensionOn(extsNow, id) }

	// ── 5) Jira
	host, email := str(j.Get("host")), str(j.Get("email"))
	apiToken, projectKey := str(j.Get("api_token")), str(j.Get("project_key"))
	jiraEnabled := truthy(j.Get("enabled"))
	if extOn("jira") {
		c.log(c.bold("\n5) Jira") + c.dim("  — task sync"))
		c.log(c.dim("   Token → https://id.atlassian.com/manage-profile/security/api-tokens"))
		host = field("  Host", str(j.Get("host")), false, "")
		email = field("  Email", str(j.Get("email")), false, idEmail)
		apiToken = ""
		if host != "" {
			apiToken = field("  API token", str(j.Get("api_token")), true, "")
		}
		// The sync needs a project to read — without one an "enabled" Jira did nothing.
		if host != "" {
			projectKey = field("  Project key (e.g. ENG)", str(j.Get("project_key")), false, "")
		}
		jiraOk := false
		if host != "" && email != "" && apiToken != "" {
			if ok, name := c.testJira(obj("host", host, "email", email, "api_token", apiToken, "project_key", projectKey)); ok {
				jiraOk = true
				if name == "" {
					name = email
				}
				c.log(c.green("   ✓ Jira: auth ok as " + name))
			} else {
				c.log(c.yellow("   ✗ Jira: " + name))
			}
		}
		// On only when it can actually sync — a failed test left on put a red Jira row on Status.
		jiraEnabled = jiraOk && projectKey != ""
		if host != "" && !jiraEnabled {
			why := "no email or API token"
			switch {
			case jiraOk:
				why = "no project key"
			case email != "" && apiToken != "":
				why = "the connection test did not pass"
			}
			c.log(c.dim("   Jira left off: " + why + " — re-run setup to finish it."))
		}
	}

	// ── 6) Slack (optional)
	curSlack := str(get(settings, "slack", "user_token"))
	slackDone := false
	if extOn("slack") {
		c.log(c.bold("\n6) Slack") + c.dim(`  — optional; the per-PR "Ask for review" button posts as you`))
		broker := strings.TrimSpace(str(get(settings, "slack", "oauth_broker_url")))
		brokerHost := ""
		if broker != "" {
			brokerHost = hostOf(broker)
		}
		via := ""
		if brokerHost != "" {
			via = " via " + brokerHost
		}
		if broker != "" && yes("   Connect via browser now (OAuth"+via+", needs SDM)?", curSlack == "") {
			slackDone = c.connectSlackBrowser(curSlack)
		}
		if !slackDone {
			c.log(c.dim("   " + jsStr(or(get(hints, "slack_help"), "Paste a user token (xoxp-) from a Slack app with user scopes."))))
			if tok := field("  User token", curSlack, true, ""); tok != "" && tok != curSlack {
				if ok, user, team, msg := c.testSlack(tok); ok {
					c.api("PATCH", "/api/v2/settings", obj("slack", obj("user_token", tok)))
					slackDone = true
					c.log(c.green("   ✓ Slack: auth ok as "+user+"@"+team) + c.dim(" — saved"))
				} else {
					c.log(c.yellow("   ✗ Slack: "+msg) + c.dim(" — not saved"))
				}
			} else if tok != "" {
				c.log(c.dim("   (unchanged)"))
			}
		}
	}

	// ── persist identity + Jira
	jira := j.Clone()
	jira.Set("enabled", jiraEnabled)
	jira.Set("host", host)
	jira.Set("email", email)
	jira.Set("api_token", apiToken)
	jira.Set("project_key", projectKey)
	c.api("PATCH", "/api/v2/settings", obj("parent_dir", parentDir, "branch_prefix", branchPrefix, "jira", jira))

	// ── flag leftover machine-specific paths (non-destructive)
	var stale []string
	for _, s := range items(get(settings, "mcp", "servers")) {
		if strings.Contains(str(get(s, "command")), "/Users/") {
			stale = append(stale, `MCP "`+jsStr(getU(s, "label"))+`"`)
		}
	}
	for _, e := range items(get(settings, "skills", "entries")) {
		if strings.Contains(str(get(e, "source")), "/Users/") {
			stale = append(stale, `skill "`+jsStr(getU(e, "label"))+`"`)
		}
	}
	if len(stale) > 0 {
		c.log(c.yellow("\nHeads up:") + c.dim(" "+strings.Join(stale, ", ")+" still point at another machine's paths — fix or remove them in Settings → MCP/Extras."))
	}

	// ── final summary. Jira and Slack are optional: one left blank is a choice, not a red ✗.
	c.log(c.bold("\nFinal check:"))
	checks = c.freshChecks()
	skipped := map[string]bool{"jira": host == "", "slack": curSlack == "" && !slackDone}
	ids := append([]string{"git"}, harnessIDs...)
	for _, id := range items(get(chosen, "checks")) {
		ids = append(ids, jsStr(id))
	}
	for _, id := range append(ids, "gh", "jira", "slack", "open-computer-use") { // the last: a Mac with BBot on only
		if !extOn(id) {
			continue
		}
		if skipped[id] {
			c.log(c.dim("  – " + checkLabel(id) + ": not configured (optional)"))
		} else {
			c.printCheck(checks, id)
		}
	}
	c.log(c.green("\nsaved.") + c.dim(" Full status + AI budgets: the app's Status page (`stackboard show`)"))

	// A configured board nobody knows how to drive is not set up: the three moves the app's tour ends on.
	c.log(c.bold("\nYour first three minutes:"))
	c.log(c.dim("  1. ") + c.bold(`stackboard task create "<what you want done>" --repo <path> --worktree --start`))
	c.log(c.dim("     …or open StackBoard, press New task, and drag it to In Progress."))
	c.log(c.dim("  2. ") + c.dim("StackBoard cuts a git worktree and runs a real agent session in it — open"))
	c.log(c.dim("     the card to watch it, steer it, or answer it. It is a terminal, not a chat box."))
	c.log(c.dim("  3. ") + c.bold("stackboard notifications watch") + c.dim(" — where StackBoard comes back to you:"))
	c.log(c.dim("     the approvals it holds, the PRs wanting a review, what it could not answer alone."))
}
