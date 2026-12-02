package bus

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// testdata/events_ts.json is lib/events.ts's StackboardEvents read with the TypeScript compiler
// API: every event name in declaration order, with each payload key's TS type and optionality.
type tsEvent struct {
	Name    string          `json:"name"`
	Payload json.RawMessage `json:"payload"`
}

type tsField struct {
	Optional bool   `json:"optional"`
	Type     string `json:"type"`
}

func TestEventsMatchTypeScript(t *testing.T) {
	raw, err := os.ReadFile("testdata/events_ts.json")
	if err != nil {
		t.Fatal(err)
	}
	var want []tsEvent
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	if len(want) != len(Events) {
		t.Fatalf("lib/events.ts has %d events, Events has %d", len(want), len(Events))
	}
	for i, ev := range want {
		got := Events[i]
		if got.Name != ev.Name {
			t.Fatalf("event %d: got %q, lib/events.ts has %q", i, got.Name, ev.Name)
		}
		var shape string
		if json.Unmarshal(ev.Payload, &shape) == nil { // Record<string, never>
			if reflect.TypeOf(got.Payload) != reflect.TypeOf(Empty{}) {
				t.Errorf("%s: an empty payload must be Empty, got %T", ev.Name, got.Payload)
			}
			continue
		}
		keys, fields := orderedKeys(t, ev.Payload)
		typ := reflect.TypeOf(got.Payload)
		if typ.NumField() != len(keys) {
			t.Errorf("%s: %T has %d fields, TS has %v", ev.Name, got.Payload, typ.NumField(), keys)
			continue
		}
		for j, key := range keys {
			f := typ.Field(j)
			tag := strings.Split(f.Tag.Get("json"), ",")
			ts := fields[key]
			if tag[0] != key {
				t.Errorf("%s field %d: json key %q, TS has %q", ev.Name, j, tag[0], key)
			}
			omit := len(tag) > 1 && tag[1] == "omitempty"
			if omit != ts.Optional {
				t.Errorf("%s.%s: omitempty=%v but TS optional=%v", ev.Name, key, omit, ts.Optional)
			}
			nullable := strings.HasSuffix(ts.Type, "| null")
			if (f.Type.Kind() == reflect.Pointer) != nullable {
				t.Errorf("%s.%s: Go %s vs TS %q (a TS `| null` is a pointer, nothing else is)", ev.Name, key, f.Type, ts.Type)
			}
			isList := strings.HasSuffix(ts.Type, "[]") || strings.HasPrefix(ts.Type, "Array<")
			if (f.Type.Kind() == reflect.Slice) != isList {
				t.Errorf("%s.%s: Go %s vs TS %q", ev.Name, key, f.Type, ts.Type)
			}
		}
	}
}

// orderedKeys decodes a JSON object keeping its key order.
func orderedKeys(t *testing.T, raw json.RawMessage) ([]string, map[string]tsField) {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	if _, err := dec.Token(); err != nil {
		t.Fatal(err)
	}
	var keys []string
	fields := map[string]tsField{}
	for dec.More() {
		k, _ := dec.Token()
		var f tsField
		if err := dec.Decode(&f); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k.(string))
		fields[k.(string)] = f
	}
	return keys, fields
}

func TestEmitIsSynchronousAndOrdered(t *testing.T) {
	b := New()
	var got []string
	b.OnAny(func(name string, p any) { got = append(got, "any1:"+name) })
	b.On(TaskChanged, func(p any) { got = append(got, fmt.Sprintf("typed1:%d", p.(TaskRef).TaskID)) })
	b.On(TaskChanged, func(any) { got = append(got, "typed2") })
	b.OnAny(func(name string, p any) { got = append(got, "any2") })
	b.On(TaskDeleted, func(any) { got = append(got, "other") })

	b.Emit(TaskChanged, TaskRef{TaskID: 7})
	want := []string{"typed1:7", "typed2", "any1:task.changed", "any2"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("delivery = %v, want %v", got, want)
	}
}

func TestPanickingListenerDoesNotStopTheRest(t *testing.T) {
	b := New()
	silence(t)
	ran := 0
	b.On(RunIdle, func(any) { panic("boom") })
	b.On(RunIdle, func(any) { ran++ })
	b.OnAny(func(string, any) { panic("boom") })
	b.OnAny(func(string, any) { ran++ })
	b.Emit(RunIdle, RunRef{RunID: 1, TaskID: 2})
	if ran != 2 {
		t.Fatalf("listeners after a panic ran %d times, want 2", ran)
	}
}

