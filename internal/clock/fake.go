package clock

import (
	"sync"
	"time"
)

// Fake is a hand-driven clock, safe for concurrent use.
// No internal goroutine: everything happens in Advance, under the lock.
type Fake struct {
	mu      sync.Mutex
	cond    *sync.Cond // signaled on every change in the number of active timers
	now     time.Time
	seq     uint64
	waiters map[*fakeTimer]struct{} // timers/tickers actifs
}

var _ Clock = (*Fake)(nil)

// NewFake creates a fake clock starting at start.
func NewFake(start time.Time) *Fake {
	f := &Fake{now: start, waiters: make(map[*fakeTimer]struct{})}
	f.cond = sync.NewCond(&f.mu)
	return f
}

// Now returns the current fake time.
func (f *Fake) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

// Since returns the fake time elapsed since t.
func (f *Fake) Since(t time.Time) time.Duration { return f.Now().Sub(t) }

// After is equivalent to NewTimer(d).C().
func (f *Fake) After(d time.Duration) <-chan time.Time { return f.NewTimer(d).C() }

// NewTimer creates a timer. If d <= 0 it fires immediately.
func (f *Fake) NewTimer(d time.Duration) Timer {
	t := &fakeTimer{f: f, ch: make(chan time.Time, 1)}
	f.mu.Lock()
	defer f.mu.Unlock()
	t.arm(d)
	return t
}

// NewTicker creates a ticker with period d (> 0, otherwise it panics like time.NewTicker).
func (f *Fake) NewTicker(d time.Duration) Ticker {
	if d <= 0 {
		panic("clock: non-positive interval for NewTicker")
	}
	t := &fakeTimer{f: f, ch: make(chan time.Time, 1), period: d}
	f.mu.Lock()
	defer f.mu.Unlock()
	t.arm(d)
	return tickerView{t}
}

// BlockUntil blocks until at least n timers/tickers are pending.
// No busy waiting: woken by sync.Cond.
func (f *Fake) BlockUntil(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for len(f.waiters) < n {
		f.cond.Wait()
	}
}

// Waiting returns the number of active timers/tickers.
func (f *Fake) Waiting() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.waiters)
}

// Advance moves the clock forward by d (d <= 0: nothing) and fires, in order of
// their deadline (then creation), all expired timers and ticks.
// While firing, Now() equals the deadline of the current timer.
// Sends never block (channels buffered to 1).
func (f *Fake) Advance(d time.Duration) {
	if d <= 0 {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	target := f.now.Add(d)
	for {
		var next *fakeTimer
		for t := range f.waiters {
			if t.when.After(target) {
				continue
			}
			if next == nil || t.when.Before(next.when) || (t.when.Equal(next.when) && t.seq < next.seq) {
				next = t
			}
		}
		if next == nil {
			break
		}
		if next.when.After(f.now) {
			f.now = next.when
		}
		next.send(next.when)
		if next.period > 0 {
			next.when = next.when.Add(next.period)
		} else {
			delete(f.waiters, next)
			f.cond.Broadcast()
		}
	}
	f.now = target
}

type fakeTimer struct {
	f      *Fake
	ch     chan time.Time
	when   time.Time
	seq    uint64
	period time.Duration // > 0 : ticker
}

// arm schedules the timer for d; f.mu must be held.
func (t *fakeTimer) arm(d time.Duration) {
	f := t.f
	f.seq++
	t.seq = f.seq
	t.when = f.now.Add(d)
	if t.period == 0 && d <= 0 {
		t.send(f.now)
		return
	}
	f.waiters[t] = struct{}{}
	f.cond.Broadcast()
}

// send delivers v without blocking (the tick is lost if the channel is full).
func (t *fakeTimer) send(v time.Time) {
	select {
	case t.ch <- v:
	default:
	}
}

// disarm removes the timer from the active ones and drains the channel; f.mu must be held.
func (t *fakeTimer) disarm() bool {
	_, active := t.f.waiters[t]
	if active {
		delete(t.f.waiters, t)
		t.f.cond.Broadcast()
	}
	select {
	case <-t.ch:
	default:
	}
	return active
}

func (t *fakeTimer) C() <-chan time.Time { return t.ch }

func (t *fakeTimer) Stop() bool {
	t.f.mu.Lock()
	defer t.f.mu.Unlock()
	return t.disarm()
}

func (t *fakeTimer) Reset(d time.Duration) bool {
	t.f.mu.Lock()
	defer t.f.mu.Unlock()
	was := t.disarm()
	t.arm(d)
	return was
}

// tickerView adapts a periodic fakeTimer to the Ticker interface
// (Stop without a return value, Reset changes the period).
type tickerView struct{ t *fakeTimer }

func (v tickerView) C() <-chan time.Time { return v.t.ch }
func (v tickerView) Stop()               { v.t.Stop() }
func (v tickerView) Reset(d time.Duration) {
	if d <= 0 {
		panic("clock: non-positive interval for Ticker.Reset")
	}
	t := v.t
	t.f.mu.Lock()
	defer t.f.mu.Unlock()
	t.disarm()
	t.period = d
	t.arm(d)
}
