//go:build conformance

package apiv2

// The Google Meet copilot routes on the harness host. The harness has no API-key launcher, so the
// suggester answers an error and `suggestions` stays empty — asserted as such. What IS pinned is the
// ingest contract the Chrome extension relies on: a heartbeat starts a call, a re-sent block id
// replaces its text, the code is validated before it names a file, and the transcript lands on disk.

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

const meetCode = "abc-defg-hij"

// meetDir is STACKBOARD_MEET_DIR, set by the harness beside the DB.
func meetDir() string { return filepath.Join(filepath.Dir(H.DBPath), "meet") }

func meetPost(t *testing.T, body J) V {
	t.Helper()
	body["code"] = meetCode
	return API(t, "POST", "/api/v2/meet/transcript", body)
}

func meetIsInt(v V) bool { return v.Type() == "number" && v.Num() == float64(v.Int()) }

func TestMeet(t *testing.T) {
	t.Run("meet", func(t *testing.T) {
		t.Run("the extension is unseen until it says hello", func(t *testing.T) {
			before := Get(t, "/api/v2/meet")
			// A caption batch is a hello too, and another file on this host posts one — so "unseen"
			// holds only when nothing captioned first; the stamp moving forward holds always.
			True(t, before.Get("extension_seen_at").Null() || meetIsInt(before.Get("extension_seen_at")))
			True(t, strings.HasSuffix(before.Get("extension_path").Str(), "chrome-extension"))
			Eq(t, API(t, "POST", "/api/v2/meet/extension", nil), J{"ok": true})
			after := Get(t, "/api/v2/meet")
			True(t, meetIsInt(after.Get("extension_seen_at")))
			True(t, after.Get("extension_seen_at").Num() >= before.Get("extension_seen_at").Num())
			_, err := os.Stat(filepath.Join(meetDir(), "extension.json"))
			True(t, err == nil, "extension.json written")
		})

		t.Run("the app's auto-start verdict rides the meet state and survives in the marker", func(t *testing.T) {
			True(t, Get(t, "/api/v2/meet").Get("autostart").Null(), "null until the pet has reported")
			post := func(body J) V { return API(t, "POST", "/api/v2/meet/autostart", body) }
			Eq(t, post(J{"ok": false, "hint": "needs the Chrome switch"}), J{"ok": true})
			v := Get(t, "/api/v2/meet").Get("autostart")
			Eq(t, v.Get("ok"), false)
			Eq(t, v.Get("hint"), "needs the Chrome switch")
			True(t, meetIsInt(v.Get("at")))
			// ok drops any hint, and the verdict is persisted beside the hello.
			post(J{"ok": true, "hint": "stale"})
			v = Get(t, "/api/v2/meet").Get("autostart")
			Eq(t, v.Get("ok"), true)
			Eq(t, v.Get("hint"), nil)
			b, err := os.ReadFile(filepath.Join(meetDir(), "extension.json"))
			if err != nil {
				t.Fatal(err)
			}
			marker := Parse(b)
			Eq(t, marker.Get("autostart", "ok"), true)
			True(t, meetIsInt(marker.Get("seen_at")), "the hello is kept, not clobbered")
		})

		t.Run("a heartbeat starts the call", func(t *testing.T) {
			Eq(t, meetPost(t, J{"lines": A{}}), J{"ok": true, "pending": A{}})
			state := Get(t, "/api/v2/meet")
			Eq(t, state.Get("in_call"), true)
			Eq(t, state.Get("code"), meetCode)
			Eq(t, state.Get("title"), nil, "an unnamed call is shown by its code alone")
			Eq(t, state.Get("lines"), A{})
			Eq(t, state.Get("suggestions"), A{})
			Eq(t, state.Get("suggestion_history"), A{})
		})

		t.Run("de-doubles the title Meet's heading hands over, and the code is unnamed", func(t *testing.T) {
			post := func(title string) { meetPost(t, J{"lines": A{}, "title": title}) }
			// An unnamed room doubles its CODE in that heading.
			post(meetCode + meetCode)
			Eq(t, Get(t, "/api/v2/meet").Get("title"), nil, "the code alone is an unnamed call")
			// Meet's level-1 heading carries a measuring clone of the name beside the name.
			post("B2B Program UpdatesB2B Program Updates")
			Eq(t, Get(t, "/api/v2/meet").Get("title"), "B2B Program Updates")
			// A name that is genuinely two of something is not a doubled one.
			post("Sync Sync")
			Eq(t, Get(t, "/api/v2/meet").Get("title"), "Sync Sync")
		})

		t.Run("a re-sent block id replaces its text instead of duplicating it", func(t *testing.T) {
			meetPost(t, J{"lines": A{J{"id": "b1", "speaker": "Alice", "text": "we should ship the"}}})
			ack := meetPost(t, J{"lines": A{
				J{"id": "b1", "speaker": "Alice", "text": "we should ship the extension today"},
				J{"id": "b2", "speaker": "Bob", "text": "agreed"},
			}})
			// The ack's `pending` is the host's dirty set. No copilot here, so both stay pending.
			Eq(t, ack, J{"ok": true, "pending": A{"b1", "b2"}})
			state := Get(t, "/api/v2/meet")
			lines := state.Get("lines")
			var got []A
			for _, l := range lines.Arr() {
				got = append(got, A{l.Get("id"), l.Get("speaker"), l.Get("text")})
			}
			Eq(t, got, []A{{"b1", "Alice", "we should ship the extension today"}, {"b2", "Bob", "agreed"}})
			for _, l := range lines.Arr() {
				True(t, meetIsInt(l.Get("at")))
				// Nothing has been handed to a copilot, so every line is unprocessed.
				Eq(t, l.Get("sent"), false)
			}

			// The meeting is an INSTANCE on record: listed live, readable whole by id.
			id := state.Get("id").Str()
			Match(t, id, `^`+meetCode+`-\d{4}-\d{2}-\d{2}T\d{2}-\d{2}-\d{2}$`)
			listed := Get(t, "/api/v2/meet/meetings").Get("items").ByID(id)
			True(t, !listed.Null(), "the live call is in the list")
			Eq(t, listed.Get("live"), true)
			Eq(t, listed.Get("line_count"), 2)
			whole := Get(t, fmt.Sprintf("/api/v2/meet/meetings/%s", id))
			Eq(t, whole.Get("lines"), lines)
			Eq(t, whole.Get("live"), true)
			Status(t, Do(t, "GET", fmt.Sprintf("/api/v2/meet/meetings/%s-2000-01-01T00-00-00", meetCode), nil), 404)

			// The transcript file is the deliverable: written whole on every ingest.
			var files []string
			entries, _ := os.ReadDir(meetDir())
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), meetCode) && strings.HasSuffix(e.Name(), ".md") {
					files = append(files, e.Name())
				}
			}
			Eq(t, len(files), 1, "expected one transcript under %s", meetDir())
			md, _ := os.ReadFile(filepath.Join(meetDir(), files[0]))
			Match(t, string(md), `\*\*Alice\*\*: we should ship the extension today\n\*\*Bob\*\*: agreed`)
		})

		t.Run("`analyze` (the Meet page's Analyze now button) is accepted and inert without a copilot", func(t *testing.T) {
			ack := meetPost(t, J{"lines": A{}, "analyze": true})
			Eq(t, ack, J{"ok": true, "pending": A{"b1", "b2"}})
			Eq(t, Get(t, "/api/v2/meet").Get("in_call"), true)
		})

		t.Run("carries the room's name, the code with it", func(t *testing.T) {
			meetPost(t, J{"title": "Weekly sync", "lines": A{J{"id": "b3", "speaker": "Alice", "text": "and that is the plan"}}})
			state := Get(t, "/api/v2/meet")
			Eq(t, state.Get("title"), "Weekly sync")
			id := state.Get("id").Str()
			Eq(t, Get(t, "/api/v2/meet/meetings").Get("items").ByID(id).Get("title"), "Weekly sync")
			Eq(t, Get(t, fmt.Sprintf("/api/v2/meet/meetings/%s", id)).Get("title"), "Weekly sync")
			md, _ := os.ReadFile(filepath.Join(meetDir(), id+".md"))
			Match(t, string(md), `^# Meet Weekly sync \(`+meetCode+`\)`)
		})

		t.Run("folds a second script's copy of a caption onto the first, refinements included", func(t *testing.T) {
			meetPost(t, J{"lines": A{J{"id": "x1", "speaker": "Carol", "text": "let's move the"}}})
			meetPost(t, J{"lines": A{J{"id": "y1", "speaker": "Carol", "text": "let's move the"}}})         // the twin
			meetPost(t, J{"lines": A{J{"id": "y1", "speaker": "Carol", "text": "let's move the standup"}}}) // refined via the twin's id
			var carol []A
			for _, l := range Get(t, "/api/v2/meet").Get("lines").Arr() {
				if l.Get("speaker").Str() == "Carol" {
					carol = append(carol, A{l.Get("id"), l.Get("text")})
				}
			}
			Eq(t, carol, []A{{"x1", "let's move the standup"}})
		})

		t.Run("a `left` ends the call at once, and never starts one", func(t *testing.T) {
			Eq(t, Get(t, "/api/v2/meet").Get("in_call"), true)
			meetPost(t, J{"lines": A{}, "left": true})
			ended := Get(t, "/api/v2/meet")
			Eq(t, ended.Get("in_call"), false)
			rec := Get(t, "/api/v2/meet/meetings").Get("items").ByID(ended.Get("id"))
			True(t, meetIsInt(rec.Get("ended_at")), "the record says when")
			// A stray `left` for a room with no live call is not a join.
			meetPost(t, J{"lines": A{}, "left": true})
			Eq(t, Get(t, "/api/v2/meet").Get("in_call"), false)
			// The next heartbeat is a NEW instance of the room, not the old one revived.
			meetPost(t, J{"lines": A{}})
			again := Get(t, "/api/v2/meet")
			Eq(t, again.Get("in_call"), true)
			Ne(t, again.Get("id"), ended.Get("id"))
		})

		t.Run("answers the bookmarklet's CORS + private-network preflight, for Meet only", func(t *testing.T) {
			preflight := func(origin string) Res {
				return Do(t, "OPTIONS", "/api/v2/meet/transcript", nil, "origin", origin,
					"access-control-request-method", "POST", "access-control-request-headers", "content-type",
					"access-control-request-private-network", "true")
			}
			meet := preflight("https://meet.google.com")
			Eq(t, meet.Status, 204)
			Eq(t, meet.Header.Get("access-control-allow-origin"), "https://meet.google.com")
			Eq(t, meet.Header.Get("access-control-allow-private-network"), "true")
			Match(t, meet.Header.Get("access-control-allow-headers"), `content-type`)
			Eq(t, preflight("https://evil.example").Status, 403)

			// The real response carries the origin back too, or the browser drops it.
			res := Do(t, "POST", "/api/v2/meet/extension", nil, "origin", "https://meet.google.com")
			Eq(t, res.Status, 200)
			Eq(t, res.Header.Get("access-control-allow-origin"), "https://meet.google.com")
			// And a same-origin caller sees no CORS header at all.
			plain := Do(t, "POST", "/api/v2/meet/extension", nil)
			_, has := plain.Header["Access-Control-Allow-Origin"]
			True(t, !has, "no CORS header for a same-origin caller")
		})

		t.Run("serves the caption script with this host baked in, for the loader bookmarklet", func(t *testing.T) {
			res := Do(t, "GET", "/api/v2/meet/script", nil, "origin", "https://meet.google.com")
			Eq(t, res.Status, 200)
			Match(t, res.Header.Get("content-type"), `javascript`)
			Eq(t, res.Header.Get("access-control-allow-origin"), "https://meet.google.com")
			// The origin baked in is `http://localhost:<port>` whatever name the caller used — the one
			// the loader bookmarklet fetches from, so the two agree.
			origin := fmt.Sprintf("http://localhost:%d", H.Port)
			m := regexp.MustCompile(`const HOST = '([^']*)'`).FindStringSubmatch(res.Text)
			True(t, m != nil, "no HOST constant in the served script")
			Eq(t, m[1], origin, "__HOST__ is replaced with the request's origin")
			// Byte-for-byte the shipped file, bar the substitution.
			file, err := os.ReadFile(filepath.Join(RepoRoot(), "assets", "meet", "meet-content.js"))
			if err != nil {
				t.Fatal(err)
			}
			True(t, res.Text == strings.ReplaceAll(string(file), "__HOST__", origin), "the served script is not assets/meet/meet-content.js")
		})

		t.Run("has its knobs under settings.meet, edited from the page", func(t *testing.T) {
			before := Get(t, "/api/v2/settings")
			Eq(t, before.Get("meet"), J{"enabled": true, "suggest_every_sec": 20, "repo_ids": A{}, "max_suggestion_chars": 80})
			next := J{"enabled": false, "suggest_every_sec": 45, "repo_ids": A{7}, "max_suggestion_chars": 120}
			patched := API(t, "PATCH", "/api/v2/settings", J{"meet": next})
			Eq(t, patched.Get("meet"), next)
			Eq(t, Get(t, "/api/v2/settings").Get("meet"), patched.Get("meet"))
			// Back to the defaults so nothing else in the suite sees them.
			API(t, "PATCH", "/api/v2/settings", J{"meet": before.Get("meet")})
		})

		t.Run("accepts suggestions only from the current call's own meeting agent", func(t *testing.T) {
			// No repo is chosen on the harness, so no agent was spawned for this call.
			Eq(t, Get(t, "/api/v2/meet").Get("agent_task_id"), nil)
			Status(t, Do(t, "POST", "/api/v2/meet/suggestions?run=999999", J{"questions": A{J{"text": "anything", "why": "a test"}}}), 400)
		})

		t.Run("rejects a code that is not a Meet code", func(t *testing.T) {
			Status(t, Do(t, "POST", "/api/v2/meet/transcript", J{"code": "../etc", "lines": A{}}), 400)
		})
	})
}
