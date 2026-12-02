// Package ext is the extension system (lib/extensions.ts): the registry of BUNDLED extensions (compiled
// into the host; their manifests carry only `owns`) and INSTALLED ones (a git repo cloned into
// STACKBOARD_EXTENSIONS with an ESM `main`, or a Go package built on install), the one on/off switch,
// the first-run step, and every seam the host reads off it.
//
// Enabled is the DEFAULT: settings.extensions.disabled is an opt-out list and Enabled(id) — "not in that
// list" — is THE one predicate every seam reads. A manifest saying `default_enabled: false` is parked in
// that list ONCE; a pending first-run `setup` parks it there too. No second predicate exists.
//
// An installed extension's code runs OUT of process: one `node runner.mjs` per active extension
// (internal/ext/runner), or the binary a Go one built (the SDK is the extension/ module), JSON-RPC over
// stdio (runtime.go). Unloading kills it, so an update or a switch-off is real; a crash costs that
// extension alone.
package ext

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Ppvnx/StackBoard_Server/extensions"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

const manifestFile = "stackboard-extension.json"

// Notification is createNotification's input from host.notify. Fix files a card-less row as an action
// item whose button is Fix.Link. Ext is the extension that sent it, which namespaces Fix.Key.
type Notification struct {
	Type   string
	Title  string
	TaskID *int64
	Once   string
	Fix    *Fix
	Ext    string
}

// Fix is the action item a card-less notification files. Key, when set, makes it a SHARED item: every
// notification of this extension with the same key folds into the one pending item that key names (filed
// by the first), which stays open until the last of them is read — several faults, one thing to do.
type Fix struct {
	Title  string  `json:"title"`
	Detail string  `json:"detail"`
	Link   *string `json:"link"`
	Key    string  `json:"key"`
}

// OneShot is host.oneshot's request: one headless call on settings.launcher_roles[Role].
type OneShot struct {
	AgentID   string // ext:<id>:<name>
	Role      string // oneshot_easy (default) | oneshot_medium
	System    string
	User      string
	MaxTokens int
	TimeoutMs int
	TaskID    int64
}

// Jobs is the cron engine's registry (cron.RegisterNamed / cron.Unregister).
type Jobs interface {
	Register(key, name, schedule string, run func(ctx context.Context, log func(string)) error)
	Unregister(key string)
}

// Deps are the other subsystems the extension system writes through. Every func may be nil (that
// host.* call then answers an error or does nothing).
type Deps struct {
	Settings *settings.Store
	Bus      *bus.Bus
	// BundledDir is where the bundled manifests sit on disk (<install dir>/extensions): only the wire
	// `dir`; the manifests themselves are embedded.
	BundledDir string
	// APIBase is the host's own base URL, for host.api (loopback passes the token gate); "" =
	// $STACKBOARD_HOOK_URL, else http://127.0.0.1:8442.
	APIBase string
	// Node runs the runner; "" = $STACKBOARD_NODE, else node on PATH.
	Node string

	Notify      func(Notification)
	ClearNotify func(typ, once string)
	// ProposeActionItems is proposeActionItems({source:"extension", source_ref:"<id>:<ref>", …}) →
	// ActionItemRow[] (any JSON value).
	ProposeActionItems func(ctx context.Context, sourceRef string, link *string, items json.RawMessage) (any, error)
	OneShot            func(ctx context.Context, q OneShot) (string, error)
	Jobs               Jobs
	// RefreshUsage is refreshUsageSnapshot() unforced, after a PATCH flips a switch.
	RefreshUsage func()
	// ToolsOff is toolsOffFor(the run's task) for GET /extensions/tools?run= ("" = board-wide).
	ToolsOff func(ctx context.Context, run string) []string
}

// Host is the registry. Build one per process (New) and install it with Use.
type Host struct {
	d  Deps
	op sync.Mutex // one lifecycle operation at a time: load, install, update, remove, switch, setup

	mu     sync.RWMutex
	order  []string
	byID   map[string]*record
	loaded bool
}

type record struct {
	m          *Manifest
	dir        string
	bundled    bool
	sourceURL  *string
	err        *string
	rt         *runtime // the live process (installed ones); nil when not loaded
	restarts   int      // consecutive crash restarts
	restarting bool     // crashed, a restart is scheduled: its cron rows stay
}

// New builds the registry; nothing is read until the first call.
func New(d Deps) *Host {
	if d.Bus == nil {
		d.Bus = bus.Default
	}
	return &Host{d: d, byID: map[string]*record{}}
}

var def atomic.Pointer[Host]

// Use installs h as the process's registry, which the package-level gates read.
func Use(h *Host) { def.Store(h) }

// Default is the installed registry, or nil.
func Default() *Host { return def.Load() }

// Enabled is extensionEnabled(id) — THE predicate. With no registry installed everything is on.
func Enabled(id string) bool {
	if h := Default(); h != nil {
		return h.Enabled(id)
	}
	return true
}

// OwnedEnabled is ownedEnabled(kind, name): false only when a BUNDLED extension owns name under kind
// ("jobs", "checks", "mcp_tools", "agents", "flows", "flow_events", "guards", "harnesses", …) and is off.
func OwnedEnabled(kind, name string) bool {
	if h := Default(); h != nil {
		return h.OwnedEnabled(kind, name)
	}
	return true
}

// APIWithdrawn is apiWithdrawn(pathname): a /api/v2 path a switched-off bundled extension owns.
func APIWithdrawn(path string) bool {
	if h := Default(); h != nil {
		return h.APIWithdrawn(path)
	}
	return false
}

