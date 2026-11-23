// Package events provides the internal pub/sub bus. It never blocks
// the sender: a slow subscriber loses events.
package events

import "sync"

type subscriber struct {
	ch      chan Event
	dropped int // events lost since the last delivery
}

// Bus broadcasts events to its subscribers. Safe for concurrent use; the zero
// value is not usable, create with NewBus.
type Bus struct {
	mu   sync.Mutex
	subs map[*subscriber]struct{}
}

// NewBus creates a bus with no subscribers.
func NewBus() *Bus { return &Bus{subs: make(map[*subscriber]struct{})} }

// Publish hands ev to each subscriber without ever waiting: if a
// subscriber's buffer is full, the event is lost for it and the Dropped
// counter of the next event it receives is incremented. No effect on a nil bus.
func (b *Bus) Publish(ev Event) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for s := range b.subs {
		out := ev
		out.Dropped = s.dropped
		select {
		case s.ch <- out:
			s.dropped = 0
		default:
			s.dropped++
		}
	}
}

// Subscribe subscribes with a buffer of buf events (at least 1). cancel
// unsubscribes, closes the channel, and is idempotent.
func (b *Bus) Subscribe(buf int) (<-chan Event, func()) {
	if buf < 1 {
		buf = 1
	}
	s := &subscriber{ch: make(chan Event, buf)}
	b.mu.Lock()
	b.subs[s] = struct{}{}
	b.mu.Unlock()
	return s.ch, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if _, ok := b.subs[s]; ok {
			delete(b.subs, s)
			close(s.ch)
		}
	}
}
