//go:build conformance

package conformance_test

// The terminal WebSocket — one bidirectional socket per live session at /api/<family>/<id>/ws, beside
// the legacy SSE path. What matters is the `offset` the PTY daemon mints on every frame: it lets a
// client that drops mid-session and reconnects splice the fresh replay onto what it already had with
// no gap and no duplicated region. The reconnect is exercised for real — the socket is closed, more
// output is driven into the same PTY while nothing listens, and the reassembled stream is compared
// against the server's own authoritative replay.
//
// Offsets and lengths are UTF-16 code units (the wire's JS heritage, internal/daemon's
// TestUTF16Arithmetic), so the assembly below counts in them.

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

func wsTerminalU16(s string) []uint16 { return utf16.Encode([]rune(s)) }

// wsTerminalSeen is the text of every data/buffer frame so far, joined.
func wsTerminalSeen(frames []V) string {
	var b strings.Builder
	for _, f := range frames {
		if t := f.Get("t").Str(); t == "data" || t == "buffer" {
			b.WriteString(f.Get("data").Str())
		}
	}
	return b.String()
}

// wsTerminalHas: some data frame contains s.
func wsTerminalHas(s string) func([]V) bool {
	return func(fs []V) bool {
		for _, f := range fs {
			if f.Get("t").Str() == "data" && strings.Contains(f.Get("data").Str(), s) {
				return true
			}
		}
		return false
	}
}

func wsTerminalAny(fs []V) bool { return len(fs) > 0 }

// wsTerminalStream is the buffer and data frames, in order.
func wsTerminalStream(frames []V) []V {
	var out []V
	for _, f := range frames {
		if t := f.Get("t").Str(); t == "data" || t == "buffer" {
			out = append(out, f)
		}
	}
	return out
}

// wsTerminalStart is where a frame's bytes begin: a buffer covers [offset - len, offset), a data
// frame starts AT its offset.
func wsTerminalStart(f V) int {
	if f.Get("t").Str() == "buffer" {
		return int(f.Get("offset").Int()) - len(wsTerminalU16(f.Get("data").Str()))
	}
	return int(f.Get("offset").Int())
}

// wsTerminalAssemble rebuilds the byte stream exactly as a client would — overlap trimmed by offset
// alone — failing t on a hole.
func wsTerminalAssemble(t *testing.T, frames []V) (base int, text string, end int) {
	t.Helper()
	var buf []uint16
	started := false
	for _, f := range wsTerminalStream(frames) {
		start, data := wsTerminalStart(f), wsTerminalU16(f.Get("data").Str())
		if !started {
			started, base, buf = true, start, data
			continue
		}
		end := base + len(buf)
		True(t, start <= end, "gap in the stream: a %s frame starts at %d but the assembled stream ends at %d", f.Get("t").Str(), start, end)
		if skip := end - start; skip < len(data) {
			buf = append(buf, data[skip:]...)
		}
	}
	return base, string(utf16.Decode(buf)), base + len(buf)
}

// wsTerminalContiguous asserts the frames neither overlap nor leave a hole, and returns where they end.
func wsTerminalContiguous(t *testing.T, stream []V) int {
	t.Helper()
	end := -1
	for _, f := range stream {
		start := wsTerminalStart(f)
		if end >= 0 {
			Eq(t, start, end, "%s frame is not contiguous", f.Get("t").Str())
		}
		end = start + len(wsTerminalU16(f.Get("data").Str()))
	}
	return end
}

func wsTerminalWaitReady(t *testing.T, runID int64, marker string) {
	t.Helper()
	Until(t, "the fixture session's replay to reach the host", 30*time.Second, func() bool {
		return strings.Contains(smokeBuffer(t, runID).Get("data").Str(), marker)
	})
}

