package announce

import (
	"log/slog"
	"net/netip"
	"time"

	"seedmirage/internal/emulation"
)

// Default values (overridable through Options).
const (
	// DefaultMinInterval: floor of the accepted regular interval.
	DefaultMinInterval = 60 * time.Second
	// DefaultMaxInterval: ceiling of the accepted regular interval.
	DefaultMaxInterval = 2 * time.Hour
	// DefaultInterval: interval used if the tracker gives none.
	DefaultInterval = 1800 * time.Second
	// DefaultIntervalJitter: amplitude of the jitter (±) on regular announces.
	DefaultIntervalJitter = 5 * time.Second
	// DefaultBackoffBase: first retry delay after a failure.
	DefaultBackoffBase = 30 * time.Second
	// DefaultBackoffMax: ceiling of the retry delay.
	DefaultBackoffMax = 30 * time.Minute
	// DefaultBackoffJitter: relative jitter (±) of the retry delay.
	DefaultBackoffJitter = 0.10
	// DefaultMaxConsecutiveFailures: consecutive failures before giving up.
	DefaultMaxConsecutiveFailures = 5
	// DefaultStopTimeout: maximum time granted to "stopped" (invariant 4).
	DefaultStopTimeout = 10 * time.Second
)

// Options configures an Announcer. Zero values take the defaults;
// negative IntervalJitter and BackoffJitter disable the jitter.
type Options struct {
	// Port announced to the trackers.
	Port int
	// PublicIP announced (zero: not sent).
	PublicIP netip.Addr

	MinInterval            time.Duration
	MaxInterval            time.Duration
	DefaultInterval        time.Duration
	IntervalJitter         time.Duration
	BackoffBase            time.Duration
	BackoffMax             time.Duration
	BackoffJitter          float64
	MaxConsecutiveFailures int
	StopTimeout            time.Duration

	// Optional Logger (slog); URLs are always passed through tracker.RedactURL.
	Logger *slog.Logger
}

func (o Options) withDefaults() Options {
	if o.MinInterval <= 0 {
		o.MinInterval = DefaultMinInterval
	}
	if o.MaxInterval <= 0 {
		o.MaxInterval = DefaultMaxInterval
	}
	if o.MaxInterval < o.MinInterval {
		o.MaxInterval = o.MinInterval
	}
	if o.DefaultInterval <= 0 {
		o.DefaultInterval = DefaultInterval
	}
	if o.IntervalJitter == 0 {
		o.IntervalJitter = DefaultIntervalJitter
	}
	if o.BackoffBase <= 0 {
		o.BackoffBase = DefaultBackoffBase
	}
	if o.BackoffMax <= 0 {
		o.BackoffMax = DefaultBackoffMax
	}
	if o.BackoffJitter == 0 {
		o.BackoffJitter = DefaultBackoffJitter
	}
	if o.MaxConsecutiveFailures <= 0 {
		o.MaxConsecutiveFailures = DefaultMaxConsecutiveFailures
	}
	if o.StopTimeout <= 0 {
		o.StopTimeout = DefaultStopTimeout
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	return o
}

// withTiming applies the profile's timing block to the (already defaulted)
// options. It can only raise the interval floor, so a profile never makes the
// announcer announce more often than `min interval` allows; jitter and the
// default interval are replaced by the client's own values. A nil block keeps
// the options as they are.
func (o Options) withTiming(t *emulation.TimingSpec) Options {
	if t == nil {
		return o
	}
	if floor := time.Duration(t.MinIntervalSeconds) * time.Second; floor > o.MinInterval {
		o.MinInterval = floor
		o.MaxInterval = max(o.MaxInterval, floor)
	}
	if d := time.Duration(t.DefaultIntervalSeconds) * time.Second; d > 0 {
		o.DefaultInterval = d
	}
	if t.JitterSeconds != nil {
		// 0 means "no jitter" for the client; a negative option disables it.
		if j := time.Duration(*t.JitterSeconds) * time.Second; j > 0 {
			o.IntervalJitter = j
		} else {
			o.IntervalJitter = -1
		}
	}
	return o
}
