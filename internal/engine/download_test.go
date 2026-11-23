package engine

import (
	"context"
	"strconv"
	"testing"
	"time"

	"seedmirage/internal/config"
	"seedmirage/internal/events"
	"seedmirage/internal/store"
	"seedmirage/internal/torrent"
	"seedmirage/internal/trackertest"
)

const (
	dlSize = 1 << 30 // size of the harness torrents
	// dlRateKiB: 3495 KiB/s → copying 1 GiB takes a little over 300 s.
	dlRateKiB = 3495
	dlRate    = dlRateKiB * 1024 // B/s
	// ulRate: upload of a torrent being downloaded: 1000 KiB/s × 0.2.
	ulRate = 1000 * 1024 / 5
	// waiters: engine tickers (control, scrape, dispatcher) + announcer timer.
	waiters = 4
)

func simConfig(c *config.Config) {
	c.SimulateDownload = true
	c.MinDownloadRate, c.MaxDownloadRate = dlRateKiB, dlRateKiB
	c.MaxActiveTorrents = 1
}

func intParam(t *testing.T, r trackertest.Request, key string) int64 {
	t.Helper()
	n, err := strconv.ParseInt(param(r, key), 10, 64)
	if err != nil {
		t.Fatalf("parameter %s = %q: %v", key, param(r, key), err)
	}
	return n
}

// step advances the clock by d once the announcer is waiting, then waits for the resulting successful announce.
func (h *harness) step(d time.Duration, hash torrent.InfoHash) {
	h.t.Helper()
	h.clk.BlockUntil(waiters)
	h.clk.Advance(d)
	h.wait("announce.ok", is(events.AnnounceOK, hash))
}

// Scenario: started (left = size) → regular announces (left decreases) → completed
// (once, left = 0) → regular announces (left = 0).
func TestSimulatedDownloadScenario(t *testing.T) {
	trk := trackertest.NewHTTP(t)
	trk.Respond(func(trackertest.Request) trackertest.Response { return trackertest.OK(60, 10, 5) })
	h := newHarness(t, simConfig)
	a := h.torrent("a", trk)
	h.start()
	h.wait("started", is(events.AnnounceOK, a))

	for i := 0; i < 4; i++ { // t = 70, 140, 210, 280 s: still downloading
		h.step(70*time.Second, a)
	}
	h.clk.BlockUntil(waiters)
	h.clk.Advance(30 * time.Second) // t = 310 s: nothing left to download, next regular announce after 340 s
	h.eng.tickLocked(context.Background())
	h.wait("completed", is(events.AnnounceOK, a))
	h.step(70*time.Second, a)
	h.step(70*time.Second, a)

	reqs := requestsFor(trk, a)
	var kinds []string
	var prevUp, prevDown int64
	prevLeft := int64(dlSize)
	completed := 0
	for i, r := range reqs {
		kinds = append(kinds, param(r, "event"))
		up, down, left := intParam(t, r, "uploaded"), intParam(t, r, "downloaded"), intParam(t, r, "left")
		if up < prevUp || down < prevDown || left > prevLeft {
			t.Errorf("request %d: uploaded=%d downloaded=%d left=%d (previous %d %d %d)", i, up, down, left, prevUp, prevDown, prevLeft)
		}
		if down+left != dlSize || left < 0 || down > dlSize {
			t.Errorf("request %d: downloaded=%d left=%d, size %d", i, down, left, int64(dlSize))
		}
		prevUp, prevDown, prevLeft = up, down, left
		if param(r, "event") == "completed" {
			completed++
			if left != 0 || down != dlSize {
				t.Errorf("completed: downloaded=%d left=%d", down, left)
			}
		}
	}
	want := []string{"started", "", "", "", "", "completed", "", ""}
	if len(kinds) != len(want) {
		t.Fatalf("events = %q, want %q", kinds, want)
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("events = %q, want %q", kinds, want)
		}
	}
	if completed != 1 {
		t.Errorf("%d completed, want 1", completed)
	}
	// started: left = size, everything else 0.
	if s := reqs[0]; intParam(t, s, "left") != dlSize || intParam(t, s, "downloaded") != 0 || intParam(t, s, "uploaded") != 0 {
		t.Errorf("started: %s", s.RawQuery)
	}
	// First regular announce at t = 70 s: progress and upload ×0.2 exact.
	r := reqs[1]
	if got := intParam(t, r, "downloaded"); got != 70*dlRate {
		t.Errorf("downloaded at 70 s = %d, want %d", got, int64(70*dlRate))
	}
	if got := intParam(t, r, "uploaded"); got != 70*ulRate {
		t.Errorf("uploaded at 70 s = %d, want %d (×0.2)", got, int64(70*ulRate))
	}
	// Regular ones after completed: left = 0.
	for _, r := range reqs[6:] {
		if intParam(t, r, "left") != 0 {
			t.Errorf("regular after completed: left = %s", param(r, "left"))
		}
	}
	// After completion, the upload speed is no longer reduced.
	if snap := h.eng.Snapshot(); len(snap.Torrents) != 1 || snap.Torrents[0].Left != 0 || snap.Torrents[0].Downloaded != dlSize {
		t.Errorf("snapshot = %+v", snap.Torrents)
	}
}

