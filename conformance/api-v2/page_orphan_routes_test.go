//go:build conformance

package apiv2

// Seven v2 routes whose only requester used to be the React page tests, deleted with the React UI.
// They are host endpoints the native client still uses, so they keep a home here as pure API
// coverage. A 200 from API() IS the schema assertion. Every request is offline: `github/viewer`
// asserts the CONTRACT, not a login; `slack/emoji` short-circuits on the empty token; the ssh host is
// `nonexistent-host.invalid` (the reserved TLD never resolves, so every probe fails fast on DNS).

import (
	"fmt"
	"testing"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

const orphanSSHHost = "nonexistent-host.invalid"

func TestPageOrphanRoutes(t *testing.T) {
	task := SeedTask(t, "orphan-routes fixture")

	t.Run("routes re-homed from the deleted page tests", func(t *testing.T) {
		t.Run("GET /api/v2/github/viewer answers who gh says you are", func(t *testing.T) {
			viewer := Get(t, "/api/v2/github/viewer")
			Eq(t, viewer.Keys(), A{"login", "logins"})
			login := viewer.Get("login")
			True(t, login.Null() || (login.Type() == "string" && login.Str() != ""), "expected a login or null, got "+login.String())
		})

		t.Run("GET /api/v2/hooks folds the registry, the live command and the disabled list", func(t *testing.T) {
			items := Get(t, "/api/v2/hooks").Get("items")
			True(t, items.Len() > 0, "the hook registry is empty")
			for _, hook := range items.Arr() {
				Eq(t, hook.Get("id").Type(), "string")
				Eq(t, hook.Get("label").Type(), "string")
				True(t, hook.Has("command") && hook.Get("command").Type() == "string", "command is absent, not just blank")
				Eq(t, hook.Get("essential").Type(), "boolean")
				Eq(t, hook.Get("enabled").Type(), "boolean")
			}
		})

		t.Run("GET /api/v2/slack/emoji serves an empty collection with no token", func(t *testing.T) {
			Eq(t, Get(t, "/api/v2/slack/emoji").Get("items"), A{}, "expected no custom emoji on a token-less host")
		})

		t.Run("GET /api/v2/ssh-hosts/{host} answers 200 with ok:false for a host it cannot reach", func(t *testing.T) {
			r := Do(t, "GET", fmt.Sprintf("/api/v2/ssh-hosts/%s", orphanSSHHost), nil)
			Eq(t, r.Status, 200, "an unreachable host is an ANSWER, not a failed request")
			Eq(t, r.JSON.Get("ok"), false)
			Eq(t, r.JSON.Get("error").Type(), "string", "no reason was given for the failure")
			Eq(t, r.JSON.Get("tools"), J{}, "nothing could have been probed on a host that never resolved")
			Eq(t, r.JSON.Get("needs_key"), false, "'could not resolve hostname' is not an auth failure")
		})

		t.Run("POST /api/v2/ssh-hosts/{host}/tools reports what it installed", func(t *testing.T) {
			r := Do(t, "POST", fmt.Sprintf("/api/v2/ssh-hosts/%s/tools", orphanSSHHost), J{})
			Eq(t, r.Status, 200)
			Eq(t, r.JSON.Get("installed"), A{}, "nothing is installable on a host that never resolved")
		})

		t.Run("POST /api/v2/ssh-hosts/{host}/key requires a password and reports the outcome", func(t *testing.T) {
			bad := Do(t, "POST", fmt.Sprintf("/api/v2/ssh-hosts/%s/key", orphanSSHHost), J{})
			Eq(t, bad.Status, 400, "a key install with no password is a bad request")
			Eq(t, bad.JSON.Get("error", "code"), "invalid_request")

			r := Do(t, "POST", fmt.Sprintf("/api/v2/ssh-hosts/%s/key", orphanSSHHost), J{"password": "nope"})
			Eq(t, r.Status, 200, "a refused install is an outcome, not a failed request")
			Eq(t, r.JSON.Get("ok"), false, "a host that cannot resolve accepted a key install")
			Eq(t, r.JSON.Get("error").Type(), "string", "no reason was given for the refusal")
		})

		t.Run("GET /api/v2/tasks/{id}/workspace-paths describes the task's workspaces on disk", func(t *testing.T) {
			items := Get(t, fmt.Sprintf("/api/v2/tasks/%d/workspace-paths", task.Get("id").Int())).Get("items")
			Eq(t, items.Type(), "array", "workspace-paths did not return an items array")
		})
	})
}
