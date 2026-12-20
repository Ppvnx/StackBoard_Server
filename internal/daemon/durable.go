package daemon

import (
	"sync"
	"syscall"
)

// Durable is a daemon session with Local's surface (replay, subscribers, State): the PTY lives on the
// daemon, so it outlives the host — a restart or an upgrade re-attaches it (AttachDurable) instead of
// killing it. Frames are deduped by offset, so a re-attach's seed and the live stream never paint twice.
type Durable struct {
	h *Remote

	mu      sync.Mutex
	replay  Replay
	subs    map[int]*localSub
	next    int
	seeding bool
	parked  []parkedFrame // frames that landed while seeding
}

type parkedFrame struct {
	data string
	off  int64
}

func newDurable() *Durable { return &Durable{subs: map[int]*localSub{}} }

func (d *Durable) handlers(onExit func(Exit)) (func(string, int64), func(Exit)) {
	return func(data string, off int64) {
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.seeding {
				d.parked = append(d.parked, parkedFrame{data, off})
				return
			}
			d.applyLocked(data, off)
		}, func(e Exit) {
			d.mu.Lock()
			subs := make([]*localSub, 0, len(d.subs))
			for _, s := range d.subs {
				subs = append(subs, s)
			}
			d.mu.Unlock()
			for _, s := range subs {
				s.onExit()
			}
			if onExit != nil {
				onExit(e)
			}
		}
}

func (d *Durable) applyLocked(data string, off int64) {
	n := int64(Len16(data))
	if off+n <= d.replay.Total {
		return
	}
	if off < d.replay.Total {
		data = Drop16(data, int(d.replay.Total-off))
	}
	at := d.replay.Append(data)
	for _, s := range d.subs {
		s.onData(data, at)
	}
}

// StartDurable spawns a session under key on the daemon. onExit runs after every subscriber has been told.
func (c *Client) StartDurable(key int64, s SpawnSpec, onExit func(Exit)) *Durable {
	d := newDurable()
	onData, exit := d.handlers(onExit)
	d.h = c.Spawn(key, s, onData, exit)
	return d
}

// AttachDurable re-attaches a session the daemon kept alive, seeding the replay from its buffer.
func (c *Client) AttachDurable(key int64, pid int, onExit func(Exit)) *Durable {
	d := newDurable()
	d.seeding = true // frames park until seeded
	onData, exit := d.handlers(onExit)
	d.h = c.Attach(key, pid, onData, exit)
	data, total, _, err := c.Buffer(key)
	d.mu.Lock()
	defer d.mu.Unlock()
	if err == nil {
		d.replay.Seed(data, total)
	}
	d.seeding = false
	for _, f := range d.parked {
		d.applyLocked(f.data, f.off)
	}
	d.parked = nil
	return d
}

// Subscribe adds an output+exit listener; the returned func removes it.
func (d *Durable) Subscribe(onData func(data string, offset int64), onExit func()) func() {
	d.mu.Lock()
	id := d.next
	d.next++
	d.subs[id] = &localSub{onData, onExit}
	d.mu.Unlock()
	return func() {
		d.mu.Lock()
		delete(d.subs, id)
		d.mu.Unlock()
	}
}

// State is the replay and the all-time end offset, read together.
func (d *Durable) State() (string, int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.replay.Read(), d.replay.Total
}

func (d *Durable) Pid() int              { return d.h.Pid() }
func (d *Durable) Write(data string)     { d.h.Write(data) }
func (d *Durable) Resize(cols, rows int) { d.h.Resize(cols, rows) }

// Kill signals the session by name; the daemon answers ESRCH silently, so it never errs.
func (d *Durable) Kill(sig syscall.Signal) error {
	name := "SIGTERM"
	if sig == syscall.SIGKILL {
		name = "SIGKILL"
	}
	d.h.Kill(name)
	return nil
}
