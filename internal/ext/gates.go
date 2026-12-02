package ext

import (
	"slices"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// SetupPending: the manifest ON DISK asks for a setup version settings.extensions.setup_done does not
// hold — which is how an update re-raises a step that had been done.
func (h *Host) SetupPending(id string) bool {
	h.ensureDiscovered()
	return h.setupPendingIn(h.settings(), h.get(id))
}

func (h *Host) setupPendingIn(s settings.Settings, rec *record) bool {
	if rec == nil || rec.m.Setup == nil {
		return false
	}
	done, ok := s.Lookup("extensions", "setup_done", rec.m.ID).(float64)
	return !ok || done != rec.m.Setup.Version
}

// defaultPending: default-off and not yet parked once by gateOnDefault.
func (h *Host) defaultPending(s settings.Settings, rec *record) bool {
	return rec != nil && !rec.m.DefaultEnabled && !slices.Contains(strList(s.Lookup("extensions", "defaulted")), rec.m.ID)
}

// OwnedEnabled is true unless a BUNDLED extension owns name under kind and is switched off — the ONE
// rule behind every owned kind, so a job, a probe and an agent cannot disagree about "off".
func (h *Host) OwnedEnabled(kind, name string) bool {
	h.ensureDiscovered()
	for _, rec := range h.records() {
		if rec.bundled && slices.Contains(rec.m.Owns.kind(kind), name) {
			return h.Enabled(rec.m.ID)
		}
	}
	return true
}

// CheckEnabled is checkEnabled: whether a code-defined status probe runs.
func (h *Host) CheckEnabled(id string) bool { return h.OwnedEnabled("checks", id) }

// JobEnabled: an `ext:<id>:<job>` key while its extension is live, else jobEnabled (owned "jobs").
func (h *Host) JobEnabled(key string) bool {
	if rest, ok := strings.CutPrefix(key, "ext:"); ok {
		id, _, _ := strings.Cut(rest, ":")
		rec := h.get(id)
		if rec == nil || !h.Enabled(id) {
			return false
		}
		h.mu.RLock()
		defer h.mu.RUnlock()
		return rec.err == nil || rec.restarting
	}
	return h.OwnedEnabled("jobs", key)
}

// APIWithdrawn: pathname matches an `owns.api` prefix of a bundled extension that is off and NOT
// parked on its setup step (its setup button must not 404). Segment match; `*` is one segment.
func (h *Host) APIWithdrawn(pathname string) bool {
	h.ensureDiscovered()
	path := segments(pathname)
	s := h.settings()
	for _, rec := range h.records() {
		if !rec.bundled || s.ExtensionEnabled(rec.m.ID) || h.setupPendingIn(s, rec) {
			continue
		}
		for _, prefix := range rec.m.Owns.API {
			want := segments(prefix)
			if len(want) > len(path) {
				continue
			}
			match := true
			for i, seg := range want {
				if seg != "*" && seg != path[i] {
					match = false
					break
				}
			}
			if match {
				return true
			}
		}
	}
	return false
}

func segments(p string) []string {
	return strings.FieldsFunc(p, func(r rune) bool { return r == '/' })
}

// Guarded is the outbound guard's set: each destination whose bundled extension (`owns.guards`) is on.
func (h *Host) Guarded(dests ...string) map[string]bool {
	out := map[string]bool{}
	for _, d := range dests {
		out[d] = h.OwnedEnabled("guards", d)
	}
	return out
}

// gateOnDefault parks, ONCE, every `default_enabled: false` extension: into `disabled` and `defaulted`
// both, so a user who switches it on afterwards keeps it on.
func (h *Host) gateOnDefault() {
	s := h.settings()
	var fresh []string
	for _, rec := range h.records() {
		if h.defaultPending(s, rec) && !slices.Contains(fresh, rec.m.ID) {
			fresh = append(fresh, rec.m.ID)
		}
	}
	if len(fresh) == 0 {
		return
	}
	disabled := strList(s.Lookup("extensions", "disabled"))
	for _, id := range fresh {
		if !slices.Contains(disabled, id) {
			disabled = append(disabled, id)
		}
	}
	_ = h.patchExtensions(map[string]any{"disabled": disabled,
		"defaulted": append(strList(s.Lookup("extensions", "defaulted")), fresh...)})
}

// setupTitle is the parked-extension notification's title; completeSetup clears by its head.
func setupTitle(name string) string {
	return name + " needs one setup step before it can run — finish it on the Extensions page."
}

// gateOnSetup parks every extension with an outstanding first-run step, and says so ONLY for one the
// user had finished at an older version — a never-set-up step must not nag a fresh install.
func (h *Host) gateOnSetup() {
	s := h.settings()
	current := strList(s.Lookup("extensions", "disabled"))
	disabled := slices.Clone(current)
	var parked []*Manifest
	for _, rec := range h.records() {
		id := rec.m.ID
		if !h.setupPendingIn(s, rec) || slices.Contains(disabled, id) {
			continue
		}
		disabled = append(disabled, id)
		if s.Lookup("extensions", "setup_done", id) != nil {
			parked = append(parked, rec.m)
		}
	}
	if len(disabled) == len(current) {
		return
	}
	_ = h.patchExtensions(map[string]any{"disabled": disabled})
	for _, m := range parked {
		if h.d.Notify == nil {
			break
		}
		link := "/extensions"
		if a := m.Setup.Action; a != nil && a.Method == "POST" && string(a.Body) == "{}" {
			link = a.Path
		}
		h.d.Notify(Notification{Type: "extension_setup", Title: setupTitle(m.Name),
			Fix: &Fix{Title: "Finish " + m.Name + "'s setup: " + m.Setup.Title, Detail: m.Setup.Body, Link: &link}})
	}
}

// ── the wire record (toExtension) ────────────────────────────────────────

// OwnsWire is `owns` as the wire shows it: agents, flows, flow_events and api stay host-side.
type OwnsWire struct {
	SettingsSections []string `json:"settings_sections"`
	McpTools         []string `json:"mcp_tools"`
	Jobs             []string `json:"jobs"`
	Checks           []string `json:"checks"`
	Harnesses        []string `json:"harnesses"`
	Guards           []string `json:"guards"`
}

// Wire is extensionSchema: the manifest flattened beside its state.
type Wire struct {
	ID           string         `json:"id"`
	Name         string         `json:"name"`
	Version      string         `json:"version"`
	Description  string         `json:"description"`
	Category     *string        `json:"category"`
	Bundled      bool           `json:"bundled"`
	Enabled      bool           `json:"enabled"`
	Dir          string         `json:"dir"`
	SourceURL    *string        `json:"source_url"`
	Error        *string        `json:"error"`
	Pages        []Page         `json:"pages"`
	Settings     []Field        `json:"settings"`
	Config       *settings.Obj  `json:"config"`
	Owns         OwnsWire       `json:"owns"`
	CorsOrigins  []string       `json:"cors_origins"`
	Slots        []string       `json:"slots"`
	Badges       map[string]int `json:"badges"`
	Tools        []string       `json:"tools"`
	Setup        *Setup         `json:"setup"`
	SetupPending bool           `json:"setup_pending"`
}

// wire is toRecord + toExtension. `enabled` agrees with the gate during the boot window: a pending step
// or a not-yet-parked default-off reads OFF from the very first read.
func (h *Host) wire(rec *record) Wire {
	s := h.settings()
	m := rec.m
	h.mu.RLock()
	srcURL, errMsg, rt := rec.sourceURL, rec.err, rec.rt
	h.mu.RUnlock()
	w := Wire{ID: m.ID, Name: m.Name, Version: m.Version, Description: m.Description, Category: m.Category,
		Bundled: rec.bundled, Dir: rec.dir, SourceURL: srcURL, Error: errMsg, Pages: m.Pages, Settings: m.Settings,
		Config: h.configOf(s, m.ID), CorsOrigins: m.CorsOrigins, Setup: m.Setup,
		Enabled:      s.ExtensionEnabled(m.ID) && !h.setupPendingIn(s, rec) && !h.defaultPending(s, rec),
		SetupPending: h.setupPendingIn(s, rec),
		Owns: OwnsWire{SettingsSections: m.Owns.SettingsSections, McpTools: m.Owns.McpTools, Jobs: m.Owns.Jobs,
			Checks: m.Owns.Checks, Harnesses: m.Owns.Harnesses, Guards: m.Owns.Guards},
		Slots: []string{}, Badges: map[string]int{}, Tools: slices.Clone(m.Owns.McpTools)}
	if rt != nil {
		rt.mu.Lock()
		w.Slots = append(w.Slots, rt.slots...)
		if rt.cards {
			w.Slots = append(w.Slots, "cards")
		}
		if rt.outbound {
			w.Slots = append(w.Slots, "outbound")
		}
		for k, v := range rt.badges {
			w.Badges[k] = v
		}
		for _, t := range rt.tools {
			w.Tools = append(w.Tools, t.Name)
		}
		rt.mu.Unlock()
	}
	return w
}

// List is every extension this host knows: bundled and installed, on and off.
func (h *Host) List() []Wire {
	h.ensureDiscovered()
	out := []Wire{}
	for _, rec := range h.records() {
		out = append(out, h.wire(rec))
	}
	return out
}

// Get is one extension's record, or false.
func (h *Host) Get(id string) (Wire, bool) {
	h.ensureDiscovered()
	rec := h.get(id)
	if rec == nil {
		return Wire{}, false
	}
	return h.wire(rec), true
}

// Loaded is extensionsLoaded(): the boot load has run (cron spares `ext:` rows until then).
func (h *Host) Loaded() bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.loaded
}

// live is the record when it is error-free and enabled, else nil.
func (h *Host) live(id string) *record {
	rec := h.get(id)
	if rec == nil || !h.Enabled(id) {
		return nil
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	if rec.err != nil {
		return nil
	}
	return rec
}

// liveRT is a live record's running process, or nil.
func (h *Host) liveRT(id string) *runtime {
	rec := h.live(id)
	if rec == nil {
		return nil
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return rec.rt
}

// CorsOrigins are the browser origins an extension's routes answer cross-origin.
func (h *Host) CorsOrigins(id string) []string {
	h.ensureDiscovered()
	if rec := h.get(id); rec != nil {
		return rec.m.CorsOrigins
	}
	return nil
}
