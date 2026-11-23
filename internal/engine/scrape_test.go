package engine

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"seedmirage/internal/clock"
	"seedmirage/internal/config"
	"seedmirage/internal/emulation"
	"seedmirage/internal/events"
	"seedmirage/internal/torrent"
	"seedmirage/internal/torrenttest"
	"seedmirage/internal/tracker"
	"seedmirage/internal/trackertest"
)

// scrapeBody builds a bencoded scrape response (sorted keys).
func scrapeBody(by map[torrent.InfoHash][2]int, minReq int) trackertest.Response {
	hashes := make([]torrent.InfoHash, 0, len(by))
	for h := range by {
		hashes = append(hashes, h)
	}
	slices.SortFunc(hashes, func(a, b torrent.InfoHash) int { return bytes.Compare(a[:], b[:]) })
	var b bytes.Buffer
	b.WriteString("d5:filesd")
	for _, h := range hashes {
		fmt.Fprintf(&b, "20:%sd8:completei%de10:downloadedi0e10:incompletei%dee", h[:], by[h][0], by[h][1])
	}
	b.WriteString("e")
	if minReq > 0 {
		fmt.Fprintf(&b, "5:flagsd20:min_request_intervali%dee", minReq)
	}
	b.WriteString("e")
	return trackertest.Response{Body: b.Bytes()}
}

// scrapeTracker answers scrapes (path /scrape) with by, or with an error if fail; announces: 10 seeders, 5 leechers.
func scrapeTracker(trk *trackertest.HTTPTracker, by map[torrent.InfoHash][2]int, minReq int, fail bool) {
	trk.Respond(func(r trackertest.Request) trackertest.Response {
		if strings.HasSuffix(r.Path, "/scrape") {
			if fail {
				return trackertest.ServerError()
			}
			return scrapeBody(by, minReq)
		}
		return trackertest.OK(1800, 10, 5)
	})
}

func scrapeRequests(trk *trackertest.HTTPTracker) (out []trackertest.Request) {
	for _, r := range trk.Requests() {
		if strings.HasSuffix(r.Path, "/scrape") {
			out = append(out, r)
		}
	}
	return out
}

// scrapedHashes decodes the info_hash values of a scrape request.
func scrapedHashes(t *testing.T, r trackertest.Request) []torrent.InfoHash {
	t.Helper()
	var out []torrent.InfoHash
	for _, kv := range strings.Split(r.RawQuery, "&") {
		k, v, _ := strings.Cut(kv, "=")
		if k != "info_hash" {
			continue
		}
		raw, err := url.QueryUnescape(v)
		if err != nil || len(raw) != 20 {
			t.Fatalf("unreadable info_hash %q", v)
		}
		out = append(out, torrent.InfoHash([]byte(raw)))
	}
	return out
}

// scanLibrary loads torrents/ without starting the engine (scrape rounds are triggered by hand).
func scanLibrary(t *testing.T, h *harness) {
	t.Helper()
	if _, err := h.eng.lib.Scan(); err != nil {
		t.Fatal(err)
	}
}

func swarmCfg(c *config.Config) { c.Selection = config.SelectionSwarm }

