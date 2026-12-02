// Package forcedbreak is the bundled `forced-break` extension's clock (lib/forced_break.ts). After
// work_minutes of work every client locks for break_minutes. A DUE break waits while a Meet call is
// live or a client saw typing in the last 10 s. The timer runs only while you work: it starts at the
// first input and goes idle once nothing was touched for a whole break's length. Nothing ticks — each
// read advances the state — and it is persisted beside the database so a restart keeps the clock.
package forcedbreak

import (
	"encoding/json"
	"log"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

const (
	typingHoldMs = 10_000
	persistEvery = 60_000 // how stale the persisted seen_at may get
)

// state is the persisted clock; WorkStart is nil while idle.
type state struct {
	WorkStart  *int64 `json:"work_start"`
	BreakStart *int64 `json:"break_start"`
	SeenAt     int64  `json:"seen_at"`
	ActiveAt   int64  `json:"active_at"`
}

// State is forcedBreakState on the wire.
type State struct {
	OnBreak     bool    `json:"on_break"`
	Idle        bool    `json:"idle"`
	ElapsedMs   int64   `json:"elapsed_ms"`
	BreakLeftMs int64   `json:"break_left_ms"`
	Held        *string `json:"held"`
	WorkMs      int64   `json:"work_ms"`
	BreakMs     int64   `json:"break_ms"`
}

// Clock owns the one clock. File is forced-break.json beside the database.
type Clock struct {
	File     string
	Settings func() settings.Settings
	// InMeetCall is lib/meet inMeetCall (the google key's Meet copilot); nil = never in a call.
	InMeetCall func() bool
	// Enabled is the route gate (apiWithdrawn of /api/v2/forced-break); nil = the extension switch.
	Enabled func() bool
	// HIDInputAt is when this Mac last saw input, epoch ms (0 = unknown); nil = ioreg on darwin.
	HIDInputAt func() int64
	Now        func() time.Time

	mu      sync.Mutex
	c       *state
	typedAt int64
	savedAt int64
}

func (k *Clock) now() int64 {
	if k.Now != nil {
		return k.Now().UnixMilli()
	}
	return time.Now().UnixMilli()
}

func (k *Clock) minutes(key string, fallback float64) int64 {
	v := 0.0
	if k.Settings != nil {
		switch x := k.Settings().Lookup("extensions", "config", "forced-break", key).(type) {
		case float64:
			v = x
		case string:
			v = api.JSNumber(x)
		}
	}
	if !(v > 0) {
		v = fallback
	}
	return int64(math.Max(1, math.Round(v*60_000)))
}

func (k *Clock) load(now int64) *state {
	if k.c != nil {
		return k.c
	}
	if b, err := os.ReadFile(k.File); err == nil {
		var raw map[string]any
		if json.Unmarshal(b, &raw) == nil {
			if seen, ok := raw["seen_at"].(float64); ok {
				c := &state{WorkStart: num(raw["work_start"]), BreakStart: num(raw["break_start"]), SeenAt: int64(seen), ActiveAt: int64(seen)}
				if a := num(raw["active_at"]); a != nil {
					c.ActiveAt = *a
				}
				k.c = c
			}
		}
	}
	if k.c == nil {
		k.c = &state{SeenAt: now}
	}
	return k.c
}

func num(v any) *int64 {
	if f, ok := v.(float64); ok {
		n := int64(f)
		return &n
	}
	return nil
}

var hidIdle = regexp.MustCompile(`"HIDIdleTime" = (\d+)`)

// hidInputAt is when this Mac last saw keyboard or mouse input in any app; 0 where it can't be told.
func hidInputAt() int64 {
	if runtime.GOOS != "darwin" || os.Getenv("STACKBOARD_FORCED_BREAK_HID") == "0" {
		return 0
	}
	cmd := exec.Command("ioreg", "-c", "IOHIDSystem", "-r", "-d", "1", "-k", "HIDIdleTime")
	done := make(chan struct{})
	timer := time.AfterFunc(2*time.Second, func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		close(done)
	})
	out, err := cmd.Output()
	if !timer.Stop() {
		<-done
		return 0
	}
	if err != nil {
		return 0
	}
	m := hidIdle.FindSubmatch(out)
	if m == nil {
		return 0
	}
	ns, err := strconv.ParseFloat(string(m[1]), 64)
	if err != nil {
		return 0
	}
	return time.Now().UnixMilli() - int64(ns/1e6)
}

