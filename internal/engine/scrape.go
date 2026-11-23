package engine

import (
	"context"
	"net/url"
	"sort"
	"sync"
	"time"

	"seedmirage/internal/bandwidth"
	"seedmirage/internal/clock"
	"seedmirage/internal/config"
	"seedmirage/internal/emulation"
	"seedmirage/internal/torrent"
	"seedmirage/internal/tracker"
)

// Load imposed on trackers: only pending
// torrents, only with selection=swarm, and for each tracker at most one request
// every scrapeMinGap (more if the tracker announces a longer
// min_request_interval). A failure or a tracker without scrape blocks that
// tracker for scrapeMinGap. A request carries at most 74 hashes in UDP
// (BEP 15) and tracker.MaxHTTPScrapeHashes in HTTP: a tracker with more
// pending torrents than that sees them rotate, the least recently scraped
// first.
const (
	scrapeTick    = time.Minute      // loop period; only triggers a request if the tracker is free
	scrapeMinGap  = 30 * time.Minute // minimum gap between two requests to the same tracker
	scrapeTimeout = 2 * time.Minute  // bound of a request (UDP: 3 sends 15/30/60 s)
	// swarmTTL: beyond it, a result is ignored (swarm "unknown").
	swarmTTL = 3 * time.Hour
	// idleRotationGap: minimum gap between two rotations for inactivity.
	idleRotationGap = 10 * time.Minute
)

// SwarmStat is the known swarm of a torrent: seeders excluding us, leechers.
type SwarmStat struct {
	Seeders, Leechers int
	At                time.Time
}

// hostState: rate-limiting state of a tracker (key scheme://host:port).
type hostState struct {
	next     time.Time // no request before
	badUntil time.Time // failure or unsupported scrape: this tracker is set aside until then
}

// SwarmCache keeps the last known swarm of each torrent (scrape of
// pending torrents, announces of active ones) and the rate-limiting state per
// tracker. Own lock, never held during I/O or a call outside the
// cache: the SwarmSelector reads it without ever blocking on the network.
type SwarmCache struct {
	clk clock.Clock

	mu    sync.Mutex
	stats map[torrent.InfoHash]SwarmStat
	hosts map[string]*hostState
}

// NewSwarmCache creates an empty cache.
func NewSwarmCache(clk clock.Clock) *SwarmCache {
	return &SwarmCache{clk: clk, stats: make(map[torrent.InfoHash]SwarmStat), hosts: make(map[string]*hostState)}
}

// Set records the swarm of h (seeders already corrected by -1 by the caller for an announce).
func (c *SwarmCache) Set(h torrent.InfoHash, seeders, leechers int) {
	c.mu.Lock()
	c.stats[h] = SwarmStat{Seeders: max(seeders, 0), Leechers: max(leechers, 0), At: c.clk.Now()}
	c.mu.Unlock()
}

// Get returns the known swarm of h; ok is false if it is unknown or older
// than swarmTTL allows.
func (c *SwarmCache) Get(h torrent.InfoHash) (SwarmStat, bool) {
	now := c.clk.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	s, ok := c.stats[h]
	if !ok || now.Sub(s.At) > swarmTTL {
		return SwarmStat{}, false
	}
	return s, true
}

// Score is bandwidth.Weight of the known swarm of h.
func (c *SwarmCache) Score(h torrent.InfoHash) (float64, bool) {
	s, ok := c.Get(h)
	if !ok {
		return 0, false
	}
	return bandwidth.Weight(s.Seeders, s.Leechers), true
}

// lastSeen: date of the last result for h (zero if never seen).
func (c *SwarmCache) lastSeen(h torrent.InfoHash) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stats[h].At
}

// purge forgets stale results.
func (c *SwarmCache) purge() {
	now := c.clk.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	for h, s := range c.stats {
		if now.Sub(s.At) > swarmTTL {
			delete(c.stats, h)
		}
	}
}

// due reserves a request to host: true (and next deadline set) if the
// tracker is free. The reservation precedes the request: a cancellation or a
// failure never allows replaying it before the minimum gap.
func (c *SwarmCache) due(host string) bool {
	now := c.clk.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	hs := c.hosts[host]
	if hs == nil {
		hs = &hostState{}
		c.hosts[host] = hs
	}
	if now.Before(hs.next) {
		return false
	}
	hs.next = now.Add(scrapeMinGap)
	return true
}

