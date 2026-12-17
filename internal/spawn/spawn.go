// Package spawn is what a session reads only when it SPAWNS (lib/spawn_settings.ts) — each run stores
// the values it was spawned with, the run resource reports the drift as restart_for, and a /clear on
// a drifted run respawns it — plus the launcher swaps that respawn a live run (lib/launcher_swap.ts).
package spawn

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"slices"
	"sync"

	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// spawnSetting is one setting a spawn reads; the label is its Settings → Harness card title.
type spawnSetting struct {
	path  []string
	key   string // the dotted path, the snapshot's key
	label string
	kinds []string
}

func ss(key, label string, kinds ...string) spawnSetting {
	var path []string
	start := 0
	for i := 0; i <= len(key); i++ {
		if i == len(key) || key[i] == '.' {
			path = append(path, key[start:i])
			start = i + 1
		}
	}
	return spawnSetting{path, key, label, kinds}
}

// settingsList is SPAWN_SETTINGS. ponytail: hand-kept — a new spawn-time setting must be added here
// or its change goes unannounced. MCP servers, skills and plugins are per TASK (last_launched_mcp).
var settingsList = []spawnSetting{
	ss("terminal.remote_control", "Remote Control", "claude"),
	ss("terminal.fullscreen", "Fullscreen renderer", "claude", "pi"),
	ss("token_saving.cache_1h", "1-hour prompt cache", "claude"),
	ss("token_saving.clear_context_on_plan_accept", "Clear context on plan accept", "claude"),
	ss("token_saving.auto_continue_at_usage_limit", "Auto-continue at usage limit", "claude"),
	ss("token_saving.cross_session_messaging", "Cross-session messaging", "claude"),
	ss("token_saving.afk_timeout_sec", "AskUserQuestion wait", "claude"),
	ss("codex.web_search", "Web search", "codex"),
	ss("codex.reasoning_summary", "Reasoning summaries", "codex"),
	ss("agy.remote_control", "Remote Control", "agy"),
	ss("agy.fullscreen", "Fullscreen renderer", "agy"),
	ss("agy.terminal_sandbox", "Terminal sandbox", "agy"),
}

var (
	buildOnce sync.Once
	hostBuild *string
)

// HostBuild identifies the binary serving this process, stamped into every snapshot as `_build`
// (TS: .next/BUILD_ID). A rebuild can change what a spawn WRITES with no setting changing, so a
// /clear on a run another build spawned respawns too. nil when unreadable: then it never triggers.
// ponytail: a hash of the executable — any rebuild counts, and a /clear's respawn is free.
func HostBuild() *string {
	buildOnce.Do(func() {
		exe, err := os.Executable()
		if err != nil {
			return
		}
		f, err := os.Open(exe)
		if err != nil {
			return
		}
		defer f.Close()
		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			return
		}
		id := hex.EncodeToString(h.Sum(nil))[:16]
		hostBuild = &id
	})
	return hostBuild
}

// valueAt is the setting's value in a settings document; nil when absent.
func valueAt(doc *settings.Obj, path []string) any {
	var v any = doc
	for _, k := range path {
		o, ok := v.(*settings.Obj)
		if !ok || !o.Has(k) {
			return nil
		}
		v = o.Get(k)
	}
	return v
}

// Snapshot is spawnSnapshot: what a `kind` session is spawned with, as the JSON stored on its run.
func Snapshot(s settings.Settings, kind string) string { return snapshot(s, kind, HostBuild()) }

func snapshot(s settings.Settings, kind string, build *string) string {
	snap := settings.NewObj()
	if build != nil {
		snap.Set("_build", *build)
	} else {
		snap.Set("_build", nil)
	}
	for _, x := range settingsList {
		if v := valueAt(s.Doc(), x.path); v != nil && slices.Contains(x.kinds, kind) {
			snap.Set(x.key, v) // a missing setting is undefined, which JSON.stringify drops
		}
	}
	return string(settings.Stringify(snap, ""))
}

func parseSnapshot(raw string) *settings.Obj {
	v, err := settings.Parse([]byte(raw))
	if err != nil {
		return nil
	}
	o, _ := v.(*settings.Obj)
	return o
}

func same(a, b any) bool {
	return string(settings.Stringify(a, "")) == string(settings.Stringify(b, ""))
}

// RestartFor is restartFor: the labels of the stored settings whose value changed since — none for a
// run spawned before the column existed or one still current.
func RestartFor(snapshot *string, s settings.Settings) []string {
	if snapshot == nil || *snapshot == "" {
		return []string{}
	}
	snap := parseSnapshot(*snapshot)
	if snap == nil {
		return []string{}
	}
	out := []string{}
	for _, x := range settingsList {
		if snap.Has(x.key) && !same(snap.Get(x.key), valueAt(s.Doc(), x.path)) && !slices.Contains(out, x.label) {
			out = append(out, x.label)
		}
	}
	return out
}

// RestartOnClear is restartOnClear: a /clear on this run respawns it when a spawn setting changed —
// and, for a Claude run, when another host build spawned it, or it predates the column (nil) or the
// _build stamp: unknown, so it restarts once and the respawn stamps a fresh snapshot. Never Codex:
// its clear is only seen on the NEXT submit, and a restart then would eat that prompt.
func RestartOnClear(snapshot *string, s settings.Settings, kind string) bool {
	return restartOnClear(snapshot, s, kind, HostBuild())
}

func restartOnClear(snapshot *string, s settings.Settings, kind string, build *string) bool {
	if snapshot == nil {
		return kind == "claude"
	}
	if len(RestartFor(snapshot, s)) > 0 {
		return true
	}
	if kind != "claude" || build == nil {
		return false
	}
	snap := parseSnapshot(*snapshot)
	if snap == nil {
		return false
	}
	b, _ := snap.Get("_build").(string) // absent or null reads "", never a build
	return b != *build
}

// Changed is spawnSettingsChanged: did any spawn-time setting change between two settings documents?
func Changed(prev, next *settings.Obj) bool {
	for _, x := range settingsList {
		if !same(valueAt(prev, x.path), valueAt(next, x.path)) {
			return true
		}
	}
	return false
}
