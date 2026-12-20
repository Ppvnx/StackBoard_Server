//go:build conformance

package conformance_test

// agy offers Gemini by default, but a provider or launcher the user points at one of agy's Claude or
// GPT models keeps it (since 34ec7fd: such a step reads the login's own Claude/GPT seat, and a
// waterfall moves on when that quota runs out).

import (
	"fmt"
	"regexp"
	"testing"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

func TestAgyClaudeAndGPTAreKept(t *testing.T) {
	banned := regexp.MustCompile(`(?i)^(claude|gpt)`)
	saved := Get(t, "/api/v2/settings").Get("providers")
	t.Cleanup(func() {
		for _, n := range []string{"sb-agy-sonnet", "sb-agy-gpt"} {
			Do(t, "DELETE", fmt.Sprintf("/api/v2/launchers/%s", n), nil)
		}
		API(t, "PATCH", "/api/v2/settings", J{"providers": saved})
	})

	t.Run("the agy provider offers Gemini by default, and keeps a Claude or GPT model the user names", func(t *testing.T) {
		agy := saved.Find(func(p V) bool { return p.Get("type").Str() == "agy" })
		offersBanned := func(p V) bool {
			return p.Get("models").Some(func(m V) bool { return banned.MatchString(m.Get("id").Str()) })
		}
		True(t, !offersBanned(agy), "the default agy provider offers Gemini only")

		models := append(agy.Get("models").Raw().([]any),
			J{"name": "Claude Sonnet 4.6 (Thinking)", "id": "claude-sonnet-4-6"},
			J{"name": "GPT-OSS 120B (Medium)", "id": "gpt-oss-120b-medium"})
		var providers A
		for _, p := range saved.Arr() {
			if p.Get("id").Is(agy.Get("id")) {
				m := map[string]any{}
				for k, v := range p.Raw().(map[string]any) {
					m[k] = v
				}
				m["models"] = models
				providers = append(providers, m)
			} else {
				providers = append(providers, p)
			}
		}
		API(t, "PATCH", "/api/v2/settings", J{"providers": providers})
		API(t, "POST", "/api/v2/launchers", J{"name": "sb-agy-sonnet", "provider": agy.Get("id"), "cmd": "agy", "model": "claude-sonnet-4-6"})
		API(t, "POST", "/api/v2/launchers", J{"name": "sb-agy-gpt", "provider": agy.Get("id"), "cmd": "agy", "model": "gpt-oss-120b-medium"})

		s := Get(t, "/api/v2/settings")
		True(t, offersBanned(s.Get("providers").ByID(agy.Get("id"))), "the stored list keeps them")
		for n, model := range map[string]string{"sb-agy-sonnet": "claude-sonnet-4-6", "sb-agy-gpt": "gpt-oss-120b-medium"} {
			Eq(t, s.Get("launchers").Find(func(l V) bool { return l.Get("name").Str() == n }).Get("model"), model)
		}
	})
}
