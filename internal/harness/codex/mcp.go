package codex

import (
	"encoding/json"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/harness"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
)

// The MCP half of a Codex launch (lib/codex_mcp.mjs). A Codex session gets its MCP servers as
// `-c mcp_servers.<id>={…}` argv overrides, NOT in the `-p stackboard` profile file: that file is
// shared by every Codex session and read at boot, so two sessions launched together would both read
// whichever profile was written LAST — one run id pinned into the stackboard server, one task's MCP
// toggles for all of them.

var tomlEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\r", `\r`, "\t", `\t`)

// TomlStr is a TOML basic ("double-quoted") string, escaped exactly as TS's hand-rolled tomlStr.
func TomlStr(s string) string { return `"` + tomlEscaper.Replace(s) + `"` }

// bare: `-c` splits its key path on every `.`, quotes or not, so only a bare-key id is addressable.
var bare = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func table(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys) // ponytail: TS keeps insertion order; a TOML table is order-free
	parts := make([]string, len(keys))
	for i, k := range keys {
		key := k
		if !bare.MatchString(k) {
			key = TomlStr(k)
		}
		parts[i] = key + " = " + TomlStr(m[k])
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

// jsNumber is String(Number(v)) for a stored callbackPort.
func jsNumber(v any) string {
	var f float64
	switch x := v.(type) {
	case float64:
		f = x
	case bool:
		if x {
			f = 1
		}
	case string:
		n, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		if err != nil && strings.TrimSpace(x) != "" {
			return "NaN"
		}
		f = n
	case nil:
		return "0"
	default:
		b, _ := json.Marshal(x)
		return string(b)
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

// McpServerInline is one resolved server as a TOML inline table.
func McpServerInline(s pty.McpServer) string {
	var f []string
	if s.Transport == "http" {
		f = append(f, "url = "+TomlStr(s.URL))
		if len(s.Headers) > 0 {
			f = append(f, "http_headers = "+table(s.Headers))
		}
		// A pre-registered client (an Okta issuer rejects dynamic registration).
		var oauth []string
		if o := harness.ParseOAuth(s.OAuth); o != nil {
			if o.ClientID != "" {
				oauth = append(oauth, "client_id = "+TomlStr(o.ClientID))
			}
			if truthy(o.CallbackPort) {
				oauth = append(oauth, "callback_port = "+jsNumber(o.CallbackPort))
			}
		}
		if len(oauth) > 0 {
			f = append(f, "oauth = { "+strings.Join(oauth, ", ")+" }")
		}
	} else {
		args := make([]string, len(s.Args))
		for i, a := range s.Args {
			args[i] = TomlStr(a)
		}
		f = append(f, "command = "+TomlStr(s.Command), "args = ["+strings.Join(args, ", ")+"]")
		if len(s.Env) > 0 {
			f = append(f, "env = "+table(s.Env))
		}
	}
	return "{ " + strings.Join(f, ", ") + " }"
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0
	case string:
		return x != ""
	}
	return true
}

var serverTable = regexp.MustCompile(`(?m)^[ \t]*\[[ \t]*mcp_servers\.(?:"((?:[^"\\]|\\.)*)"|([A-Za-z0-9_-]+))[ \t]*\][ \t]*(?:#.*)?$`)

// TomlMcpServerIDs are the `[mcp_servers.<id>]` tables a config.toml defines.
// ponytail: table headers only — a server written inline under `[mcp_servers]` or as a dotted key
// is missed.
func TomlMcpServerIDs(text string) []string {
	var ids []string
	for _, m := range serverTable.FindAllStringSubmatchIndex(text, -1) {
		if m[2] >= 0 {
			var id string
			if json.Unmarshal([]byte(`"`+text[m[2]:m[3]]+`"`), &id) == nil {
				ids = append(ids, id)
			}
			continue
		}
		ids = append(ids, text[m[4]:m[5]])
	}
	return ids
}

// McpOverrides is the `-c` argv that gives a Codex session exactly servers. A server the user's own
// config.toml (baseConfig) already defines is LEFT to it — Codex merges two tables of one name into
// one it refuses ("url is not supported for stdio") and the session dies at boot. strict is Claude's
// --strict-mcp-config: every other server the user's config defines is switched off.
func McpOverrides(servers []pty.McpServer, baseConfig string, strict bool) []string {
	theirIDs := TomlMcpServerIDs(baseConfig)
	theirs := map[string]bool{}
	for _, id := range theirIDs {
		theirs[id] = true
	}
	wanted := map[string]bool{}
	out := []string{}
	for _, s := range servers {
		wanted[s.ID] = true
		// ponytail: an id `-c` can't address is skipped; quote-aware ids need a per-session
		// CODEX_HOME, which would also cost the profile's hook trust.
		if !theirs[s.ID] && bare.MatchString(s.ID) {
			out = append(out, "-c", "mcp_servers."+s.ID+"="+McpServerInline(s))
		}
	}
	if strict {
		seen := map[string]bool{} // a Set in TS: a table defined twice is switched off once
		for _, id := range theirIDs {
			if !wanted[id] && !seen[id] && bare.MatchString(id) {
				seen[id] = true
				out = append(out, "-c", "mcp_servers."+id+".enabled=false")
			}
		}
	}
	return out
}
