package bandwidth

import (
	"bytes"
	"context"
	"math"
	"math/bits"
	"math/rand/v2"
	"sort"
	"sync"
	"time"

	"seedmirage/internal/clock"
)

// Hash is the info_hash of a torrent.
type Hash = [20]byte

// SeedStats holds a torrent's counters for the tracker. Uploaded and
// Downloaded are session values (reset to 0 by ResetSession); Left =
// size − progress. Without simulated download (SetProgress), Downloaded
// and Left are 0.
type SeedStats struct {
	Uploaded   int64
	Downloaded int64
	Left       int64
}

// Config configures a Dispatcher.
type Config struct {
	Clock clock.Clock // obligatoire
	Tick  time.Duration
	Model SpeedModel // nil : vitesse globale 0

	// NoiseRand enables per-torrent noise (smoothed factor in [0.8, 1.2]
	// applied to the weights); nil: no noise, purely proportional
	// distribution. Used under the Dispatcher lock only.
	NoiseRand *rand.Rand

	// OnSpeedsChanged receives a copy of the speed table each time it
	// changes. Called outside the main lock, serialized and in order; it
	// must not synchronously call a method that mutates the Dispatcher
	// (Register, UpdatePeers…).
	OnSpeedsChanged func(map[Hash]int64)
}

// DefaultTick is the default period of Run.
const DefaultTick = time.Second

const nsPerSecond = 1_000_000_000

// downloadUploadDivisor: while downloading, upload is 1/5 (×0.2).
const downloadUploadDivisor = 5

type entry struct {
	seeders, leechers int
	uploaded          int64
	rem               uint64 // fractional remainder in byte×ns (< 1e9)
	speed             int64
	noise             float64       // smoothed noise factor (1 = neutral)
	size              int64         // torrent size (0: unknown)
	interval          time.Duration // last announce interval (0: unknown)
	win               *window       // 24 h upload (if DailyRatioMax > 0 or swarm budget)
	comp              []compSample  // completions counter history (tracker scrape), for the swarm budget

	// sessionStart: instant of ResetSession (new session); zero = never
	// reset, hence no ramp.
	sessionStart time.Time

	// Simulated download: sim is true after SetProgress. As long as
	// progress < size, the torrent "downloads" at dlSpeed and its upload is
	// reduced (see recalcLocked). progress never decreases and stays ≤ size.
	sim       bool
	progress  int64  // bytes already "downloaded" (cumulative, all sessions)
	startProg int64  // progress at the start of the session (Downloaded = progress − startProg)
	dlSpeed   int64  // current download speed (B/s)
	dlRem     uint64 // fractional download remainder (byte×ns, < 1e9)
}

// downloading: the torrent is not complete yet.
func (e *entry) downloading() bool { return e.sim && e.progress < e.size }

type notification struct {
	seq    uint64
	speeds map[Hash]int64
}

// Dispatcher distributes the global speed and advances the counters.
//
// Counters: on each event (tick, Register, UpdatePeers…, Stats), the
// time elapsed since the last reference is measured by the clock, and
// uploaded += speed × elapsed in 128-bit integer arithmetic (bytes × ns),
// the remainder (< 1e9) being carried per torrent: no cumulative loss. As
// speeds only change after the counters have been "settled", each
// interval is billed at the speed that was actually in effect.
// The time reference is the first event (Run, or a mutation).
//
// Distribution: see allocate.
type Dispatcher struct {
	clk  clock.Clock
	tick time.Duration
	cb   func(map[Hash]int64)

	mu       sync.Mutex
	model    SpeedModel
	caps     Caps
	dlMin    int64 // simulated download speed, bounds in B/s
	dlMax    int64
	ramp     time.Duration // speed ramp duration after ResetSession (0: none)
	torrents map[Hash]*entry
	last     time.Time
	started  bool
	seq      uint64
	noiseRng *rand.Rand
	noiseAt  time.Time // last noise advance

	notifyMu  sync.Mutex
	delivered uint64
}

// New creates a Dispatcher.
func New(cfg Config) *Dispatcher {
	tick := cfg.Tick
	if tick <= 0 {
		tick = DefaultTick
	}
	return &Dispatcher{
		clk:      cfg.Clock,
		tick:     tick,
		cb:       cfg.OnSpeedsChanged,
		model:    cfg.Model,
		noiseRng: cfg.NoiseRand,
		torrents: make(map[Hash]*entry),
	}
}

// Register adds a torrent (no effect if it exists). Without swarm
// information, its weight is 0 and so is its speed.
func (d *Dispatcher) Register(h Hash) {
	d.mutate(func() {
		if _, ok := d.torrents[h]; !ok {
			d.torrents[h] = &entry{noise: 1}
		}
	})
}

