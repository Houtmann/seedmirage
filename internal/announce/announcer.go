// Package announce contains the announcer: one per active torrent, it sends
// started, the regular announces and stopped to the torrent's trackers.
//
// Invariants held here:
//  1. the uploaded sent never decreases during a session (clamped to the
//     last value sent), downloaded ≤ size, left ≥ 0;
//  2. two successful regular announces are spaced by at least `min
//     interval` (or `interval` if absent); only started, stopped and the
//     retry after failure (backoff) escape this rule;
//  4. a single stopped is sent, bounded by Options.StopTimeout.
package announce

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/url"
	"sync"
	"time"

	"seedmirage/internal/clock"
	"seedmirage/internal/emulation"
	"seedmirage/internal/torrent"
	"seedmirage/internal/tracker"
)

// Erreurs sentinelles.
var (
	// ErrNoTrackers: the torrent has no usable tracker URL.
	ErrNoTrackers = errors.New("announce: no usable tracker")
	// ErrAlreadyStarted: Start called twice.
	ErrAlreadyStarted = errors.New("announce: already started")
	// ErrStopped: Start called after Stop.
	ErrStopped = errors.New("announce: stopped")
)

// Emulator produces the announces (satisfied by *emulation.Emulator).
type Emulator interface {
	BuildAnnounce(p emulation.AnnounceParams) (emulation.Announce, error)
}

// Stats is the torrent's transfer state at the time of an announce.
type Stats struct {
	Uploaded   int64
	Downloaded int64
	Left       int64
}

// StatsSource provides the torrent's counters; called from the announcer's goroutine.
type StatsSource interface{ Stats() Stats }

// Deps groups the injected collaborators.
type Deps struct {
	Emulator Emulator
	// Trackers returns the client suited to the URL scheme (nil: URL ignored, counted as a failure).
	Trackers func(*url.URL) tracker.Client
	Stats    StatsSource
	Clock    clock.Clock
	// Rand is used for tier shuffling and jitter; nobody else may use it.
	Rand *rand.Rand
	// Events is optional.
	Events Sink
}

// Phase is the life phase of an announcer.
type Phase uint8

// Phases.
const (
	PhaseIdle     Phase = iota // created, not started
	PhaseRunning               // goroutine active
	PhaseStopping              // Stop requested
	PhaseStopped               // finished (stop requested or context cancelled)
	PhaseFailed                // given up after too many failures
)

// State is a snapshot of the announcer, safe to read from any goroutine.
type State struct {
	Phase Phase
	// Tracker: URL of the current tracker (redacted), empty before the first success.
	Tracker string
	// TrackerID: last trackerid received from the current tracker.
	TrackerID string
	// NextEvent: event of the next announce.
	NextEvent emulation.Event
	// NextAnnounce: planned deadline (zero if an announce is in progress or none is scheduled).
	NextAnnounce time.Time
	LastAnnounce time.Time
	Interval     time.Duration
	MinInterval  time.Duration
	// Failures: consecutive failed announce cycles.
	Failures int
	// Seeders and Leechers: raw values from the last response (0 as long as Announced is false).
	Seeders  int
	Leechers int
	// Announced: at least one announce succeeded during this session.
	Announced bool
	// Uploaded: last uploaded sent to the tracker.
	Uploaded int64
}

type trackerRef struct {
	u   *url.URL
	key string // u.String(), key of the maps
}

// Announcer announces a torrent. Create with New, start with Start, stop with Stop.
type Announcer struct {
	t    *torrent.Torrent
	deps Deps
	opts Options

	// Exclusively owned by the goroutine (after Start).
	tiers       [][]trackerRef
	trackerIDs  map[string]string
	current     string // key of the tracker that knows us (last success)
	startedOK   bool   // a started succeeded: the tracker knows us
	stoppedSent bool
	lastUp      int64
	// lastDown and lastLeft: last downloaded/left sent (invariant 1:
	// downloaded does not decrease, left does not increase within a session).
	lastDown      int64
	lastLeft      int64
	haveLeft      bool
	completedSent bool // a completed succeeded (goroutine only)
	failures      int

	mu sync.Mutex
	// completedReq: NotifyCompleted was called (under mu).
	completedReq bool
	// wake wakes the wait between two announces (capacity 1).
	wake     chan struct{}
	state    State
	started  bool
	stopping bool
	inflight context.CancelFunc
	stopCtx  context.Context

	stopCh chan struct{}
	done   chan struct{}
	// stopErr is written by the goroutine before done is closed.
	stopErr error
}

