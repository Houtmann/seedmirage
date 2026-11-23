package engine

import (
	"math/rand/v2"
	"slices"
	"sort"

	"seedmirage/internal/torrent"
)

// Selector chooses the torrents to start among the candidates (library
// torrents that are not active). It is only called from the
// goroutine holding the engine's operations lock: it does not need to be
// safe for concurrent use.
type Selector interface {
	Pick(candidates []*torrent.Torrent, n int) []*torrent.Torrent
}

// swarmNoise: amplitude of the multiplicative randomness of the score (±10 %), so as not to
// always pick the same torrents with close scores.
const swarmNoise = 0.1

// SwarmSelector ranks the candidates by bandwidth.Weight of the known swarm
// (scrape or announce), with ±10 % randomness. Torrents with an unknown swarm
// come after all the known ones, in random order. Reads the cache without
// ever blocking on the network.
type SwarmSelector struct {
	Cache *SwarmCache
	Rand  *rand.Rand
}

// Pick returns at most n candidates: known ones by decreasing score, then unknown ones.
func (s SwarmSelector) Pick(candidates []*torrent.Torrent, n int) []*torrent.Torrent {
	if n <= 0 || len(candidates) == 0 {
		return nil
	}
	type scored struct {
		t     *torrent.Torrent
		score float64
	}
	var known []scored
	var unknown []*torrent.Torrent
	for _, t := range candidates {
		if sc, ok := s.Cache.Score(t.InfoHash); ok {
			known = append(known, scored{t, sc * (1 + swarmNoise*(2*s.Rand.Float64()-1))})
		} else {
			unknown = append(unknown, t)
		}
	}
	s.Rand.Shuffle(len(known), func(i, j int) { known[i], known[j] = known[j], known[i] }) // breaks ties
	sort.SliceStable(known, func(i, j int) bool { return known[i].score > known[j].score })
	s.Rand.Shuffle(len(unknown), func(i, j int) { unknown[i], unknown[j] = unknown[j], unknown[i] })
	out := make([]*torrent.Torrent, 0, min(n, len(candidates)))
	for _, k := range known {
		out = append(out, k.t)
	}
	out = append(out, unknown...)
	return out[:min(n, len(out))]
}

// RandomSelector draws n candidates at random.
type RandomSelector struct {
	Rand *rand.Rand
}

// Pick returns at most n candidates, in random order.
func (s RandomSelector) Pick(candidates []*torrent.Torrent, n int) []*torrent.Torrent {
	if n <= 0 || len(candidates) == 0 {
		return nil
	}
	out := slices.Clone(candidates)
	s.Rand.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
	return out[:min(n, len(out))]
}
