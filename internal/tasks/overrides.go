package tasks

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"sort"
	"strconv"

	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// Per-task tool overrides: mcp_overrides is a JSON {serverId: bool}, extra_overrides a JSON
// {skills?, plugins?, tools?} of the same maps. A key present forces that entry for this task; absent
// follows the per-repo default, then the global one. NULL column = no overrides. The maps are read
// and written as ordered objects (internal/settings' Obj), so a stored column stays byte-identical to
// what JSON.stringify wrote.

// boolMap is the boolean entries of a parsed JSON object, in order.
func boolMap(v any) *settings.Obj {
	out := settings.NewObj()
	if o, ok := v.(*settings.Obj); ok && o != nil {
		for _, k := range o.Keys() {
			if b, ok := o.Get(k).(bool); ok {
				out.Set(k, b)
			}
		}
	}
	return out
}

func parseObj(raw *string) *settings.Obj {
	if raw == nil || *raw == "" {
		return nil
	}
	v, err := settings.Parse([]byte(*raw))
	if err != nil {
		return nil
	}
	o, _ := v.(*settings.Obj)
	return o
}

func toMap(o *settings.Obj) map[string]bool {
	m := make(map[string]bool, o.Len())
	for _, k := range o.Keys() {
		m[k], _ = o.Get(k).(bool)
	}
	return m
}

// ParseMCPOverrides is parseMcpOverrides: the boolean entries, else {}.
func ParseMCPOverrides(raw *string) map[string]bool { return toMap(boolMap(parseObj(raw))) }

// ExtraOverrides is the parsed extra_overrides column.
type ExtraOverrides struct {
	Skills, Plugins, Tools map[string]bool
}

var extraGroups = []string{"skills", "plugins", "tools"}

func parseExtra(raw *string) map[string]*settings.Obj {
	o := parseObj(raw)
	out := map[string]*settings.Obj{}
	for _, g := range extraGroups {
		var v any
		if o != nil {
			v = o.Get(g)
		}
		out[g] = boolMap(v)
	}
	return out
}

// ParseExtraOverrides is parseExtraOverrides.
func ParseExtraOverrides(raw *string) ExtraOverrides {
	e := parseExtra(raw)
	return ExtraOverrides{Skills: toMap(e["skills"]), Plugins: toMap(e["plugins"]), Tools: toMap(e["tools"])}
}

// SetMCPOverride is setTaskMcpOverride: enabled nil DROPS the override (different from false).
func (s *Service) SetMCPOverride(ctx context.Context, taskID int64, serverID string, enabled *bool) error {
	var raw *string
	if err := s.DB.QueryRowContext(ctx, `SELECT mcp_overrides FROM task WHERE id = ?`, taskID).Scan(&raw); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	cur := boolMap(parseObj(raw))
	if enabled == nil {
		cur.Delete(serverID)
	} else {
		cur.Set(serverID, *enabled)
	}
	var v *string
	if cur.Len() > 0 {
		str := string(settings.Stringify(cur, ""))
		v = &str
	}
	_, err := s.exec(ctx, `UPDATE task SET mcp_overrides = ? WHERE id = ?`, v, taskID)
	s.invalidate()
	return err
}

// SetExtraOverride is setTaskExtraOverride (group = skills|plugins|tools); the column collapses to
// NULL once every group is empty.
func (s *Service) SetExtraOverride(ctx context.Context, taskID int64, group, id string, enabled *bool) error {
	var raw *string
	if err := s.DB.QueryRowContext(ctx, `SELECT extra_overrides FROM task WHERE id = ?`, taskID).Scan(&raw); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	cur := parseExtra(raw)
	if enabled == nil {
		cur[group].Delete(id)
	} else {
		cur[group].Set(id, *enabled)
	}
	out := settings.NewObj()
	any := false
	for _, g := range extraGroups {
		out.Set(g, cur[g])
		any = any || cur[g].Len() > 0
	}
	var v *string
	if any {
		str := string(settings.Stringify(out, ""))
		v = &str
	}
	_, err := s.exec(ctx, `UPDATE task SET extra_overrides = ? WHERE id = ?`, v, taskID)
	s.invalidate()
	return err
}

