// Package bus is the host's one process-wide event bus — the port of lib/events.ts.
//
// Delivery is SYNCHRONOUS and ordered, as Node's EventEmitter has it: Emit runs every listener of
// the event inline, in registration order, then every OnAny listener, and only then returns — some
// emitters read state right after emitting. A listener must therefore never block: one that has
// real work to do enqueues it (or starts a goroutine) and returns.
//
// One deliberate difference from TS: a panicking listener is recovered and logged and the rest
// still run. In Node a throwing typed listener escaped emit() and skipped the listeners after it;
// a throwing any-listener was already swallowed.
package bus

import (
	"log"
	"sync"
	"sync/atomic"
)

const (
	// anyListenersMax: past this many OnAny listeners cleanup is broken somewhere (an SSE handler
	// that never unsubscribed), so say so loudly. lib/events.ts ANY_LISTENERS_MAX.
	anyListenersMax = 64
	// maxListeners: Node's per-event MaxListenersExceededWarning threshold, set to 50 in TS.
	maxListeners = 50
)

// logf is swapped by tests to capture the leak warnings.
var logf = log.Printf

// Default is THE bus. One per process: every subsystem emits and subscribes here.
var Default = New()

type listener struct {
	fn    func(any)
	once  bool
	fired atomic.Bool
}

type anyListener struct {
	fn func(name string, payload any)
}

// Bus is a typed event bus. The zero value is not usable; call New (or use Default).
type Bus struct {
	mu     sync.Mutex
	typed  map[string][]*listener // copy-on-write: Emit iterates a snapshot without the lock
	any    []*anyListener         // copy-on-write
	warned map[string]bool
}

func New() *Bus {
	return &Bus{typed: map[string][]*listener{}, warned: map[string]bool{}}
}

// On subscribes fn to one event. The returned func unsubscribes it (TS off); calling it twice is fine.
func (b *Bus) On(name string, fn func(payload any)) (off func()) {
	return b.add(name, &listener{fn: fn})
}

// Once subscribes fn for the next emit of name only — at most once even under concurrent emits.
// Pair the returned off with a timeout to stop waiting, exactly as TS pairs once() with off().
func (b *Bus) Once(name string, fn func(payload any)) (off func()) {
	return b.add(name, &listener{fn: fn, once: true})
}

// OnAny subscribes fn to every event. The SSE streams forward everything through it.
func (b *Bus) OnAny(fn func(name string, payload any)) (off func()) {
	l := &anyListener{fn: fn}
	b.mu.Lock()
	b.any = append(b.any[:len(b.any):len(b.any)], l)
	n := len(b.any)
	b.mu.Unlock()
	if n > anyListenersMax {
		logf("[events] anyListeners.size=%d > %d — likely an SSE leak", n, anyListenersMax)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			b.any = without(b.any, l)
		})
	}
}

// Emit delivers payload to name's listeners, then to every OnAny listener, before it returns.
// A payload is normally the event's struct from events.go, passed by value.
func (b *Bus) Emit(name string, payload any) {
	b.mu.Lock()
	typed, anys := b.typed[name], b.any
	b.mu.Unlock()
	for _, l := range typed {
		if l.once {
			if !l.fired.CompareAndSwap(false, true) {
				continue
			}
			b.remove(name, l) // Node removes a once-listener before calling it
		}
		safely(name, func() { l.fn(payload) })
	}
	for _, l := range anys {
		safely(name, func() { l.fn(name, payload) })
	}
}

func (b *Bus) add(name string, l *listener) func() {
	b.mu.Lock()
	ls := b.typed[name]
	b.typed[name] = append(ls[:len(ls):len(ls)], l)
	n := len(ls) + 1
	warn := n > maxListeners && !b.warned[name]
	if warn {
		b.warned[name] = true
	}
	b.mu.Unlock()
	if warn {
		logf("[events] MaxListenersExceededWarning: possible leak — %d %s listeners added (max %d)", n, name, maxListeners)
	}
	var once sync.Once
	return func() { once.Do(func() { b.remove(name, l) }) }
}

func (b *Bus) remove(name string, l *listener) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if ls := without(b.typed[name], l); len(ls) > 0 {
		b.typed[name] = ls
	} else {
		delete(b.typed, name)
	}
}

// without returns s minus x as a NEW slice, so a snapshot an Emit is iterating never changes.
func without[T comparable](s []T, x T) []T {
	out := make([]T, 0, len(s))
	for _, v := range s {
		if v != x {
			out = append(out, v)
		}
	}
	return out
}

func safely(name string, fn func()) {
	defer func() {
		if r := recover(); r != nil {
			logf("[events] a %s listener panicked: %v", name, r)
		}
	}()
	fn()
}