// Unregister removes a torrent (its counters are lost).
func (d *Dispatcher) Unregister(h Hash) {
	d.mutate(func() { delete(d.torrents, h) })
}

// UpdatePeers updates the swarm of a registered torrent; seeders is already
// corrected by −1 by the caller.
func (d *Dispatcher) UpdatePeers(h Hash, seeders, leechers int) {
	d.mutate(func() {
		if e, ok := d.torrents[h]; ok {
			e.seeders, e.leechers = seeders, leechers
		}
	})
}

// UpdateCompletions records the tracker's cumulative completions counter
// ("downloaded" of a scrape) for a registered torrent. It feeds the completions
// term of the swarm budget; without it only the leechers term applies.
func (d *Dispatcher) UpdateCompletions(h Hash, total int64) {
	d.mutate(func() {
		if e, ok := d.torrents[h]; ok {
			e.comp = recordCompletions(e.comp, d.clk.Now(), total)
		}
	})
}

// SetModel replaces the speed model (nil: global speed 0).
func (d *Dispatcher) SetModel(m SpeedModel) { d.mutate(func() { d.model = m }) }

// SetNoise enables (rng non-nil) or disables (nil) per-torrent noise on
// the fly. Disabled, the noise factors return to 1: the distribution is
// purely proportional again. rng is only used under the lock.
func (d *Dispatcher) SetNoise(rng *rand.Rand) {
	d.mutate(func() {
		d.noiseRng = rng
		d.noiseAt = time.Time{}
		for _, e := range d.torrents {
			e.noise = 1
		}
	})
}

// SetCaps installs the plausibility caps (Caps{}: no cap).
func (d *Dispatcher) SetCaps(c Caps) { d.mutate(func() { d.caps = c }) }

// SetTorrentInfo sets the torrent size and the last announce interval
// of the tracker's announce; a value ≤ 0 keeps the previous one.
func (d *Dispatcher) SetTorrentInfo(h Hash, size int64, interval time.Duration) {
	d.mutate(func() {
		if e, ok := d.torrents[h]; ok {
			if size > 0 {
				e.size = size
			}
			if interval > 0 {
				e.interval = interval
			}
		}
	})
}

// SetDownloadRates sets the bounds (B/s) of the simulated download speed;
// negative values are brought to 0, max < min is brought to min.
func (d *Dispatcher) SetDownloadRates(minRate, maxRate int64) {
	minRate = max(minRate, 0)
	maxRate = max(maxRate, minRate)
	d.mutate(func() { d.dlMin, d.dlMax = minRate, maxRate })
}

// SetProgress enables the torrent's simulated download: it has already
// "downloaded" progress bytes out of size (clamped to [0, size]). To be called
// before ResetSession, only for an incomplete torrent; without a call, the
// torrent is complete (Left = 0).
func (d *Dispatcher) SetProgress(h Hash, size, progress int64) {
	d.mutate(func() {
		if e, ok := d.torrents[h]; ok && size > 0 {
			e.sim, e.size = true, size
			e.progress = min(max(progress, 0), size)
			e.startProg, e.dlRem = e.progress, 0
		}
	})
}

// SetRamp sets the duration of a session's ramp-up: after
// ResetSession, a torrent's speed grows linearly from 0 to its normal
// value over this duration. The ramp only lowers the speed (caps
// and the swarm budget apply before); d ≤ 0 disables it.
func (d *Dispatcher) SetRamp(ramp time.Duration) {
	d.mutate(func() { d.ramp = max(ramp, 0) })
}

// ResetSession resets a torrent's session counters (new
// `started`); the simulated download progress is kept.
func (d *Dispatcher) ResetSession(h Hash) {
	d.mutate(func() {
		if e, ok := d.torrents[h]; ok {
			e.uploaded, e.rem = 0, 0
			e.startProg = e.progress
			e.sessionStart = d.clk.Now()
		}
	})
}

// Stats returns the up-to-date counters at the present instant (zero if the
// torrent is unknown).
func (d *Dispatcher) Stats(h Hash) SeedStats {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.settleLocked(d.clk.Now())
	e, ok := d.torrents[h]
	if !ok {
		return SeedStats{}
	}
	st := SeedStats{Uploaded: e.uploaded}
	if e.sim {
		st.Downloaded = e.progress - e.startProg
		st.Left = e.size - e.progress
	}
	return st
}

// Speeds returns a copy of the current speeds (bytes/s).
func (d *Dispatcher) Speeds() map[Hash]int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.speedsLocked()
}

// Run runs the dispatcher until ctx is cancelled: on each tick
// counters advance and speeds are recomputed (the model may
// have changed). Run is synchronous: the caller owns and waits for the goroutine.
func (d *Dispatcher) Run(ctx context.Context) error {
	t := d.clk.NewTicker(d.tick)
	defer t.Stop()
	d.mutate(nil) // sets the time reference
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C():
			d.mutate(nil)
		}
	}
}

