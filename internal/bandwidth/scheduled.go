package bandwidth

import (
	"errors"
	"time"
)

// ScheduledModel wraps a SpeedModel and multiplies its speed by an
// hourly coefficient. The coefficient hourly[h] is reached at h:00
// (local time of loc); between two hours it is linearly interpolated, and
// after 23:00 the interpolation joins hourly[0] (midnight crossing). The time
// comes only from the argument of Next (the Dispatcher's injected clock).
//
// Time change: the coefficient depends on wall-clock time. At the
// spring transition (02:00 -> 03:00) the curve jumps from hour 1 to
// hour 3 without going through the 02:00 value; in autumn the 02:xx hour is
// lived twice, with the same curve. No discontinuity of `uploaded` results:
// only the speed changes, never the counters.
type ScheduledModel struct {
	inner  SpeedModel
	hourly [24]float64
	loc    *time.Location
}

// NewScheduledModel builds the wrapper. Coefficients are bounded to [0, 2].
func NewScheduledModel(inner SpeedModel, hourly [24]float64, loc *time.Location) (*ScheduledModel, error) {
	if inner == nil {
		return nil, errors.New("bandwidth: missing speed model")
	}
	if loc == nil {
		loc = time.Local
	}
	for i, v := range hourly {
		hourly[i] = min(max(v, 0), 2)
	}
	return &ScheduledModel{inner: inner, hourly: hourly, loc: loc}, nil
}

// Multiplier returns the coefficient at instant now.
func (m *ScheduledModel) Multiplier(now time.Time) float64 {
	t := now.In(m.loc)
	h := t.Hour()
	frac := (float64(t.Minute()*60+t.Second()) + float64(t.Nanosecond())/1e9) / 3600
	a, b := m.hourly[h], m.hourly[(h+1)%24]
	return a + (b-a)*frac
}

// Next implements SpeedModel.
func (m *ScheduledModel) Next(now time.Time) int64 {
	return int64(float64(m.inner.Next(now)) * m.Multiplier(now))
}
