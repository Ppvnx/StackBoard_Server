package hooks

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"io"
	"math"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// Statusline is `stackboard hook statusline` — the exec form of hooks/statusline-command.sh (what a
// Windows session, which has no jq/bc/awk, and agy on Windows run): the same two-to-three line bar,
// and the same two best-effort reports to /api/runs/context and /api/runs/model that show a session's
// context usage and follow a native /model switch. The .sh stays the POSIX bar; the two draw the same
// bytes for the same input — keep them in step when the bar changes. Always exits 0.
func Statusline(stdin io.Reader, stdout io.Writer, getenv func(string) string) int {
	var raw []byte
	if stdin != nil {
		raw, _ = io.ReadAll(stdin)
	}
	input, _ := settingsObj(raw)
	str := func(path ...string) string { s, _ := lookup(input, path...).(string); return s }
	num := func(path ...string) (float64, bool) { f, ok := lookup(input, path...).(float64); return f, ok }

	modelDisplay, modelID := str("model", "display_name"), str("model", "id")
	isAgy := lookup(input, "product") == "antigravity" || jsTruthy(lookup(input, "conversation_id"))
	indent := ""
	if isAgy {
		indent = "  "
	}
	model := firstOf(bedrockName(modelID, getenv), modelDisplay, modelID, "unknown")
	model = effortSuffix.ReplaceAllString(model, "")
	effort := firstOf(str("effort", "level"), str("model", "effort"), str("effort"))
	perm := str("permissions", "defaultMode")
	if isAgy && perm == "" {
		perm = "bypassPermissions"
	}
	used, hasUsed := num("context_window", "used_percentage")
	window, hasWindow := num("context_window", "context_window_size")
	if total, ok := num("context_window", "total_input_tokens"); (!hasUsed || used == 0) && ok && hasWindow && window > 0 {
		used, hasUsed = total/window*100, true
	}
	cwd := firstOf(str("workspace", "current_dir"), str("cwd"))

	// Claude Code exports COLUMNS; agy sends terminal_width. Claude indents every line by 2 and keeps
	// 1 column for its own ellipsis, so the usable width is cols − 3.
	cols, ok := parseIntJS(getenv("COLUMNS"))
	if !ok || cols <= 0 {
		cols = 80
		if w, isNum := num("terminal_width"); isNum {
			cols = w
		}
	}
	cols = math.Max(cols, 20) - 3

	// Both reports fire once per real change (debounced on a per-session state file), never per redraw.
	var reports sync.WaitGroup
	base, run := getenv("HOOK_BASE_URL"), getenv("STACKBOARD_RUN_ID")
	// Not agy's: its used_percentage does not drop on a compaction — `stackboard hook agy` reports
	// the context from its transcript instead.
	if !isAgy && hasUsed && hasWindow && base != "" && cwd != "" {
		tokens := math.Floor(used*window/100 + 0.5) // Math.round
		reportOnce(&reports, "ctx", firstOf(run, cwd), jsNum(math.Floor(tokens/1000)), base+"/api/runs/context?run="+run,
			settings.NewObj("cwd", cwd, "tokens", tokens), time.Second)
	}
	if (modelID != "" || modelDisplay != "") && base != "" && run != "" {
		reportOnce(&reports, "model", run, modelID+"|"+modelDisplay, base+"/api/runs/model?run="+run,
			settings.NewObj("cwd", cwd, "modelId", modelID, "modelName", modelDisplay), time.Second)
	}

	windowStr := ""
	switch {
	case !hasWindow:
	case window >= 1e6:
		windowStr = jsNum(math.Floor(window/1e6)) + "M"
	case window >= 1000:
		windowStr = jsNum(math.Floor(window/1000)) + "K"
	default:
		windowStr = jsNum(window)
	}
	launcher := getenv("STACKBOARD_LAUNCHER_NAME")
	extras := ""
	if effort != "" {
		extras += dimItalic + "@" + effort + reset
	}
	if windowStr != "" {
		extras += dimItalic + "@" + windowStr + reset
	}
	// Line 1's fixed width, so the context bar is sized to fit cols. Every piece is ASCII.
	baseLen := float64(jsLen(model) + len(indent))
	if launcher != "" {
		baseLen += float64(jsLen(launcher) + 3)
	}
	if effort != "" {
		baseLen += float64(jsLen(effort) + 1)
	}
	if windowStr != "" {
		baseLen += float64(len(windowStr) + 1)
	}
	// "[T] ": this session exports traces (STACKBOARD_TRACING rides the --settings env with the OTLP
	// config). "[R] ": Remote Control on a claude.ai login — an API key / gateway / cloud session ignores it.
	tracing := getenv("STACKBOARD_TRACING") != ""
	if tracing {
		baseLen += 4
	}
	remoteControl := getenv("STACKBOARD_REMOTE_CONTROL") != ""
	for _, k := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY"} {
		if getenv(k) != "" {
			remoteControl = false
		}
	}
	if remoteControl {
		baseLen += 4
	}

	ctxStr := ""
	if hasUsed {
		pct := jsNum(roundHalfEven(used))
		color := green
		if used >= 90 {
			color = red
		} else if used >= 70 {
			color = yellow
		}
		// Reserve " | " (3) + the space before pct (1) + pct + "%" (1).
		barMax := math.Min(math.Min(cols-baseLen-5-float64(len(pct)), math.Floor(cols*15/100)), 20)
		if barMax >= 2 {
			filled := math.Min(math.Max(roundHalfEven(used*barMax/100), 0), barMax)
			ctxStr = color + strings.Repeat("█", int(filled)) + reset + dimGray + strings.Repeat("░", int(barMax-filled)) + reset + " " + color + pct + "%" + reset
		} else if cols-baseLen-3-float64(len(pct))-1 >= 0 {
			ctxStr = color + pct + "%" + reset // the bar dropped; the percentage alone still fits
		}
	}
	sep := dimGray + " | " + reset
	line1 := ""
	if tracing {
		line1 = green + "[T]" + reset + " "
	}
	if remoteControl {
		line1 += brightBlue + "[R]" + reset + " "
	}
	if launcher != "" {
		line1 += dimItalic + launcher + reset + sep
	}
	line1 += cyan + model + reset + extras
	if ctxStr != "" {
		line1 += sep + ctxStr
	}

	home := paths.Home()
	tilde := func(p string) string {
		if strings.HasPrefix(p, home) {
			return dimBlue + "~" + reset + brightBlue + p[len(home):] + reset
		}
		return brightBlue + p + reset
	}
	dirs := []string{}
	if cwd != "" {
		dirs = append(dirs, cwd)
	}
	if added, ok := lookup(input, "workspace", "added_dirs").([]any); ok {
		for _, a := range added {
			if s, _ := a.(string); s != "" {
				dirs = append(dirs, s)
			}
		}
	}
	line2 := ""
	switch {
	case len(dirs) == 1:
		line2 = tilde(dirs[0])
	case len(dirs) > 1:
		// Trim the first path a component at a time until every entry sits under it: siblings
		// collapse to ~/parent/{leafA|leafB}.
		common := dirs[0]
		for common != "" && common != "/" && !allUnder(dirs, common) {
			if i := strings.LastIndex(common, "/"); i >= 0 {
				common = common[:i]
			} else {
				common = common[:len(common)-1] // slice(0, -1), as JS does
			}
		}
		if common != "" && common != "/" {
			leaves := make([]string, len(dirs))
			for i, p := range dirs {
				leaves[i] = brightBlue + p[len(common)+1:] + reset
			}
			line2 = tilde(common) + dimGray + "/{" + reset + strings.Join(leaves, dimGray+"|"+reset) + dimGray + "}" + reset
		} else {
			parts := make([]string, len(dirs))
			for i, p := range dirs {
				parts[i] = tilde(p)
			}
			line2 = strings.Join(parts, dimGray+"  "+reset)
		}
	}
	prefix := green + username() + reset
	if line2 != "" {
		line2 = prefix + dimGray + "@" + reset + line2
	} else {
		line2 = prefix
	}
	lines := []string{indent + line1, indent + line2}
	if perm == "bypassPermissions" {
		lines = append(lines, indent+red+"▶▶ bypass permissions on"+reset)
	} else if perm != "" {
		lines = append(lines, indent+magenta+"▶▶ "+perm+reset)
	}
	for i, l := range lines {
		lines[i] = clip(l, cols)
	}
	_, _ = io.WriteString(stdout, strings.Join(lines, "\n"))
	reports.Wait()
	return 0
}

