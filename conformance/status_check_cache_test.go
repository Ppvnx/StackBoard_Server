//go:build conformance

package conformance_test

// A probe's verdict reaches the client without anyone opening the Status panel. The `stackboard` MCP
// server failing to load is the one fleet-wide outage the host cannot otherwise see, and
// `builtin:mcp-health` probes for it every 5 minutes — but a job that probes without CACHING leaves
// `GET /api/v2/status` answering with whatever verdict a person last asked for. So the refresh is the
// one writer of the round, and this pins both halves of it over the wire:
//   - the verdict is cached, so a plain read (which never probes) serves it;
//   - a CHANGED verdict emits a `status` frame, and an unchanged one does not.

import (
	"bufio"
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

// statusCheckCacheFrames collects every `event: status` frame of /api/v2/events until t ends.
type statusCheckCacheFrames struct {
	mu     sync.Mutex
	frames []V
}

func (s *statusCheckCacheFrames) mcp() []V {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []V
	for _, f := range s.frames {
		if f.Get("id").Str() == "stackboard-mcp" {
			out = append(out, f)
		}
	}
	return out
}

func statusCheckCacheSubscribe(t *testing.T) *statusCheckCacheFrames {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	res, err := http.DefaultClient.Do(Request(t, "GET", "/api/v2/events", nil, "accept", "text/event-stream").WithContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	Eq(t, res.StatusCode, 200)
	s := &statusCheckCacheFrames{}
	attached := make(chan struct{})
	go func() {
		defer res.Body.Close()
		br := bufio.NewReader(res.Body)
		var kind, data string
		once := sync.Once{}
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimRight(line, "\n")
			switch {
			case line == "":
				once.Do(func() { close(attached) }) // the first frame: the subscription is live
				if kind == "status" && data != "" {
					s.mu.Lock()
					s.frames = append(s.frames, Parse([]byte(data)))
					s.mu.Unlock()
				}
				kind, data = "", ""
			case strings.HasPrefix(line, "event: "):
				kind = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				data = strings.TrimPrefix(line, "data: ")
			}
		}
	}()
	select {
	case <-attached:
	case <-time.After(10 * time.Second):
		t.Fatal("the event stream sent no first frame")
	}
	return s
}

func TestStatusCheckCache(t *testing.T) {
	t.Run("status check caching", func(t *testing.T) {
		stream := statusCheckCacheSubscribe(t)
		ids := func(v V) []string {
			var out []string
			for _, c := range v.Get("items").Arr() {
				out = append(out, c.Get("id").Str())
			}
			return out
		}

		t.Run("caches a probed verdict so a plain read serves it", func(t *testing.T) {
			// A plain read never probes: asserted as "no NEW id appeared" rather than "the round is
			// empty" — an earlier test on this host may have probed first.
			cold := Get(t, "/api/v2/status")
			Eq(t, ids(Get(t, "/api/v2/status")), ids(cold), "a plain read must not probe")

			probed := Get(t, "/api/v2/status?refresh=stackboard-mcp")
			verdict := probed.Get("items").ByID("stackboard-mcp")
			True(t, !verdict.Null(), "the named probe ran")
			Eq(t, verdict.Get("ok").Type(), "boolean")
			Eq(t, probed.Get("checked_at").Type(), "number")

			// The point of the cache: the NEXT plain read — the one every client makes — carries it.
			Eq(t, Get(t, "/api/v2/status").Get("items").ByID("stackboard-mcp"), verdict, "a plain read serves the cached verdict")
		})

		t.Run("says nothing when a re-probe finds the same verdict", func(t *testing.T) {
			time.Sleep(400 * time.Millisecond) // frames settle a tick after the write that caused them
			// Whether THIS probe first learned the verdict depends on what ran before on the shared
			// host, so the starting count is not a constant — the claim is that re-probing adds nothing.
			announced := len(stream.mcp())
			Get(t, "/api/v2/status?refresh=stackboard-mcp")
			time.Sleep(400 * time.Millisecond)
			Eq(t, len(stream.mcp()), announced, "an unchanged verdict must stay silent")
			for _, f := range stream.mcp() {
				Eq(t, f.Get("resource"), "status")
			}
		})
	})
}
