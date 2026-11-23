package bandwidth

import (
	"math"
	"math/rand/v2"
)

// Per-torrent noise: smoothed multiplicative factor (OU around 1) in
// [noiseMin, noiseMax], faster than the global model.
const (
	noiseMin   = 0.8
	noiseMax   = 1.2
	noiseTheta = 1.0 / 120 // rappel (1/s)
	noiseSigma = 0.01      // per √s

	noiseScaleBits = 10 // fixed-point factor 2^10
)

// stepNoise advances the factor f by dt seconds and bounds it to [0.8, 1.2].
func stepNoise(f, dt float64, rng *rand.Rand) float64 {
	return min(max(ouStep(f, 1, noiseTheta, noiseSigma, dt, rng), noiseMin), noiseMax)
}

// applyNoise multiplies a fixed-point weight by the factor f (fixed-point
// 2^10). A zero weight stays zero; the product fits in 64 bits (weight
// < 2^52, factor < 2^11).
func applyNoise(w uint64, f float64) uint64 {
	if w == 0 {
		return 0
	}
	k := uint64(math.Round(f * (1 << noiseScaleBits)))
	return w * k >> noiseScaleBits
}
