//go:build conformance

package apiv2

// The v2 i18n group: the bundled Language extension's catalog. On by default, set to English, so it
// answers an empty catalog and never calls a model; switched off, the route is withdrawn.

import (
	"testing"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

func TestI18n(t *testing.T) {
	t.Cleanup(func() { Do(t, "PATCH", "/api/v2/extensions/language", J{"enabled": true, "config": J{"language": nil}}) })

	t.Run("answers English with nothing to translate, by default", func(t *testing.T) {
		got := Get(t, "/api/v2/i18n")
		Eq(t, got.Get("locale"), "en")
		Eq(t, got.Get("rtl"), false)
		filled := Do(t, "POST", "/api/v2/i18n", J{"strings": []string{"Board"}}).JSON
		Eq(t, filled.Get("locale"), "en", "English is the source: no model call, no rows")
	})

	t.Run("names the card's language and its direction", func(t *testing.T) {
		Do(t, "PATCH", "/api/v2/extensions/language", J{"config": J{"language": "العربية"}})
		got := Get(t, "/api/v2/i18n")
		Eq(t, got.Get("locale"), "ar")
		Eq(t, got.Get("rtl"), true)
	})

	t.Run("is withdrawn while the extension is off", func(t *testing.T) {
		Do(t, "PATCH", "/api/v2/extensions/language", J{"enabled": false})
		Status(t, Do(t, "GET", "/api/v2/i18n", nil), 404)
	})
}
