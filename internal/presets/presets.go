// Package presets is the one place a TEAM's defaults live (lib/presets.ts). DEFAULT_SETTINGS is
// generic; a team's gateway, Jira and Slack broker are a preset — a partial settings object plus the
// words the setup assistant uses for it — applied through the same settings write as everything else.
//
// Applying is a by-identity MERGE: providers by id (the preset wins, but a non-empty *_KEY / *_TOKEN
// the install already holds is kept), launchers by name, mcp.servers by id (unnamed entries stay, in
// place); jira/github one level; slack one level with channel_overrides and activity a level deeper;
// launcher_roles per role; priority.auto_resolve per kind; parent_dir and default_launcher only while
// still the generic default. Idempotent. Launcher NAMES are the contract with the builtin agents.
package presets

import (
	"regexp"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// Repo is a checkout a preset offers to set up, and the tint it carries on the board.
type Repo struct {
	Name  string `json:"name"`
	URL   string `json:"url"`
	Color string `json:"color"`
}

type Hints struct {
	APIKeyLabel string  `json:"api_key_label"`
	APIKeyURL   *string `json:"api_key_url"`
	APIKeyHelp  string  `json:"api_key_help"`
	SlackHelp   string  `json:"slack_help"`
}

// Preset is one setup preset. Settings is what applying writes (parent_dir, jira, github, slack,
// providers, launchers, launcher_roles, default_launcher, mcp_servers, priority.auto_resolve).
type Preset struct {
	ID          string        `json:"id"`
	Label       string        `json:"label"`
	Description string        `json:"description"`
	Checks      []string      `json:"checks,omitempty"`     // extra status probe ids (`<extension>:<probe>`)
	Repos       []Repo        `json:"repos,omitempty"`      // offered for Clone/Link; applying clones nothing
	Extensions  []string      `json:"extensions,omitempty"` // switched ON by applying; a repo/URL is installed first
	Hints       Hints         `json:"hints"`
	Settings    *settings.Obj `json:"settings"`
}

// SlackUserScopes are the user scopes lib/slack.ts calls with, for the bring-your-own-app guide.
var SlackUserScopes = []string{
	"chat:write", "reactions:write", "channels:history", "groups:history", "im:history", "mpim:history",
	"im:write", "mpim:write", "search:read", "users:read", "usergroups:read", "emoji:read",
}

func ptr[T any](v T) *T { return &v }

// Standard is the only code-defined preset: the defaults themselves. Team presets come from
// extensions (Extensions.Presets).
var Standard = Preset{
	ID:          "standard",
	Label:       "Standard",
	Description: "The defaults: the public Anthropic API and/or a Claude subscription, your own Jira and Slack.",
	Hints: Hints{
		APIKeyLabel: "Anthropic API key",
		APIKeyURL:   ptr("https://console.anthropic.com/settings/keys"),
		APIKeyHelp: "Backs the api-* launchers and every headless one-shot — the judge, PR triage, Jira " +
			"updates. Interactive sessions can run on a Claude subscription without it, but the " +
			"one-shot agents cannot: with no key they fail, and Status says so.",
		SlackHelp: "Create a Slack app for your workspace at api.slack.com/apps, give it the user scopes " +
			strings.Join(SlackUserScopes, ", ") + ", install it, and paste the user token (xoxp-) here.",
	},
	Settings: settings.NewObj(),
}

// Extensions is what presets need from the extension system (lib/extensions.ts).
type Extensions interface {
	Presets() []Preset                                         // every preset a loaded extension contributed
	Get(id string) (enabled, ok bool)                          // a known extension and whether it is on
	Install(entry string) (id string, enabled bool, err error) // install from owner/repo or a git URL
	SetEnabled(id string, on bool) error
}

// RepoIdentity is a registered repo as presetRepoStates matches it (lib/repos.ts repoIdentities).
type RepoIdentity struct {
	ID        int64
	Name      string
	Path      string
	RemoteURL *string
	Color     *string
}

// Repos is what presets need from the repo registry (lib/repos.ts).
type Repos interface {
	Identities() ([]RepoIdentity, error)
	// AddTinted registers the checkout at path (addRepo), tints it (setRepoColor) and returns it as
	// the v2 wire repo (repos.repoSchema).
	AddTinted(path, color string) (any, error)
}

// Service applies and lists presets over one settings store.
type Service struct {
	Store *settings.Store
	Ext   Extensions // nil: no extension presets, nothing to switch on
	Repos Repos      // nil: no repo states, repo setup unavailable
}

// List is every preset this install offers: the code-defined one, then the extensions'.
func (s *Service) List() []Preset {
	out := []Preset{Standard}
	if s.Ext != nil {
		out = append(out, s.Ext.Presets()...)
	}
	return out
}

func (s *Service) Get(id string) *Preset {
	for _, p := range s.List() {
		if p.ID == id {
			return &p
		}
	}
	return nil
}

var secretKey = regexp.MustCompile(`_(KEY|TOKEN)$`)

// mergeEnv is the preset's env with every non-empty secret the install already holds kept.
func mergeEnv(cur, next any) *settings.Obj {
	env := settings.NewObj()
	spread(env, next)
	if o, ok := cur.(*settings.Obj); ok {
		for _, k := range o.Keys() {
			if v := get(o, k); secretKey.MatchString(k) && truthy(v) {
				env.Set(k, v)
			}
		}
	}
	return env
}

// mergeBy: preset entries win by key; everything else the install has stays, in place; new ones last
// (in the order a JS Map keyed by key(t) holds them: first slot, last duplicate's value).
func mergeBy(cur, next []any, key string, combine func(c, n *settings.Obj) *settings.Obj) []any {
	var order []string
	incoming := map[string]*settings.Obj{}
	for _, n := range next {
		if o, ok := n.(*settings.Obj); ok {
			k := keyOf(o, key)
			if _, seen := incoming[k]; !seen {
				order = append(order, k)
			}
			incoming[k] = o
		}
	}
	used := map[string]bool{}
	out := []any{}
	for _, c := range cur {
		co, ok := c.(*settings.Obj)
		if !ok {
			out = append(out, c)
			continue
		}
		k := keyOf(co, key)
		n, found := incoming[k]
		if !found || used[k] {
			out = append(out, c)
			continue
		}
		used[k] = true
		if combine != nil {
			n = combine(co, n)
		}
		out = append(out, n)
	}
	for _, k := range order {
		if !used[k] {
			out = append(out, incoming[k])
		}
	}
	return out
}

func keyOf(o *settings.Obj, key string) string {
	s, _ := o.Get(key).(string)
	return s
}

// Apply makes this install a preset one: the preset's extensions switched on (installing any the host
// lacks), then the merge written through the settings store. Returns what is now stored.
func (s *Service) Apply(id string) (*settings.Obj, error) {
	preset := s.Get(id)
	if preset == nil {
		return nil, errUnknown(id)
	}
	if s.Ext != nil {
		for _, entry := range preset.Extensions {
			if enabled, ok := s.Ext.Get(entry); ok {
				if !enabled {
					if err := s.Ext.SetEnabled(entry, true); err != nil {
						return nil, err
					}
				}
				continue
			}
			installed, enabled, err := s.Ext.Install(entry)
			if err != nil {
				return nil, err
			}
			if !enabled {
				if err := s.Ext.SetEnabled(installed, true); err != nil {
					return nil, err
				}
			}
		}
	}
	cur, err := s.Store.Current()
	if err != nil {
		return nil, err
	}
	c := cur.Doc()
	defaults := s.Store.Defaults()
	p := preset.Settings
	if p == nil {
		p = settings.NewObj()
	}
	patch := settings.NewObj("setup", settings.NewObj("preset", id))
	for _, k := range []string{"parent_dir", "default_launcher"} {
		if v := get(p, k); truthy(v) && get(c, k) == get(defaults, k) {
			patch.Set(k, v)
		}
	}
	for _, k := range []string{"jira", "github"} {
		if v := get(p, k); truthy(v) {
			patch.Set(k, merged(get(c, k), v))
		}
	}
	if v := get(p, "slack"); truthy(v) {
		slack := merged(get(c, "slack"), v)
		slack.Set("channel_overrides", merged(get(get(c, "slack"), "channel_overrides"), get(v, "channel_overrides")))
		slack.Set("activity", merged(get(get(c, "slack"), "activity"), get(v, "activity")))
		patch.Set("slack", slack)
	}
	if v, ok := get(p, "providers").([]any); ok {
		patch.Set("providers", mergeBy(list(get(c, "providers")), v, "id", func(cur, nxt *settings.Obj) *settings.Obj {
			out := merged(nxt)
			out.Set("env", mergeEnv(get(cur, "env"), get(nxt, "env")))
			return out
		}))
	}
	if v, ok := get(p, "launchers").([]any); ok {
		patch.Set("launchers", mergeBy(list(get(c, "launchers")), v, "name", nil))
	}
	if v := get(p, "launcher_roles"); truthy(v) {
		patch.Set("launcher_roles", merged(get(c, "launcher_roles"), v))
	}
	if ar := get(get(p, "priority"), "auto_resolve"); truthy(ar) {
		priority := merged(get(c, "priority"))
		priority.Set("auto_resolve", merged(get(get(c, "priority"), "auto_resolve"), ar))
		patch.Set("priority", priority)
	}
	if v, ok := get(p, "mcp_servers").([]any); ok {
		mcp := merged(get(c, "mcp"))
		mcp.Set("servers", mergeBy(list(get(get(c, "mcp"), "servers")), v, "id", nil))
		patch.Set("mcp", mcp)
	}
	return s.Store.Update(patch)
}

type unknownPreset string

func (e unknownPreset) Error() string { return "unknown preset: " + string(e) }
func errUnknown(id string) error      { return unknownPreset(id) }

// ── tiny JS-semantics helpers over settings values ──

func get(v any, k string) any {
	if o, ok := v.(*settings.Obj); ok && o != nil && o.Has(k) {
		return o.Get(k)
	}
	return nil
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
	case *settings.Obj:
		return x != nil
	}
	return true
}

func list(v any) []any {
	a, _ := v.([]any)
	return a
}

// spread copies an object's own keys into dst ({...v}); presets carry objects, nothing stranger.
func spread(dst *settings.Obj, v any) {
	if o, ok := v.(*settings.Obj); ok && o != nil {
		for _, k := range o.Keys() {
			dst.Set(k, get(o, k))
		}
	}
}

func merged(parts ...any) *settings.Obj {
	o := settings.NewObj()
	for _, p := range parts {
		spread(o, p)
	}
	return o
}
