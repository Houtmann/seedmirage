package engine

import (
	"context"
	"testing"
	"time"

	"seedmirage/internal/config"
	"seedmirage/internal/events"
	"seedmirage/internal/trackertest"
)

// At most one rotation every 10 min, even if the active torrent has already been
// without leechers for longer than rotateIdleAfter.
func TestIdleRotationSpacedByTenMinutes(t *testing.T) {
	trk := trackertest.NewHTTP(t)
	h := newHarness(t, func(c *config.Config) {
		c.KeepIdleTorrents = true
		c.MaxActiveTorrents = 1
		c.RotateIdleAfter = config.Duration(time.Minute)
	})
	a := h.torrent("a", trk)
	b := h.torrent("b", trk)
	swarm(trk, map[string][2]int{a.Hex(): {5, 0}, b.Hex(): {5, 0}}) // both without leechers
	scanLibrary(t, h)
	ctx := context.Background()
	h.eng.cache.Set(b, 10, 20)
	h.start()
	h.wait("announce.ok a", is(events.AnnounceOK, a))

	h.clk.Advance(61 * time.Second)
	h.eng.tickLocked(ctx) // synchronous tick: the engine loop may also have done it, rotation is idempotent
	h.wait("seed.stopped a", is(events.SeedStopped, a))
	h.wait("seed.started b", is(events.SeedStarted, b))
	h.wait("announce.ok b", is(events.AnnounceOK, b))

	// b has had no leechers for over a minute and a is interesting, but less than 10 min have passed.
	h.eng.cache.Set(a, 10, 20)
	h.clk.Advance(2 * time.Minute)
	h.eng.tickLocked(ctx)
	if n := h.count(events.SeedStopped); n != 1 {
		t.Fatalf("%d seed.stopped after 2 min, want 1 (one rotation per 10 min)", n)
	}

	h.eng.cache.Set(a, 10, 20)
	h.clk.Advance(9 * time.Minute)
	h.eng.tickLocked(ctx)
	h.wait("seed.stopped b", is(events.SeedStopped, b))
	h.wait("seed.started a", is(events.SeedStarted, a))
}

// The swarm cache expires after 3 h: a rotation never relies on an old result.
func TestIdleRotationIgnoresStaleCandidate(t *testing.T) {
	trk := trackertest.NewHTTP(t)
	h := newHarness(t, func(c *config.Config) {
		c.KeepIdleTorrents = true
		c.MaxActiveTorrents = 1
		c.RotateIdleAfter = config.Duration(time.Minute)
	})
	a := h.torrent("a", trk)
	b := h.torrent("b", trk)
	swarm(trk, map[string][2]int{a.Hex(): {5, 0}})
	scanLibrary(t, h)
	h.eng.cache.Set(b, 10, 20)
	h.start()
	h.wait("announce.ok a", is(events.AnnounceOK, a))
	h.clk.Advance(swarmTTL + time.Second)
	h.eng.tickLocked(context.Background())
	if n := h.count(events.SeedStopped); n != 0 {
		t.Errorf("%d seed.stopped: rotation on a stale result", n)
	}
}
