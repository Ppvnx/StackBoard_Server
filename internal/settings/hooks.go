package settings

// AgentHooks is the agent registry's part of reading settings.json — lib/agents.ts normalizeAgents,
// normalizeFlows and the two one-time legacy migrations getSettings() runs. internal/agents imports
// this package (it resolves agents against Settings), so it registers these instead of being imported.
// Values cross as JSON text, so neither side depends on the other's types. A nil raw is JavaScript's
// undefined (the key is absent).
//
// Unregistered, the agents/flows arrays pass through as stored (a non-array reads as []) and no legacy
// overrides are synthesised: a write then keeps the user's overrides rather than dropping them.
type AgentHooks struct {
	NormalizeAgents func(raw []byte) []byte // → a JSON array
	NormalizeFlows  func(raw []byte) []byte // → a JSON array
	// LegacyMigrationOverrides turns the old judge / auto_start sections of the parsed file into agent
	// and flow overrides (both JSON arrays; empty once those keys are gone).
	LegacyMigrationOverrides func(parsed []byte) (agents, flows []byte)
	// FeatureLauncherOverrides turns the old slack.* launcher fields and the ire slice into overrides
	// of the five feature-launcher builtins (a JSON array).
	FeatureLauncherOverrides func(parsed []byte) []byte
	// ResolveAgents / ResolveFlows are the effective registries, persisted by PruneLegacy.
	ResolveAgents func(s Settings) []byte
	ResolveFlows  func(s Settings) []byte
}

func rawJSON(v any) []byte {
	if v == undef {
		return nil
	}
	return Stringify(v, "")
}

func parseArray(b []byte) []any {
	if v, err := Parse(b); err == nil {
		if arr, ok := v.([]any); ok {
			return arr
		}
	}
	return []any{}
}

func (h AgentHooks) normalizeAgents(raw any) []any {
	if h.NormalizeAgents != nil {
		return parseArray(h.NormalizeAgents(rawJSON(raw)))
	}
	return passThrough(raw)
}

func (h AgentHooks) normalizeFlows(raw any) []any {
	if h.NormalizeFlows != nil {
		return parseArray(h.NormalizeFlows(rawJSON(raw)))
	}
	return passThrough(raw)
}

func passThrough(raw any) []any {
	if arr, ok := raw.([]any); ok {
		return Clone(arr).([]any)
	}
	return []any{}
}

func (h AgentHooks) legacyOverrides(parsed any) (agents, flows, feature []any) {
	if h.LegacyMigrationOverrides != nil {
		a, f := h.LegacyMigrationOverrides(rawJSON(parsed))
		agents, flows = parseArray(a), parseArray(f)
	}
	if h.FeatureLauncherOverrides != nil {
		feature = parseArray(h.FeatureLauncherOverrides(rawJSON(parsed)))
	}
	return
}