// PrimaryRepoID is primaryRepoIdForTask: is_primary first, then the lowest id; nil when none.
func (s *Service) PrimaryRepoID(ctx context.Context, taskID int64) (*int64, error) {
	var id int64
	err := s.DB.QueryRowContext(ctx, `SELECT repo_id FROM workspace WHERE task_id = ? ORDER BY is_primary DESC, id ASC LIMIT 1`, taskID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &id, nil
}

// effectiveDefault: a per-repo default wins over the entry's global `enabled`.
func effectiveDefault(e toolEntry, repoID *int64) bool {
	if repoID != nil {
		if v, ok := e.RepoDefaults[strconv.FormatInt(*repoID, 10)]; ok {
			return v
		}
	}
	return e.Enabled
}

func enabledFor(id string, ov map[string]bool, e toolEntry, repoID *int64) bool {
	if v, ok := ov[id]; ok {
		return v
	}
	return effectiveDefault(e, repoID)
}

// toolsOff is toolsOffFor: the extension tools OFF for the task (its override, else the Tools
// default for its primary repo, else on), sorted.
func toolsOff(tools map[string]bool, defaults map[string]toolEntry, repoID *int64) []string {
	names := map[string]bool{}
	for k := range tools {
		names[k] = true
	}
	for k := range defaults {
		names[k] = true
	}
	out := []string{}
	for name := range names {
		on, ok := tools[name]
		if !ok {
			on = true
			if d, has := defaults[name]; has {
				on = effectiveDefault(d, repoID)
			}
		}
		if !on {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// ToolsOffFor is toolsOffFor for a task (nil = the board-wide answer: the global defaults alone).
func (s *Service) ToolsOffFor(ctx context.Context, t *Task) ([]string, error) {
	v := s.view()
	if t == nil {
		return toolsOff(nil, v.Tools.Defaults, nil), nil
	}
	repoID, err := s.PrimaryRepoID(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	return toolsOff(ParseExtraOverrides(t.ExtraOverrides).Tools, v.Tools.Defaults, repoID), nil
}

func enabledIDs(entries []toolEntry, ov map[string]bool, repoID *int64) []string {
	out := []string{}
	for _, e := range entries {
		if enabledFor(e.ID, ov, e, repoID) {
			out = append(out, e.ID)
		}
	}
	sort.Strings(out)
	return out
}

// mcpSignature is mcpSignatureFor over resolved inputs. It is compared BYTE FOR BYTE with the
// client's own recomputation, so it is exactly JSON.stringify of
// {strict, stackboard, ids, skills?, plugins?, tools_off?} — the optional keys only when non-empty,
// in that order. The MCP server COMMAND is not in it, on purpose.
// ponytail: sort.Strings orders by UTF-8 bytes where JS sorts by UTF-16 units; they differ only for
// ids mixing astral and U+E000–U+FFFF characters.
func mcpSignature(v view, mcpOv map[string]bool, extra ExtraOverrides, repoID *int64) string {
	ids := enabledIDs(v.MCP.Servers, mcpOv, repoID)
	o := settings.NewObj("strict", v.MCP.Strict, "stackboard", v.MCP.Stackboard, "ids", strs(ids))
	if sk := enabledIDs(v.Skills.Entries, extra.Skills, repoID); len(sk) > 0 {
		o.Set("skills", strs(sk))
	}
	if pl := enabledIDs(v.Plugins.Entries, extra.Plugins, repoID); len(pl) > 0 {
		o.Set("plugins", strs(pl))
	}
	if off := toolsOff(extra.Tools, v.Tools.Defaults, repoID); len(off) > 0 {
		o.Set("tools_off", strs(off))
	}
	return string(settings.Stringify(o, ""))
}

func strs(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

// MCPSignatureFor is mcpSignatureFor(task): the tool surface a spawn resolves to, recorded as
// last_launched_mcp and compared to warn that a resume re-primes the prompt cache.
func (s *Service) MCPSignatureFor(ctx context.Context, t *Task) (string, error) {
	repoID, err := s.PrimaryRepoID(ctx, t.ID)
	if err != nil {
		return "", err
	}
	return mcpSignature(s.view(), ParseMCPOverrides(t.MCPOverrides), ParseExtraOverrides(t.ExtraOverrides), repoID), nil
}

// TaskExtras is resolveTaskExtras: the enabled Skills/Plugins sources, split by kind.
func (s *Service) TaskExtras(ctx context.Context, t *Task) (pluginDirs, pluginURLs []string, err error) {
	repoID, err := s.PrimaryRepoID(ctx, t.ID)
	if err != nil {
		return nil, nil, err
	}
	v := s.view()
	extra := ParseExtraOverrides(t.ExtraOverrides)
	pluginDirs, pluginURLs = []string{}, []string{}
	for _, g := range []struct {
		entries []toolEntry
		ov      map[string]bool
	}{{v.Skills.Entries, extra.Skills}, {v.Plugins.Entries, extra.Plugins}} {
		for _, e := range g.entries {
			if !enabledFor(e.ID, g.ov, e, repoID) || jsTrim(e.Source) == "" {
				continue
			}
			if e.Kind == "url" {
				pluginURLs = append(pluginURLs, e.Source)
			} else {
				pluginDirs = append(pluginDirs, e.Source)
			}
		}
	}
	return pluginDirs, pluginURLs, nil
}

// MCPServer is a Settings → MCP server row as stored (the launch fields a harness reads).
type MCPServer struct {
	ID        string            `json:"id"`
	Enabled   bool              `json:"enabled"`
	Transport string            `json:"transport"`
	URL       string            `json:"url,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
	OAuth     any               `json:"oauth,omitempty"`
	Command   string            `json:"command,omitempty"`
	Args      []string          `json:"args,omitempty"`
	Env       map[string]string `json:"env,omitempty"`

	RepoDefaults map[string]bool `json:"repo_defaults,omitempty"`
}

// StackboardMCPServer is the built-in kanban-control server. TS ran `node …/server.mjs`; the Go host
// is one binary, so it is this binary's `mcp` subcommand — the signature never names the command, so
// the move invalidates no one's prompt cache.
func StackboardMCPServer() MCPServer {
	exe, err := os.Executable()
	if err != nil {
		exe = "stackboard"
	}
	return MCPServer{ID: "stackboard", Transport: "stdio", Command: exe, Args: []string{"mcp", "agent-state"}}
}

// TaskMCPServers is resolveTaskMcpServers before the per-server launch adjustments: the built-in
// server (when mcp.stackboard) plus every Settings → MCP server this task resolves to enabled whose
// extension is on and which has the field its transport needs. The colab bridge, Playwright's shared
// login env and Google Docs' OAuth env are applied by the launcher that owns them (toResolvedMcpServer).
func (s *Service) TaskMCPServers(ctx context.Context, t *Task) ([]MCPServer, error) {
	var doc struct {
		MCP struct {
			Stackboard bool        `json:"stackboard"`
			Servers    []MCPServer `json:"servers"`
		} `json:"mcp"`
	}
	st := s.Settings.Get()
	if err := st.Decode(&doc); err != nil {
		return nil, err
	}
	repoID, err := s.PrimaryRepoID(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	ov := ParseMCPOverrides(t.MCPOverrides)
	out := []MCPServer{}
	if doc.MCP.Stackboard {
		out = append(out, StackboardMCPServer())
	}
	for _, sv := range doc.MCP.Servers {
		e := toolEntry{ID: sv.ID, Enabled: sv.Enabled, RepoDefaults: sv.RepoDefaults}
		if !enabledFor(sv.ID, ov, e, repoID) || !st.ExtensionEnabled(sv.ID) {
			continue
		}
		if sv.Transport == "http" {
			if sv.URL == "" {
				continue
			}
		} else if sv.Command == "" && sv.ID != "colab" {
			continue
		}
		out = append(out, sv)
	}
	return out, nil
}