const (
	reset      = "\x1b[0m"
	cyan       = "\x1b[96m"   // model name
	dimItalic  = "\x1b[2;3m"  // effort / window / launcher
	magenta    = "\x1b[95m"   // permission mode
	red        = "\x1b[91m"   // bypassPermissions, a full context
	yellow     = "\x1b[93m"   // a filling context
	dimGray    = "\x1b[2;37m" // separators, the empty bar
	brightBlue = "\x1b[94m"   // cwd path
	dimBlue    = "\x1b[2;34m" // the leading ~
	green      = "\x1b[92m"   // username
)

var (
	effortSuffix = regexp.MustCompile(`(?i)\s*\((High|Medium|Low)\)$`)
	sgr          = regexp.MustCompile(`^\x1b\[[0-9;?]*[A-Za-z]`)
)

// settingsObj is JSON.parse(raw || "{}") as an ordered object; anything else (unparseable, not an
// object) is {} and false.
func settingsObj(raw []byte) (*settings.Obj, bool) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return settings.NewObj(), true
	}
	v, err := settings.Parse(raw)
	o, ok := v.(*settings.Obj)
	if err != nil || !ok {
		return settings.NewObj(), false
	}
	return o, true
}

// lookup is `o?.a?.b`: nil when any step is not an object.
func lookup(o *settings.Obj, path ...string) any {
	var v any = o
	for _, k := range path {
		obj, ok := v.(*settings.Obj)
		if !ok || obj == nil || !obj.Has(k) {
			return nil
		}
		v = obj.Get(k)
	}
	return v
}

// jsTruthy is JavaScript's Boolean(v) of a parsed value.
func jsTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0 && !math.IsNaN(x)
	case string:
		return x != ""
	}
	return true
}

