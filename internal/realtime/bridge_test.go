package realtime

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
)

func TestBridge(t *testing.T) {
	silence(t)
	prev := bridgeRetry
	bridgeRetry = 10 * time.Millisecond
	t.Cleanup(func() { bridgeRetry = prev })

	var conns atomic.Int32
	var gotPty atomic.Bool
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPty.Store(r.URL.RawQuery == "pty=1")
		w.Header().Set("Content-Type", "text/event-stream")
		if conns.Add(1) == 1 { // first connection: a burst, then the upstream drops it
			fmt.Fprint(w, "event: ping\ndata: {\"ready\":true}\n\n")
			fmt.Fprint(w, "event: nag.state\ndata: {\"playing\":false,\"sound\":\"chime\",\"backgroundOnly\":true}\n\n")
			fmt.Fprint(w, ": heartbeat\n\n")
			fmt.Fprint(w, "event: task.column_changed\ndata: {\"taskId\":3,\"column\":\"in_review\",\"from\":null}\n\n")
			fmt.Fprint(w, "event: task.changed\ndata: {\"taskId\":1,\"extra\":true}\n\n")
			fmt.Fprint(w, "event: pr.merged\ndata: {\"url\":null,\"taskId\":1,\"mergedAt\":null,\"title\":null}\n\n")
			return
		}
		fmt.Fprint(w, "event: stats.dirty\ndata: {}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(up.Close)

	b := bus.New()
	var mu sync.Mutex
	type got struct {
		name    string
		payload any
	}
	var seen []got
	done := make(chan struct{})
	b.OnAny(func(name string, p any) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, got{name, p})
		if name == bus.StatsDirty {
			close(done)
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { Bridge(ctx, up.URL+"/", b, true); close(stopped) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the bridge did not reconnect and deliver")
	}
	cancel()
	<-stopped

	if !gotPty.Load() {
		t.Error("pty=true must ask for ?pty=1")
	}
	mu.Lock()
	defer mu.Unlock()
	want := []got{
		{bus.NagState, bus.NagStatePayload{Sound: "chime", BackgroundOnly: true}},
		{bus.TaskColumnChanged, bus.TaskColumnChangedPayload{TaskID: 3, Column: "in_review"}},
		{bus.TaskChanged, json.RawMessage(`{"taskId":1,"extra":true}`)},                         // the struct would drop `extra`
		{bus.PRMerged, json.RawMessage(`{"url":null,"taskId":1,"mergedAt":null,"title":null}`)}, // url null
		{bus.StatsDirty, bus.Empty{}},
	}
	if !reflect.DeepEqual(seen, want) {
		t.Fatalf("bridged:\n got %#v\nwant %#v", seen, want)
	}
}