// bad says whether the tracker is set aside (recent failure or unsupported scrape).
func (c *SwarmCache) bad(host string) bool {
	now := c.clk.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	hs := c.hosts[host]
	return hs != nil && now.Before(hs.badUntil)
}

// fail sets the tracker aside for scrapeMinGap.
func (c *SwarmCache) fail(host string) {
	now := c.clk.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if hs := c.hosts[host]; hs != nil {
		hs.badUntil = now.Add(scrapeMinGap)
	}
}

// minInterval lengthens the gap before the next request to host (min_request_interval).
func (c *SwarmCache) minInterval(host string, d time.Duration) {
	if d <= scrapeMinGap {
		return
	}
	now := c.clk.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if hs := c.hosts[host]; hs != nil {
		hs.next = now.Add(d)
	}
}

// hostKey identifies a tracker: scheme, host and port. The passkeys in the path
// are not part of it: a tracker receives at most one request per minimum gap.
func hostKey(u *url.URL) string { return u.Scheme + "://" + u.Host }

// scrapeBatchMax: maximum size of a request for the scheme of u.
func scrapeBatchMax(u *url.URL) int {
	if u.Scheme == "udp" {
		return tracker.MaxScrapeHashes
	}
	return tracker.MaxHTTPScrapeHashes
}

// scrapeURL chooses the tracker to scrape for t: the first, in tier order,
// that is not set aside and whose scheme is handled.
func (c *SwarmCache) scrapeURL(t *torrent.Torrent) *url.URL {
	for _, tier := range t.Tiers {
		for _, raw := range tier {
			u, err := url.Parse(raw)
			if err != nil || u.Host == "" {
				continue
			}
			switch u.Scheme {
			case "http", "https", "udp":
			default:
				continue
			}
			if c.bad(hostKey(u)) {
				continue
			}
			return u
		}
	}
	return nil
}

// applyScrapeProfile aligns HTTP scrapes with the active profile: same
// headers, and info_hash encoded like the "info_hash" parameter of the profile
// query (its own encoding, otherwise the profile's). Called at
// construction and on every profile change; does no I/O.
func (e *Engine) applyScrapeProfile(p *emulation.Profile) {
	enc := p.Encoding
	for _, prm := range p.Query {
		if prm.Name == "info_hash" {
			if prm.Encoding != nil {
				enc = *prm.Encoding
			}
			break
		}
	}
	e.mux.SetScrapeProfile(p.Headers, &enc)
}

// scrapeLoop runs a round right away then on every tick, until ctx is canceled.
func (e *Engine) scrapeLoop(ctx context.Context, tk clock.Ticker) {
	defer tk.Stop()
	e.scrapeRound(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C():
			e.scrapeRound(ctx)
		}
	}
}

type scrapeItem struct {
	t    *torrent.Torrent
	u    *url.URL
	last time.Time
}

// scrapeRound scrapes the pending torrents, one batch per free tracker. The
// requests of a round go out in parallel (a slow tracker does not delay the
// others) and the round waits for them: no goroutine outlives ctx. No
// engine lock is held during the requests.
func (e *Engine) scrapeRound(ctx context.Context) {
	e.mu.Lock()
	cfg := e.cfg
	active := make(map[torrent.InfoHash]bool, len(e.seeds))
	for h := range e.seeds {
		active[h] = true
	}
	e.mu.Unlock()
	if cfg.Selection != config.SelectionSwarm || ctx.Err() != nil {
		return
	}
	if _, paused := cfg.Schedule.PausedAt(e.clk.Now()); paused {
		return // scheduled pause: no request to trackers
	}
	e.cache.purge()

	groups := make(map[string][]scrapeItem)
	for _, t := range e.lib.Torrents() {
		if active[t.InfoHash] {
			continue
		}
		if u := e.cache.scrapeURL(t); u != nil {
			k := hostKey(u)
			groups[k] = append(groups[k], scrapeItem{t: t, u: u, last: e.cache.lastSeen(t.InfoHash)})
		}
	}
	hosts := make([]string, 0, len(groups))
	for k := range groups {
		hosts = append(hosts, k)
	}
	sort.Strings(hosts)

	var wg sync.WaitGroup
	for _, host := range hosts {
		items := groups[host]
		if !e.cache.due(host) {
			continue
		}
		// Least recently scraped first (never scraped at the head), library order otherwise.
		sort.SliceStable(items, func(i, j int) bool { return items[i].last.Before(items[j].last) })
		items = items[:min(len(items), scrapeBatchMax(items[0].u))]
		wg.Go(func() { e.scrapeBatch(ctx, host, items) })
	}
	wg.Wait()
}