// New prepares an announcer. The URLs of each tier are shuffled (deps.Rand);
// unreadable URLs are ignored. Nothing is sent before Start.
func New(t *torrent.Torrent, deps Deps, opts Options) (*Announcer, error) {
	if t == nil || deps.Emulator == nil || deps.Trackers == nil || deps.Stats == nil || deps.Clock == nil || deps.Rand == nil {
		return nil, errors.New("announce: torrent, emulator, trackers, stats, clock and rand are required")
	}
	opts = opts.withDefaults()
	// An emulator that exposes its profile (*emulation.Emulator) tunes the
	// interval handling to the emulated client; others keep the defaults.
	if pe, ok := deps.Emulator.(interface{ Profile() *emulation.Profile }); ok {
		if p := pe.Profile(); p != nil {
			opts = opts.withTiming(p.Timing)
		}
	}
	a := &Announcer{
		t: t, deps: deps, opts: opts,
		trackerIDs: make(map[string]string),
		stopCh:     make(chan struct{}),
		done:       make(chan struct{}),
		wake:       make(chan struct{}, 1),
	}
	for _, tier := range t.Tiers {
		var refs []trackerRef
		for _, raw := range tier {
			u, err := url.Parse(raw)
			if err != nil || u.Host == "" {
				continue
			}
			refs = append(refs, trackerRef{u: u, key: u.String()})
		}
		if len(refs) == 0 {
			continue
		}
		deps.Rand.Shuffle(len(refs), func(i, j int) { refs[i], refs[j] = refs[j], refs[i] })
		a.tiers = append(a.tiers, refs)
	}
	if len(a.tiers) == 0 {
		return nil, ErrNoTrackers
	}
	a.state.NextEvent = emulation.EventStarted
	return a, nil
}

// Snapshot returns the current state.
func (a *Announcer) Snapshot() State {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.state
}

// Start launches the goroutine: immediate started, then regular announces.
// Cancelling ctx stops the announcer WITHOUT sending stopped; for a clean stop, call Stop.
func (a *Announcer) Start(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.stopping {
		return ErrStopped
	}
	if a.started {
		return ErrAlreadyStarted
	}
	a.started = true
	a.state.Phase = PhaseRunning
	go a.run(ctx)
	return nil
}

// Stop sends stopped (only once, bounded by Options.StopTimeout and ctx) if
// the tracker knows us, interrupts an announce in progress, and waits for the end of
// the goroutine. Idempotent; subsequent calls also wait and return
// the same error. Without a prior Start, does nothing.
func (a *Announcer) Stop(ctx context.Context) error {
	a.mu.Lock()
	if !a.started {
		if !a.stopping {
			a.stopping = true
			a.state.Phase = PhaseStopped
		}
		a.mu.Unlock()
		return nil
	}
	if !a.stopping {
		a.stopping = true
		a.stopCtx = ctx
		if a.state.Phase == PhaseRunning {
			a.state.Phase = PhaseStopping
		}
		if a.inflight != nil {
			a.inflight()
		}
		close(a.stopCh)
	}
	a.mu.Unlock()
	select {
	case <-a.done:
		return a.stopErr
	case <-ctx.Done():
		return fmt.Errorf("announce %s: waiting for stop: %w", a.t.InfoHash, ctx.Err())
	}
}

