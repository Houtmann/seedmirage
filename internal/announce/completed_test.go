package announce

import (
	"context"
	"errors"
	"testing"
	"time"

	"seedmirage/internal/emulation"
	"seedmirage/internal/tracker"
)

const size = 1 << 20

func eventsOf(calls []call) []emulation.Event {
	out := make([]emulation.Event, len(calls))
	for i, c := range calls {
		out[i] = c.params.Event
	}
	return out
}

// completed is sent only once, right away (without waiting for the interval).
func TestCompletedImmediateAndOnce(t *testing.T) {
	h := newHarness(t, [][]string{{urlA}}, Options{})
	h.stats.left.Store(size)
	h.start()
	h.cl.waitCalls(1)
	h.clk.BlockUntil(1)
	h.stats.down.Store(size)
	h.stats.left.Store(0)
	h.a.NotifyCompleted()
	calls := h.cl.waitCalls(2)
	if calls[1].params.Event != emulation.EventCompleted || calls[1].at != t0 {
		t.Fatalf("2nd announce: %v at %v, want completed at t0", calls[1].params.Event, calls[1].at)
	}
	if p := calls[1].params; p.Left != 0 || p.Downloaded != size {
		t.Errorf("completed : %+v", p)
	}
	h.a.NotifyCompleted() // idempotent
	h.clk.BlockUntil(1)
	h.clk.Advance(1800 * time.Second)
	h.cl.waitCalls(3)
	h.clk.BlockUntil(1)
	h.clk.Advance(1800 * time.Second)
	calls = h.cl.waitCalls(4)
	want := []emulation.Event{emulation.EventStarted, emulation.EventCompleted, emulation.EventNone, emulation.EventNone}
	for i, ev := range eventsOf(calls) {
		if ev != want[i] {
			t.Fatalf("events = %v, want %v", eventsOf(calls), want)
		}
	}
	if err := h.stop(); err != nil {
		t.Fatal(err)
	}
}

// A completed failure makes it retry (with the backoff), without duplicates after the success.
func TestCompletedRetriedAfterFailure(t *testing.T) {
	h := newHarness(t, [][]string{{urlA}}, Options{})
	h.cl.fn = func(n int, _ call, _ context.Context) (*tracker.Response, error) {
		if n == 2 {
			return nil, errors.New("tracker down")
		}
		return &tracker.Response{Interval: 1800 * time.Second}, nil
	}
	h.stats.left.Store(size)
	h.start()
	h.cl.waitCalls(1)
	h.clk.BlockUntil(1)
	h.stats.down.Store(size)
	h.stats.left.Store(0)
	h.a.NotifyCompleted()
	h.cl.waitCalls(2)
	h.clk.BlockUntil(1)
	h.clk.Advance(30 * time.Second) // backoff de base
	calls := h.cl.waitCalls(3)
	if calls[1].params.Event != emulation.EventCompleted || calls[2].params.Event != emulation.EventCompleted {
		t.Fatalf("events = %v, want completed twice", eventsOf(calls))
	}
	h.clk.BlockUntil(1)
	h.clk.Advance(1800 * time.Second)
	calls = h.cl.waitCalls(4)
	if calls[3].params.Event != emulation.EventNone {
		t.Errorf("after the success: %v, want a regular announce", calls[3].params.Event)
	}
}

// NotifyCompleted before the started succeeds: completed waits for that success, then goes right away.
func TestCompletedWaitsForStarted(t *testing.T) {
	h := newHarness(t, [][]string{{urlA}}, Options{})
	h.cl.fn = func(n int, _ call, _ context.Context) (*tracker.Response, error) {
		if n == 1 {
			return nil, errors.New("tracker down")
		}
		return &tracker.Response{Interval: 1800 * time.Second}, nil
	}
	h.start()
	h.cl.waitCalls(1)
	h.clk.BlockUntil(1) // backoff of the started
	h.a.NotifyCompleted()
	h.clk.Advance(30 * time.Second)
	calls := h.cl.waitCalls(3)
	want := []emulation.Event{emulation.EventStarted, emulation.EventStarted, emulation.EventCompleted}
	for i, ev := range eventsOf(calls) {
		if ev != want[i] {
			t.Fatalf("events = %v, want %v", eventsOf(calls), want)
		}
	}
}

// No NotifyCompleted: never a completed (torrent already complete at startup).
func TestNoCompletedWithoutNotify(t *testing.T) {
	h := newHarness(t, [][]string{{urlA}}, Options{})
	h.start()
	h.cl.waitCalls(1)
	for i := 1; i <= 2; i++ {
		h.clk.BlockUntil(1)
		h.clk.Advance(1800 * time.Second)
		h.cl.waitCalls(1 + i)
	}
	for _, c := range h.cl.snapshot() {
		if c.params.Event == emulation.EventCompleted {
			t.Fatal("completed sent without request")
		}
	}
}

// downloaded does not decrease and left does not increase within a session (invariant 1).
func TestDownloadedLeftMonotonic(t *testing.T) {
	h := newHarness(t, [][]string{{urlA}}, Options{})
	h.stats.left.Store(size)
	h.start()
	h.cl.waitCalls(1)
	vals := [][2]int64{{500, size - 500}, {200, size - 200}, {900, size - 900}}
	for i, v := range vals {
		h.clk.BlockUntil(1)
		h.stats.down.Store(v[0])
		h.stats.left.Store(v[1])
		h.clk.Advance(1800 * time.Second)
		h.cl.waitCalls(2 + i)
	}
	var prevD int64
	prevL := int64(size)
	for i, c := range h.cl.snapshot() {
		p := c.params
		if p.Downloaded < prevD || p.Left > prevL {
			t.Errorf("call %d: downloaded=%d left=%d (previous %d, %d)", i, p.Downloaded, p.Left, prevD, prevL)
		}
		prevD, prevL = p.Downloaded, p.Left
	}
}
