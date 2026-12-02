//go:build conformance

package conformance_test

// The Waterfall launcher: an alias that spawns the first member whose Claude subscription seat still
// has session usage left. Over the live host: the member list round-trips the settings parse, and a
// task pinned to the alias presents a CONCRETE member in `launcher_resolved` — which is what makes
// the client's swap overlay (and the spawn-time `last_launched_with` gate) fire exactly as a manual
// re-pin does.
//
// The exhaustion half cannot be driven over HTTP: the seat reading is the usage snapshot the host
// builds off the developer's REAL account, and whether one exists yet is a race against the usage
// cron. So this pins only what is account-independent — order ends on a member that has budget (the
// seatless one), and a nested alias is skipped. The seat rules (an api-keyed provider is seatless, an
// unread seat is not exhausted, the 95% threshold, an unpinned task's default alias, the alias coming
// back when the window resets) are internal/agents' TestWaterfallComesBackWhenTheWindowResets.

import (
	"fmt"
	"testing"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

func TestWaterfallLauncher(t *testing.T) {
	const (
		seatProvider = "sb-wf-seat"
		apiProvider  = "sb-wf-api"
		seatLauncher = "sb-wf-subscription"
		apiLauncher  = "sb-wf-gateway"
		alias        = "sb-wf-alias"
		nested       = "sb-wf-nested"
	)
	launcher := func(name string) string { return fmt.Sprintf("/api/v2/launchers/%s", name) }
	pin := func(title string) V {
		task := SeedTask(t, title).Get("id").Int()
		t.Cleanup(func() { Do(t, "DELETE", fmt.Sprintf("/api/v2/tasks/%d", task), nil) })
		return API(t, "PATCH", fmt.Sprintf("/api/v2/tasks/%d", task), J{"launcher_name": alias})
	}

	t.Run("waterfall launcher", func(t *testing.T) {
		saved := Get(t, "/api/v2/settings").Get("providers")
		t.Cleanup(func() {
			for _, n := range []string{alias, nested, seatLauncher, apiLauncher} {
				Do(t, "DELETE", launcher(n), nil)
			}
			API(t, "PATCH", "/api/v2/settings", J{"providers": saved})
		})
		API(t, "PATCH", "/api/v2/settings", J{"providers": append(saved.Raw().([]any),
			// No CLAUDE_CODE_OAUTH_TOKEN → this provider bills the keychain "default" seat, exactly
			// like the real claude-sub provider.
			J{"id": seatProvider, "label": "WF seat", "type": "claude-code", "env": J{}},
			J{"id": apiProvider, "label": "WF gateway", "type": "claude-code",
				"env": J{"ANTHROPIC_BASE_URL": "https://example.invalid", "ANTHROPIC_API_KEY": "x"}},
		)})
		API(t, "POST", "/api/v2/launchers", J{"name": seatLauncher, "provider": seatProvider, "cmd": "claude"})
		API(t, "POST", "/api/v2/launchers", J{"name": apiLauncher, "provider": apiProvider, "cmd": "claude"})

		t.Run("round-trips the ordered member list, and carries NO provider of its own", func(t *testing.T) {
			// Sent with no `provider` at all: an alias carries no credential. `provider` is optional
			// for a waterfall alone.
			created := API(t, "POST", "/api/v2/launchers", J{"name": alias, "waterfall": A{seatLauncher, apiLauncher}})
			Eq(t, created.Get("waterfall"), A{seatLauncher, apiLauncher})
			read := Get(t, launcher(alias))
			Eq(t, read.Get("waterfall"), A{seatLauncher, apiLauncher}, "the member list did not survive the settings parse")
			True(t, !read.Has("provider"), "a provider was force-filled onto an alias — that is the dead credential picker")
		})

		t.Run("drops a provider sent WITH a waterfall rather than keeping a dead one", func(t *testing.T) {
			name := alias + "-converted"
			t.Cleanup(func() { Do(t, "DELETE", launcher(name), nil) })
			API(t, "POST", "/api/v2/launchers", J{"name": name, "provider": seatProvider, "cmd": "claude"})
			// Turning a provider launcher INTO an alias, the way picking "Waterfall" in the dropdown
			// does: the provider it had must not ride along.
			API(t, "PATCH", launcher(name), J{"waterfall": A{apiLauncher}})
			read := Get(t, launcher(name))
			Eq(t, read.Get("waterfall"), A{apiLauncher})
			True(t, !read.Has("provider"), "the stale provider survived the conversion to an alias")
		})

		t.Run("resolves a pinned alias to its first member, never to itself", func(t *testing.T) {
			// The API member FIRST on purpose: it is seatless, so it always has budget and the walk must
			// stop on it whatever the real account reads.
			API(t, "PATCH", launcher(alias), J{"waterfall": A{apiLauncher, seatLauncher}})
			pinned := pin("sb-wf fixture")
			Eq(t, pinned.Get("launcher_name"), alias, "the pin stays the alias — that is what fails over")
			Ne(t, pinned.Get("launcher_resolved"), alias, "launcher_resolved must name a member; the alias would strand the swap overlay")
			Eq(t, pinned.Get("launcher_resolved"), apiLauncher, "a member with budget must end the walk at its own position, not fall through")
		})

		t.Run("skips a member that is itself a waterfall, and walks on to the next", func(t *testing.T) {
			// The one-level-deep rule, and the only FALLTHROUGH this suite can force deterministically.
			API(t, "POST", "/api/v2/launchers", J{"name": nested, "provider": seatProvider, "waterfall": A{seatLauncher}})
			API(t, "PATCH", launcher(alias), J{"waterfall": A{nested, apiLauncher}})
			pinned := pin("sb-wf nested")
			Eq(t, pinned.Get("launcher_resolved"), apiLauncher, "a nested alias must be skipped, not spawned and not followed")
		})
	})
}