// mutate settles the counters, applies fn, recomputes the speeds, then
// notifies outside the lock if they changed.
func (d *Dispatcher) mutate(fn func()) {
	d.mu.Lock()
	now := d.clk.Now()
	d.settleLocked(now)
	if fn != nil {
		fn()
	}
	n := d.recalcLocked(now)
	d.mu.Unlock()
	d.notify(n)
}

func (d *Dispatcher) notify(n *notification) {
	if n == nil || d.cb == nil {
		return
	}
	d.notifyMu.Lock()
	defer d.notifyMu.Unlock()
	if n.seq > d.delivered { // a more recent notification has already gone out
		d.delivered = n.seq
		d.cb(n.speeds)
	}
}

func (d *Dispatcher) speedsLocked() map[Hash]int64 {
	m := make(map[Hash]int64, len(d.torrents))
	for h, e := range d.torrents {
		m[h] = e.speed
	}
	return m
}

// settleLocked advances the counters up to now. A time going backwards is ignored.
func (d *Dispatcher) settleLocked(now time.Time) {
	if !d.started {
		d.started, d.last = true, now
		return
	}
	el := now.Sub(d.last)
	if el <= 0 {
		return
	}
	d.last = now
	ns := uint64(el)
	for _, e := range d.torrents {
		e.advanceDownload(ns)
		if e.speed <= 0 {
			continue
		}
		before := e.uploaded
		hi, lo := bits.Mul64(uint64(e.speed), ns)
		lo, c := bits.Add64(lo, e.rem, 0)
		hi += c
		if hi >= nsPerSecond { // > 2^64 octets : saturation
			e.uploaded = math.MaxInt64
			d.recordLocked(e, now, e.uploaded-before)
			continue
		}
		q, r := bits.Div64(hi, lo, nsPerSecond)
		e.rem = r
		if q > uint64(math.MaxInt64-e.uploaded) { //nolint:gosec // uploaded >= 0
			e.uploaded = math.MaxInt64
		} else {
			e.uploaded += int64(q) //nolint:gosec // bounded by the computation
		}
		d.recordLocked(e, now, e.uploaded-before)
	}
}

// advanceDownload advances the progress by ns nanoseconds at dlSpeed, in
// 128-bit integer arithmetic with remainder carry, bounded by size.
func (e *entry) advanceDownload(ns uint64) {
	if !e.downloading() || e.dlSpeed <= 0 {
		return
	}
	hi, lo := bits.Mul64(uint64(e.dlSpeed), ns)
	lo, c := bits.Add64(lo, e.dlRem, 0)
	hi += c
	left := uint64(e.size - e.progress) //nolint:gosec // progress < size
	if hi >= nsPerSecond {
		e.progress, e.dlRem = e.size, 0
		return
	}
	q, r := bits.Div64(hi, lo, nsPerSecond)
	if q >= left {
		e.progress, e.dlRem = e.size, 0
		return
	}
	e.progress += int64(q) //nolint:gosec // q < left ≤ MaxInt64
	e.dlRem = r
}

// downloadRate: download speed (B/s) of a downloading torrent depending on the number
// of seeders: 0 without seeders, otherwise min + (max−min) × s/(s+4), increasing,
// in [min, max[. Pure function, no floating point.
func downloadRate(seeders int, minRate, maxRate int64) int64 {
	s := clampPeers(seeders)
	if s == 0 || maxRate <= 0 {
		return 0
	}
	span := uint64(max(maxRate-minRate, 0))
	hi, lo := bits.Mul64(span, s)
	q, _ := bits.Div64(hi, lo, s+4) // hi < s+4 car span < 2^63 et s < s+4
	return minRate + int64(q)       //nolint:gosec // q ≤ span
}

// recordLocked adds n bytes to the torrent's 24 h history (if the daily
// ratio is active).
func (d *Dispatcher) recordLocked(e *entry, now time.Time, n int64) {
	if (d.caps.DailyRatioMax <= 0 && !d.caps.SwarmBudgetOn) || n <= 0 {
		return
	}
	if e.win == nil {
		e.win = new(window)
	}
	e.win.add(now, n)
}