func TestSwarmSelectorOrdersByScoreUnknownLast(t *testing.T) {
	clk := clock.NewFake(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	cache := NewSwarmCache(clk)
	mk := func(b byte) *torrent.Torrent {
		return &torrent.Torrent{InfoHash: torrent.InfoHash{b}, Name: string('a' + b)}
	}
	a, b, c, d := mk(0), mk(1), mk(2), mk(3)
	cache.Set(a.InfoHash, 10, 100) // weight ≈ 90
	cache.Set(b.InfoHash, 10, 1)   // weight ≈ 0.09
	cache.Set(c.InfoHash, 10, 0)   // known, without leechers
	// d: unknown
	for seed := range uint64(20) {
		sel := SwarmSelector{Cache: cache, Rand: rand.New(rand.NewPCG(seed, 1))} //nolint:gosec // deterministic test
		got := sel.Pick([]*torrent.Torrent{d, c, b, a}, 4)
		want := []*torrent.Torrent{a, b, c, d}
		if !slices.Equal(got, want) {
			t.Fatalf("seed %d: order %v, want a b c d", seed, names(got))
		}
		if got := sel.Pick([]*torrent.Torrent{d, c, b, a}, 1); len(got) != 1 || got[0] != a {
			t.Fatalf("seed %d: Pick(1) = %v", seed, names(got))
		}
	}
	// Stale result (> 3 h): the swarm becomes unknown again.
	clk.Advance(swarmTTL + time.Second)
	if _, ok := cache.Score(a.InfoHash); ok {
		t.Error("stale result still used")
	}
}

func names(ts []*torrent.Torrent) []byte {
	out := make([]byte, len(ts))
	for i, t := range ts {
		out[i] = t.InfoHash[0]
	}
	return out
}

// Criterion: candidates sorted by score coming from a real scrape (fake tracker);
// the request carries the headers and encoding of the profile.
func TestScrapeRanksCandidatesAndFollowsProfile(t *testing.T) {
	trk := trackertest.NewHTTP(t)
	h := newHarness(t, func(c *config.Config) { swarmCfg(c); c.MaxActiveTorrents = 1 })
	a := h.torrent("a", trk)
	b := h.torrent("b", trk)
	c := h.torrent("c", trk)
	scrapeTracker(trk, map[torrent.InfoHash][2]int{a: {10, 0}, b: {10, 50}, c: {10, 5}}, 0, false)
	scanLibrary(t, h)

	h.eng.scrapeRound(context.Background())

	reqs := scrapeRequests(trk)
	if len(reqs) != 1 {
		t.Fatalf("%d scrapes, want 1 (one batch for the 3 torrents)", len(reqs))
	}
	if got := scrapedHashes(t, reqs[0]); len(got) != 3 {
		t.Fatalf("%d info_hash in the batch, want 3", len(got))
	}
	p, err := emulation.LoadEmbedded("qbittorrent-5.3.0")
	if err != nil {
		t.Fatal(err)
	}
	var wantNames []string
	for _, hd := range p.Headers {
		wantNames = append(wantNames, hd.Name)
	}
	if got := reqs[0].HeaderNames(); len(got) != len(wantNames)+1 || !slices.Equal(got[1:], wantNames) {
		t.Errorf("scrape headers %v, want Host then %v", got, wantNames)
	}
	if ua := reqs[0].HeaderValue("User-Agent"); ua == "" || ua != headerOf(p, "User-Agent") {
		t.Errorf("scrape User-Agent %q, profile %q", ua, headerOf(p, "User-Agent"))
	}
	if !strings.Contains(reqs[0].RawQuery, "info_hash="+emulation.Encode(a[:], p.Encoding)) {
		t.Errorf("info_hash not encoded like the profile: %s", reqs[0].RawQuery)
	}

	// The engine starts the best candidate (b: 50 leechers), not a draw.
	h.start()
	if got := h.eng.Snapshot().Torrents; len(got) != 1 || got[0].InfoHash != b {
		t.Fatalf("active = %v, want b", got)
	}
	// The engine loop did a round at startup: the tracker is rate-limited, no 2nd request.
	if n := len(scrapeRequests(trk)); n != 1 {
		t.Errorf("%d scrapes after Start, want 1", n)
	}
}

func headerOf(p *emulation.Profile, name string) string {
	for _, hd := range p.Headers {
		if hd.Name == name {
			return hd.Value
		}
	}
	return ""
}

// A hot profile change changes the headers of subsequent scrapes.
func TestScrapeHeadersFollowHotProfileChange(t *testing.T) {
	trk := trackertest.NewHTTP(t)
	h := newHarness(t, swarmCfg)
	a := h.torrent("a", trk)
	scrapeTracker(trk, map[torrent.InfoHash][2]int{a: {1, 1}}, 0, false)
	scanLibrary(t, h)
	h.eng.scrapeRound(context.Background())

	cfg := h.eng.Snapshot().Config
	cfg.Profile = "transmission-4.1.4"
	if err := h.eng.ApplyConfig(cfg); err != nil {
		t.Fatal(err)
	}
	h.clk.Advance(scrapeMinGap)
	h.eng.scrapeRound(context.Background())

	reqs := scrapeRequests(trk)
	if len(reqs) != 2 {
		t.Fatalf("%d scrapes, want 2", len(reqs))
	}
	p1, _ := emulation.LoadEmbedded("qbittorrent-5.3.0")
	p2, _ := emulation.LoadEmbedded("transmission-4.1.4")
	if got := reqs[0].HeaderValue("User-Agent"); got != headerOf(p1, "User-Agent") {
		t.Errorf("1st scrape: UA %q", got)
	}
	if got := reqs[1].HeaderValue("User-Agent"); got != headerOf(p2, "User-Agent") || got == headerOf(p1, "User-Agent") {
		t.Errorf("2nd scrape after profile change: UA %q, want %q", got, headerOf(p2, "User-Agent"))
	}
}

// Criterion: a tracker that does not scrape is not queried again before 30 min.
func TestScrapeFailureBlocksTrackerFor30Minutes(t *testing.T) {
	trk := trackertest.NewHTTP(t)
	h := newHarness(t, swarmCfg)
	h.torrent("a", trk)
	h.torrent("b", trk)
	scrapeTracker(trk, nil, 0, true)
	scanLibrary(t, h)
	ctx := context.Background()

	h.eng.scrapeRound(ctx)
	for range 29 {
		h.clk.Advance(time.Minute)
		h.eng.scrapeRound(ctx)
	}
	if n := len(scrapeRequests(trk)); n != 1 {
		t.Fatalf("%d scrapes before 30 min, want 1", n)
	}
	h.clk.Advance(time.Minute)
	h.eng.scrapeRound(ctx)
	if n := len(scrapeRequests(trk)); n != 2 {
		t.Fatalf("%d scrapes at 30 min, want 2", n)
	}
	// Torrents marked "unknown": no entry in the cache.
	for _, tr := range h.eng.lib.Torrents() {
		if _, ok := h.eng.cache.Get(tr.InfoHash); ok {
			t.Errorf("%s known although the scrape fails", tr.Name)
		}
	}
}

// A tracker without scrape (announce URL not convertible) is not queried at all, not even in a loop.
func TestScrapeUnsupportedTrackerIsNotRetried(t *testing.T) {
	trk := trackertest.NewHTTP(t)
	h := newHarness(t, swarmCfg)
	o := torrenttest.Options{Name: "a", Announce: "http://" + trk.Addr() + "/tracker", Length: 1 << 30, PieceLength: 1 << 24}
	if err := os.WriteFile(filepath.Join(h.dir, "a.torrent"), torrenttest.Build(o), 0o600); err != nil {
		t.Fatal(err)
	}
	scanLibrary(t, h)
	ctx := context.Background()
	h.eng.scrapeRound(ctx)
	for range 59 {
		h.clk.Advance(time.Minute)
		h.eng.scrapeRound(ctx)
	}
	if n := len(trk.Requests()); n != 0 {
		t.Errorf("%d requests to a tracker without scrape (ErrScrapeUnsupported is detected without network)", n)
	}
}

// Criterion: bounded number of requests — 1 per tracker per 30 min (or min_request_interval if longer).
func TestScrapeRequestsAreBoundedOverSixHours(t *testing.T) {
	for _, tc := range []struct {
		name   string
		minReq int // seconds
		want   int
	}{
		{"30 min", 0, 13},                     // t = 0, 30, …, 360 min
		{"min_request_interval 1 h", 3600, 7}, // t = 0, 60, …, 360 min
	} {
		t.Run(tc.name, func(t *testing.T) {
			trk := trackertest.NewHTTP(t)
			h := newHarness(t, swarmCfg)
			by := map[torrent.InfoHash][2]int{}
			for i := range 5 {
				by[h.torrent(fmt.Sprintf("t%d", i), trk)] = [2]int{3, i}
			}
			scrapeTracker(trk, by, tc.minReq, false)
			scanLibrary(t, h)
			ctx := context.Background()
			h.eng.scrapeRound(ctx)
			for range 360 {
				h.clk.Advance(time.Minute)
				h.eng.scrapeRound(ctx)
			}
			if got := len(scrapeRequests(trk)); got != tc.want {
				t.Errorf("%d scrapes in 6 simulated hours, want %d", got, tc.want)
			}
		})
	}
}

// Batches: at most MaxHTTPScrapeHashes per HTTP request, torrents rotate.
func TestScrapeHTTPBatchesAreBoundedAndRotate(t *testing.T) {
	trk := trackertest.NewHTTP(t)
	h := newHarness(t, swarmCfg)
	by := map[torrent.InfoHash][2]int{}
	for i := range 120 {
		by[h.torrent(fmt.Sprintf("t%03d", i), trk)] = [2]int{1, 1}
	}
	scrapeTracker(trk, by, 0, false)
	scanLibrary(t, h)
	ctx := context.Background()
	for range 3 {
		h.eng.scrapeRound(ctx)
		h.clk.Advance(scrapeMinGap)
	}
	reqs := scrapeRequests(trk)
	if len(reqs) != 3 {
		t.Fatalf("%d scrapes, want 3", len(reqs))
	}
	seen := map[torrent.InfoHash]bool{}
	for i, r := range reqs {
		hs := scrapedHashes(t, r)
		if len(hs) > tracker.MaxHTTPScrapeHashes {
			t.Errorf("request %d: %d hashes (> %d)", i, len(hs), tracker.MaxHTTPScrapeHashes)
		}
		for _, x := range hs {
			if seen[x] && i < 2 { // 3rd batch: 20 new ones + the oldest
				t.Errorf("request %d: %s already scraped while others are waiting", i, x)
			}
			seen[x] = true
		}
	}
	if len(seen) != 120 {
		t.Errorf("%d torrents covered in 3 requests, want 120", len(seen))
	}
}

// Only pending torrents are scraped, and only with selection=swarm.
func TestScrapeOnlyWaitingTorrentsAndOnlyForSwarm(t *testing.T) {
	trk := trackertest.NewHTTP(t)
	h := newHarness(t, func(c *config.Config) { swarmCfg(c); c.MaxActiveTorrents = 1 })
	h.torrent("a", trk)
	h.torrent("b", trk)
	scrapeTracker(trk, nil, 0, false)
	h.start()
	// The startup round runs in the engine goroutine: we wait for its effect.
	trk.WaitRequests(2, waitBound) // 1 announce + 1 scrape
	reqs := scrapeRequests(trk)
	if len(reqs) != 1 {
		t.Fatalf("%d scrapes, want 1", len(reqs))
	}
	active := h.eng.Snapshot().Torrents
	if len(active) != 1 {
		t.Fatalf("%d active", len(active))
	}
	hs := scrapedHashes(t, reqs[0])
	if len(hs) != 1 || hs[0] == active[0].InfoHash {
		t.Errorf("the scrape contains %v: must be the only pending torrent, not the active %s", hs, active[0].InfoHash)
	}

	// selection=random: no more scrapes, even 31 min later.
	cfg := h.eng.Snapshot().Config
	cfg.Selection = config.SelectionRandom
	if err := h.eng.ApplyConfig(cfg); err != nil {
		t.Fatal(err)
	}
	h.eng.scrapeRound(context.Background())
	h.clk.Advance(scrapeMinGap + time.Minute)
	h.eng.scrapeRound(context.Background())
	if n := len(scrapeRequests(trk)); n != 1 {
		t.Errorf("%d scrapes with selection=random, want 1 (the earlier one)", n)
	}
}

// Criterion: rotation after 6 simulated hours without leechers (keepIdleTorrents=true);
// the replaced torrent receives "stopped", is not archived, and the replacement has leechers.
func TestIdleTorrentRotatedAfterSixHours(t *testing.T) {
	trk := trackertest.NewHTTP(t)
	h := newHarness(t, func(c *config.Config) { c.KeepIdleTorrents = true; c.MaxActiveTorrents = 1 })
	a := h.torrent("a", trk)
	b := h.torrent("b", trk)
	swarm(trk, map[string][2]int{a.Hex(): {5, 0}}) // a: no leechers; b: 5 leechers
	scanLibrary(t, h)
	h.eng.cache.Set(b, 10, 20) // scrape result
	h.start()
	h.wait("announce.ok a", is(events.AnnounceOK, a))

	step := 40 * time.Minute // > interval + jitter: one announce per step
	for i := 1; i <= 8; i++ {
		if i == 8 {
			h.eng.cache.Set(b, 10, 20) // fresh result (the cache forgets after 3 h)
		}
		h.clk.BlockUntil(waiters) // announcer timer registered: otherwise the advance is lost
		h.clk.Advance(step)
		h.wait("announce.ok a", is(events.AnnounceOK, a))
		if h.count(events.SeedStopped) != 0 {
			t.Fatalf("rotation after only %v", time.Duration(i)*step)
		}
	}
	h.clk.BlockUntil(waiters)
	h.clk.Advance(step) // exactly 6 h since the first announce without leechers
	h.wait("seed.stopped a", is(events.SeedStopped, a))
	h.wait("seed.started b", is(events.SeedStarted, b))

	if h.count(events.TorrentArchived) != 0 {
		t.Error("the rotated torrent must not be archived")
	}
	if _, err := os.Stat(filepath.Join(h.dir, "a.torrent")); err != nil {
		t.Errorf("a must stay in torrents/: %v", err)
	}
	reqs := requestsFor(trk, a)
	if param(reqs[len(reqs)-1], "event") != "stopped" {
		t.Errorf("a: last request %q, want stopped", param(reqs[len(reqs)-1], "event"))
	}
	if got := h.eng.Snapshot().Torrents; len(got) != 1 || got[0].InfoHash != b {
		t.Errorf("active = %v, want b", got)
	}
}

// Without a candidate of score > 0, or with keepIdleTorrents=false, or rotateIdleAfter=0: no rotation.
func TestIdleRotationNeedsCandidateAndSetting(t *testing.T) {
	for _, tc := range []struct {
		name      string
		keep      bool
		after     time.Duration
		candidate bool
	}{
		{"no candidate", true, 6 * time.Hour, false},
		{"rotateIdleAfter=0", true, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trk := trackertest.NewHTTP(t)
			h := newHarness(t, func(c *config.Config) {
				c.KeepIdleTorrents = tc.keep
				c.RotateIdleAfter = config.Duration(tc.after)
				c.MaxActiveTorrents = 1
			})
			a := h.torrent("a", trk)
			b := h.torrent("b", trk)
			swarm(trk, map[string][2]int{a.Hex(): {5, 0}})
			scanLibrary(t, h)
			h.start()
			h.wait("announce.ok a", is(events.AnnounceOK, a))
			for range 10 { // 400 min > 6 h
				if tc.candidate {
					h.eng.cache.Set(b, 10, 20)
				}
				h.clk.BlockUntil(waiters) // announcer timer registered: otherwise the advance is lost
				h.clk.Advance(40 * time.Minute)
				h.wait("announce.ok a", is(events.AnnounceOK, a))
			}
			if n := h.count(events.SeedStopped); n != 0 {
				t.Errorf("%d seed.stopped: unexpected rotation", n)
			}
		})
	}
}
