package extras

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"unicode/utf16"

	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// Item is one installed MCP server / plugin / skill and where it came from: "user", "claude.ai", or
// the name of the repo that enables it.
type Item struct {
	Name   string `json:"name"`
	Source string `json:"source"`
}

// Tools is the wire shape (config.installedToolsSchema).
type Tools struct {
	MCP     []Item `json:"mcp"`
	Plugins []Item `json:"plugins"`
	Skills  []Item `json:"skills"`
}

// List scans user scope (home) and every registered repo for what a spawned `claude` picks up on its
// own. Only ENABLED items come back. A plugin's enabled state is per project — each repo's
// .claude/settings{,.local}.json over a ~/.claude/settings.json global layer — so the files are read
// directly rather than asking `claude plugin list`, which answers for its own cwd only.
func List(home string, repos []Repo) Tools {
	t := Tools{MCP: []Item{}, Plugins: []Item{}, Skills: []Item{}}

	// MCP: ~/.claude.json mcpServers + each repo's .mcp.json, minus what the project disabled; then the
	// claude.ai connectors Claude Code caches.
	claudeJSON := readJSON(filepath.Join(home, ".claude.json"))
	for _, name := range keys(get(claudeJSON, "mcpServers")) {
		t.MCP = append(t.MCP, Item{name, "user"})
	}
	projects := get(claudeJSON, "projects")
	for _, r := range repos {
		servers := get(readJSON(filepath.Join(r.Path, ".mcp.json")), "mcpServers")
		if _, ok := servers.(*settings.Obj); !ok {
			if _, ok := servers.([]any); !ok {
				continue
			}
		}
		disabled := map[any]bool{}
		if list, ok := get(get(projects, r.Path), "disabledMcpjsonServers").([]any); ok {
			for _, d := range list {
				disabled[d] = true
			}
		}
		for _, name := range keys(servers) {
			if !disabled[name] {
				t.MCP = append(t.MCP, Item{name, r.Name})
			}
		}
	}
	for _, name := range keys(readJSON(filepath.Join(home, ".claude", "mcp-needs-auth-cache.json"))) {
		t.MCP = append(t.MCP, Item{name, "claude.ai"})
	}

	// Plugins: enabled globally (source "user"), or by whichever repo enables one that is not.
	globalOn := map[string]bool{}
	global := enabledPlugins(filepath.Join(home, ".claude", "settings.json"))
	for _, id := range global.Keys() {
		if truthy(global.Get(id)) {
			t.Plugins = append(t.Plugins, Item{id, "user"})
			globalOn[id] = true
		}
	}
	for _, r := range repos {
		// local over shared within the repo — a later spread wins, an earlier key keeps its place.
		merged := enabledPlugins(filepath.Join(r.Path, ".claude", "settings.json"))
		local := enabledPlugins(filepath.Join(r.Path, ".claude", "settings.local.json"))
		for _, k := range local.Keys() {
			merged.Set(k, local.Get(k))
		}
		for _, id := range merged.Keys() {
			if truthy(merged.Get(id)) && !globalOn[id] {
				t.Plugins = append(t.Plugins, Item{id, r.Name})
			}
		}
	}

	// Skills: ~/.claude/skills + each repo's .claude/skills, one per directory.
	for _, name := range skillDirs(filepath.Join(home, ".claude", "skills")) {
		t.Skills = append(t.Skills, Item{name, "user"})
	}
	for _, r := range repos {
		for _, name := range skillDirs(filepath.Join(r.Path, ".claude", "skills")) {
			t.Skills = append(t.Skills, Item{name, r.Name})
		}
	}
	return t
}

// readJSON parses a file, keeping key order; nil when unreadable or not an object (an array counts:
// typeof [] is "object").
func readJSON(path string) any {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	v, err := settings.Parse(b)
	if err != nil {
		return nil
	}
	switch v.(type) {
	case *settings.Obj, []any:
		return v
	}
	return nil
}

// get is v[k] for an object; nil otherwise.
func get(v any, k string) any {
	if o, ok := v.(*settings.Obj); ok && o.Has(k) {
		return o.Get(k)
	}
	return nil
}

// keys is Object.keys(v ?? {}) for what a JSON file can hold: an object's keys in JavaScript order, an
// array's indices, a string's UTF-16 indices.
func keys(v any) []string {
	n := 0
	switch x := v.(type) {
	case *settings.Obj:
		return x.Keys()
	case []any:
		n = len(x)
	case string:
		n = len(utf16.Encode([]rune(x)))
	}
	out := make([]string, n)
	for i := range out {
		out[i] = strconv.Itoa(i)
	}
	return out
}

// enabledPlugins is a settings file's enabledPlugins map ({"<id>": bool}), or {}.
func enabledPlugins(path string) *settings.Obj {
	switch ep := get(readJSON(path), "enabledPlugins").(type) {
	case *settings.Obj:
		return settings.Clone(ep).(*settings.Obj)
	case []any:
		o := settings.NewObj()
		for i, v := range ep {
			o.Set(strconv.Itoa(i), v)
		}
		return o
	}
	return settings.NewObj()
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0 && x == x
	case string:
		return x != ""
	}
	return true
}

// skillDirs lists dir's subdirectories (symlinks followed), sorted; none when dir is missing.
func skillDirs(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if st, err := os.Stat(filepath.Join(dir, e.Name())); err == nil && st.IsDir() {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}
