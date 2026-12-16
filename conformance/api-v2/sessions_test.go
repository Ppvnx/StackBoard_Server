//go:build conformance

package apiv2

// The v2 session resources (M0-F11, D8 + D12): terminals, aux-sessions and chats.
//
// End-to-end against the isolated host, which is what makes these assertions worth anything: the host
// validates every response against its declared schema before shipping it, so a 200 here means the
// live payload satisfied the schema — a drift between the schema and what the route returns is a 500,
// not a quietly wrong body.
//
// Determinism, and what it costs:
//   - a terminal and a 'shell' aux session spawn the user's LOGIN SHELL, which is local, offline and
//     exits on `exit`. Both are used, and the message round-trip is asserted by sending `exit` and
//     watching the session die — bytes that never reached the PTY cannot do that.
//   - a CHAT spawns a real `claude`: network, a seat, and no determinism at all. That family is
//     covered on its reads and its error paths only, deliberately.

import (
	"bytes"
	"fmt"
	"mime/multipart"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

// The full declared surface of each resource — pinned so a field cannot appear on the wire without
// this test being updated to say why.
var (
	sessionsTerminalKeys = A{"cwd", "id", "repo_id", "repo_name", "started_at", "task_id", "title"}
	sessionsChatKeys     = A{"agent", "claude_session_id", "cwd", "id", "last_user_prompt", "launcher_name",
		"repo_id", "repo_name", "started_at", "task_id", "title"}
	sessionsAuxKeys = A{"activity", "claude_session_id", "crashed", "created_at", "cwd", "ended_at", "id", "kind",
		"label", "last_user_prompt", "launcher_name", "live", "remote_host", "status", "task_id"}
)

// sessionsWait bounds a PTY dying: it dies when it dies, so it is polled for, never slept on.
const sessionsWait = 30 * time.Second

// sessionsOK is a 200, or a failure that says what came back instead.
func sessionsOK(t *testing.T, method, path string, body any) V {
	t.Helper()
	r := Do(t, method, path, body)
	Status(t, r, 200, fmt.Sprintf("%s %s", method, path))
	return r.JSON
}

// sessionsUpload is a multipart POST of one file under the form field `file` ("" filename = an
// empty form) — the upload routes read the form themselves.
func sessionsUpload(t *testing.T, path, filename, contents string) Res {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if filename != "" {
		w, err := mw.CreateFormFile("file", filename)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(contents))
	}
	_ = mw.Close()
	return Do(t, "POST", path, buf.Bytes(), "content-type", mw.FormDataContentType())
}

func sessionsRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func sessionsTerminals(t *testing.T) V {
	t.Helper()
	return sessionsOK(t, "GET", "/api/v2/terminals", nil).Get("items")
}

func sessionsParked(t *testing.T, id int64) bool {
	t.Helper()
	row := sessionsOK(t, "GET", fmt.Sprintf("/api/v2/aux-sessions/%d", id), nil)
	return row.Get("status").Str() == "stopped" && !row.Get("live").Bool()
}

