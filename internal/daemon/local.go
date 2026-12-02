package daemon

import (
	"sync"
	"syscall"
	"time"
)

// Local is an in-process PTY session: the process, its rolling replay and its subscribers. Chats,
// login shells and Managers are Local — they die with the host, by design. Output is appended and
// fanned out under one lock, and State reads under it, so a subscriber racing the seed is deduped
// by offset rather than painted twice.
type Local struct {
	proc      *Proc
	StartedAt time.Time

	mu     sync.Mutex
	replay Replay
	subs   map[int]*localSub
	next   int
	cols   int
	rows   int
}

type localSub struct {
	onData func(data string, offset int64)
	onExit func()
}

// StartLocal spawns a Local PTY. onExit runs after every subscriber has been told.
func StartLocal(file string, args []string, cwd string, env map[string]string, cols, rows int, onExit func(Exit)) (*Local, error) {
	l := &Local{subs: map[int]*localSub{}, StartedAt: time.Now(), cols: cols, rows: rows}
	l.mu.Lock() // no output fans out before the caller has the handle
	defer l.mu.Unlock()
	p, err := Spawn(file, args, cwd, env, cols, rows, func(s string) {
		l.mu.Lock()
		off := l.replay.Append(s)
		for _, sub := range l.subs {
			sub.onData(s, off)
		}
		l.mu.Unlock()
	}, func(e Exit) {
		l.mu.Lock()
		subs := make([]*localSub, 0, len(l.subs))
		for _, s := range l.subs {
			subs = append(subs, s)
		}
		l.mu.Unlock()
		for _, s := range subs {
			s.onExit()
		}
		if onExit != nil {
			onExit(e)
		}
	})
	if err != nil {
		return nil, err
	}
	l.proc = p
	return l, nil
}

// Subscribe adds an output+exit listener; the returned func removes it.
func (l *Local) Subscribe(onData func(data string, offset int64), onExit func()) func() {
	l.mu.Lock()
	id := l.next
	l.next++
	l.subs[id] = &localSub{onData, onExit}
	l.mu.Unlock()
	return func() {
		l.mu.Lock()
		delete(l.subs, id)
		l.mu.Unlock()
	}
}

// State is the replay (≤ MaxReplay) and the all-time end offset, read together.
func (l *Local) State() (string, int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.replay.Read(), l.replay.Total
}

// Size is the PTY's current geometry.
func (l *Local) Size() (int, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cols, l.rows
}

func (l *Local) Pid() int                      { return l.proc.Pid }
func (l *Local) Write(data string)             { l.proc.Write(data) }
func (l *Local) Kill(sig syscall.Signal) error { return l.proc.Kill(sig) }

// Resize sets the PTY size (errors swallowed: the leader may have exited).
func (l *Local) Resize(cols, rows int) {
	if l.proc.Resize(cols, rows) == nil {
		l.mu.Lock()
		l.cols, l.rows = cols, rows
		l.mu.Unlock()
	}
}
