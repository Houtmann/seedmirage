package bandwidth

import (
	"errors"
	"math"
	"math/rand/v2"
	"sync"
	"time"
)

// Default parameters of SmoothModel.
const (
	// DefaultSmoothTheta is the mean-reversion strength (1/s): time constant 600 s.
	DefaultSmoothTheta = 1.0 / 600
	// DefaultSmoothSigma is the noise standard deviation, as a fraction of the amplitude
	// (max − min) per √minute.
	DefaultSmoothSigma = 0.15
	// DefaultRegimeShort and DefaultRegimeLong bound the duration of a regime.
	DefaultRegimeShort = 30 * time.Minute
	DefaultRegimeLong  = 90 * time.Minute

	// noiseClip bounds the Gaussian draw (in standard deviations): a step never exceeds
	// ~2.2 σ√dt, which guarantees the absence of abrupt jumps.
	noiseClip = 2.2
)

// SmoothParams configures SmoothModel; a zero value takes the default.
type SmoothParams struct {
	Theta                float64       // mean reversion, 1/s
	Sigma                float64       // fraction of the amplitude per √min
	RegimeMin, RegimeMax time.Duration // regime duration
}

// SmoothModel is an Ornstein-Uhlenbeck process on the global speed,
// bounded to [min, max]. The mean is initially the middle of the interval, then
// changes regime every 30 to 90 min (new mean drawn in
// [min, max]). The discretization step is the time actually elapsed between
// two calls (exact OU scheme): the result assumes no fixed tick.
// Safe for concurrent use; never calls back into the Dispatcher.
type SmoothModel struct {
	lo, hi float64
	p      SmoothParams

	mu       sync.Mutex
	rng      *rand.Rand
	x, mu0   float64 // current speed, regime mean
	last     time.Time
	regimeAt time.Time
	primed   bool
}

// NewSmoothModel creates a smoothed model. rng is the injected random source
// (required).
func NewSmoothModel(lo, hi int64, p SmoothParams, rng *rand.Rand) (*SmoothModel, error) {
	switch {
	case rng == nil:
		return nil, errors.New("bandwidth: missing random source")
	case lo < 0:
		return nil, errors.New("bandwidth: negative minimum speed")
	case hi < lo:
		return nil, errors.New("bandwidth: maximum speed below minimum")
	}
	if p.Theta <= 0 {
		p.Theta = DefaultSmoothTheta
	}
	if p.Sigma <= 0 {
		p.Sigma = DefaultSmoothSigma
	}
	if p.RegimeMin <= 0 {
		p.RegimeMin = DefaultRegimeShort
	}
	if p.RegimeMax < p.RegimeMin {
		p.RegimeMax = max(DefaultRegimeLong, p.RegimeMin)
	}
	return &SmoothModel{lo: float64(lo), hi: float64(hi), p: p, rng: rng}, nil
}

func (m *SmoothModel) newRegime(now time.Time) {
	span := m.p.RegimeMax - m.p.RegimeMin
	d := m.p.RegimeMin
	if span > 0 {
		d += time.Duration(m.rng.Int64N(int64(span)))
	}
	m.regimeAt = now.Add(d)
}

// Next returns the global speed at instant now (bytes/s).
func (m *SmoothModel) Next(now time.Time) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	amp := m.hi - m.lo
	if !m.primed {
		m.primed = true
		m.mu0 = m.lo + amp/2
		m.x = m.mu0
		m.last = now
		m.newRegime(now)
		return int64(math.Round(m.x))
	}
	dt := now.Sub(m.last)
	if dt <= 0 {
		return int64(math.Round(m.x))
	}
	m.last = now
	if !now.Before(m.regimeAt) {
		m.mu0 = m.lo + m.rng.Float64()*amp
		m.newRegime(now)
	}
	sigmaPerSec := m.p.Sigma * amp / math.Sqrt(60)
	m.x = ouStep(m.x, m.mu0, m.p.Theta, sigmaPerSec, dt.Seconds(), m.rng)
	m.x = min(max(m.x, m.lo), m.hi)
	return int64(math.Round(m.x))
}

// ouStep advances an Ornstein-Uhlenbeck process by dt seconds (exact
// scheme: mean x·e^(−θdt) + μ(1−e^(−θdt)), variance σ²(1−e^(−2θdt))/(2θ)),
// with a Gaussian draw bounded to ±noiseClip.
func ouStep(x, mu, theta, sigma, dt float64, rng *rand.Rand) float64 {
	a := math.Exp(-theta * dt)
	sd := sigma * math.Sqrt((1-a*a)/(2*theta))
	z := min(max(rng.NormFloat64(), -noiseClip), noiseClip)
	return mu + (x-mu)*a + sd*z
}
