//go:build conformance

package apiv2

// The worked endpoint for the /api/v2 kit (M0-F6, D6): GET /api/v2/version.
//
// The end-to-end half of the card — the static conventions checks live in internal/api. A 200 here
// is not just "the route answered": the route wrapper validated the real payload against its
// declared schema before shipping it, and a mismatch would have been a 500. The assertions below
// then check that what arrived is domain data.

import (
	"math"
	"regexp"
	"testing"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

// versionPresentation is the presentation check's pattern, applied to a LIVE payload's keys.
var versionPresentation = regexp.MustCompile(`(?i)display|formatted|_html|_text`)

func TestVersion(t *testing.T) {
	t.Run("GET /api/v2/version", func(t *testing.T) {
		res := Do(t, "GET", "/api/v2/version", nil)
		body := res.JSON

		t.Run("validates against its declared schema", func(t *testing.T) {
			// A payload that missed its schema would come back 500 from the wrapper, carrying the
			// failing paths — so surface them if that happens.
			Eq(t, res.Status, 200, "expected 200, got %d: %s", res.Status, res.Text)
		})

		t.Run("returns exactly the declared fields", func(t *testing.T) {
			// The schema strips what it does not declare, so the response can only ever carry the
			// documented surface — no stray internals leak through.
			Eq(t, body.Keys(), A{"behind", "comparable", "upstream"})
		})

		t.Run("returns the upstream comparison as domain facts", func(t *testing.T) {
			behind := body.Get("behind")
			True(t, behind.Type() == "number" && behind.Num() == math.Trunc(behind.Num()) && behind.Num() >= 0,
				"behind should be a non-negative integer, got %s", behind)
			Eq(t, body.Get("upstream").Type(), "string")
			True(t, body.Get("upstream").Len() > 0)
			Eq(t, body.Get("comparable").Type(), "boolean")
		})

		t.Run("omits `available` — the client computes it from `behind`", func(t *testing.T) {
			True(t, !body.Has("available"),
				"`available` is exactly `behind > 0`; a derivable flag is presentation, not domain data")
		})

		t.Run("carries no presentation-shaped field", func(t *testing.T) {
			bad := []string{}
			for _, k := range body.Keys() {
				if versionPresentation.MatchString(k) {
					bad = append(bad, k)
				}
			}
			Eq(t, bad, A{}, "presentation-shaped key(s) on a live v2 payload")
		})

		t.Run("is the only /api/version — the legacy route is retired", func(t *testing.T) {
			// M1-F22 deleted it, and `available` went with it: a client computes `behind > 0` for itself.
			Eq(t, Do(t, "GET", "/api/version", nil).Status, 404)
		})
	})
}