func TestSessions(t *testing.T) {
	t.Run("api/v2 sessions", func(t *testing.T) {
		repo := SeedRepo(t, "")
		task := SeedTask(t, "M0-F11 sessions fixture", repo.Get("id").Int())
		taskID := task.Get("id").Int()

		// ── terminals ──

		t.Run("terminals", func(t *testing.T) {
			t.Run("creates a free-standing terminal, lists it, and stops it", func(t *testing.T) {
				created := sessionsOK(t, "POST", "/api/v2/terminals", J{"repo_id": repo.Get("id"), "title": "Harness 1"})
				Eq(t, created.Keys(), sessionsTerminalKeys)
				Eq(t, created.Get("repo_id"), repo.Get("id"))
				Eq(t, created.Get("repo_name"), repo.Get("name"))
				Eq(t, created.Get("cwd"), repo.Get("path"))
				Eq(t, created.Get("task_id"), nil, "a repo_id terminal is not a task pane")
				Eq(t, created.Get("title"), "Harness 1")
				True(t, created.Get("started_at").Num() > 1_700_000_000_000, "started_at is epoch MILLISECONDS")

				Eq(t, sessionsTerminals(t).ByID(created.Get("id")), created, "the collection and the create answer the same facts")

				id := created.Get("id").Int()
				Eq(t, sessionsOK(t, "POST", fmt.Sprintf("/api/v2/terminals/%d/stop", id), nil), J{"ok": true})
				Until(t, "the stopped terminal to leave the collection", sessionsWait, func() bool {
					return sessionsTerminals(t).ByID(id).Null()
				})

				// Unlike the legacy route's `{ ok: false }` with a 200.
				gone := Do(t, "POST", fmt.Sprintf("/api/v2/terminals/%d/stop", id), nil)
				Eq(t, gone.Status, 404)
				Eq(t, gone.JSON.Get("error", "code"), "not_found")
			})

			t.Run("delivers a whole message into the shell", func(t *testing.T) {
				id := sessionsOK(t, "POST", "/api/v2/terminals", J{"repo_id": repo.Get("id")}).Get("id").Int()
				Eq(t, sessionsOK(t, "POST", fmt.Sprintf("/api/v2/terminals/%d/messages", id), J{"text": "exit"}), J{"ok": true})
				// The shell acting on the message is the proof it arrived — an ok that wrote nowhere
				// could not end the session.
				Until(t, "the shell to exit on the delivered message", sessionsWait, func() bool {
					return sessionsTerminals(t).ByID(id).Null()
				})
			})

			t.Run("opens a terminal in a task's workspace and filters by task", func(t *testing.T) {
				pane := sessionsOK(t, "POST", "/api/v2/terminals", J{"task_id": taskID})
				id := pane.Get("id").Int()
				Eq(t, pane.Get("task_id"), taskID)
				Eq(t, pane.Get("cwd"), repo.Get("path"), "the fixture task runs in the repo root, no worktree")

				var scoped A
				for _, s := range sessionsOK(t, "GET", fmt.Sprintf("/api/v2/terminals?task_id=%d", taskID), nil).Get("items").Arr() {
					scoped = append(scoped, s.Get("id"))
				}
				Eq(t, scoped, A{id}, "?task_id= returns that task's panes and nothing else")
				// The whole collection carries both kinds; the legacy route's no-param case returned
				// only the free-standing ones, which v2 leaves to the client.
				True(t, !sessionsTerminals(t).ByID(id).Null(), "an unfiltered list includes task panes")

				sessionsOK(t, "POST", fmt.Sprintf("/api/v2/terminals/%d/stop", id), nil)
				Until(t, "the task pane to stop", sessionsWait, func() bool { return sessionsTerminals(t).ByID(id).Null() })
			})

			t.Run("rejects a create with neither repo_id nor task_id", func(t *testing.T) {
				r := Do(t, "POST", "/api/v2/terminals", J{})
				Eq(t, r.Status, 400)
				Eq(t, r.JSON.Get("error", "code"), "invalid_request")
			})

			t.Run("rejects a non-integer id in the path", func(t *testing.T) {
				r := Do(t, "POST", "/api/v2/terminals/abc/stop", nil)
				Eq(t, r.Status, 400)
				Eq(t, r.JSON.Get("error", "code"), "invalid_request")
			})

			t.Run("rejects a resize that is not a pair of dimensions", func(t *testing.T) {
				r := Do(t, "POST", "/api/v2/terminals/1/resize", J{"cols": "wide"})
				Eq(t, r.Status, 400)
				Eq(t, r.JSON.Get("error", "code"), "invalid_request")
				Eq(t, r.JSON.Get("error", "details").Type(), "array", "zod issues ride along as details")
			})
		})

		// ── aux sessions ──

		t.Run("aux-sessions", func(t *testing.T) {
			var aux V
			var auxID int64

			// `task_id` was REQUIRED here until M1-F7 needed the whole board's panes for the Sessions
			// tab; it filters now (docs/api_v2/sessions.md § M1 gap fixes).
			t.Run("lists every task's panes when task_id is omitted", func(t *testing.T) {
				r := Do(t, "GET", "/api/v2/aux-sessions", nil)
				Eq(t, r.Status, 200)
				Eq(t, r.JSON.Get("items").Type(), "array")
			})

			t.Run("still rejects a task_id that is not an integer", func(t *testing.T) {
				r := Do(t, "GET", "/api/v2/aux-sessions?task_id=nope", nil)
				Eq(t, r.Status, 400)
				Eq(t, r.JSON.Get("error", "code"), "invalid_request")
			})

			t.Run("opens a pane and returns it live", func(t *testing.T) {
				aux = sessionsOK(t, "POST", "/api/v2/aux-sessions", J{"task_id": taskID, "kind": "shell", "label": "Harness pane"})
				auxID = aux.Get("id").Int()
				Eq(t, aux.Keys(), sessionsAuxKeys)
				Eq(t, aux.Get("task_id"), taskID)
				Eq(t, aux.Get("kind"), "shell")
				Eq(t, aux.Get("label"), "Harness pane")
				Eq(t, aux.Get("status"), "running")
				Eq(t, aux.Get("live"), true)
				Eq(t, aux.Get("crashed"), false)
				Eq(t, aux.Get("launcher_name"), nil, "a shell pane has no launcher")
				Eq(t, aux.Get("ended_at"), nil)
				True(t, aux.Get("created_at").Num() > 1_700_000_000_000, "the row's unixepoch SECONDS reach the wire as ms")
			})

			t.Run("records the pane's own last prompt from the aux UserPromptSubmit hook", func(t *testing.T) {
				Eq(t, aux.Get("last_user_prompt"), nil, "a fresh pane has no prompt yet")
				// The hook Claude Code fires for THIS pane (?aux=), body carrying `prompt`.
				r := Do(t, "POST", fmt.Sprintf("/api/aux-hooks/UserPromptSubmit?aux=%d", auxID), J{"prompt": "refactor the parser"})
				Eq(t, r.Status, 200)
				row := sessionsOK(t, "GET", fmt.Sprintf("/api/v2/aux-sessions/%d", auxID), nil)
				Eq(t, row.Get("last_user_prompt"), "refactor the parser", "the pane's own bar, not the task's")
			})

			t.Run("lists and reads the same facts, collection and member", func(t *testing.T) {
				items := sessionsOK(t, "GET", fmt.Sprintf("/api/v2/aux-sessions?task_id=%d", taskID), nil).Get("items")
				var ids A
				for _, s := range items.Arr() {
					ids = append(ids, s.Get("id"))
				}
				Eq(t, ids, A{aux.Get("id")})
				Eq(t, sessionsOK(t, "GET", fmt.Sprintf("/api/v2/aux-sessions/%d", auxID), nil), items.Get(0))
				// …and against what the create returned, so the read is not just self-consistent.
				for _, key := range []string{"task_id", "kind", "label", "cwd", "status", "activity", "live", "crashed"} {
					Eq(t, items.Get(0, key), aux.Get(key), key+" changed between write and read")
				}
				Eq(t, items.Get(0, "created_at"), aux.Get("created_at"), "created_at changed between write and read")
			})

			t.Run("delivers message-level feedback, asserted against the session row", func(t *testing.T) {
				Eq(t, sessionsOK(t, "POST", fmt.Sprintf("/api/v2/aux-sessions/%d/messages", auxID), J{"text": "exit"}), J{"ok": true})
				// The row flipping to stopped is the PTY having ACTED on the message — one an ok that
				// wrote nowhere could not produce.
				var dead V
				Until(t, "the pane's shell to exit on the delivered message", sessionsWait, func() bool {
					dead = sessionsOK(t, "GET", fmt.Sprintf("/api/v2/aux-sessions/%d", auxID), nil)
					return dead.Get("status").Str() == "stopped" && !dead.Get("live").Bool()
				})
				True(t, dead.Get("ended_at").Num() > 1_700_000_000_000, "ended_at is stamped, in milliseconds")
			})

			t.Run("refuses a message to a dormant pane", func(t *testing.T) {
				r := Do(t, "POST", fmt.Sprintf("/api/v2/aux-sessions/%d/messages", auxID), J{"text": "hello"})
				Eq(t, r.Status, 409)
				Eq(t, r.JSON.Get("error", "code"), "conflict")
			})

			t.Run("resumes a dormant pane, then stops it again", func(t *testing.T) {
				resumed := sessionsOK(t, "POST", fmt.Sprintf("/api/v2/aux-sessions/%d/resume", auxID), nil)
				Eq(t, resumed.Get("status"), "running")
				Eq(t, resumed.Get("live"), true)

				Eq(t, sessionsOK(t, "POST", fmt.Sprintf("/api/v2/aux-sessions/%d/stop", auxID), nil), J{"ok": true})
				Until(t, "the resumed pane to park again", sessionsWait, func() bool { return sessionsParked(t, auxID) })
			})

			t.Run("removes the pane for good", func(t *testing.T) {
				Eq(t, sessionsOK(t, "DELETE", fmt.Sprintf("/api/v2/aux-sessions/%d", auxID), nil), J{"deleted": true})
				gone := Do(t, "GET", fmt.Sprintf("/api/v2/aux-sessions/%d", auxID), nil)
				Eq(t, gone.Status, 404)
				Eq(t, gone.JSON.Get("error", "code"), "not_found")
				items := sessionsOK(t, "GET", fmt.Sprintf("/api/v2/aux-sessions?task_id=%d", taskID), nil).Get("items")
				Eq(t, items, A{}, "and it is out of the collection")
			})

			t.Run("rejects a create for a task with no provisioned workspace", func(t *testing.T) {
				bare := SeedTask(t, "M0-F11 unprovisioned")
				r := Do(t, "POST", "/api/v2/aux-sessions", J{"task_id": bare.Get("id"), "kind": "shell", "label": "nope"})
				Eq(t, r.Status, 400)
				Eq(t, r.JSON.Get("error", "code"), "invalid_request")
			})

			t.Run("rejects a create with a blank label", func(t *testing.T) {
				r := Do(t, "POST", "/api/v2/aux-sessions", J{"task_id": taskID, "kind": "shell", "label": "   "})
				Eq(t, r.Status, 400)
				Eq(t, r.JSON.Get("error", "code"), "invalid_request")
			})
		})

		// ── chats ──

		t.Run("chats", func(t *testing.T) {
			// Reads and error paths only: creating a chat spawns a real `claude`.
			t.Run("lists chats, every row carrying the declared shape", func(t *testing.T) {
				body := sessionsOK(t, "GET", "/api/v2/chats", nil)
				Eq(t, body.Get("items").Type(), "array")
				for _, chat := range body.Get("items").Arr() {
					Eq(t, chat.Keys(), sessionsChatKeys)
				}
			})

			t.Run("rejects a create with neither repo_id nor task_id", func(t *testing.T) {
				r := Do(t, "POST", "/api/v2/chats", J{"title": "nowhere"})
				Eq(t, r.Status, 400)
				Eq(t, r.JSON.Get("error", "code"), "invalid_request")
			})

			t.Run("rejects an agent a chat cannot be spawned as", func(t *testing.T) {
				r := Do(t, "POST", "/api/v2/chats", J{"agent": "nobody"})
				Eq(t, r.Status, 400)
				Eq(t, r.JSON.Get("error", "code"), "invalid_request")
			})

			// BBot Chat is `POST {agent: "bbot"}` — spawning it is a real `claude`, so what is pinned
			// is the definition it spawns from: the prompt IS its CLI context, and it may edit
			// StackBoard's checkout when asked.
			t.Run("the bbot agent is a builtin session agent that knows the stackboard CLI", func(t *testing.T) {
				agent := sessionsOK(t, "GET", "/api/v2/agents/bbot", nil)
				Eq(t, agent.Get("builtin"), "bbot")
				Eq(t, agent.Get("mode"), "session")
				for _, verb := range []string{"task list", "task show", "task conversation", "task inject"} {
					True(t, strings.Contains(agent.Get("system_prompt").Str(), "stackboard "+verb), "the prompt never names `%s`", verb)
				}
				True(t, agent.Get("disallowed_tools").Len() == 0, "disallowed_tools: "+agent.Get("disallowed_tools").String())
			})

			t.Run("404s a stop for a chat that is not live", func(t *testing.T) {
				r := Do(t, "POST", "/api/v2/chats/424242/stop", nil)
				Eq(t, r.Status, 404)
				Eq(t, r.JSON.Get("error", "code"), "not_found")
			})

			t.Run("409s a message to a chat that is not live", func(t *testing.T) {
				r := Do(t, "POST", "/api/v2/chats/424242/messages", J{"text": "hi"})
				Eq(t, r.Status, 409)
				Eq(t, r.JSON.Get("error", "code"), "conflict")
			})
		})

		// ── uploads and resize ──

		t.Run("uploads and resize", func(t *testing.T) {
			// Uploads land in `<session cwd>/.stackboard-drops/`, so they get a repo of their own.
			dropDir := MakeFixtureRepo(t)
			dropRepo := SeedRepo(t, dropDir)
			dropTask := SeedTask(t, "M0-F11 drops fixture", dropRepo.Get("id").Int())

			t.Run("drops a file into a terminal's own cwd and answers with where it landed", func(t *testing.T) {
				id := sessionsOK(t, "POST", "/api/v2/terminals", J{"repo_id": dropRepo.Get("id"), "title": "Drops"}).Get("id").Int()
				up := sessionsUpload(t, fmt.Sprintf("/api/v2/terminals/%d/uploads", id), "note.txt", "dropped by the harness")
				Status(t, up, 200)
				Eq(t, up.JSON.Keys(), A{"paths"})
				Eq(t, up.JSON.Get("paths").Len(), 1)
				first := up.JSON.Get("paths", 0).Str()
				// The path it returned is where the file actually is — an `ok` that wrote nowhere, or
				// wrote somewhere else, could not satisfy this.
				True(t, strings.HasPrefix(first, dropRepo.Get("path").Str()), "the drop is inside the session's cwd")
				Eq(t, sessionsRead(t, first), "dropped by the harness")

				// And the drop dir is kept out of the repo's `git status` — through `info/exclude`,
				// never `.gitignore`, so a screenshot cannot become a diff and an agent's `git add -A`
				// cannot pick it up.
				repoPath := dropRepo.Get("path").Str()
				exclude := strings.TrimSpace(Git(t, repoPath, "rev-parse", "--git-path", "info/exclude"))
				if !filepath.IsAbs(exclude) {
					exclude = filepath.Join(repoPath, exclude)
				}
				True(t, slices.Contains(strings.Split(sessionsRead(t, exclude), "\n"), ".stackboard-drops/"), "info/exclude lists the drop dir")
				True(t, !strings.Contains(Git(t, repoPath, "status", "--porcelain"), ".stackboard-drops"), "invisible to git status")

				// A second drop of the same name is a second file, never an overwrite.
				again := sessionsUpload(t, fmt.Sprintf("/api/v2/terminals/%d/uploads", id), "note.txt", "the second one")
				Eq(t, again.Status, 200)
				Ne(t, again.JSON.Get("paths", 0), first)
				Eq(t, sessionsRead(t, first), "dropped by the harness")

				sessionsOK(t, "POST", fmt.Sprintf("/api/v2/terminals/%d/stop", id), nil)
			})

			t.Run("refuses an upload with no file rather than writing an empty drop", func(t *testing.T) {
				id := sessionsOK(t, "POST", "/api/v2/terminals", J{"repo_id": dropRepo.Get("id")}).Get("id").Int()
				r := sessionsUpload(t, fmt.Sprintf("/api/v2/terminals/%d/uploads", id), "", "")
				Eq(t, r.Status, 400)
				Eq(t, r.JSON.Get("error", "code"), "invalid_request")
				sessionsOK(t, "POST", fmt.Sprintf("/api/v2/terminals/%d/stop", id), nil)
			})

			t.Run("resizes a live terminal's PTY", func(t *testing.T) {
				id := sessionsOK(t, "POST", "/api/v2/terminals", J{"repo_id": dropRepo.Get("id")}).Get("id").Int()
				Eq(t, sessionsOK(t, "POST", fmt.Sprintf("/api/v2/terminals/%d/resize", id), J{"cols": 100, "rows": 30}), J{"ok": true})
				sessionsOK(t, "POST", fmt.Sprintf("/api/v2/terminals/%d/stop", id), nil)

				// A dead session cannot be resized, and says so rather than pretending. Stop is a
				// SIGHUP and the manager drops the entry when the PTY EXITS, so the refusal is polled
				// for — never slept on. On a loaded host the first resize after the stop still lands
				// on a live PTY and answers 200.
				var gone Res
				Until(t, "the terminal's PTY to exit", sessionsWait, func() bool {
					gone = Do(t, "POST", fmt.Sprintf("/api/v2/terminals/%d/resize", id), J{"cols": 100, "rows": 30})
					return gone.Status != 200
				})
				Eq(t, gone.Status, 409)
				Eq(t, gone.JSON.Get("error", "code"), "conflict")
			})

			t.Run("resizes an aux pane and drops a file into it", func(t *testing.T) {
				pane := sessionsOK(t, "POST", "/api/v2/aux-sessions", J{"task_id": dropTask.Get("id"), "kind": "shell", "label": "Drops pane"})
				id := pane.Get("id").Int()
				Eq(t, pane.Get("cwd"), dropRepo.Get("path"))

				Eq(t, sessionsOK(t, "POST", fmt.Sprintf("/api/v2/aux-sessions/%d/resize", id), J{"cols": 90, "rows": 24}), J{"ok": true})

				drop := sessionsUpload(t, fmt.Sprintf("/api/v2/aux-sessions/%d/uploads", id), "pane.txt", "into the pane")
				Status(t, drop, 200)
				Eq(t, sessionsRead(t, drop.JSON.Get("paths", 0).Str()), "into the pane")

				sessionsOK(t, "POST", fmt.Sprintf("/api/v2/aux-sessions/%d/stop", id), nil)
				Until(t, "the pane to park", sessionsWait, func() bool { return sessionsParked(t, id) })

				// Dormant, not deleted — so the refusal is a conflict, not a 404.
				dormant := Do(t, "POST", fmt.Sprintf("/api/v2/aux-sessions/%d/resize", id), J{"cols": 90, "rows": 24})
				Eq(t, dormant.Status, 409)
				Eq(t, dormant.JSON.Get("error", "code"), "conflict")

				// An upload still lands, though, and deliberately: a dormant pane keeps its cwd, so
				// dropping a file in before resuming it is the normal way to hand the session
				// something to look at.
				late := sessionsUpload(t, fmt.Sprintf("/api/v2/aux-sessions/%d/uploads", id), "late.txt", "for later")
				Status(t, late, 200)
				Eq(t, sessionsRead(t, late.JSON.Get("paths", 0).Str()), "for later")

				// Deleting the pane is what takes the cwd away with it.
				sessionsOK(t, "DELETE", fmt.Sprintf("/api/v2/aux-sessions/%d", id), nil)
				gone := sessionsUpload(t, fmt.Sprintf("/api/v2/aux-sessions/%d/uploads", id), "gone.txt", "nowhere")
				Eq(t, gone.Status, 409)
				Eq(t, gone.JSON.Get("error", "code"), "conflict")
			})

			t.Run("409s a resize and an upload for a chat that is not live", func(t *testing.T) {
				// Creating a chat spawns a real `claude`; the error paths are what this family can
				// assert deterministically.
				resized := Do(t, "POST", "/api/v2/chats/424242/resize", J{"cols": 80, "rows": 24})
				Eq(t, resized.Status, 409)
				Eq(t, resized.JSON.Get("error", "code"), "conflict")

				dropped := sessionsUpload(t, "/api/v2/chats/424242/uploads", "nowhere.txt", "no session")
				Eq(t, dropped.Status, 409)
				Eq(t, dropped.JSON.Get("error", "code"), "conflict")
			})

			t.Run("rejects a resize that is not a pair of dimensions, on every family", func(t *testing.T) {
				for _, p := range []string{
					"/api/v2/aux-sessions/1/resize",
					"/api/v2/chats/1/resize",
				} {
					r := Do(t, "POST", p, J{"rows": 0})
					Eq(t, r.Status, 400, fmt.Sprintf("%s → %d", p, r.Status))
					Eq(t, r.JSON.Get("error", "code"), "invalid_request")
				}
			})
		})
	})
}