// NotifyCompleted signals that the torrent is fully "downloaded":
// the announcer sends a single `completed` as soon as possible (without waiting
// for the interval, an exception allowed to invariant 2 like started and stopped),
// after a successful `started`; on failure it is retried with the backoff.
// Never blocking, idempotent; no effect after Stop. To be called only for a
// torrent that started incomplete: an already complete torrent does not receive
// completed.
func (a *Announcer) NotifyCompleted() {
	a.mu.Lock()
	a.completedReq = true
	a.mu.Unlock()
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

// completedDue: a completed was requested, not yet sent, and the tracker
// knows us (started succeeded).
func (a *Announcer) completedDue() bool {
	if a.completedSent || !a.startedOK {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.completedReq
}

func (a *Announcer) emit(ev Event) {
	if a.deps.Events != nil {
		a.deps.Events.Emit(ev)
	}
}

// begin opens the context of an announce, cancellable by Stop; ok is false if stop is requested.
func (a *Announcer) begin(parent context.Context) (context.Context, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.stopping {
		return nil, false
	}
	ctx, cancel := context.WithCancel(parent)
	a.inflight = cancel
	return ctx, true
}

func (a *Announcer) end() {
	a.mu.Lock()
	cancel := a.inflight
	a.inflight = nil
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (a *Announcer) isStopping() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.stopping
}

type exitReason uint8

const (
	exitStop exitReason = iota
	exitCancelled
	exitTooMany
)

func (a *Announcer) run(ctx context.Context) {
	defer close(a.done)
	event := emulation.EventStarted
	var delay time.Duration
	for {
		if event == emulation.EventNone && a.completedDue() {
			event, delay = emulation.EventCompleted, 0
		}
		if delay > 0 {
			woken, ok := a.wait(ctx, delay, event == emulation.EventNone)
			if !ok {
				a.finish(a.exitReason(ctx))
				return
			}
			if woken { // completed requested during the wait
				event, delay = emulation.EventCompleted, 0
			}
		}
		annCtx, ok := a.begin(ctx)
		if !ok {
			a.finish(exitStop)
			return
		}
		a.setNext(event, time.Time{})
		resp, err := a.cycle(annCtx, event)
		a.end()
		if a.isStopping() || ctx.Err() != nil {
			a.finish(a.exitReason(ctx))
			return
		}
		if err != nil {
			a.failures++
			a.setFailures(a.failures)
			a.emit(AnnounceFailed{Torrent: a.t.InfoHash, Tracker: a.currentRedacted(), Err: err, Consecutive: a.failures})
			if a.failures >= a.opts.MaxConsecutiveFailures {
				a.emit(TooManyFailures{Torrent: a.t.InfoHash, Failures: a.failures})
				a.finish(exitTooMany)
				return
			}
			delay = a.backoff(a.failures)
			a.setNext(event, a.deps.Clock.Now().Add(delay))
			continue
		}
		a.failures = 0
		a.setFailures(0)
		event = emulation.EventNone // an unsent completed (other tracker) is rescheduled at the top of the loop
		delay = a.nextDelay(resp)
		a.setNext(event, a.deps.Clock.Now().Add(delay))
	}
}

func (a *Announcer) exitReason(ctx context.Context) exitReason {
	if a.isStopping() {
		return exitStop
	}
	if ctx.Err() != nil {
		return exitCancelled
	}
	return exitStop
}

// wait waits for d (injected clock). ok is false if stop is requested or the
// context cancelled. If wakeable, woken is true when a completed becomes due
// before the deadline; pointless wake-ups are ignored and the wait continues.
func (a *Announcer) wait(ctx context.Context, d time.Duration, wakeable bool) (woken, ok bool) {
	deadline := a.deps.Clock.Now().Add(d)
	var wake <-chan struct{}
	if wakeable {
		wake = a.wake
	}
	for {
		tm := a.deps.Clock.NewTimer(max(deadline.Sub(a.deps.Clock.Now()), 0))
		select {
		case <-tm.C():
			return false, true
		case <-a.stopCh:
			tm.Stop()
			return false, false
		case <-ctx.Done():
			tm.Stop()
			return false, false
		case <-wake:
			tm.Stop()
			if a.completedDue() {
				return true, true
			}
		}
	}
}

func (a *Announcer) setNext(ev emulation.Event, at time.Time) {
	a.mu.Lock()
	a.state.NextEvent = ev
	a.state.NextAnnounce = at
	a.mu.Unlock()
}

func (a *Announcer) setFailures(n int) {
	a.mu.Lock()
	a.state.Failures = n
	a.mu.Unlock()
}

func (a *Announcer) currentRedacted() string {
	for _, tier := range a.tiers {
		for _, r := range tier {
			if r.key == a.current {
				return tracker.RedactURL(r.u)
			}
		}
	}
	if len(a.tiers) > 0 {
		return tracker.RedactURL(a.tiers[0][0].u)
	}
	return ""
}

// params prepares the parameters of an announce; counters are clamped
// (invariant 1): uploaded does not decrease, downloaded ≤ size, left ∈ [0, size].
func (a *Announcer) params(ev emulation.Event, trackerID string) emulation.AnnounceParams {
	s := a.deps.Stats.Stats()
	if s.Uploaded < a.lastUp {
		s.Uploaded = a.lastUp
	}
	if s.Downloaded < 0 {
		s.Downloaded = 0
	}
	if s.Downloaded > a.t.Size {
		s.Downloaded = a.t.Size
	}
	if s.Left < 0 {
		s.Left = 0
	}
	if s.Left > a.t.Size {
		s.Left = a.t.Size
	}
	s.Downloaded = max(s.Downloaded, a.lastDown)
	if a.haveLeft && s.Left > a.lastLeft {
		s.Left = a.lastLeft
	}
	a.lastUp, a.lastDown, a.lastLeft, a.haveLeft = s.Uploaded, s.Downloaded, s.Left, true
	return emulation.AnnounceParams{
		InfoHash:   a.t.InfoHash,
		Port:       a.opts.Port,
		Uploaded:   s.Uploaded,
		Downloaded: s.Downloaded,
		Left:       s.Left,
		Event:      ev,
		PublicIP:   a.opts.PublicIP,
		Private:    a.t.Private,
		TrackerID:  trackerID,
	}
}

// send executes an announce to a tracker.
func (a *Announcer) send(ctx context.Context, r trackerRef, ev emulation.Event) (*tracker.Response, error) {
	p := a.params(ev, a.trackerIDs[r.key])
	a.mu.Lock()
	a.state.Uploaded = p.Uploaded
	a.mu.Unlock()
	a.emit(WillAnnounce{Torrent: a.t.InfoHash, Tracker: tracker.RedactURL(r.u), Event: ev, Uploaded: p.Uploaded})
	ann, err := a.deps.Emulator.BuildAnnounce(p)
	if err != nil {
		return nil, fmt.Errorf("announce %s: %w", tracker.RedactURL(r.u), err)
	}
	c := a.deps.Trackers(r.u)
	if c == nil {
		return nil, fmt.Errorf("announce %s: %w", tracker.RedactURL(r.u), tracker.ErrUnsupportedScheme)
	}
	return c.Announce(ctx, r.u, ann, p)
}

// cycle tries the trackers in tier order until the first success.
// A tracker different from the current tracker receives a started (new tracker).
// Success promotes the URL to the head of its tier.
func (a *Announcer) cycle(ctx context.Context, planned emulation.Event) (*tracker.Response, error) {
	var lastErr error
	for ti, tier := range a.tiers {
		for ui, r := range tier {
			ev := planned
			if (ev == emulation.EventNone || ev == emulation.EventCompleted) && r.key != a.current {
				ev = emulation.EventStarted
			}
			resp, err := a.send(ctx, r, ev)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if err != nil {
				lastErr = err
				a.opts.Logger.Warn("announce failed", "torrent", a.t.InfoHash.Hex(), "tracker", tracker.RedactURL(r.u), "event", ev.String(), "err", tracker.RedactText(err.Error()))
				continue
			}
			tier[0], tier[ui] = tier[ui], tier[0]
			a.tiers[ti] = tier
			a.onSuccess(r, ev, resp)
			return resp, nil
		}
	}
	return nil, lastErr
}

func (a *Announcer) onSuccess(r trackerRef, ev emulation.Event, resp *tracker.Response) {
	a.current = r.key
	a.startedOK = true
	if ev == emulation.EventCompleted {
		a.completedSent = true
	}
	if resp.TrackerID != "" {
		a.trackerIDs[r.key] = resp.TrackerID
	}
	a.emit(Announced{
		Torrent: a.t.InfoHash, Tracker: tracker.RedactURL(r.u), Event: ev,
		Seeders: resp.Seeders, Leechers: resp.Leechers, Interval: resp.Interval,
	})
	a.mu.Lock()
	a.state.Tracker = tracker.RedactURL(r.u)
	a.state.TrackerID = a.trackerIDs[r.key]
	a.state.LastAnnounce = a.deps.Clock.Now()
	a.state.Interval = resp.Interval
	a.state.MinInterval = resp.MinInterval
	a.state.Seeders = resp.Seeders
	a.state.Leechers = resp.Leechers
	a.state.Announced = true
	a.mu.Unlock()
}

// nextDelay computes the delay before the next regular announce: interval
// (default, bounded to [MinInterval, MaxInterval]), never lower than `min
// interval` (or than interval if absent), with symmetric jitter reflected
// above the floor.
func (a *Announcer) nextDelay(resp *tracker.Response) time.Duration {
	iv := resp.Interval
	if iv <= 0 {
		iv = a.opts.DefaultInterval
	}
	iv = min(max(iv, a.opts.MinInterval), a.opts.MaxInterval)
	floor := resp.MinInterval
	if floor <= 0 {
		floor = iv
	}
	if iv < floor {
		iv = floor
	}
	delay := iv
	if j := a.opts.IntervalJitter; j > 0 {
		off := time.Duration(a.deps.Rand.Int64N(2*int64(j)+1)) - j
		delay = iv + off
		if delay < floor {
			delay = floor + abs(off)
		}
	}
	return delay
}

// backoff: min(base × 2^(n-1), max) ± relative jitter; n ≥ 1 is the number of consecutive failures.
func (a *Announcer) backoff(n int) time.Duration {
	d := a.opts.BackoffBase
	for i := 1; i < n && d < a.opts.BackoffMax; i++ {
		d *= 2
	}
	d = min(d, a.opts.BackoffMax)
	if f := a.opts.BackoffJitter; f > 0 {
		d += time.Duration((a.deps.Rand.Float64()*2 - 1) * f * float64(d))
	}
	return d
}

func abs(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// finish ends the goroutine: sends stopped if the tracker knows us
// (stop requested or giving up after failures), then emits Stopped.
func (a *Announcer) finish(why exitReason) {
	var sent bool
	var err error
	if why != exitCancelled && a.startedOK && !a.stoppedSent && a.current != "" {
		sent = true
		err = a.sendStopped()
	}
	a.stopErr = err
	a.mu.Lock()
	if why == exitTooMany {
		a.state.Phase = PhaseFailed
	} else {
		a.state.Phase = PhaseStopped
	}
	a.state.NextAnnounce = time.Time{}
	a.mu.Unlock()
	a.emit(Stopped{Torrent: a.t.InfoHash, Sent: sent, Err: err})
}

// sendStopped sends the single stopped to the current tracker, bounded by StopTimeout (injected clock).
func (a *Announcer) sendStopped() error {
	a.stoppedSent = true // set before sending: never two stoppeds, even on failure
	parent := context.Background()
	a.mu.Lock()
	if a.stopCtx != nil {
		parent = a.stopCtx
	}
	a.mu.Unlock()
	ctx, release := withClockTimeout(parent, a.deps.Clock, a.opts.StopTimeout)
	defer release()
	var ref trackerRef
	found := false
	for _, tier := range a.tiers {
		for _, r := range tier {
			if r.key == a.current {
				ref, found = r, true
			}
		}
	}
	if !found {
		return nil
	}
	if _, err := a.send(ctx, ref, emulation.EventStopped); err != nil {
		return fmt.Errorf("announce stopped: %w", err)
	}
	return nil
}

// withClockTimeout derives a context cancelled after d on the injected clock.
// release stops the auxiliary goroutine and waits for it.
func withClockTimeout(parent context.Context, clk clock.Clock, d time.Duration) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parent)
	tm := clk.NewTimer(d)
	stop := make(chan struct{})
	fin := make(chan struct{})
	go func() {
		defer close(fin)
		select {
		case <-tm.C():
			cancel()
		case <-ctx.Done():
		case <-stop:
		}
	}()
	return ctx, func() {
		close(stop)
		<-fin
		tm.Stop()
		cancel()
	}
}