// scrapeBatch sends a request for items (same tracker) and stores the result.
func (e *Engine) scrapeBatch(ctx context.Context, host string, items []scrapeItem) {
	hashes := make([]torrent.InfoHash, len(items))
	for i, it := range items {
		hashes[i] = it.t.InfoHash
	}
	u := items[0].u
	rctx, release := timeoutContext(ctx, e.clk, scrapeTimeout)
	res, err := e.mux.Scrape(rctx, u, hashes)
	release()
	if err != nil {
		if ctx.Err() == nil { // a stop is not a tracker failure
			e.cache.fail(host)
			e.log.Debug("scrape failed", "tracker", tracker.RedactURL(u), "torrents", len(hashes), "err", err)
		}
		return
	}
	var minReq time.Duration
	known := 0
	for _, h := range hashes {
		if st, ok := res[h]; ok {
			e.cache.Set(h, st.Seeders, st.Leechers)
			// Only registered (active) torrents are known to the dispatcher: this
			// feeds the swarm budget's completions term when a tracker gives it.
			e.disp.UpdateCompletions(bandwidth.Hash(h), int64(st.Downloaded))
			minReq = max(minReq, st.MinRequestInterval)
			known++
		}
	}
	e.cache.minInterval(host, minReq)
	e.log.Debug("scrape", "tracker", tracker.RedactURL(u), "torrents", len(hashes), "known", known)
}

// bestCandidate returns the pending torrent with the highest score (> 0), excluding
// exclude, or nil. Cache read only, no I/O.
func (e *Engine) bestCandidate(exclude torrent.InfoHash) *torrent.Torrent {
	e.mu.Lock()
	active := make(map[torrent.InfoHash]bool, len(e.seeds))
	for h := range e.seeds {
		active[h] = true
	}
	e.mu.Unlock()
	var best *torrent.Torrent
	var bestScore float64
	for _, t := range e.lib.Torrents() {
		if active[t.InfoHash] || t.InfoHash == exclude {
			continue
		}
		if sc, ok := e.cache.Score(t.InfoHash); ok && sc > bestScore {
			best, bestScore = t, sc
		}
	}
	return best
}

// rotateIdle replaces an active torrent without leechers since cfg.RotateIdleAfter
// (measured from successful announces) with the best candidate with score > 0.
// Only applies to keepIdleTorrents=true: otherwise the swarm without leechers is already
// archived (ReasonIdle). The replaced torrent receives "stopped", is not
// archived and becomes a candidate again. At most one rotation every idleRotationGap.
// opMu held.
func (e *Engine) rotateIdle(parent context.Context, cfg config.Config, seeds []*seed) {
	after := time.Duration(cfg.RotateIdleAfter)
	if !cfg.KeepIdleTorrents || after <= 0 {
		return
	}
	now := e.clk.Now()
	if !e.lastIdleRotation.IsZero() && now.Sub(e.lastIdleRotation) < idleRotationGap {
		return
	}
	var victim *seed
	var since int64
	for _, s := range seeds {
		ns := s.idleSince.Load()
		if ns == 0 || now.Sub(time.Unix(0, ns)) < after {
			continue
		}
		if ms := time.Duration(cfg.MinSession); ms > 0 && now.Sub(s.started) < ms {
			continue // a session is never cut before its minimum length
		}
		if victim == nil || ns < since {
			victim, since = s, ns
		}
	}
	if victim == nil {
		return
	}
	cand := e.bestCandidate(victim.t.InfoHash)
	if cand == nil {
		return
	}
	e.lastIdleRotation = now
	e.log.Info("rotation: torrent without leecher replaced", "torrent", victim.t.InfoHash.Hex(), "replacement", cand.InfoHash.Hex())
	if err := e.retire(parent, []drop{{s: victim}}); err != nil {
		e.log.Warn("rotation: stop", "err", err)
	}
	e.startOrDefer(cand)
}
