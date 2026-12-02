//go:build conformance

package apiv2

// The v2 files group (Toolbox › Tools › Files): share → list → content → delete, over the live wire.
// A 2xx here IS the schema assertion.

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

// filesRunCron runs a cron job now and waits it out (409 = its own schedule beat us to it).
func filesRunCron(t *testing.T, key string) {
	t.Helper()
	job := Get(t, "/api/v2/cron-jobs").Get("items").Find(func(j V) bool { return j.Get("key").Str() == key })
	r := Do(t, "POST", fmt.Sprintf("/api/v2/cron-jobs/%d/run", job.Get("id").Int()), nil)
	True(t, r.Status == 200 || r.Status == 409, fmt.Sprintf("could not start %s: %d", key, r.Status))
	for i := 0; i < 100; i++ {
		if Get(t, "/api/v2/cron-jobs").Get("items").ByID(job.Get("id")).Get("last_status").Str() != "running" {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func filesWrite(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestFiles(t *testing.T) {
	dir := t.TempDir()
	at := func(name string) string { return filepath.Join(dir, name) }

	t.Run("/api/v2/files", func(t *testing.T) {
		t.Run("links a file, serves its bytes, re-shares in place and forgets it", func(t *testing.T) {
			filesWrite(t, at("plan.md"), "# Plan\n")
			shared := Do(t, "POST", "/api/v2/files", J{"path": "plan.md", "cwd": dir, "note": "check it"})
			Status(t, shared, 200)
			Eq(t, shared.JSON.Get("path"), at("plan.md"))
			Eq(t, shared.JSON.Get("kind"), "markdown")
			Eq(t, shared.JSON.Get("size"), 7)
			Eq(t, shared.JSON.Get("task_id"), nil)
			id := shared.JSON.Get("id").Int()

			content := Do(t, "GET", fmt.Sprintf("/api/v2/files/%d/content", id), nil)
			Eq(t, content.Status, 200)
			Eq(t, content.Text, "# Plan\n")

			// One row per path: sharing again updates it rather than adding one.
			again := Do(t, "POST", "/api/v2/files", J{"path": at("plan.md"), "title": "v2"})
			Eq(t, again.JSON.Get("id"), id)
			Eq(t, again.JSON.Get("title"), "v2")
			same := Get(t, "/api/v2/files").Get("items").Filter(func(f V) bool { return f.Get("path").Str() == at("plan.md") })
			Eq(t, len(same), 1)

			// Gone from disk: the row stays, size null, content 404.
			_ = os.Remove(at("plan.md"))
			Eq(t, Get(t, "/api/v2/files").Get("items").ByID(id).Get("size"), nil)
			Eq(t, Do(t, "GET", fmt.Sprintf("/api/v2/files/%d/content", id), nil).Status, 404)

			Eq(t, Do(t, "DELETE", fmt.Sprintf("/api/v2/files/%d", id), nil).JSON, J{"deleted": true})
			Eq(t, Do(t, "DELETE", fmt.Sprintf("/api/v2/files/%d", id), nil).Status, 404)
		})

		t.Run("tells text from binary when the extension says nothing", func(t *testing.T) {
			filesWrite(t, at("out.log"), "hello\n")
			filesWrite(t, at("blob.bin"), "\x01\x00\x02")
			Eq(t, Do(t, "POST", "/api/v2/files", J{"path": at("out.log")}).JSON.Get("kind"), "text")
			Eq(t, Do(t, "POST", "/api/v2/files", J{"path": at("blob.bin")}).JSON.Get("kind"), "other")
		})

		t.Run("files ONE notification + review item per pending share, and removal dismisses it", func(t *testing.T) {
			filesWrite(t, at("song.mp3"), "ID3")
			file := Do(t, "POST", "/api/v2/files", J{"path": at("song.mp3"), "title": "Theme"}).JSON
			Eq(t, file.Get("kind"), "audio")
			link := fmt.Sprintf("/tools?tab=files&file=%d", file.Get("id").Int())
			items := func() []V {
				return Get(t, "/api/v2/action-items").Get("items").Filter(func(i V) bool { return i.Get("source_link").Str() == link })
			}
			item := items()[0]
			Eq(t, item.Get("status"), "pending")
			Eq(t, item.Get("title"), "Review Theme")
			Eq(t, item.Get("source"), "notification")
			notes := Get(t, "/api/v2/notifications").Get("items").Filter(func(n V) bool { return n.Get("title").Str() == "Review Theme" })
			Eq(t, len(notes), 1)

			Do(t, "POST", "/api/v2/files", J{"path": at("song.mp3"), "title": "Theme"}) // re-share while pending
			Eq(t, len(items()), 1)

			Do(t, "DELETE", fmt.Sprintf("/api/v2/files/%d", file.Get("id").Int()), nil)
			var statuses []string
			for _, i := range items() {
				statuses = append(statuses, i.Get("status").Str())
			}
			Eq(t, statuses, A{"dismissed"})
		})

		t.Run("closes the review item once the file is gone from disk, on the session sweep", func(t *testing.T) {
			filesWrite(t, at("draft-2.jpg"), "x")
			file := Do(t, "POST", "/api/v2/files", J{"path": at("draft-2.jpg")}).JSON
			link := fmt.Sprintf("/tools?tab=files&file=%d", file.Get("id").Int())
			item := func() V {
				return Get(t, "/api/v2/action-items").Get("items").Find(func(i V) bool { return i.Get("source_link").Str() == link })
			}
			filesRunCron(t, "builtin:session-sweep")
			Eq(t, item().Get("status"), "pending", "a file still on disk stays asked about")

			_ = os.Remove(at("draft-2.jpg"))
			filesRunCron(t, "builtin:session-sweep")
			Eq(t, item().Get("status"), "dismissed")
			Eq(t, Get(t, "/api/v2/files").Get("items").ByID(file.Get("id")).Get("size"), nil, "the row stays")
		})

		t.Run("refuses a path that is not a file", func(t *testing.T) {
			Eq(t, Do(t, "POST", "/api/v2/files", J{"path": at("nope.png")}).Status, 400)
			Eq(t, Do(t, "POST", "/api/v2/files", J{"path": dir}).Status, 400)
		})
	})
}
