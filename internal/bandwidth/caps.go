package bandwidth

import (
	"math"
	"time"
)

// Default values of the caps.
const (
	// DefaultPerLeecherMax: maximum plausible rate towards a single leecher (B/s).
	DefaultPerLeecherMax int64 = 500 * 1024
	// DefaultSwarmShare: maximum share of the swarm's demand that we serve.
	DefaultSwarmShare = 0.5
	// DefaultInterval is the assumed announce interval as long as the tracker
	// has not announced one.
	DefaultInterval = 1800 * time.Second
)

// Unlimited is the cap of a torrent that no rule bounds.
const Unlimited = int64(math.MaxInt64)

// Caps are the plausibility caps. The zero value applies no cap.
type Caps struct {
	// PerLeecherMax: maximum rate per leecher, in B/s (0 = no bound).
	PerLeecherMax int64
	// LineMax: declared upstream rate, in B/s, bounds the sum of speeds
	// (0 = unlimited).
	LineMax int64
	// DailyRatioMax: upload of the last 24 hours ≤ ratio × size
	// (0 = disabled).
	DailyRatioMax float64
	// SwarmShare: maximum share of the swarm's demand, ]0,1]
	// (0 = no demand bound).
	SwarmShare float64
	// SwarmBudget enables the demand budget (see SwarmBudget): upload over the
	// sliding window stays compatible with what the swarm could download.
	SwarmBudgetOn bool
	// SwarmProgress is the assumed average progress of a leecher, ]0,1]
	// (0 = DefaultSwarmProgress).
	SwarmProgress float64
}

// DefaultCaps returns the default caps of the specification.
func DefaultCaps() Caps {
	return Caps{PerLeecherMax: DefaultPerLeecherMax, SwarmShare: DefaultSwarmShare}
}

// TorrentCap returns the cap (B/s) of a torrent:
//
//	min( leechers × PerLeecherMax,
//	     leechers × size × SwarmShare / interval,
//	     remaining daily budget / horizon )
//
// size ≤ 0 (unknown) disables the demand bound and the daily ratio;
// interval ≤ 0 means DefaultInterval. uploaded24h is the upload already done over
// the last 24 hours; horizon (≤ 0: 1 s) is the duration over which the
// remaining budget is spread, so as not to exceed it between two recomputations.
// Without leechers the cap is 0 (invariant 3). Pure function.
func (c Caps) TorrentCap(leechers int, size int64, interval time.Duration, uploaded24h int64, horizon time.Duration) int64 {
	if leechers <= 0 {
		return 0
	}
	limit := Unlimited
	l := int64(clampPeers(leechers)) //nolint:gosec // bounded by maxPeers
	if c.PerLeecherMax > 0 {
		limit = min(limit, mulSat(l, c.PerLeecherMax))
	}
	if size > 0 {
		if c.SwarmShare > 0 {
			if interval <= 0 {
				interval = DefaultInterval
			}
			d := float64(l) * float64(size) * c.SwarmShare / interval.Seconds()
			limit = min(limit, floatToInt(d))
		}
		if c.DailyRatioMax > 0 {
			budget := floatToInt(c.DailyRatioMax*float64(size)) - max(uploaded24h, 0)
			if budget <= 0 {
				return 0
			}
			if horizon <= 0 {
				horizon = time.Second
			}
			limit = min(limit, floatToInt(float64(budget)/horizon.Seconds()))
		}
	}
	return max(limit, 0)
}

func mulSat(a, b int64) int64 {
	if a <= 0 || b <= 0 {
		return 0
	}
	if a > math.MaxInt64/b {
		return Unlimited
	}
	return a * b
}

// floatToInt rounds down while saturating (NaN → 0).
func floatToInt(f float64) int64 {
	switch {
	case math.IsNaN(f) || f <= 0:
		return 0
	case f >= float64(math.MaxInt64):
		return Unlimited
	}
	return int64(f)
}

// maxCapPasses bounds the number of redistribution passes.
const maxCapPasses = 5

// allocateCapped distributes global proportionally to weights like allocate,
// without any share exceeding caps[i]; the excess of capped torrents
// is redistributed to the others, in at most maxCapPasses passes. Shares are
// integers; the sum equals global unless everyone is capped (or if the
// passes are exhausted), never more. A zero weight receives nothing.
func allocateCapped(global int64, weights []uint64, caps []int64) []int64 {
	out := make([]int64, len(weights))
	active := append([]uint64(nil), weights...)
	remaining := global
	for pass := 0; pass < maxCapPasses && remaining > 0; pass++ {
		share := allocate(remaining, active)
		capped := false
		for i, s := range share {
			if s == 0 {
				continue
			}
			if room := caps[i] - out[i]; s >= room {
				out[i] += max(room, 0)
				active[i] = 0
				if s > room {
					capped = true
				}
			} else {
				out[i] += s
			}
		}
		if !capped {
			break
		}
		remaining = global
		for _, v := range out {
			remaining -= v
		}
	}
	return out
}

// window is a torrent's 24 h upload history, in buckets of one
// minute (ring of 1440). Pure: the time is supplied by the caller.
type window struct {
	slots [windowMinutes]slot
}

const windowMinutes = 24 * 60

type slot struct {
	minute int64
	n      int64
}

func minuteOf(t time.Time) int64 { return t.Unix() / 60 }

// add records n bytes sent at instant now.
func (w *window) add(now time.Time, n int64) {
	if n <= 0 {
		return
	}
	m := minuteOf(now)
	s := &w.slots[((m%windowMinutes)+windowMinutes)%windowMinutes]
	if s.minute != m {
		*s = slot{minute: m}
	}
	if n > math.MaxInt64-s.n {
		s.n = math.MaxInt64
		return
	}
	s.n += n
}

// sum returns the upload of the last 24 hours at instant now.
func (w *window) sum(now time.Time) int64 {
	m := minuteOf(now)
	var total int64
	for _, s := range w.slots {
		if s.n > 0 && s.minute > m-windowMinutes && s.minute <= m {
			if s.n > math.MaxInt64-total {
				return math.MaxInt64
			}
			total += s.n
		}
	}
	return total
}