func firstOf(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

// bedrockName resolves a Bedrock inference-profile ARN (which Claude can show as the model's display
// name on a resume) to the friendly name a provider's env pairs it with — every provider, since which
// one spawned this session is unknown here.
func bedrockName(id string, getenv func(string) string) string {
	if id == "" {
		return ""
	}
	p := getenv("STACKBOARD_SETTINGS")
	if p == "" {
		p = filepath.Join(paths.Home(), ".stackboard", "settings.json")
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	cfg, ok := settingsObj(b)
	if !ok {
		return ""
	}
	providers, _ := lookup(cfg, "providers").([]any)
	for _, pv := range providers {
		e, _ := lookup(asObj(pv), "env").(*settings.Obj)
		for _, tier := range []struct{ key, def string }{{"OPUS", "Opus"}, {"SONNET", "Sonnet"}, {"HAIKU", "Haiku"}} {
			if lookup(e, "ANTHROPIC_DEFAULT_"+tier.key+"_MODEL") == id {
				name, _ := lookup(e, "ANTHROPIC_DEFAULT_"+tier.key+"_MODEL_NAME").(string)
				return firstOf(name, tier.def)
			}
		}
	}
	return ""
}

func asObj(v any) *settings.Obj { o, _ := v.(*settings.Obj); return o }

// reportOnce POSTs payload unless signature is what this key last reported (a state file under
// <tmp>/stackboard-<bucket>/sha1(key)). Best effort: a failed read, write or POST still draws.
func reportOnce(wg *sync.WaitGroup, bucket, key, signature, url string, payload *settings.Obj, timeout time.Duration) {
	dir := filepath.Join(os.TempDir(), "stackboard-"+bucket)
	sum := sha1.Sum([]byte(key))
	state := filepath.Join(dir, hex.EncodeToString(sum[:]))
	if b, err := os.ReadFile(state); err == nil && string(b) == signature {
		return
	}
	if os.MkdirAll(dir, 0o755) != nil || os.WriteFile(state, []byte(signature), 0o644) != nil {
		return
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		c := &http.Client{Timeout: timeout}
		if res, err := c.Post(url, "application/json", bytes.NewReader(settings.Stringify(payload, ""))); err == nil {
			_, _ = io.Copy(io.Discard, res.Body)
			res.Body.Close()
		}
	}()
}

// parseIntJS is parseInt(s, 10): leading whitespace, a sign, then as many digits as there are.
func parseIntJS(s string) (float64, bool) {
	s = strings.TrimLeft(s, " \t\n\r\v\f")
	neg := false
	if s != "" && (s[0] == '+' || s[0] == '-') {
		neg, s = s[0] == '-', s[1:]
	}
	n := 0
	for n < len(s) && s[n] >= '0' && s[n] <= '9' {
		n++
	}
	if n == 0 {
		return 0, false
	}
	f, _ := strconv.ParseFloat(s[:n], 64)
	if neg {
		f = -f
	}
	return f, true
}

// jsNum is String(n) for the integers and plain decimals the bar prints.
func jsNum(f float64) string {
	if f == 0 {
		return "0" // String(-0)
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

// jsLen is a string's .length: UTF-16 code units.
func jsLen(s string) int {
	n := 0
	for _, r := range s {
		n++
		if r >= 0x10000 {
			n++
		}
	}
	return n
}

// roundHalfEven is `printf "%.0f"`, what the .sh rounds with: a tie goes to the even integer.
func roundHalfEven(x float64) float64 {
	r := math.Floor(x + 0.5)
	if math.Abs(math.Mod(x, 1)) == 0.5 && math.Mod(r, 2) != 0 {
		r--
	}
	return r
}

func allUnder(ps []string, dir string) bool {
	for _, p := range ps {
		if !strings.HasPrefix(p, dir+"/") {
			return false
		}
	}
	return true
}

// clip hard-cuts a line to cols visible characters (ANSI SGR runs are free) and re-emits a reset
// after a cut so colour cannot bleed: Claude does not reliably truncate a multi-line statusline.
// ponytail: a character outside the BMP counts 2 (JavaScript's .length) and is never split in half.
func clip(line string, cols float64) string {
	var out strings.Builder
	visible := 0.0
	for i := 0; i < len(line); {
		if m := sgr.FindString(line[i:]); m != "" {
			out.WriteString(m)
			i += len(m)
			continue
		}
		r, size := utf8.DecodeRuneInString(line[i:])
		w := 1.0
		if r >= 0x10000 {
			w = 2
		}
		if visible+w-1 >= cols {
			return out.String() + reset
		}
		out.WriteString(line[i : i+size])
		visible += w
		i += size
	}
	return out.String()
}

// username is the OS account name (os.userInfo().username): no DOMAIN\ prefix.
func username() string {
	name := ""
	if u, err := user.Current(); err == nil {
		name = u.Username
	}
	if name == "" {
		name = firstOf(os.Getenv("USER"), os.Getenv("USERNAME"))
	}
	if i := strings.LastIndex(name, `\`); i >= 0 {
		name = name[i+1:]
	}
	return name
}
