//go:build conformance

package conformance_test

// When a quiet fleet says so — the `oneshot` status probe. The outage it exists for is silent by
// construction: every one-shot consumer fails safe and retries on its next cron pass, so a dead
// gateway looks exactly like a quiet board (`gateway.acme.dev` went NXDOMAIN on 2026-10-24 and
// nothing proposed an action item for two days). The THRESHOLD is what the probe is about: one or two
// failures are a flake the in-call retry already covered; three in a row is the gateway, and a
// success resets it.

import (
	"testing"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

// oneshotHealthSeed writes one run row straight to the table: no HTTP route writes an `oneshot_run`,
// and the alternative is billing real model calls to fail.
func oneshotHealthSeed(t *testing.T, ok bool, reason string) {
	t.Helper()
	var r any
	if !ok {
		r = reason
	}
	Exec(t, `INSERT INTO oneshot_run (agent_id, started_at, duration_ms, ok, reason, launcher, model)
	         VALUES ('harness_probe', unixepoch(), 8, ?, ?, 'api-sonnet', 'test-model')`, ok, r)
}

func TestOneshotHealth(t *testing.T) {
	probe := func() V { return Get(t, "/api/v2/status?refresh=oneshot").Get("items").ByID("oneshot") }

	t.Run("the oneshot status probe", func(t *testing.T) {
		t.Run("reads ok until the failures pile up, then names the reason", func(t *testing.T) {
			oneshotHealthSeed(t, true, "")
			Eq(t, probe().Get("ok"), true, "a successful call is not an outage")

			oneshotHealthSeed(t, false, "fetch error: fetch failed")
			oneshotHealthSeed(t, false, "fetch error: fetch failed")
			Eq(t, probe().Get("ok"), true, "two failures are a flake, not the gateway")

			oneshotHealthSeed(t, false, "fetch error: fetch failed")
			down := probe()
			Eq(t, down.Get("ok"), false, "three in a row is the gateway")
			Match(t, down.Get("detail").Str(), `3 consecutive failures`)
			Match(t, down.Get("detail").Str(), `fetch failed`, "the probe must carry WHY")
			True(t, down.Get("hint").Str() != "", "a failing probe without a next step is half a probe")

			oneshotHealthSeed(t, true, "")
			Eq(t, probe().Get("ok"), true, "one answer clears the streak")
		})
	})
}