func eq(a, b *int64) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

func i64(n int64) *int64 { return &n }

// Read is forcedBreakState: the clock as of now after applying event ("", "typing" or "end_break").
func (k *Clock) Read(event string) State {
	hid := int64(0)
	if k.HIDInputAt != nil {
		hid = k.HIDInputAt()
	} else {
		hid = hidInputAt()
	}
	inCall := k.InMeetCall != nil && k.InMeetCall()
	k.mu.Lock()
	defer k.mu.Unlock()
	now := k.now()
	c := k.load(now)
	workMs := k.minutes("work_minutes", 30)
	breakMs := k.minutes("break_minutes", 5)
	workStart, breakStart := c.WorkStart, c.BreakStart

	if event == "typing" {
		k.typedAt = now
	}
	// Both events are a person at a client — a tap on a phone included.
	c.ActiveAt = max(c.ActiveAt, hid)
	if event != "" || inCall {
		c.ActiveAt = max(c.ActiveAt, now)
	}

	if c.BreakStart != nil && (event == "end_break" || now-*c.BreakStart >= breakMs) {
		c.BreakStart, c.WorkStart = nil, nil
	}
	if c.BreakStart == nil {
		if now-c.ActiveAt >= breakMs || now-c.SeenAt >= breakMs {
			c.WorkStart = nil
		}
		if c.WorkStart == nil && now-c.ActiveAt < breakMs {
			c.WorkStart = i64(now)
		}
	}
	c.SeenAt = now

	elapsed := int64(0)
	if c.WorkStart != nil {
		elapsed = now - *c.WorkStart
	}
	var held *string
	if c.BreakStart == nil && c.WorkStart != nil && elapsed >= workMs {
		switch {
		case inCall:
			held = strp("meeting")
		case now-k.typedAt < typingHoldMs:
			held = strp("typing")
		}
	}
	if c.BreakStart == nil && c.WorkStart != nil && elapsed >= workMs && held == nil {
		c.BreakStart = i64(now)
	}

	if !eq(c.WorkStart, workStart) || !eq(c.BreakStart, breakStart) || now-k.savedAt >= persistEvery {
		b, _ := json.Marshal(c)
		if err := os.WriteFile(k.File, b, 0o644); err != nil {
			log.Printf("[forced-break] clock write failed: %v", err)
		} else {
			k.savedAt = now
		}
	}

	out := State{OnBreak: c.BreakStart != nil, Idle: c.BreakStart == nil && c.WorkStart == nil, ElapsedMs: elapsed,
		Held: held, WorkMs: workMs, BreakMs: breakMs}
	if c.BreakStart != nil {
		out.BreakLeftMs = max(0, breakMs-(now-*c.BreakStart))
	}
	return out
}

func strp(s string) *string { return &s }

// Register mounts GET/POST /api/v2/forced-break (404 while the extension is off).
func Register(mux *http.ServeMux, k *Clock) {
	gate := func(r *http.Request) error {
		on := true
		if k.Enabled != nil {
			on = k.Enabled()
		} else if k.Settings != nil {
			on = k.Settings().ExtensionEnabled("forced-break")
		}
		if !on {
			return api.NotFound(r.URL.Path)
		}
		return nil
	}
	mux.HandleFunc("GET /api/v2/forced-break", api.Handle(func(r *http.Request) (any, error) {
		if err := gate(r); err != nil {
			return nil, err
		}
		return k.Read(""), nil
	}))
	mux.HandleFunc("POST /api/v2/forced-break", api.Handle(func(r *http.Request) (any, error) {
		if err := gate(r); err != nil {
			return nil, err
		}
		var body struct {
			Event string `json:"event"`
		}
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		if body.Event != "typing" && body.Event != "end_break" { // the contract 400s first; belt and braces
			return nil, api.Invalid("request body failed validation", nil)
		}
		return k.Read(body.Event), nil
	}))
}

// File is forced-break.json beside the database.
func File(dbPath string) string { return filepath.Join(filepath.Dir(dbPath), "forced-break.json") }