func TestWsTerminal(t *testing.T) {
	t.Run("terminal WebSocket", func(t *testing.T) {
		fixture := SeedFixture(t, "WS terminal fixture", "")
		wsTerminalWaitReady(t, fixture.RunID, PtyReadyMarker)
		path := fmt.Sprintf("/api/runs/%d/ws", fixture.RunID)
		client := Dial(t, path)

		t.Run("opens with a buffer frame carrying the session's replay", func(t *testing.T) {
			first := client.WaitFor(t, "the first frame", wsTerminalAny)[0]
			Eq(t, first.Get("t"), "buffer", "the first frame must be the replay buffer")
			Eq(t, first.Get("key"), fixture.RunID)
			Eq(t, first.Get("running"), true)
			Eq(t, first.Get("offset").Type(), "number")
			Match(t, first.Get("data").Str(), PtyReadyMarker, "replay should hold the session's output")
			Eq(t, first.Get("offset"), len(wsTerminalU16(first.Get("data").Str())),
				"this session is well under the replay cap, so the buffer covers [0, offset)")
			// What a WebSocket client cannot learn any other way: whether the TUI's mouse-tracking enables
			// sit beyond the replay window, and the scroll step.
			Eq(t, first.Get("fullscreen").Type(), "boolean", "the seed must state it")
			Eq(t, first.Get("scrollSensitivity").Type(), "number")
			True(t, first.Get("scrollSensitivity").Num() >= 1, "lines per notch, never zero")
			// The input fence, so a client mounting MID-`/rename` starts disabled.
			Eq(t, first.Get("input_locked"), false, "an unfenced session seeds unlocked")
			Eq(t, first.Get("lock_reason").Type(), "string")
		})

		t.Run("delivers typed input to the PTY and echoes it back in a data frame", func(t *testing.T) {
			client.Send(t, J{"t": "input", "data": "WS_ROUNDTRIP_1\n"})
			client.WaitFor(t, "the echo of WS_ROUNDTRIP_1 in a data frame", wsTerminalHas("WS_ROUNDTRIP_1"))
		})

		t.Run("accepts a resize frame", func(t *testing.T) {
			client.Send(t, J{"t": "resize", "cols": 100, "rows": 30})
			Until(t, "the PTY to report the resized geometry", 30*time.Second, func() bool {
				s := smokeBuffer(t, fixture.RunID)
				return s.Get("cols").Is(100) && s.Get("rows").Is(30)
			})
		})

		t.Run("carries a monotonically increasing offset on every buffer and data frame", func(t *testing.T) {
			stream := wsTerminalStream(client.Frames())
			True(t, len(stream) >= 2, "expected a buffer frame plus live output")
			previous, end := -1, -1
			for _, f := range stream {
				Eq(t, f.Get("offset").Type(), "number", "%s frame is missing its offset", f.Get("t").Str())
				off := int(f.Get("offset").Int())
				True(t, off >= previous, "offset went backwards: %d after %d", off, previous)
				previous = off
				if f.Get("t").Str() == "data" {
					if end >= 0 {
						Eq(t, off, end, "consecutive data frames must be contiguous, never overlapping")
					}
					end = off + len(wsTerminalU16(f.Get("data").Str()))
				} else {
					end = off
				}
			}
		})

		t.Run("reconnects gap-free after dropping mid-session", func(t *testing.T) {
			before := client.Frames()
			_, _, droppedAt := wsTerminalAssemble(t, before)
			client.Close()

			// Output continues while nothing listens, driven through the legacy feedback route.
			API(t, "POST", fmt.Sprintf("/api/runs/%d/feedback", fixture.RunID), J{"data": "WS_WHILE_OFFLINE\n"})
			wsTerminalWaitReady(t, fixture.RunID, "WS_WHILE_OFFLINE")

			resumed := Dial(t, path)
			replay := resumed.WaitFor(t, "the replay frame on the reconnected socket", wsTerminalAny)[0]
			Eq(t, replay.Get("t"), "buffer")
			replayStart := wsTerminalStart(replay)
			True(t, replayStart <= droppedAt, "the replay starts at %d, past where the old socket stopped (%d) — that is a gap", replayStart, droppedAt)
			True(t, int(replay.Get("offset").Int()) > droppedAt, "the session should have produced output while the socket was closed")

			resumed.Send(t, J{"t": "input", "data": "WS_AFTER_RECONNECT\n"})
			resumed.WaitFor(t, "the echo of WS_AFTER_RECONNECT after reconnecting", func(fs []V) bool {
				return strings.Contains(wsTerminalSeen(fs), "WS_AFTER_RECONNECT")
			})

			// Splice the two sockets' frames and hold the result against the server's own replay: equal
			// means no gap AND no duplicated region.
			var state V
			var base int
			var text string
			Until(t, "the client's assembled stream to reach the server's offset", 30*time.Second, func() bool {
				state = smokeBuffer(t, fixture.RunID)
				var end int
				base, text, end = wsTerminalAssemble(t, append(append([]V(nil), before...), resumed.Frames()...))
				return state.Get("offset").Is(end)
			})
			Eq(t, base, 0, "the first socket's replay covered the whole session")
			Eq(t, state.Get("offset"), len(wsTerminalU16(state.Get("data").Str())),
				"this session is under the replay cap, so the server's buffer is the whole stream")
			Eq(t, text, state.Get("data").Str(), "the reassembled stream must match the session's output exactly")
			True(t, strings.Contains(text, "WS_WHILE_OFFLINE"), "output produced while offline must survive")
		})

		t.Run("round-trips through the LAN TLS proxy as well as plain HTTP", func(t *testing.T) {
			tls := Dial(t, fmt.Sprintf("wss://127.0.0.1:%d/api/runs/%d/ws", H.TLSPort, fixture.RunID))
			first := tls.WaitFor(t, "the replay frame over TLS", wsTerminalAny)[0]
			Eq(t, first.Get("t"), "buffer")
			Match(t, first.Get("data").Str(), PtyReadyMarker)
			tls.Send(t, J{"t": "input", "data": "WS_OVER_TLS\n"})
			tls.WaitFor(t, "the echo of WS_OVER_TLS over TLS", wsTerminalHas("WS_OVER_TLS"))
		})
	})

	// The input fence, end to end (the `/rename`-after-`/clear` window). The host does not BLOCK writes —
	// it broadcasts `run.input_locked` and the client stops typing — so the transport's job is to carry
	// the fence: on the seed for a client mounting mid-window, and on a `lock` frame for every change.
	// Driven through the REAL trigger, the `SessionEnd:clear` hook (pure lockInput, self-heals in ~30 s),
	// never the launcher-swap path, whose fence RESTARTS the run. Its own fixture.
	t.Run("terminal WebSocket — the input fence", func(t *testing.T) {
		fixture := SeedFixture(t, "WS fence fixture", "")
		wsTerminalWaitReady(t, fixture.RunID, PtyReadyMarker)
		// The fence is gated on a claude_session_id (no route writes one) and a claude-kind launcher (the
		// fixture's default is one). Wait until the HOST reads the stamp back: its task memo is never
		// told about a write from this process.
		taskID := fixture.Task.Get("id").Int()
		SetClaudeSessionID(t, taskID, "ws-fence-fixture")
		Until(t, "the host to read the stamped claude_session_id", 30*time.Second, func() bool {
			return Get(t, fmt.Sprintf("/api/v2/tasks/%d", taskID)).Get("claude_session_id").Str() == "ws-fence-fixture"
		})
		path := fmt.Sprintf("/api/runs/%d/ws", fixture.RunID)

		t.Run("carries a lock frame live, and the fence on the seed for a mid-window attach", func(t *testing.T) {
			client := Dial(t, path)
			Eq(t, client.WaitFor(t, "the replay frame", wsTerminalAny)[0].Get("input_locked"), false, "seeds unlocked before any fence")

			// transcript_path/session_id omitted so only the fence runs, not transcript archival.
			API(t, "POST", fmt.Sprintf("/api/agent-hooks/SessionEnd?run=%d", fixture.RunID), J{"hook_event_name": "SessionEnd", "reason": "clear"})
			isLock := func(f V) bool { return f.Get("t").Str() == "lock" && f.Get("locked").Is(true) }
			frames := client.WaitFor(t, "a lock frame once the host fences input", func(fs []V) bool {
				for _, f := range fs {
					if isLock(f) {
						return true
					}
				}
				return false
			})
			var lock V
			for _, f := range frames {
				if isLock(f) {
					lock = f
					break
				}
			}
			Eq(t, lock.Get("key"), fixture.RunID)
			True(t, lock.Get("reason").Str() != "", "the fence carries the label to show over the terminal")

			// A SECOND client attaching mid-fence starts locked from the seed alone.
			late := Dial(t, path)
			seed := late.WaitFor(t, "the late client's seed", wsTerminalAny)[0]
			Eq(t, seed.Get("input_locked"), true, "a mid-fence attach seeds LOCKED")
			Eq(t, seed.Get("lock_reason"), lock.Get("reason"), "and carries the same reason")
		})
	})

	// The SECOND family: a task's secondary panes, keyed by aux_session.id. Its bytes come from a
	// different manager whose chunks are already deduped, so the socket ASSIGNS their offsets; a client
	// must still reassemble the stream from the numbers alone.
	t.Run("terminal WebSocket — aux sessions", func(t *testing.T) {
		repo, repoDir := SeedGitRepo(t)
		t.Cleanup(func() { CleanupFixture(repoDir, nil) })
		// Repo ROOT, not a worktree: a pane only needs a resolvable cwd.
		task := SeedTask(t, "WS aux fixture", repo.Get("id").Int())
		pane := API(t, "POST", "/api/v2/aux-sessions", J{"task_id": task.Get("id"), "kind": "shell", "label": "WS aux"})
		path := fmt.Sprintf("/api/aux-sessions/%d/ws", pane.Get("id").Int())
		client := Dial(t, path)

		t.Run("opens with a buffer frame for the pane", func(t *testing.T) {
			first := client.WaitFor(t, "the first frame", wsTerminalAny)[0]
			Eq(t, first.Get("t"), "buffer")
			Eq(t, first.Get("key"), pane.Get("id"))
			Eq(t, first.Get("running"), true)
			Eq(t, first.Get("offset").Type(), "number")
		})

		t.Run("delivers typed input to the pane's shell and streams what it prints", func(t *testing.T) {
			// `%s` keeps the marker out of the tty's echo: only the shell's OUTPUT carries the whole word.
			client.Send(t, J{"t": "input", "data": "printf 'WS_AUX_%s\\n' ROUNDTRIP\n"})
			client.WaitFor(t, "the pane's output in a data frame", wsTerminalHas("WS_AUX_ROUNDTRIP"))
		})

		t.Run("carries contiguous offsets a client can reassemble the stream from", func(t *testing.T) {
			stream := wsTerminalStream(client.Frames())
			True(t, len(stream) >= 2, "expected a buffer frame plus live output")
			_, text, mergedEnd := wsTerminalAssemble(t, stream)
			Eq(t, mergedEnd, wsTerminalContiguous(t, stream))
			True(t, strings.Contains(text, "WS_AUX_ROUNDTRIP"))
		})

		t.Run("splices a reconnect onto what the first socket already had", func(t *testing.T) {
			before := client.Frames()
			_, _, droppedAt := wsTerminalAssemble(t, before)
			client.Close()

			// Output while nothing is listening, through the pane's own v2 route.
			API(t, "POST", fmt.Sprintf("/api/v2/aux-sessions/%d/messages", pane.Get("id").Int()), J{"text": "printf 'WS_AUX_%s\\n' OFFLINE"})

			resumed := Dial(t, path)
			frames := resumed.WaitFor(t, "the offline output in the reconnected socket's replay", func(fs []V) bool {
				return strings.Contains(wsTerminalSeen(fs), "WS_AUX_OFFLINE")
			})
			replay := frames[0]
			Eq(t, replay.Get("t"), "buffer")
			True(t, wsTerminalStart(replay) <= droppedAt, "the replay starts past where the old socket stopped — that is a gap")
			True(t, int(replay.Get("offset").Int()) > droppedAt, "the pane produced output while the socket was closed")

			// Splicing by offset alone leaves neither a hole nor a duplicated region.
			_, text, _ := wsTerminalAssemble(t, append(append([]V(nil), before...), resumed.Frames()...))
			Eq(t, len(regexp.MustCompile(`WS_AUX_ROUNDTRIP`).FindAllString(text, -1)), 1,
				"a marker printed once must appear once in the reassembled stream")
			True(t, strings.Contains(text, "WS_AUX_OFFLINE"))
		})

		t.Run("404s nothing and simply reports a pane that is not live", func(t *testing.T) {
			// A stopped pane still has a socket; it just has no bytes and says so.
			API(t, "POST", fmt.Sprintf("/api/v2/aux-sessions/%d/stop", pane.Get("id").Int()), "{}")
			// `stop` returns before the PTY is gone: poll for the state asserted on.
			Until(t, "the pane's PTY to actually exit", 30*time.Second, func() bool {
				return !Get(t, fmt.Sprintf("/api/v2/aux-sessions/%d", pane.Get("id").Int())).Get("live").Bool()
			})
			dead := Dial(t, path)
			first := dead.WaitFor(t, "the buffer frame for a dead pane", wsTerminalAny)[0]
			Eq(t, first.Get("t"), "buffer")
			Eq(t, first.Get("running"), false)
		})
	})

	// The Toolbox's ad-hoc login shells at /api/terminals/<id>/ws (chats share the same subscribeAdHoc
	// path): a socket on a process-local id that is not an agent_run still opens with a replay, carries
	// contiguous offsets, and delivers typed input.
	t.Run("terminal WebSocket — the Toolbox's login shells", func(t *testing.T) {
		repo, repoDir := SeedGitRepo(t)
		t.Cleanup(func() { CleanupFixture(repoDir, nil) })
		shell := API(t, "POST", "/api/v2/terminals", J{"repo_id": repo.Get("id")})
		path := fmt.Sprintf("/api/terminals/%d/ws", shell.Get("id").Int())
		client := Dial(t, path)

		t.Run("opens with a buffer frame for the shell", func(t *testing.T) {
			first := client.WaitFor(t, "the first frame", wsTerminalAny)[0]
			Eq(t, first.Get("t"), "buffer")
			Eq(t, first.Get("key"), shell.Get("id"))
			Eq(t, first.Get("running"), true)
			Eq(t, first.Get("offset").Type(), "number")
		})

		t.Run("delivers typed input to the shell and streams what it prints", func(t *testing.T) {
			client.Send(t, J{"t": "input", "data": "printf 'WS_SHELL_%s\\n' ROUNDTRIP\n"})
			client.WaitFor(t, "the shell's output in a data frame", func(fs []V) bool {
				return strings.Contains(wsTerminalSeen(fs), "WS_SHELL_ROUNDTRIP")
			})
		})

		t.Run("carries contiguous offsets a client can reassemble the stream from", func(t *testing.T) {
			stream := wsTerminalStream(client.Frames())
			True(t, len(stream) >= 2, "expected a buffer frame plus live output")
			_, _, mergedEnd := wsTerminalAssemble(t, stream)
			Eq(t, mergedEnd, wsTerminalContiguous(t, stream))
		})

		t.Run("reports a shell that is no longer live rather than 404ing", func(t *testing.T) {
			API(t, "POST", fmt.Sprintf("/api/v2/terminals/%d/stop", shell.Get("id").Int()), nil)
			// A stopped shell leaves the collection when its PTY exits.
			Until(t, "the shell's PTY to actually exit", 30*time.Second, func() bool {
				return !Get(t, "/api/v2/terminals").Get("items").Some(func(x V) bool { return x.Get("id").Is(shell.Get("id")) })
			})
			dead := Dial(t, path)
			first := dead.WaitFor(t, "the buffer frame for a dead shell", wsTerminalAny)[0]
			Eq(t, first.Get("t"), "buffer")
			Eq(t, first.Get("running"), false)
		})
	})

	// The SessionStart re-render nudge: a resumed session spawns its PTY at the 120-col SPAWN width; a
	// client resize landing before Claude's SIGWINCH handler is up is swallowed, leaving the transcript
	// wrapped narrow. The hook nudges (cols-1 → cols) once the TUI is up, forcing a repaint. The fixture
	// reports every SIGWINCH, so the nudge is observable — re-sending the SAME size would do nothing.
	t.Run("terminal WebSocket — SessionStart re-render nudge", func(t *testing.T) {
		const ready = "WINCH_PTY_READY"
		// The trap is armed BEFORE the marker prints: a SIGWINCH in between would be discarded for good.
		// `sleep & wait` so the trap runs the moment the signal lands, not when a foreground sleep ends.
		script := `trap 'printf "WINCH %s\n" "$(stty size | cut -d" " -f2)"' WINCH; printf '%s\n' ` + ready +
			`; while :; do sleep 1 & wait $!; done`
		winch := regexp.MustCompile(`WINCH \d+`)
		winches := func(fs []V) int { return len(winch.FindAllString(wsTerminalSeen(fs), -1)) }

		repo := SeedRepo(t, "")
		task := SeedTask(t, "WINCH nudge fixture", repo.Get("id").Int()).Get("id").Int()
		MoveTask(t, task, "in_progress")
		runID, _ := SeedRun(t, task, script)
		wsTerminalWaitReady(t, runID, ready)
		client := Dial(t, fmt.Sprintf("/api/runs/%d/ws", runID))
		client.WaitFor(t, "the first frame", wsTerminalAny)

		t.Run("a resume SessionStart forces the live session to repaint at its real width", func(t *testing.T) {
			// Drive the PTY to a known width; assert on DELIVERY, the width itself through the buffer.
			prior := winches(client.Frames())
			client.Send(t, J{"t": "resize", "cols": 100, "rows": 30})
			client.WaitFor(t, "the child to report the resize SIGWINCH", func(fs []V) bool { return winches(fs) > prior })
			Until(t, "the PTY to report its resized width", 30*time.Second, func() bool { return smokeBuffer(t, runID).Get("cols").Is(100) })
			before := winches(client.Frames())

			// The PTY is already at 100, so ONLY the nudge (100 → 99 → 100) can produce another SIGWINCH.
			API(t, "POST", fmt.Sprintf("/api/agent-hooks/SessionStart?run=%d", runID), J{"hook_event_name": "SessionStart", "source": "resume"})
			client.WaitFor(t, "the resume nudge to deliver a fresh SIGWINCH", func(fs []V) bool { return winches(fs) > before })
			// ...and it lands back at the real width, never stranded one column narrow.
			Eq(t, smokeBuffer(t, runID).Get("cols"), 100, "the nudge returns to the client's real width")
		})
	})
}
