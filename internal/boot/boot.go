// Package boot is the host's ONE registry of boot-time subscribers — what the TypeScript host's
// POST /api/internal/restore installs once per process: built-in transitions, Auto Start, the flow
// engine, orchestrator dispatch and its monitor, the notification listeners, the cron loop, the gh
// account warm-up, the keychain guard, extensions. Each subsystem Adds its installer from its own
// wiring; server.New calls RunAll once, after the PTY host has re-attached, so every listener is on
// the bus before the first poller diff and before the first request can trigger one.
//
// Installers run in registration order (listeners before the loops that feed them — register them
// that way). Each runs at most once per process (TS guarded each with a globalThis flag); a panic in
// one is logged and the rest still install. An Add after RunAll installs at once.
package boot

import (
	"context"
	"log"
	"sync"
)

type entry struct {
	name    string
	install func(ctx context.Context) (stop func())
}

var (
	mu      sync.Mutex
	pending []entry
	done    = map[string]bool{}
	stops   []func()
	started bool
	runCtx  context.Context
)

// Add registers an installer under name. A second Add of a name already installed is ignored —
// the idempotence the TS installers each kept on globalThis. install returns its stop (nil = none).
func Add(name string, install func(ctx context.Context) (stop func())) {
	mu.Lock()
	if done[name] {
		mu.Unlock()
		return
	}
	if !started {
		pending = append(pending, entry{name, install})
		mu.Unlock()
		return
	}
	ctx := runCtx
	mu.Unlock()
	run(ctx, entry{name, install})
}

// RunAll installs every registered subscriber, in order. Calling it again installs only what was
// added since.
func RunAll(ctx context.Context) {
	mu.Lock()
	started = true
	runCtx = ctx
	list := pending
	pending = nil
	mu.Unlock()
	for _, e := range list {
		run(ctx, e)
	}
}

func run(ctx context.Context, e entry) {
	mu.Lock()
	if done[e.name] {
		mu.Unlock()
		return
	}
	done[e.name] = true
	mu.Unlock()
	var stop func()
	func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[boot] %s failed to install: %v", e.name, r)
			}
		}()
		stop = e.install(ctx)
	}()
	if stop != nil {
		mu.Lock()
		stops = append(stops, stop)
		mu.Unlock()
	}
	log.Printf("[boot] %s installed", e.name)
}

// StopAll stops every installed subscriber, newest first, and forgets them, so a later RunAll (a
// test, a re-wired server) installs afresh.
func StopAll() {
	mu.Lock()
	list := stops
	stops, done, started, pending = nil, map[string]bool{}, false, nil
	mu.Unlock()
	for i := len(list) - 1; i >= 0; i-- {
		list[i]()
	}
}
