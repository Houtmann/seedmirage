package engine

import (
	"context"
	"testing"
	"time"

	"seedmirage/internal/bandwidth"
	"seedmirage/internal/config"
	"seedmirage/internal/events"
	"seedmirage/internal/trackertest"
)

// The fake clock starts on Monday 2026-06-01 at 12:00 UTC.
func pauseSchedule(day, rng string) config.Schedule {
	s := config.Schedule{Enabled: true, Timezone: "UTC", Hourly: config.DefaultHourly()}
	if rng != "" {
		s.Pauses = []config.Pause{{Day: day, Range: rng}}
	}
	return s
}

func eventsOf(trk *trackertest.HTTPTracker) []string {
	var out []string
	for _, r := range trk.Requests() {
		out = append(out, param(r, "event"))
	}
	return out
}

// Pause: "stopped" on entry, nothing during, "started" on exit.
func TestSchedulePauseStopsThenResumes(t *testing.T) {
	trk := trackertest.NewHTTP(t)
	h := newHarness(t, func(c *config.Config) { c.Schedule = pauseSchedule("mon", "12:30-13:00") })
	a := h.torrent("a", trk)
	ctx := context.Background()
	h.start()
	h.wait("seed.started a", is(events.SeedStarted, a))
	h.wait("announce.ok a", is(events.AnnounceOK, a))

	h.clk.BlockUntil(waiters) // announcer timer registered: otherwise the advance is lost
	h.clk.Advance(29 * time.Minute)
	h.eng.tickLocked(ctx)
	if n := h.count(events.SeedStopped); n != 0 {
		t.Fatalf("%d seed.stopped before the pause", n)
	}
	if !h.eng.Snapshot().PausedUntil.IsZero() {
		t.Fatal("PausedUntil set outside a pause")
	}

	h.clk.Advance(2 * time.Minute) // 12:31, paused
	snap := h.eng.Snapshot()
	if want := time.Date(2026, 6, 1, 13, 0, 0, 0, time.UTC); !snap.PausedUntil.Equal(want) {
		t.Fatalf("PausedUntil = %v, want %v", snap.PausedUntil, want)
	}
	h.eng.tickLocked(ctx)
	h.wait("seed.stopped a", is(events.SeedStopped, a))
	evs := eventsOf(trk)
	if last := evs[len(evs)-1]; last != "stopped" {
		t.Fatalf("last tracker event %q, want stopped (%v)", last, evs)
	}
	if got := len(h.eng.Snapshot().Torrents); got != 0 {
		t.Fatalf("%d active torrents during the pause", got)
	}

	// During the pause: no start and no archiving, even with a scan.
	started := h.count(events.SeedStarted)
	h.clk.Advance(10 * time.Minute) // 12:41
	h.eng.tickLocked(ctx)
	if n := h.count(events.SeedStarted); n != started {
		t.Fatalf("start during the pause (%d -> %d)", started, n)
	}
	if len(h.eng.lib.Torrents()) != 1 {
		t.Fatal("torrent archived by the pause")
	}

	h.clk.Advance(20 * time.Minute) // 13:01, end of pause
	h.eng.tickLocked(ctx)
	h.wait("seed.started a (resume)", is(events.SeedStarted, a))
	h.wait("announce.ok a (resume)", is(events.AnnounceOK, a))
	evs = eventsOf(trk)
	if len(evs) < 3 || evs[len(evs)-2] != "stopped" || evs[len(evs)-1] != "started" { // new session
		t.Fatalf("tracker sequence %v: want ... stopped, started", evs)
	}
}

// A range that crosses midnight belongs to the day it starts on.
func TestSchedulePauseAcrossMidnight(t *testing.T) {
	trk := trackertest.NewHTTP(t)
	h := newHarness(t, func(c *config.Config) { c.Schedule = pauseSchedule("mon", "23:00-02:00") })
	a := h.torrent("a", trk)
	ctx := context.Background()
	h.start()
	h.wait("seed.started a", is(events.SeedStarted, a))
	h.clk.BlockUntil(waiters)
	h.clk.Advance(11*time.Hour + 30*time.Minute) // Monday 23:30
	h.eng.tickLocked(ctx)
	h.wait("seed.stopped a", is(events.SeedStopped, a))
	h.clk.Advance(time.Hour) // Tuesday 00:30: still paused
	h.eng.tickLocked(ctx)
	if got := len(h.eng.Snapshot().Torrents); got != 0 {
		t.Fatalf("%d active torrents at 00:30", got)
	}
	h.clk.Advance(2 * time.Hour) // 02:30
	h.eng.tickLocked(ctx)
	h.wait("seed.started a", is(events.SeedStarted, a))
}

// ApplyConfig that adds then removes a pause in progress: effect at the next tick.
func TestSchedulePauseAppliedAndRemovedAtRuntime(t *testing.T) {
	trk := trackertest.NewHTTP(t)
	h := newHarness(t, nil)
	a := h.torrent("a", trk)
	ctx := context.Background()
	h.start()
	h.wait("seed.started a", is(events.SeedStarted, a))

	cfg := h.eng.Snapshot().Config
	cfg.Schedule = pauseSchedule("mon", "11:00-14:00") // in progress (12:00)
	if err := h.eng.ApplyConfig(cfg); err != nil {
		t.Fatal(err)
	}
	h.eng.tickLocked(ctx)
	h.wait("seed.stopped a", is(events.SeedStopped, a))
	if h.eng.Snapshot().PausedUntil.IsZero() {
		t.Fatal("PausedUntil not set")
	}

	cfg.Schedule = pauseSchedule("mon", "")
	if err := h.eng.ApplyConfig(cfg); err != nil {
		t.Fatal(err)
	}
	h.eng.tickLocked(ctx)
	h.wait("seed.started a (pause removed)", is(events.SeedStarted, a))
	if !h.eng.Snapshot().PausedUntil.IsZero() {
		t.Fatal("PausedUntil still set")
	}
}

// Schedule disabled (default): no pause, model not wrapped; enabled:
// ScheduledModel, applied and removed hot.
func TestScheduleModelAppliedHot(t *testing.T) {
	h := newHarness(t, nil)
	cfg := h.eng.Snapshot().Config
	m, err := h.eng.newModel(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, wrapped := m.(*bandwidth.ScheduledModel); wrapped {
		t.Fatal("model wrapped while the schedule is disabled")
	}
	cfg.Schedule = pauseSchedule("mon", "")
	if m, err = h.eng.newModel(cfg); err != nil {
		t.Fatal(err)
	}
	if _, wrapped := m.(*bandwidth.ScheduledModel); !wrapped {
		t.Fatal("model not wrapped while the schedule is enabled")
	}
	if err := h.eng.ApplyConfig(cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Schedule.Enabled = false
	if err := h.eng.ApplyConfig(cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Schedule.Timezone = "Mars/Olympus"
	if err := h.eng.ApplyConfig(cfg); err == nil {
		t.Fatal("unknown time zone accepted")
	}
}
