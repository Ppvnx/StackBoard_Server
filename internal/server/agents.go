package server

import (
	"bytes"
	"encoding/json"
	"errors"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// The settings store and the agent registry meet here: settings.json's agents/flows are normalised
// by internal/agents (settings cannot import it — agents resolves against settings), and the agents
// routes read and write through the store. Values cross as JSON text; a nil raw is JS undefined.

func agentHooks() settings.AgentHooks {
	return settings.AgentHooks{
		NormalizeAgents: func(raw []byte) []byte { return marshal(agents.NormalizeAgents(decode(raw))) },
		NormalizeFlows:  func(raw []byte) []byte { return marshal(agents.NormalizeFlows(decode(raw))) },
		LegacyMigrationOverrides: func(parsed []byte) ([]byte, []byte) {
			a, f := agents.LegacyMigrationOverrides(decodeObj(parsed))
			return marshal(a), marshal(f)
		},
		FeatureLauncherOverrides: func(parsed []byte) []byte {
			return marshal(agents.FeatureLauncherOverrides(decodeObj(parsed)))
		},
		ResolveAgents: func(s settings.Settings) []byte { return marshal(agents.ResolveAgents(parseAgents(s))) },
		ResolveFlows:  func(s settings.Settings) []byte { return marshal(agents.ResolveFlows(parseAgents(s))) },
	}
}

// agentDeps: the agents routes read getSettings() and write through updateSettings — the merge, not
// PATCH /api/v2/settings' body schema (the TS routes call updateSettings directly).
func agentDeps(store *settings.Store) agents.Deps {
	return agents.Deps{
		Settings: func() ([]byte, error) {
			cur, err := store.Current()
			if err != nil {
				return nil, err
			}
			return settings.Stringify(cur.Doc(), ""), nil
		},
		Patch: func(patch json.RawMessage) error {
			v, err := settings.Parse(patch)
			if err != nil {
				return err
			}
			obj, ok := v.(*settings.Obj)
			if !ok {
				return errors.New("settings patch is not an object")
			}
			_, err = store.Update(obj)
			return err
		},
	}
}

func parseAgents(s settings.Settings) *agents.Settings {
	as, err := agents.ParseSettings(settings.Stringify(s.Doc(), ""))
	if err != nil { // a document settings itself produced: cannot fail to decode
		return &agents.Settings{}
	}
	return as
}

func decode(raw []byte) any {
	var v any
	if raw != nil {
		_ = json.Unmarshal(raw, &v)
	}
	return v
}

func decodeObj(raw []byte) map[string]any {
	m, _ := decode(raw).(map[string]any)
	return m
}

// marshal writes JSON without HTML escaping (prompts hold <, > and &).
func marshal(v any) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return []byte("[]")
	}
	return bytes.TrimSpace(b.Bytes())
}
