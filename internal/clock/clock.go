// Package clock provides an injectable clock: real in production,
// drivable (Fake) in tests. It is the only package allowed to call
// time.Now and time.Sleep.
package clock

import "time"

// Clock is the program's single source of time.
type Clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
	NewTimer(d time.Duration) Timer
	NewTicker(d time.Duration) Ticker
	Since(t time.Time) time.Duration
}

// Timer is a one-shot timer.
type Timer interface {
	// C returns the channel on which the deadline is signaled.
	C() <-chan time.Time
	// Stop stops the timer; it returns true if it was still active.
	// A value already pending in C is discarded.
	Stop() bool
	// Reset rearms the timer for d; it returns true if it was active.
	// A value already pending in C is discarded.
	Reset(d time.Duration) bool
}

// Ticker emits periodically. Ticks are dropped if nobody reads (buffered channel of 1).
type Ticker interface {
	C() <-chan time.Time
	Stop()
	Reset(d time.Duration)
}

// Real returns the system clock.
func Real() Clock { return realClock{} }

type realClock struct{}

func (realClock) Now() time.Time                         { return time.Now() }
func (realClock) After(d time.Duration) <-chan time.Time { return time.After(d) }
func (realClock) Since(t time.Time) time.Duration        { return time.Since(t) }
func (realClock) NewTimer(d time.Duration) Timer         { return &realTimer{t: time.NewTimer(d)} }
func (realClock) NewTicker(d time.Duration) Ticker       { return &realTicker{t: time.NewTicker(d)} }

type realTimer struct{ t *time.Timer }

func (r *realTimer) C() <-chan time.Time        { return r.t.C }
func (r *realTimer) Stop() bool                 { return r.t.Stop() }
func (r *realTimer) Reset(d time.Duration) bool { return r.t.Reset(d) }

type realTicker struct{ t *time.Ticker }

func (r *realTicker) C() <-chan time.Time   { return r.t.C }
func (r *realTicker) Stop()                 { r.t.Stop() }
func (r *realTicker) Reset(d time.Duration) { r.t.Reset(d) }
