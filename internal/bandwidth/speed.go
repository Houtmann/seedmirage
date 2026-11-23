package bandwidth

import (
	"errors"
	"math/rand/v2"
	"sync"
	"time"
)

// DefaultRenewInterval is the default renewal interval of UniformModel.
const DefaultRenewInterval = 20 * time.Minute

// SpeedModel provides the global upload speed (bytes/s) at a given instant.
// The Dispatcher calls it under its lock: the implementation must be
// fast and must not call back into the Dispatcher.
type SpeedModel interface {
	Next(now time.Time) int64
}

// UniformModel draws the global speed uniformly in [min, max) and
// renews it at a fixed interval. Safe for concurrent use.
type UniformModel struct {
	min, max int64
	interval time.Duration

	mu      sync.Mutex
	rng     *rand.Rand
	current int64
	renewAt time.Time
	primed  bool
}

// NewUniformModel creates a uniform model. interval <= 0 means
// DefaultRenewInterval. If max == min the speed is constant. rng is the
// injected random source (required).
func NewUniformModel(lo, hi int64, interval time.Duration, rng *rand.Rand) (*UniformModel, error) {
	switch {
	case rng == nil:
		return nil, errors.New("bandwidth: missing random source")
	case lo < 0:
		return nil, errors.New("bandwidth: negative minimum speed")
	case hi < lo:
		return nil, errors.New("bandwidth: maximum speed below minimum")
	}
	if interval <= 0 {
		interval = DefaultRenewInterval
	}
	return &UniformModel{min: lo, max: hi, interval: interval, rng: rng}, nil
}

// Next returns the current speed, redrawing it if the renewal
// deadline has passed (the first call draws a value).
func (m *UniformModel) Next(now time.Time) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.primed || !now.Before(m.renewAt) {
		m.primed = true
		m.current = m.min
		if m.max > m.min {
			m.current = m.min + m.rng.Int64N(m.max-m.min)
		}
		m.renewAt = now.Add(m.interval)
	}
	return m.current
}
