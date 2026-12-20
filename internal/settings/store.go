// Package settings is the settings model: settings.json read through the TypeScript host's
// getSettings() normaliser (every legacy shape migrated, every leaf clamped, unknown top-level keys
// kept) and written through updateSettings()' per-group merge. The document stays an ordered JSON
// object rather than a Go struct — a struct would drop the keys this host does not know yet, which
// the TS host and the client both rely on round-tripping — so a file Go writes is byte-identical to
// the one TS would have written.
package settings

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
)

// Settings is one normalised read of settings.json. It is shared between callers: never mutate it.
type Settings struct{ doc *Obj }

// Doc is the document itself (read-only by convention).
func (s Settings) Doc() *Obj { return s.doc }

// Lookup reads a value by path (`s.Lookup("jira", "host")`); nil when absent.
func (s Settings) Lookup(path ...string) any {
	v := getPath(s.doc, path...)
	if v == undef {
		return nil
	}
	return v
}

// Decode unmarshals the document into a typed view (any struct with JSON tags).
func (s Settings) Decode(v any) error { return json.Unmarshal(Stringify(s.doc, ""), v) }

func (s Settings) MarshalJSON() ([]byte, error) { return Stringify(s.doc, ""), nil }

// ExtensionEnabled is THE predicate every seam an extension owns reads.
func (s Settings) ExtensionEnabled(id string) bool {
	if arr, ok := asArr(s.Lookup("extensions", "disabled")); ok {
		for _, x := range arr {
			if x == id {
				return false
			}
		}
	}
	return true
}

// AutoCompactPrompt is the exact prompt the auto-compact sweep injects — a bare `/compact`, or
// `/compact <instructions>` — shared by the sweep and the message queue that matches it.
func (s Settings) AutoCompactPrompt() string {
	instr, _ := s.Lookup("token_saving", "auto_compact", "compact_instructions").(string)
	if instr = jsTrim(instr); instr != "" {
		return "/compact " + instr
	}
	return "/compact"
}

// AutoCompactPromptFor is AutoCompactPrompt for a harness kind: cursor's (Grok Build's) /compact takes no
// instructions — it refuses them and compacts nothing, so the sweep would fire again every idle window.
func (s Settings) AutoCompactPromptFor(kind string) string {
	if kind == "cursor" {
		return "/compact"
	}
	return s.AutoCompactPrompt()
}

// IsAutoCompactPrompt: text is the sweep's /compact, in either form AutoCompactPromptFor writes it.
func (s Settings) IsAutoCompactPrompt(text string) bool {
	return text == "/compact" || text == s.AutoCompactPrompt()
}

// Options configure a Store; the zero value is this process's Env and no agent registry.
type Options struct {
	Env   *Env
	Hooks AgentHooks
}

// Store owns one settings.json. Reads are cached by (mtime, size) like the TS host's; writes are a
// read-modify-write under one lock, so this process never loses its own write (another process
// writing the same file still can — keep one writer, see docs/port/core-data.md).
type Store struct {
	path  string
	env   Env
	hooks AgentHooks

	defOnce  sync.Once
	defaults *Obj

	mu      sync.Mutex // guards cache, last; held across a whole Update
	cache   *cached
	last    Settings
	writeMu sync.Mutex
}

type cached struct {
	mtime time.Time
	size  int64
	doc   *Obj
}

// Load opens the settings file at path (the caller resolves STACKBOARD_SETTINGS). Nothing is read or
// written until the first Get.
func Load(path string) (*Store, error) { return Open(path, Options{}) }

func Open(path string, o Options) (*Store, error) {
	if path == "" {
		return nil, errors.New("settings: empty path")
	}
	env := DefaultEnv()
	if o.Env != nil {
		env = *o.Env
	}
	return &Store{path: path, env: env, hooks: o.Hooks}, nil
}

// SetAgentHooks plugs in the agent registry's normalisers (see AgentHooks).
func (s *Store) SetAgentHooks(h AgentHooks) {
	s.mu.Lock()
	s.hooks = h
	s.cache = nil
	s.mu.Unlock()
}

func (s *Store) Path() string { return s.path }

// Defaults is a fresh copy of DEFAULT_SETTINGS (GET /api/v2/settings?defaults).
func (s *Store) Defaults() *Obj {
	s.defOnce.Do(func() { s.defaults = Defaults(s.env) })
	return Clone(s.defaults).(*Obj)
}

// Get is getSettings(). On an unreadable file — where TS throws and every caller 500s — it returns
// the last good read (the defaults before any), so a caller with no error path keeps working; the
// routes use Current and answer the error.
func (s *Store) Get() Settings {
	cur, err := s.Current()
	if err != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.last.doc == nil {
			return Settings{s.Defaults()}
		}
		return s.last
	}
	return cur
}

