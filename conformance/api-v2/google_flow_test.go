//go:build conformance

package apiv2

// The v2 google_flow group: the Google Flow extension's Sign in button and the `generate_image`
// tool's host half.
//
// Both drive gflow-cli, which opens Chrome on the machine running the host, so the harness pins
// STACKBOARD_GFLOW to a file that is not there (conformance/host.go) and every POST here answers
// before anything opens.

import (
	"testing"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

func TestGoogleFlow(t *testing.T) {
	t.Run("POST /api/v2/google-flow/login", func(t *testing.T) {
		t.Run("without gflow-cli, fails the step and installs nothing (the binary is pinned)", func(t *testing.T) {
			r := Do(t, "POST", "/api/v2/google-flow/login", nil)
			Status(t, r, 200)
			Eq(t, r.JSON.Get("ok"), false)
			Match(t, r.JSON.Get("detail").Str(), `not installed`)
		})

		t.Run("is what the google-flow extension's setup step calls, and the step gates it", func(t *testing.T) {
			flow := Get(t, "/api/v2/extensions").Get("items").ByID("google-flow")
			True(t, !flow.Null(), "google-flow is a bundled extension")
			Eq(t, flow.Get("setup", "action", "path"), "/api/v2/google-flow/login")
			Eq(t, flow.Get("setup", "action", "method"), "POST")
			Eq(t, flow.Get("enabled"), false, "never signed in = off")
			Eq(t, flow.Get("setup_pending"), true)
		})
	})

	t.Run("POST /api/v2/google-flow/images", func(t *testing.T) {
		t.Run("while the extension is off, refuses without running gflow", func(t *testing.T) {
			r := Do(t, "POST", "/api/v2/google-flow/images", J{"prompt": "a red apple", "cwd": "/tmp"})
			Status(t, r, 200)
			Eq(t, J{"ok": r.JSON.Get("ok"), "path": r.JSON.Get("path")}, J{"ok": false, "path": nil})
			Match(t, r.JSON.Get("detail").Str(), `extension is off`)
		})

		t.Run("rejects a body with no prompt", func(t *testing.T) {
			Status(t, Do(t, "POST", "/api/v2/google-flow/images", J{"prompt": "", "cwd": "/tmp"}), 400)
		})
	})
}
