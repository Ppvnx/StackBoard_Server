//go:build conformance

package conformance_test

// Proves the harness itself works: an isolated host on free ports, reachable both directly and
// through the TLS proxy, running against a temp database, with the seed fixtures landing in it. If
// this is red, no other failure in the suite means anything.

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

// smokeBuffer is a run's replay buffer, as the legacy buffer route serves it.
func smokeBuffer(t *testing.T, runID int64) V {
	t.Helper()
	return Get(t, fmt.Sprintf("/api/runs/%d/buffer", runID))
}

func TestSmoke(t *testing.T) {
	fixture := SeedFixture(t, "Smoke fixture", "")

	t.Run("test harness", func(t *testing.T) {
		t.Run("answers on the plain test port", func(t *testing.T) {
			r := Do(t, "GET", "/api/v2/version", nil)
			Status(t, r, 200)
			Eq(t, r.JSON.Get("comparable").Type(), "boolean")
		})

		t.Run("answers through the TLS proxy", func(t *testing.T) {
			// The proxy's cert is the run's own, issued for no name this client trusts.
			c := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
			res, err := c.Get(H.TLSURL + "/api/v2/version")
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			Eq(t, res.StatusCode, 200)
			var v struct{ Comparable any }
			b, _ := io.ReadAll(res.Body)
			_ = json.Unmarshal(b, &v)
			_, isBool := v.Comparable.(bool)
			True(t, isBool, "comparable is a boolean: %s", b)
		})

		t.Run("runs against a temp database, not the user's real board", func(t *testing.T) {
			home, _ := os.UserHomeDir()
			True(t, filepath.Clean(H.DBPath) != filepath.Join(home, ".stackboard", "db.sqlite"))
			_, err := os.Stat(H.DBPath)
			True(t, err == nil, "%s should exist once the host has booted", H.DBPath)
			// The seeded task is in the TEMP file — proof the host wrote there.
			Eq(t, Row(t, "SELECT title FROM task WHERE id = ?", fixture.Task.Get("id").Int()).Get("title"), "Smoke fixture")
		})

		t.Run("seeds a repo, a task, a column move and a live run", func(t *testing.T) {
			True(t, !Get(t, "/api/v2/repos").Get("items").ByID(fixture.Repo.Get("id")).Null(), "seeded repo should be registered")
			task := Get(t, "/api/v2/tasks").Get("items").ByID(fixture.Task.Get("id"))
			Eq(t, task.Get("column_id"), fixture.Column, "seeded task should sit in the moved-to column")

			// The replay reaches the host asynchronously: SeedRun returns once the daemon SPAWNED it.
			Until(t, "the fixture session's replay to reach the host", 10*time.Second, func() bool {
				return strings.Contains(smokeBuffer(t, fixture.RunID).Get("data").Str(), PtyReadyMarker)
			})
			Eq(t, smokeBuffer(t, fixture.RunID).Get("running"), true, "the fixture run's PTY should be live")
		})
	})
}