// Current is getSettings() with its error.
func (s *Store) Current() (Settings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.read()
	if err != nil {
		return Settings{}, err
	}
	s.last = Settings{doc}
	return s.last, nil
}

func (s *Store) read() (*Obj, error) {
	st, err := os.Stat(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		// A missing file is written with the defaults, which are returned as they are (un-normalised).
		d := s.Defaults()
		if err := s.write(Stringify(d, "  ")); err != nil {
			return nil, err
		}
		return d, nil
	}
	if err != nil {
		return nil, err
	}
	if c := s.cache; c != nil && c.mtime.Equal(st.ModTime()) && c.size == st.Size() {
		return c.doc, nil
	}
	text, err := os.ReadFile(s.path)
	if err != nil {
		return nil, err
	}
	parsed, err := Parse(text)
	if err != nil {
		return nil, fmt.Errorf("settings: %s is not valid JSON: %w", s.path, err)
	}
	doc, writeBack, err := normalize(parsed, s.Defaults(), s.hooks)
	if err != nil {
		return nil, fmt.Errorf("settings: %w", err)
	}
	if writeBack != nil {
		// Persist the migrated two-tier shape once; non-fatal, the in-memory result is right either way.
		_ = s.write(writeBack)
	}
	// The pre-write stat, as TS caches it: a write-back costs one re-parse on the next read.
	s.cache = &cached{st.ModTime(), st.Size(), doc}
	return doc, nil
}

// write replaces the file atomically (tmp + rename): a reader — this host's or the TS host's — never
// sees half a file, and a rename still bumps what both caches key on.
func (s *Store) write(text []byte) error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.%d.tmp", s.path, os.Getpid())
	if err := os.WriteFile(tmp, text, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// Update is updateSettings(patch): merged over the current settings, written, and returned as merged
// (not re-normalised — the next read normalises). patch is not validated; Patch is the route's door.
func (s *Store) Update(patch *Obj) (*Obj, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	cur, err := s.Current()
	if err != nil {
		return nil, err
	}
	next := mergeUpdate(cur.doc, patch, s.Defaults(), s.hooks)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.write(Stringify(next, "  ")); err != nil {
		return nil, err
	}
	s.cache = nil
	return next, nil
}

// ParsePatch is the PATCH body as the route kit hands it to the handler: parsed (blank = {}) and
// validated against updateSettingsBody, whose parse output — typed entries stripped — is the patch,
// with the Google refresh token and account dropped (only the OAuth callback writes those).
func ParsePatch(body []byte) (*Obj, error) {
	v, err := readBody(body)
	if err != nil {
		return nil, err
	}
	p, issues := parseUpdateBody(v)
	if issues != nil {
		return nil, api.Invalid("request body failed validation", issues)
	}
	if g, ok := asObj(p.Get("google")); ok {
		g.Delete("refresh_token")
		g.Delete("account")
	}
	return p, nil
}

// Patch is PATCH /api/v2/settings minus its side effects: ParsePatch, then Update. (The route reads
// the previous settings between the two, for its OnPatched hook.)
func (s *Store) Patch(body json.RawMessage) (*Obj, error) {
	p, err := ParsePatch(body)
	if err != nil {
		return nil, err
	}
	return s.Update(p)
}

// readBody is the v2 kit's readJson: an absent body reads as {}.
func readBody(body []byte) (any, error) {
	if len(trimJSONSpace(body)) == 0 {
		return NewObj(), nil
	}
	v, err := Parse(body)
	if err != nil {
		return nil, api.Invalid("request body is not valid JSON", nil)
	}
	return v, nil
}

func trimJSONSpace(b []byte) []byte {
	s := jsTrim(string(b))
	return []byte(s)
}

// PruneLegacy is pruneLegacySettingsFromDisk (boot): when the file still carries the legacy judge /
// auto_start sections, persist the resolved agents/flows and slack_conversation so they drop from
// disk. A no-op without the agent registry's resolvers.
func (s *Store) PruneLegacy() error {
	text, err := os.ReadFile(s.path)
	if err != nil {
		return nil
	}
	raw, err := Parse(text)
	if err != nil || (!truthy(get(raw, "judge")) && !truthy(get(raw, "auto_start"))) {
		return nil
	}
	if s.hooks.ResolveAgents == nil || s.hooks.ResolveFlows == nil {
		return nil
	}
	cur, err := s.Current()
	if err != nil {
		return err
	}
	_, err = s.Update(NewObj(
		"agents", parseArray(s.hooks.ResolveAgents(cur)),
		"flows", parseArray(s.hooks.ResolveFlows(cur)),
		"slack_conversation", cur.doc.Get("slack_conversation"),
	))
	return err
}