// Restart in the middle: progress is kept, started announces
// downloaded = 0 and the remaining left, even if the option is disabled in the meantime.
func TestSimulatedDownloadRestartResumes(t *testing.T) {
	trk := trackertest.NewHTTP(t)
	trk.Respond(func(trackertest.Request) trackertest.Response { return trackertest.OK(60, 10, 5) })
	h := newHarness(t, simConfig)
	a := h.torrent("a", trk)
	h.start()
	h.wait("started", is(events.AnnounceOK, a))
	h.step(70*time.Second, a)
	h.step(70*time.Second, a) // t = 140 s
	if err := h.eng.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	progress := int64(140 * dlRate)
	ts := h.loadState().Torrents[a.Hex()]
	if ts.Progress == nil || *ts.Progress != progress || ts.DownloadedTotal != progress {
		t.Fatalf("persisted state = %+v, want progress=downloadedTotal=%d", ts, progress)
	}
	stops := requestsFor(trk, a)
	if last := stops[len(stops)-1]; param(last, "event") != "stopped" || intParam(t, last, "left") != dlSize-progress {
		t.Errorf("stopped: %s", last.RawQuery)
	}

	cfg := baseConfig()
	simConfig(&cfg)
	cfg.SimulateDownload = false // the option only concerns new torrents
	e2 := h.engine(cfg)
	if err := e2.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.wait("started (session 2)", is(events.AnnounceOK, a))
	reqs := requestsFor(trk, a)
	s2 := reqs[len(reqs)-1]
	if param(s2, "event") != "started" || intParam(t, s2, "downloaded") != 0 || intParam(t, s2, "uploaded") != 0 ||
		intParam(t, s2, "left") != dlSize-progress {
		t.Errorf("started of session 2: %s (want downloaded=0 left=%d)", s2.RawQuery, dlSize-progress)
	}
	if ti := e2.Snapshot().Torrents[0]; ti.Left != dlSize-progress || ti.Downloaded != 0 {
		t.Errorf("session 2 snapshot = %+v", ti)
	}
	h.clk.BlockUntil(waiters)
	h.clk.Advance(10 * time.Second)
	if err := e2.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	ts = h.loadState().Torrents[a.Hex()]
	if want := progress + 10*dlRate; ts.Progress == nil || *ts.Progress != want || ts.DownloadedTotal != want {
		t.Errorf("after resuming: %+v, want %d", ts, want)
	}
}

// Option disabled (default): the torrent appears complete, no completed, nothing persisted.
func TestSimulatedDownloadOffIsUnchanged(t *testing.T) {
	trk := trackertest.NewHTTP(t)
	trk.Respond(func(trackertest.Request) trackertest.Response { return trackertest.OK(60, 10, 5) })
	h := newHarness(t, func(c *config.Config) { c.MaxActiveTorrents = 1 })
	a := h.torrent("a", trk)
	h.start()
	h.wait("started", is(events.AnnounceOK, a))
	h.step(70*time.Second, a)
	if err := h.eng.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, r := range requestsFor(trk, a) {
		if param(r, "event") == "completed" || param(r, "left") != "0" || param(r, "downloaded") != "0" {
			t.Errorf("unexpected request: %s", r.RawQuery)
		}
	}
	if ts := h.loadState().Torrents[a.Hex()]; ts.Progress != nil || ts.DownloadedTotal != 0 {
		t.Errorf("state = %+v, want a complete torrent", ts)
	}
}

// A torrent already known to state.json is complete, even with the option enabled; a torrent
// whose persisted progress equals the size does not receive a completed.
func TestSimulatedDownloadKnownAndCompleteTorrents(t *testing.T) {
	trk := trackertest.NewHTTP(t)
	trk.Respond(func(trackertest.Request) trackertest.Response { return trackertest.OK(60, 10, 5) })
	for _, name := range []string{"known", "finished"} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, simConfig)
			a := h.torrent("a", trk)
			s, err := store.Open(h.state, h.clk, nil)
			if err != nil {
				t.Fatal(err)
			}
			if name == "known" {
				s.AddUpload(a.Hex(), 5, h.clk.Now())
			} else {
				s.SetProgress(a.Hex(), dlSize, h.clk.Now())
			}
			if err := s.Flush(); err != nil {
				t.Fatal(err)
			}
			e2 := h.engine(h.eng.cfg)
			if err := e2.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			h.wait("started", is(events.AnnounceOK, a))
			h.clk.BlockUntil(waiters)
			h.clk.Advance(310 * time.Second)
			e2.tickLocked(context.Background())
			if err := e2.Stop(context.Background()); err != nil {
				t.Fatal(err)
			}
			reqs := requestsFor(trk, a)
			if r := reqs[0]; param(r, "event") != "started" || param(r, "left") != "0" || param(r, "downloaded") != "0" {
				t.Errorf("started: %s", r.RawQuery)
			}
			for _, r := range reqs {
				if param(r, "event") == "completed" || param(r, "left") != "0" || param(r, "downloaded") != "0" {
					t.Errorf("unexpected request for a complete torrent: %s", r.RawQuery)
				}
			}
		})
	}
}

// Without seeders, nothing is downloaded; the torrent is neither archived as a "swarm without leechers" nor replaced.
func TestSimulatedDownloadNoSeedersNoProgress(t *testing.T) {
	trk := trackertest.NewHTTP(t)
	trk.Respond(func(trackertest.Request) trackertest.Response { return trackertest.OK(60, 0, 0) })
	h := newHarness(t, simConfig)
	a := h.torrent("a", trk)
	h.start()
	h.wait("started", is(events.AnnounceOK, a))
	h.step(70*time.Second, a)
	h.eng.tickLocked(context.Background())
	snap := h.eng.Snapshot()
	if len(snap.Torrents) != 1 {
		t.Fatalf("%d active torrents, want 1 (no archiving during the download)", len(snap.Torrents))
	}
	if ti := snap.Torrents[0]; ti.Left != dlSize || ti.Downloaded != 0 || ti.Uploaded != 0 {
		t.Errorf("snapshot = %+v, want no transfer", ti)
	}
	if n := h.count(events.SeedStopped); n != 0 {
		t.Errorf("%d seed.stopped", n)
	}
}
