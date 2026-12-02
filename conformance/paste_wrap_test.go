//go:build conformance

package conformance_test

// A queued message longer than ONE tty read is delivered as a bracketed paste. The tty hands a reader
// at most 1022 bytes per read, so a longer write reaches the TUI as several reads; while it is busy
// they arrive back-to-back and Claude Code's composer keeps only the LAST one (SB-122's reviewer got
// the final 174 bytes of its 1196-byte kickoff). Wrapping the write in `ESC[200~ … ESC[201~` makes the
// TUI accumulate every read into one paste.
//
// The fixture PTY is a RAW-mode `cat` with echo off, so the replay buffer holds exactly the bytes the
// host wrote and the markers are asserted verbatim.

import (
	"fmt"
	"strings"
	"testing"
	"time"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

func TestPasteWrap(t *testing.T) {
	repo := SeedRepo(t, "")
	task := SeedTask(t, "paste-wrap fixture", repo.Get("id").Int()).Get("id").Int()
	MoveTask(t, task, "in_progress")
	runID, _ := SeedRun(t, task, "stty raw -echo; printf '%s\\n' "+PtyReadyMarker+"; exec cat")
	buffer := func() string { return smokeBuffer(t, runID).Get("data").Str() }
	Until(t, "the fixture session's replay to reach the host", 20*time.Second, func() bool {
		return strings.Contains(buffer(), PtyReadyMarker)
	})

	// send queues message, flushes it now, and returns the PTY buffer once it holds it.
	send := func(t *testing.T, message string) string {
		API(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/queue", task), J{"message": message})
		API(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/queue/flush", task), nil)
		Until(t, "the message to reach the PTY", 20*time.Second, func() bool { return strings.Contains(buffer(), message) })
		return buffer()
	}

	t.Run("queued-message delivery past one tty read", func(t *testing.T) {
		t.Run("wraps a multi-read message in bracketed-paste markers", func(t *testing.T) {
			// Multibyte on purpose: the gate is BYTES (what the tty counts), not chars.
			kickoff := "Review this pull request — " + strings.Repeat("a casual reviewer — ", 60) + "end"
			True(t, len(kickoff) > 1022, "fixture must span two tty reads")
			True(t, strings.Contains(send(t, kickoff), "\x1b[200~"+kickoff+"\x1b[201~"),
				"the whole message should sit between ESC[200~ and ESC[201~")
		})

		t.Run("types a one-read message as-is, so slash commands keep their semantics", func(t *testing.T) {
			short := "/goal " + strings.Repeat("keep going ", 80) + "until done"
			True(t, len(short) < 1000)
			True(t, !strings.Contains(send(t, short), "\x1b[200~"+short), "a one-read message is not pasted")
		})
	})
}
