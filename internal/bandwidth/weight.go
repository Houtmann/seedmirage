// Package bandwidth distributes a simulated global upload speed among
// torrents according to their swarm, and advances the `uploaded` counters according to
// the time measured by clock.Clock.
//
// All byte computations are integer (see Dispatcher): no floating point is
// accumulated, hence no drift.
package bandwidth

import "math/bits"

// maxPeers bounds the headcounts taken into account so that products stay
// within 64 bits. No real swarm comes close to this value.
const maxPeers = 1 << 31

// weightScale is the fixed-point factor of the internal weight (2^20).
const weightScale = 1 << 20

// Weight returns a torrent's weight in the distribution of the global
// speed. Formula specific to seedmirage:
//
//	Weight = leechers × leechers / (seeders + leechers)
//
// The weight grows with the number of leechers and with their proportion in
// the swarm; it is 0 without leechers. Seeders are already corrected by −1
// (ourselves) by the caller; negative values are brought to 0.
func Weight(seeders, leechers int) float64 {
	s, l := clampPeers(seeders), clampPeers(leechers)
	if l == 0 {
		return 0
	}
	return float64(l) * float64(l) / float64(s+l)
}

// fixedWeight is Weight in fixed point (weight × 2^20, rounded down),
// used for the integer distribution: exact for integer weights.
func fixedWeight(seeders, leechers int) uint64 {
	s, l := clampPeers(seeders), clampPeers(leechers)
	if l == 0 {
		return 0
	}
	hi, lo := bits.Mul64(l*l, weightScale)
	q, _ := bits.Div64(hi, lo, s+l) // hi < s+l car l²·2^20/2^64 < l
	return q
}

func clampPeers(n int) uint64 {
	if n <= 0 {
		return 0
	}
	if n > maxPeers {
		return maxPeers
	}
	return uint64(n)
}
