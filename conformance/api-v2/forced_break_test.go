//go:build conformance

package apiv2

// The v2 forced_break group: the Forced Break extension's clock. The extension is
// `default_enabled: false`, so the route 404s until this file switches it on — with a 60 ms work
// stretch, so a break comes due inside the test, and a minute-long break, so the "a whole break with
// no input counts as one" rule never fires between two reads here. The suite host reads no keyboard
// (STACKBOARD_FORCED_BREAK_HID=0), so the only input is what a client reports; an `end_break`
// outside a break is a bare tap — input that, unlike `typing`, holds no due break.

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

func forcedBreakPatch(t *testing.T, body J) {
	t.Helper()
	Do(t, "PATCH", "/api/v2/extensions/forced-break", body)
}

func forcedBreakGet(t *testing.T) V { t.Helper(); return Get(t, "/api/v2/forced-break") }

func forcedBreakPost(t *testing.T, event string) V {
	t.Helper()
	return Do(t, "POST", "/api/v2/forced-break", J{"event": event}).JSON
}

func TestForcedBreak(t *testing.T) {
	t.Cleanup(func() {
		forcedBreakPatch(t, J{"enabled": false, "config": J{"work_minutes": nil, "break_minutes": nil}})
	})

	t.Run("/api/v2/forced-break", func(t *testing.T) {
		t.Run("is withdrawn while the extension is off, which is its default", func(t *testing.T) {
			Status(t, Do(t, "GET", "/api/v2/forced-break", nil), 404)
		})

		t.Run("waits for the first input, starts a due break, ends it on end_break, and holds one while typing", func(t *testing.T) {
			forcedBreakPatch(t, J{"enabled": true, "config": J{"work_minutes": 0.001, "break_minutes": 1}})

			first := forcedBreakGet(t)
			Eq(t, first.Get("work_ms"), 60)
			Eq(t, first.Get("break_ms"), 60_000)
			Eq(t, first.Get("on_break"), false)
			Eq(t, first.Get("idle"), true, "nobody has touched anything, so the timer waits")
			time.Sleep(100 * time.Millisecond)
			still := forcedBreakGet(t)
			Eq(t, still.Get("idle"), true)
			Eq(t, still.Get("elapsed_ms"), 0, "an open window is not work")

			tapped := forcedBreakPost(t, "end_break")
			Eq(t, tapped.Get("idle"), false, "the first input starts the stretch")
			time.Sleep(100 * time.Millisecond)
			due := forcedBreakGet(t)
			Eq(t, due.Get("on_break"), true, "past work_ms with no typing and no call, the break starts")
			Eq(t, due.Get("held"), nil)
			True(t, due.Get("break_left_ms").Num() > 0 && due.Get("break_left_ms").Num() <= 60_000)

			ended := forcedBreakPost(t, "end_break")
			Eq(t, ended.Get("on_break"), false, "the click-through ends the break")
			True(t, ended.Get("elapsed_ms").Num() < 60, "and starts a fresh work stretch")

			time.Sleep(100 * time.Millisecond)
			held := forcedBreakPost(t, "typing")
			Eq(t, held.Get("on_break"), false, "a keystroke in the last 10 s holds a due break")
			Eq(t, held.Get("held"), "typing")
			True(t, held.Get("elapsed_ms").Num() >= 60, "the timer runs on past work_ms while held")
		})

		t.Run("goes idle, the timer back to zero, after a break's length with no input", func(t *testing.T) {
			forcedBreakPatch(t, J{"config": J{"work_minutes": 1, "break_minutes": 0.005}})
			working := forcedBreakPost(t, "typing")
			Eq(t, working.Get("idle"), false)

			time.Sleep(400 * time.Millisecond)
			idle := forcedBreakGet(t)
			Eq(t, idle.Get("idle"), true, "300 ms untouched is the break")
			Eq(t, idle.Get("elapsed_ms"), 0)
			Eq(t, idle.Get("on_break"), false, "and it is taken, not locked")

			back := forcedBreakPost(t, "typing")
			Eq(t, back.Get("idle"), false)
			True(t, back.Get("elapsed_ms").Num() < 300, "a fresh stretch from the next keystroke")
		})

		// The manifest's `default` is what the Extensions page shows before a save, and the host keeps
		// its own fallback; the two must agree.
		t.Run("falls back to the manifest's defaults when nothing is saved", func(t *testing.T) {
			b, err := os.ReadFile(filepath.Join(RepoRoot(), "extensions", "forced-break", "stackboard-extension.json"))
			if err != nil {
				t.Fatal(err)
			}
			manifest := Parse(b)
			dflt := func(path string) float64 {
				return manifest.Get("settings").Find(func(f V) bool { return f.Get("path").Str() == path }).Get("default").Num()
			}
			forcedBreakPatch(t, J{"config": J{"work_minutes": nil, "break_minutes": nil}})
			clock := forcedBreakGet(t)
			Eq(t, clock.Get("work_ms"), dflt("work_minutes")*60_000)
			Eq(t, clock.Get("break_ms"), dflt("break_minutes")*60_000)

			ext := Get(t, "/api/v2/extensions").Get("items").ByID("forced-break")
			var got []A
			for _, f := range ext.Get("settings").Arr() {
				got = append(got, A{f.Get("path"), f.Get("default")})
			}
			Eq(t, got, []A{{"work_minutes", 30}, {"break_minutes", 5}}, "the Extensions page's form is handed 30 and 5")
		})

		t.Run("refuses an unknown event", func(t *testing.T) {
			Status(t, Do(t, "POST", "/api/v2/forced-break", J{"event": "nap"}), 400)
		})
	})
}
