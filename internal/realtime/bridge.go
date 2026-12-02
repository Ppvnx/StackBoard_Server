package realtime

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
)

// Strangler only — delete at cutover. While emitters still live in the TypeScript host, Bridge
// feeds the Go bus from its legacy stream (already a verbatim dump of every TS emit), so the Go
// routes above serve the TS host's events. The other direction (Go emits reaching TS subscribers)
// needs a shim on the TS side and is not here.

var payloadTypes = func() map[string]reflect.Type {
	m := map[string]reflect.Type{}
	for _, ev := range bus.Events {
		m[ev.Name] = reflect.TypeOf(ev.Payload)
	}
	return m
}()

// bridgeRetry is how long Bridge waits before reconnecting (the CLI's watch uses the same 2 s).
var bridgeRetry = 2 * time.Second

// Bridge subscribes to upstream's GET /api/events/stream (with ?pty=1 when pty) and re-emits every
// frame into b until ctx ends, reconnecting after a drop. A payload is emitted as its bus struct
// when the struct carries it losslessly, so Go listeners can type-assert it; otherwise (a key the
// struct lacks, a null it cannot hold) as json.RawMessage, which both streams forward verbatim.
func Bridge(ctx context.Context, upstream string, b *bus.Bus, pty bool) {
	url := strings.TrimSuffix(upstream, "/") + "/api/events/stream"
	if pty {
		url += "?pty=1"
	}
	for ctx.Err() == nil {
		if err := bridgeOnce(ctx, url, b); err != nil && ctx.Err() == nil {
			logf("[events/bridge] %s: %v", url, err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(bridgeRetry):
		}
	}
}

func bridgeOnce(ctx context.Context, url string, b *bus.Bus) error {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(nil, 16<<20) // one pty.data frame can be ~400 KB of escaped JSON
	var event, data string
	for sc.Scan() {
		switch line := sc.Text(); {
		case line == "":
			if event != "" && event != "ping" {
				b.Emit(event, decodePayload(event, []byte(data)))
			}
			event, data = "", ""
		case strings.HasPrefix(line, "event: "):
			event = line[len("event: "):]
		case strings.HasPrefix(line, "data: "):
			data = line[len("data: "):]
		}
	}
	return sc.Err()
}

func decodePayload(event string, data []byte) any {
	raw := json.RawMessage(append([]byte(nil), data...))
	t, ok := payloadTypes[event]
	if !ok {
		return raw
	}
	ptr := reflect.New(t)
	if json.Unmarshal(data, ptr.Interface()) != nil {
		return raw
	}
	typed := ptr.Elem().Interface()
	if back, err := marshal(typed); err != nil || !sameJSON(back, data) {
		return raw
	}
	return typed
}

func sameJSON(a, b []byte) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}