// recalcLocked recomputes the speeds; returns a notification if they changed.
func (d *Dispatcher) recalcLocked(now time.Time) *notification {
	hashes := make([]Hash, 0, len(d.torrents))
	for h := range d.torrents {
		hashes = append(hashes, h)
	}
	sort.Slice(hashes, func(i, j int) bool { return bytes.Compare(hashes[i][:], hashes[j][:]) < 0 })

	var global int64
	if d.model != nil {
		global = max(d.model.Next(now), 0)
	}
	var noiseDt float64
	if d.noiseRng != nil {
		if !d.noiseAt.IsZero() {
			noiseDt = now.Sub(d.noiseAt).Seconds()
		}
		if d.noiseAt.IsZero() || noiseDt > 0 {
			d.noiseAt = now
		}
	}
	weights := make([]uint64, len(hashes))
	for i, h := range hashes {
		e := d.torrents[h]
		w := fixedWeight(e.seeders, e.leechers)
		if d.noiseRng != nil {
			if noiseDt > 0 { // sorted hashes: deterministic draws
				e.noise = stepNoise(e.noise, noiseDt, d.noiseRng)
			}
			w = applyNoise(w, e.noise)
		}
		weights[i] = w
	}
	if d.caps.LineMax > 0 {
		global = min(global, d.caps.LineMax)
	}
	caps := make([]int64, len(hashes))
	for i, h := range hashes {
		e := d.torrents[h]
		var up24 int64
		if e.win != nil {
			up24 = e.win.sum(now)
		}
		caps[i] = d.caps.TorrentCap(e.leechers, e.size, e.interval, up24, d.tick)
		// Extra bound: what the swarm can plausibly have downloaded (never
		// raises a cap, only lowers it; the excess is redistributed below).
		if budget, ok := d.caps.SwarmBudget(e.size, e.seeders, e.leechers, completionsDelta(e.comp, now)); ok {
			caps[i] = min(caps[i], swarmRate(budget, up24, d.tick))
		}
	}
	speeds := allocateCapped(global, weights, caps)

	// Simulated download: an incomplete torrent only uploads a fifth
	// of what it would receive. It is capped at that fifth and the excess is
	// redistributed to the other torrents (sum preserved as long as another
	// torrent can take it; otherwise the excess is lost, the global speed
	// being only a maximum).
	anyDl := false
	for i, h := range hashes {
		e := d.torrents[h]
		if e.downloading() {
			anyDl = true
			caps[i] = min(caps[i], speeds[i]/downloadUploadDivisor)
		}
	}
	if anyDl {
		speeds = allocateCapped(global, weights, caps)
	}
	for _, e := range d.torrents {
		if e.downloading() {
			e.dlSpeed = downloadRate(e.seeders, d.dlMin, d.dlMax)
		} else {
			e.dlSpeed = 0
		}
	}

	changed := false
	for i, h := range hashes {
		s := speeds[i]
		e := d.torrents[h]
		s = d.rampedLocked(e, s, now)
		if e.speed != s {
			e.speed, changed = s, true
		}
	}
	if !changed {
		return nil
	}
	d.seq++
	return &notification{seq: d.seq, speeds: d.speedsLocked()}
}

// rampedLocked applies the session ramp to speed s: s × elapsed / ramp
// while the session is younger than d.ramp. Never greater than s. The excess
// is not redistributed: the global speed is only a maximum and the
// other torrents must not speed up because a torrent starts.
func (d *Dispatcher) rampedLocked(e *entry, s int64, now time.Time) int64 {
	if d.ramp <= 0 || e.sessionStart.IsZero() {
		return s
	}
	el := now.Sub(e.sessionStart)
	if el >= d.ramp {
		return s
	}
	if el <= 0 {
		return 0
	}
	// Milliseconds: s (≤ ~1e10 B/s) × ms (≤ ~1e7) fits in an int64.
	return s * el.Milliseconds() / max(d.ramp.Milliseconds(), 1)
}

// allocate distributes global (B/s) proportionally to weights, in integers,
// with an exact sum: if at least one weight is > 0, the sum of the speeds
// equals global.
//
// Rounding method (largest remainders): part_i = floor(global × w_i / W) by
// exact 128-bit division, with remainder r_i (common denominator W). There
// are then k = global − Σ part_i units missing, k < number of weights > 0; they
// are given one by one to the k torrents with the largest remainder r_i (tie:
// input order, i.e. increasing hashes, deterministic). A zero weight has a
// zero remainder and therefore never receives anything.
func allocate(global int64, weights []uint64) []int64 {
	out := make([]int64, len(weights))
	var total uint64
	for _, w := range weights {
		total += w
	}
	if total == 0 || global <= 0 {
		return out
	}
	rems := make([]uint64, len(weights))
	var given int64
	for i, w := range weights {
		hi, lo := bits.Mul64(uint64(global), w)
		q, r := bits.Div64(hi, lo, total) // hi < total since w ≤ total
		out[i], rems[i] = int64(q), r     //nolint:gosec // bounded by the computation
		given += int64(q)                 //nolint:gosec // bounded by the computation
	}
	idx := make([]int, len(weights))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return rems[idx[a]] > rems[idx[b]] })
	for n, k := 0, global-given; int64(n) < k; n++ {
		out[idx[n]]++
	}
	return out
}