func TestOffAndOnce(t *testing.T) {
	b := New()
	n, m, k := 0, 0, 0
	off := b.On(StatsDirty, func(any) { n++ })
	b.Once(StatsDirty, func(any) { m++ })
	offAny := b.OnAny(func(string, any) { k++ })
	b.Emit(StatsDirty, Empty{})
	b.Emit(StatsDirty, Empty{})
	off()
	off() // idempotent
	offAny()
	offAny()
	b.Emit(StatsDirty, Empty{})
	if n != 2 || m != 1 || k != 2 {
		t.Fatalf("on=%d once=%d any=%d, want 2 1 2", n, m, k)
	}
	// An unfired Once can be cancelled — the timeout pattern.
	cancel := b.Once(MeetChanged, func(any) { t.Fatal("cancelled once fired") })
	cancel()
	b.Emit(MeetChanged, Empty{})
	if len(b.typed) != 0 || len(b.any) != 0 {
		t.Fatalf("listeners left behind: %v %v", b.typed, b.any)
	}
}

func TestOnceFiresOnceUnderConcurrentEmits(t *testing.T) {
	b := New()
	var mu sync.Mutex
	fired := 0
	b.Once(UsageChanged, func(any) { mu.Lock(); fired++; mu.Unlock() })
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() { defer wg.Done(); b.Emit(UsageChanged, Empty{}) }()
	}
	wg.Wait()
	if fired != 1 {
		t.Fatalf("once fired %d times", fired)
	}
}

// Node clones the listener list before an emit: a listener added during the emit waits for the
// next one, and one removed during it still runs this time.
func TestListenersChangedMidEmit(t *testing.T) {
	b := New()
	var got []string
	var offB func()
	b.On(FolderChanged, func(any) {
		got = append(got, "a")
		b.On(FolderChanged, func(any) { got = append(got, "late") })
		offB()
	})
	offB = b.On(FolderChanged, func(any) { got = append(got, "b") })
	b.Emit(FolderChanged, Empty{})
	if !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Fatalf("first emit = %v", got)
	}
}

func TestLeakWarnings(t *testing.T) {
	b := New()
	var msgs []string
	logf = func(f string, a ...any) { msgs = append(msgs, fmt.Sprintf(f, a...)) }
	t.Cleanup(func() { logf = defaultLogf })
	for range anyListenersMax {
		b.OnAny(func(string, any) {})
	}
	if len(msgs) != 0 {
		t.Fatalf("warned at %d any-listeners: %v", anyListenersMax, msgs)
	}
	b.OnAny(func(string, any) {})
	if len(msgs) != 1 || !strings.Contains(msgs[0], "anyListeners.size=65 > 64") {
		t.Fatalf("no leak warning past %d: %v", anyListenersMax, msgs)
	}
	msgs = nil
	for range maxListeners + 3 {
		b.On(PtyData, func(any) {})
	}
	if len(msgs) != 1 || !strings.Contains(msgs[0], "51 pty.data listeners") {
		t.Fatalf("per-event warning should fire once past %d: %v", maxListeners, msgs)
	}
}

// A list is a list on the wire even when the emitter's slice is nil.
func TestNilListsMarshalAsArrays(t *testing.T) {
	for _, tc := range []struct {
		v    any
		want string
	}{
		{TaskQueueChangedPayload{TaskID: 1}, `{"taskId":1,"messages":[]}`},
		{NotificationResolvedPayload{Unread: 2}, `{"ids":[],"unread":2}`},
		{NotificationResolvedPayload{IDs: []int64{4}, Source: "manager"}, `{"ids":[4],"unread":0,"source":"manager"}`},
		{NotificationReadPayload{}, `{"ids":[],"unread":0}`},
		{ManagerDecisionsChangedPayload{TaskID: 3}, `{"taskId":3,"decisions":[]}`},
		{SizeChallengePayload{RunID: 5}, `{"runId":5}`},
		{Empty{}, `{}`},
		{TaskColumnChangedPayload{TaskID: 1, Column: "c"}, `{"taskId":1,"column":"c","from":null}`},
	} {
		b, err := json.Marshal(tc.v)
		if err != nil || string(b) != tc.want {
			t.Errorf("%T = %s (%v), want %s", tc.v, b, err, tc.want)
		}
	}
}

var defaultLogf = logf

func silence(t *testing.T) {
	logf = func(string, ...any) {}
	t.Cleanup(func() { logf = defaultLogf })
}
