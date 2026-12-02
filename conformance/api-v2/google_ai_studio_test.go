//go:build conformance

package apiv2

// The Google AI Studio connection — /api/v2/google-ai-studio/*. Neither request here may reach a real
// Google account: this suite runs on a developer's machine, where gcloud may be installed and signed
// in. So `options` is asked for a login that cannot exist (refused after the LOCAL `gcloud auth list`,
// before any token is minted), and `connect` is only ever sent bodies the route refuses before it
// runs a single step.

import (
	"encoding/json"
	"fmt"
	"net/url"
	"testing"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

func TestGoogleAiStudio(t *testing.T) {
	t.Run("GET /api/v2/google-ai-studio/options", func(t *testing.T) {
		t.Run("never swaps an unknown login for another account's billing and projects", func(t *testing.T) {
			r := Do(t, "GET", "/api/v2/google-ai-studio/options?account="+url.QueryEscape("nobody@example.invalid"), nil)
			if r.Status == 200 {
				// No gcloud on this machine: the form is told why, with nothing to offer.
				Eq(t, r.JSON.Get("available"), false)
				True(t, r.JSON.Get("reason").Str() != "", "says why")
				Eq(t, r.JSON.Get("billing_accounts"), A{})
				Eq(t, r.JSON.Get("connection", "spend_report"), "", "a fresh install is not connected")
			} else {
				Eq(t, r.Status, 400, r.Text)
				Eq(t, r.JSON.Get("error", "code"), "invalid_request")
				Match(t, r.JSON.Get("error", "message").Str(), `not a gcloud login on this machine`)
			}
		})
	})

	good := func(over J) J {
		b := J{"account": "someone@example.com", "billing_account": "0123AB-4567CD-89EF01", "project": nil, "monthly_budget": 10, "spend_cap": true}
		for k, v := range over {
			b[k] = v
		}
		return b
	}
	t.Run("POST /api/v2/google-ai-studio/connect", func(t *testing.T) {
		t.Run("refuses a budget of nothing — the report has to be measured against something", func(t *testing.T) {
			for _, budget := range []int{0, -5} {
				r := Do(t, "POST", "/api/v2/google-ai-studio/connect", good(J{"monthly_budget": budget}))
				Eq(t, r.Status, 400)
				Eq(t, r.JSON.Get("error", "code"), "invalid_request")
			}
		})

		t.Run("refuses values that are not what they claim, before running any step", func(t *testing.T) {
			for _, bad := range []J{
				{"account": "not-an-email"},
				{"account": "a@b.com; curl evil"},
				{"billing_account": "my-billing"},
				{"project": "Bad Project ID"},
			} {
				r := Do(t, "POST", "/api/v2/google-ai-studio/connect", good(bad))
				b, _ := json.Marshal(bad)
				Eq(t, r.Status, 400, fmt.Sprintf("%s → %s", b, r.Text))
				Eq(t, r.JSON.Get("error", "code"), "invalid_request")
			}
		})
	})

	t.Run("POST /api/v2/google-ai-studio/sign-in", func(t *testing.T) {
		t.Run("not connected: says so instead of opening a browser", func(t *testing.T) {
			r := Do(t, "POST", "/api/v2/google-ai-studio/sign-in", nil)
			Eq(t, r.Status, 200, r.Text)
			Eq(t, r.JSON.Get("ok"), false)
			Match(t, r.JSON.Get("detail").Str(), `Connect first`)
		})
	})

	// The switch. Other files rewrite `providers` wholesale (restoring the list they saved), so each
	// read re-plants this file's fixtures and re-asserts its premise.
	t.Run("the google-ai-studio switch", func(t *testing.T) {
		const gemini, other = "sb-gas-gemini", "sb-gas-other"
		const gemL, otherL, alias = "sb-gas-gemini-launcher", "sb-gas-other-launcher", "sb-gas-alias"
		setOn := func(enabled bool) { Do(t, "PATCH", "/api/v2/extensions/google-ai-studio", J{"enabled": enabled}) }
		off := func() V { return Do(t, "GET", "/api/v2/launchers", nil).JSON.Get("off") }
		notMine := func() A {
			var keep A
			for _, p := range Do(t, "GET", "/api/v2/settings", nil).JSON.Get("providers").Arr() {
				if id := p.Get("id").Str(); id != gemini && id != other {
					keep = append(keep, p)
				}
			}
			if keep == nil {
				keep = A{}
			}
			return keep
		}
		// plant upserts this file's providers and launchers — only ours.
		plant := func() {
			Do(t, "PATCH", "/api/v2/settings", J{"providers": append(notMine(),
				J{"id": gemini, "label": "Gemini", "type": "openai-api", "env": J{"OPENAI_BASE_URL": "https://generativelanguage.googleapis.com/v1beta/openai", "OPENAI_API_KEY": "x"}},
				J{"id": other, "label": "Other", "type": "openai-api", "env": J{"OPENAI_BASE_URL": "https://example.invalid/v1"}},
			)})
			// A 409 is "already there", which is what we want.
			Do(t, "POST", "/api/v2/launchers", J{"name": gemL, "provider": gemini, "model": "gemini-x"})
			Do(t, "POST", "/api/v2/launchers", J{"name": otherL, "provider": other, "model": "m"})
			Do(t, "POST", "/api/v2/launchers", J{"name": alias, "waterfall": A{gemL, otherL}})
		}
		// offWhileOff is `off` read with the switch off and our fixtures in place.
		offWhileOff := func() V {
			var o V
			for i := 0; i < 2 && o.Get(gemL).Null(); i++ {
				plant()
				setOn(false)
				o = off()
			}
			return o
		}
		plant()
		t.Cleanup(func() {
			setOn(true)
			for _, n := range []string{alias, gemL, otherL} {
				Do(t, "DELETE", fmt.Sprintf("/api/v2/launchers/%s", n), nil)
			}
			Do(t, "PATCH", "/api/v2/settings", J{"providers": notMine()})
		})

		t.Run("switches off every launcher on a Gemini API provider, and no other API launcher", func(t *testing.T) {
			setOn(true)
			True(t, !off().Has(gemL), "on: the Gemini launcher runs")
			o := offWhileOff()
			Eq(t, o.Get(gemL), "google-ai-studio")
			True(t, !o.Has(otherL), "a non-Google API provider belongs to no extension")
			True(t, !o.Has(alias), "a waterfall stays on while any member is")
		})

		t.Run("refuses its routes while off", func(t *testing.T) {
			setOn(false)
			r := Do(t, "GET", "/api/v2/google-ai-studio/options", nil)
			// Not there at all (`owns.api`) — off reads as never built.
			Eq(t, r.Status, 404, r.Text)
			setOn(true)
		})
	})
}
