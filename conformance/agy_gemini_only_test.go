//go:build conformance

package conformance_test

// agy runs Gemini only: its Claude and GPT models drain the subscription's shared Claude/GPT quota.
// A stored agy provider or launcher that still names one loses it.

import (
	"fmt"
	"regexp"
	"testing"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

func TestAgyGeminiOnly(t *testing.T) {
	banned := regexp.MustCompile(`(?i)^(claude|gpt)`)
	saved := Get(t, "/api/v2/settings").Get("providers")
	t.Cleanup(func() {
		for _, n := range []string{"sb-agy-sonnet", "sb-agy-gpt"} {
			Do(t, "DELETE", fmt.Sprintf("/api/v2/launchers/%s", n), nil)
		}
		API(t, "PATCH", "/api/v2/settings", J{"providers": saved})
	})

	t.Run("the agy provider offers no Claude or GPT, even when the stored list or a launcher names one", func(t *testing.T) {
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
		True(t, !offersBanned(s.Get("providers").ByID(agy.Get("id"))))
		for _, n := range []string{"sb-agy-sonnet", "sb-agy-gpt"} {
			Eq(t, s.Get("launchers").Find(func(l V) bool { return l.Get("name").Str() == n }).Get("model"), "gemini-3.8-flash-high")
		}
	})
}