// SetupPending is setupPending(id): its manifest's first-run step is not done at this version.
func SetupPending(id string) bool {
	if h := Default(); h != nil {
		return h.SetupPending(id)
	}
	return false
}

// JobEnabled is jobEnabled(key) for the cron engine: a builtin a disabled bundled extension owns is
// off, and an `ext:<id>:<job>` key lives exactly while its extension is live.
func JobEnabled(key string) bool {
	if h := Default(); h != nil {
		return h.JobEnabled(key)
	}
	return true
}

// ── settings.extensions ──────────────────────────────────────────────────

func (h *Host) settings() settings.Settings { return h.d.Settings.Get() }

func (h *Host) Enabled(id string) bool { return h.settings().ExtensionEnabled(id) }

func strList(v any) []string {
	arr, _ := v.([]any)
	out := make([]string, 0, len(arr))
	for _, x := range arr {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func anyList(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

func objAt(s settings.Settings, path ...string) *settings.Obj {
	if o, ok := s.Lookup(path...).(*settings.Obj); ok {
		return settings.Clone(o).(*settings.Obj)
	}
	return settings.NewObj()
}

// patchExtensions is the ONE writer of settings.extensions: updateSettings replaces the group whole,
// so every write carries the members it is not changing (keys: disabled, defaulted, setup_done, config).
func (h *Host) patchExtensions(patch map[string]any) error {
	s := h.settings()
	next := settings.NewObj(
		"disabled", anyList(strList(s.Lookup("extensions", "disabled"))),
		"config", objAt(s, "extensions", "config"),
		"setup_done", objAt(s, "extensions", "setup_done"),
		"defaulted", anyList(strList(s.Lookup("extensions", "defaulted"))),
	)
	for _, k := range []string{"disabled", "config", "setup_done", "defaulted"} {
		if v, ok := patch[k]; ok {
			if ss, ok := v.([]string); ok {
				v = anyList(ss)
			}
			next.Set(k, v)
		}
	}
	_, err := h.d.Settings.Update(settings.NewObj("extensions", next))
	return err
}

// configOf is settings.extensions.config[id] ({} when unset).
func (h *Host) configOf(s settings.Settings, id string) *settings.Obj {
	return objAt(s, "extensions", "config", id)
}

// ── discovery ────────────────────────────────────────────────────────────

func (h *Host) get(id string) *record {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.byID[id]
}

// records is the registry in its order (bundled first, each root sorted by directory).
func (h *Host) records() []*record {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]*record, 0, len(h.order))
	for _, id := range h.order {
		out = append(out, h.byID[id])
	}
	return out
}

// ensureDiscovered: reads before the boot load still see the manifests on disk.
func (h *Host) ensureDiscovered() {
	h.mu.RLock()
	need := !h.loaded && len(h.byID) == 0
	h.mu.RUnlock()
	if need {
		h.discover()
	}
}

func installedDirs() []string {
	root := paths.Extensions()
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries { // ReadDir is sorted, as the TS host's .sort()
		dir := filepath.Join(root, e.Name())
		if st, err := os.Stat(dir); err != nil || !st.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, manifestFile)); err == nil {
			out = append(out, dir)
		}
	}
	return out
}

// errorID is the row id an unreadable manifest is listed under: its directory's name, sanitized.
func errorID(dir string) string {
	base := strings.ToLower(filepath.Base(dir))
	b := []rune(base)
	for i, r := range b {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			b[i] = '-'
		}
	}
	return string(b)
}

// discover re-reads both roots. Bundled manifests win an id; a second claimant stays listed as
// `<id>@<n>` with an error; a live record's registrations survive when its directory is unchanged.
func (h *Host) discover() {
	type found struct {
		dir     string
		bundled bool
		text    []byte
		err     error
	}
	var all []found
	entries, _ := fs.ReadDir(extensions.FS, ".")
	for _, e := range entries {
		text, err := fs.ReadFile(extensions.FS, e.Name()+"/"+manifestFile)
		if err != nil {
			continue
		}
		all = append(all, found{dir: filepath.Join(h.d.BundledDir, e.Name()), bundled: true, text: text})
	}
	for _, dir := range installedDirs() {
		text, err := os.ReadFile(filepath.Join(dir, manifestFile))
		all = append(all, found{dir: dir, text: text, err: err})
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	next := map[string]*record{}
	var order []string
	for _, f := range all {
		var rec *record
		man, err := (*Manifest)(nil), f.err
		if err == nil {
			man, err = ParseManifestJSON(f.text)
		}
		if err == nil {
			rec = &record{m: man, dir: f.dir, bundled: f.bundled}
		} else {
			id := errorID(f.dir)
			if !idRE.MatchString(id) {
				id = "broken"
			}
			stub, _ := ParseManifest(map[string]any{"id": id, "name": errorID(f.dir)})
			stub.Name = errorID(f.dir)
			msg := "manifest: " + err.Error()
			rec = &record{m: stub, dir: f.dir, bundled: f.bundled, err: &msg}
		}
		id := rec.m.ID
		if taken, ok := next[id]; ok {
			msg := "id " + jsQuote(id) + " is already taken by " + taken.dir
			rec.err = &msg
			key := id + "@" + strconv.Itoa(len(next))
			next[key] = rec
			order = append(order, key)
			continue
		}
		if prior := h.byID[id]; prior != nil && prior.dir == f.dir && rec.err == nil {
			rec = prior
		}
		next[id] = rec
		order = append(order, id)
	}
	h.byID, h.order = next, order
}
