// Package engine orchestrates seeding: torrent library, announcers,
// bandwidth dispatcher, rotation and hot configuration.
//
// Ownership and locks
//
//   - The engine is the sole owner of the state (active announcers,
//     emulator, configuration, dispatcher). Other packages read it through
//     Snapshot or drive it through ApplyConfig / Start / Stop.
//   - opMu serializes the operations that change torrent lifecycle
//     (start, stop, rotation, ApplyConfig, Stop). It may be held
//     while waiting for a "stopped" (up to 10 s): nothing else
//     takes it than these operations.
//   - mu protects the fields read by Snapshot and by the announcer callbacks.
//     It is only held for short sections: never during a call to an
//     Announcer, the dispatcher or the library. Announcer callbacks
//     (Emit) only take mu: they can therefore never be blocked by an
//     ongoing operation, and vice versa.
//   - Goroutines: the control loop and Dispatcher.Run belong to
//     the engine (wg), stopped by Stop (context cancellation then wait).
//     Each announcer is stopped, and waited for, by Announcer.Stop.
//
// Invariants: every started torrent receives a "stopped"
// (Announcer.Stop) on shutdown, deletion, archiving and
// profile change, within 10 s on the injected clock, at most 8 in parallel.
// The others (uploaded never decreasing, announce spacing, no upload without
// leechers) are upheld by the announcer and the dispatcher; the engine only
// resets a torrent's counter at the start of a new session.
package engine

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	mrand "math/rand/v2"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"seedmirage/internal/announce"
	"seedmirage/internal/bandwidth"
	"seedmirage/internal/clock"
	"seedmirage/internal/config"
	"seedmirage/internal/emulation"
	"seedmirage/internal/events"
	"seedmirage/internal/library"
	"seedmirage/internal/store"
	"seedmirage/internal/torrent"
	"seedmirage/internal/tracker"
)

// Default values.
const (
	// DefaultPollInterval: scan period of torrents/.
	DefaultPollInterval = 5 * time.Second
	// DefaultStopTimeout: global deadline granted to the "stopped" events.
	DefaultStopTimeout = 10 * time.Second
	// housekeepingTick: period of the control loop (ratio, scan).
	housekeepingTick = time.Second
	// FlushInterval: write period of state.json (and final flush on shutdown).
	FlushInterval = 60 * time.Second
	bytesPerKiB   = 1024
)

// Archiving reasons (Detail of torrent.archived).
const (
	ReasonRatio       = "ratio"
	ReasonIdle        = "idle-swarm"
	ReasonFailures    = "too-many-failures"
	ReasonStartFailed = "start-failed"
)

// Sentinel errors.
var (
	// ErrRunning: Start called on an already started engine.
	ErrRunning = errors.New("engine: already started")
	// ErrBadProfileName: profile name containing a separator.
	ErrBadProfileName = errors.New("engine: invalid profile name")
)

// Options configures an Engine.
type Options struct {
	Config                              config.Config
	TorrentsDir, ArchiveDir, ClientsDir string
	// StatePath: state.json (cumulative totals, history, archives). Empty:
	// in-memory state only, never written.
	StatePath string

	Clock clock.Clock
	// Bus: default, a new bus (accessible through Bus()).
	Bus *events.Bus
	// Rand: source of engine seeds; default, cryptographic seed.
	Rand *mrand.Rand
	// Selector: default, according to config.Selection (hot): SwarmSelector or RandomSelector.
	Selector Selector
	// Mux: tracker clients; default tracker.NewMux().
	Mux *tracker.Mux
	// LoadProfile loads a profile by name; default clients/<name>.json then embedded profile.
	LoadProfile  func(name string) (*emulation.Profile, error)
	PollInterval time.Duration
	StopTimeout  time.Duration
	Logger       *slog.Logger
	// ReleaseChecker: check for new client versions (profiles
	// page, on demand); default releases.New (network). Injectable in tests.
	ReleaseChecker ReleaseChecker
}

// seed is a started torrent.
type seed struct {
	t       *torrent.Torrent
	ann     *announce.Announcer
	order   uint64
	started time.Time
	// lastUp: share of the session upload already credited to the store (read by
	// Snapshot, modified under opMu only).
	lastUp atomic.Int64
	// idleSince: instant (UnixNano of the injected clock) of the first
	// successful announce without leechers of the current series; 0 = leechers or no announce.
	idleSince atomic.Int64
	failed    atomic.Bool // TooManyFailures received
	sent      atomic.Bool // a "stopped" was sent to the tracker
	// dl: the torrent started incomplete (simulated download).
	// lastDown: share of the session download already credited to the store (opMu).
	// completeNotified: the announcer received NotifyCompleted (opMu).
	dl               bool
	lastDown         int64
	completeNotified bool
}

// Engine is the seeding engine.
type Engine struct {
	clk  clock.Clock
	log  *slog.Logger
	bus  *events.Bus
	lib  *library.Library
	disp *bandwidth.Dispatcher
	st   *store.Store
	mux  *tracker.Mux
	sel  Selector // imposed by Options.Selector; nil: according to Config.Selection
	// randSel and swarmSel: default selectors (used under opMu only).
	randSel  RandomSelector
	swarmSel SwarmSelector
	// cache: known swarm of torrents (scrape of pending torrents,
	// announces of active ones), read without blocking by the SwarmSelector.
	cache *SwarmCache
	load  func(string) (*emulation.Profile, error)
	relMu sync.Mutex
	rel   ReleaseChecker  // nil: created at the first check
	upd   UpdateSource    // state of the release check (mu); nil: none
	inst  UpdateInstaller // installer of new releases (mu); nil: none
	// lastStarted: last time a torrent was started (mu), for the automatic update.
	lastStarted time.Time

	clientsDir string // clients/ directory (list of profiles offered by the UI)

	poll, stopTimeout time.Duration

	// lifeMu serializes Start and Stop.
	lifeMu sync.Mutex
	// opMu: see the package documentation. Also protects rng, lastScan, annCtx.
	opMu     sync.Mutex
	rng      *mrand.Rand
	lastScan time.Time
	// lastIdleRotation: last rotation for inactivity (opMu).
	lastIdleRotation time.Time
	// pending: torrents picked but whose start is delayed by startSpread
	// (opMu). They occupy a slot and are launched by launchDue.
	pending map[torrent.InfoHash]time.Time
	annCtx  context.Context
	annStop context.CancelFunc
	// lastFlush: last flush of state.json; touched by Start then by the
	// control loop only (never in parallel).
	lastFlush time.Time

	mu      sync.Mutex
	cfg     config.Config
	ip      netip.Addr
	emu     *emulation.Emulator
	running bool
	cancel  context.CancelFunc
	seeds   map[torrent.InfoHash]*seed
	seq     uint64
	// hist: latest announces and per-torrent tracker state (detail.go).
	hist map[torrent.InfoHash]*history

	// statMu: speed ring and per-tracker counters (stats.go), leaf lock.
	statMu sync.Mutex
	speeds speedRing
	trk    map[string]*trackerCount

	wake chan struct{}
	wg   sync.WaitGroup
}

// New builds a stopped engine: validates the configuration, loads the profile,
// prepares the library and the dispatcher. Nothing is read or sent before Start.
func New(opts Options) (*Engine, error) {
	if err := opts.Config.Validate(); err != nil {
		return nil, err
	}
	if opts.TorrentsDir == "" || opts.ArchiveDir == "" {
		return nil, errors.New("engine: torrents and archive directories are required")
	}
	e := &Engine{
		clk: opts.Clock, log: opts.Logger, bus: opts.Bus, mux: opts.Mux, sel: opts.Selector,
		load: opts.LoadProfile, poll: opts.PollInterval, stopTimeout: opts.StopTimeout,
		rng: opts.Rand, cfg: opts.Config,
		seeds:   make(map[torrent.InfoHash]*seed),
		pending: make(map[torrent.InfoHash]time.Time),
		hist:    make(map[torrent.InfoHash]*history),
		trk:     make(map[string]*trackerCount),
		wake:    make(chan struct{}, 1),
	}
	if e.clk == nil {
		e.clk = clock.Real()
	}
	if e.log == nil {
		e.log = slog.New(slog.DiscardHandler)
	}
	if e.bus == nil {
		e.bus = events.NewBus()
	}
	if e.mux == nil {
		e.mux = tracker.NewMux()
	}
	e.clientsDir = opts.ClientsDir
	e.rel = opts.ReleaseChecker
	if e.load == nil {
		e.load = fileProfileLoader(opts.ClientsDir)
	}
	if e.poll <= 0 {
		e.poll = DefaultPollInterval
	}
	if e.stopTimeout <= 0 {
		e.stopTimeout = DefaultStopTimeout
	}
	if e.rng == nil {
		var seedBytes [16]byte
		if _, err := rand.Read(seedBytes[:]); err != nil {
			return nil, fmt.Errorf("engine: random seed: %w", err)
		}
		e.rng = mrand.New(mrand.NewPCG(binary.LittleEndian.Uint64(seedBytes[:8]), binary.LittleEndian.Uint64(seedBytes[8:]))) //nolint:gosec // jitter and selection, not a secret
	}
	e.cache = NewSwarmCache(e.clk)
	e.randSel = RandomSelector{Rand: e.newRand()}
	e.swarmSel = SwarmSelector{Cache: e.cache, Rand: e.newRand()}
	ip, err := parseIP(e.cfg.AnnounceIP)
	if err != nil {
		return nil, err
	}
	e.ip = ip
	if e.emu, err = e.newEmulator(e.cfg.Profile); err != nil {
		return nil, err
	}
	e.applyScrapeProfile(e.emu.Profile())
	if e.st, err = store.Open(opts.StatePath, e.clk, e.log); err != nil {
		return nil, err
	}
	lib, err := library.New(library.Options{
		Dir: opts.TorrentsDir, ArchiveDir: opts.ArchiveDir, Clock: e.clk, Bus: e.bus, Logger: e.log,
	})
	if err != nil {
		return nil, err
	}
	e.lib = lib
	model, err := e.newModel(e.cfg)
	if err != nil {
		return nil, err
	}
	dcfg := bandwidth.Config{Clock: e.clk, Model: model, OnSpeedsChanged: e.onSpeeds}
	if e.cfg.SpeedModel == config.SpeedModelSmooth {
		dcfg.NoiseRand = e.newRand()
	}
	e.disp = bandwidth.New(dcfg)
	e.disp.SetCaps(capsOf(e.cfg))
	e.disp.SetDownloadRates(downloadRatesOf(e.cfg))
	e.disp.SetRamp(time.Duration(e.cfg.StartRamp))
	return e, nil
}

// Bus returns the event bus.
func (e *Engine) Bus() *events.Bus { return e.bus }

// Library returns the library (for adding .torrent files from the UI).
func (e *Engine) Library() *library.Library { return e.lib }

// Running reports whether the engine is started.
func (e *Engine) Running() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.running
}

func (e *Engine) newRand() *mrand.Rand {
	return mrand.New(mrand.NewPCG(e.rng.Uint64(), e.rng.Uint64())) //nolint:gosec // jitter and selection, not a secret
}

func parseIP(s string) (netip.Addr, error) {
	if strings.TrimSpace(s) == "" {
		return netip.Addr{}, nil
	}
	ip, err := netip.ParseAddr(strings.TrimSpace(s))
	if err != nil {
		return netip.Addr{}, fmt.Errorf("engine: announceIP %q invalid: %w", s, err)
	}
	return ip, nil
}

// fileProfileLoader reads clients/<name>.json, then falls back to the embedded profile.
func fileProfileLoader(dir string) func(string) (*emulation.Profile, error) {
	return func(name string) (*emulation.Profile, error) {
		name = strings.TrimSuffix(name, ".json")
		if name == "" || name != filepath.Base(name) || strings.ContainsAny(name, `/\`) {
			return nil, fmt.Errorf("%w: %q", ErrBadProfileName, name)
		}
		if dir != "" {
			data, err := os.ReadFile(filepath.Join(dir, name+".json")) //nolint:gosec // name cleaned above
			if err == nil {
				return emulation.Parse(data)
			}
			if !errors.Is(err, fs.ErrNotExist) {
				return nil, fmt.Errorf("engine: profile %s: %w", name, err)
			}
		}
		return emulation.LoadEmbedded(name)
	}
}

// newEmulator loads the profile name. Called with opMu held (or from New).
func (e *Engine) newEmulator(name string) (*emulation.Emulator, error) {
	p, err := e.load(name)
	if err != nil {
		return nil, fmt.Errorf("engine: profile %q: %w", name, err)
	}
	emu, err := emulation.New(p, e.clk, e.newRand(), emulation.Options{})
	if err != nil {
		return nil, fmt.Errorf("engine: profile %q: %w", name, err)
	}
	return emu, nil
}

// newModel builds the speed model of cfg (speeds in KiB/s in the configuration).
// Hourly schedule enabled: the model is wrapped in a ScheduledModel.
func (e *Engine) newModel(cfg config.Config) (bandwidth.SpeedModel, error) {
	lo, hi := int64(cfg.UploadRateMin)*bytesPerKiB, int64(cfg.UploadRateMax)*bytesPerKiB
	var (
		model bandwidth.SpeedModel
		err   error
	)
	if cfg.SpeedModel == config.SpeedModelUniform {
		model, err = bandwidth.NewUniformModel(lo, hi, 0, e.newRand())
	} else {
		model, err = bandwidth.NewSmoothModel(lo, hi, bandwidth.SmoothParams{}, e.newRand())
	}
	if err != nil || !cfg.Schedule.Enabled {
		return model, err
	}
	loc, err := cfg.Schedule.Location()
	if err != nil {
		return nil, fmt.Errorf("engine: schedule: %w", err)
	}
	return bandwidth.NewScheduledModel(model, cfg.Schedule.Hourly, loc)
}

// scheduleModelChanged: the schedule changes the speed curve (pauses,
// for their part, are evaluated on every tick and do not require a new model).
func scheduleModelChanged(a, b config.Schedule) bool {
	return a.Enabled != b.Enabled || a.Timezone != b.Timezone || a.Hourly != b.Hourly
}

// pausedNow: scheduled pause in progress (until when), according to the current
// configuration and the injected clock.
func (e *Engine) pausedNow() (time.Time, bool) {
	e.mu.Lock()
	sch := e.cfg.Schedule
	e.mu.Unlock()
	return sch.PausedAt(e.clk.Now())
}

// capsOf converts the configuration caps (KiB/s) into bytes/s.
func capsOf(cfg config.Config) bandwidth.Caps {
	return bandwidth.Caps{
		PerLeecherMax: int64(cfg.Caps.PerLeecherMax) * bytesPerKiB,
		LineMax:       int64(cfg.Caps.LineMax) * bytesPerKiB,
		DailyRatioMax: cfg.Caps.DailyRatioMax,
		SwarmShare:    cfg.Caps.SwarmShare,
		SwarmBudgetOn: cfg.Caps.SwarmBudget,
		SwarmProgress: bandwidth.DefaultSwarmProgress,
	}
}

// downloadRatesOf converts the simulated download bounds (KiB/s) into bytes/s.
func downloadRatesOf(cfg config.Config) (minRate, maxRate int64) {
	return int64(cfg.MinDownloadRate) * bytesPerKiB, int64(cfg.MaxDownloadRate) * bytesPerKiB
}

// publishError is publish for an event carrying an error text and its code.
func (e *Engine) publishError(typ events.Type, hash, tracker, detail string, info ErrorInfo, value int64) {
	e.bus.Publish(events.Event{Type: typ, At: e.clk.Now(), Torrent: hash, Tracker: tracker, Detail: detail, Error: info, Value: value})
}

func (e *Engine) publish(typ events.Type, hash, tracker, detail string, value int64) {
	e.bus.Publish(events.Event{Type: typ, At: e.clk.Now(), Torrent: hash, Tracker: tracker, Detail: detail, Value: value})
}

func (e *Engine) nudge() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// onSpeeds is the dispatcher callback (outside its lock): only publishes.
func (e *Engine) onSpeeds(m map[bandwidth.Hash]int64) {
	var total int64
	for _, v := range m {
		total += v
	}
	e.sampleSpeed(total)
	e.publish(events.SpeedChanged, "", "", "", total)
}

// Start starts the engine: initial scan, start of torrents (up to
// maxActiveTorrents), control loop and dispatcher. Canceling ctx stops the
// engine goroutines but sends no "stopped": the clean shutdown is Stop.
func (e *Engine) Start(ctx context.Context) error {
	e.lifeMu.Lock()
	defer e.lifeMu.Unlock()
	e.opMu.Lock()
	defer e.opMu.Unlock()

	e.mu.Lock()
	if e.running {
		e.mu.Unlock()
		return ErrRunning
	}
	e.mu.Unlock()

	if _, err := e.lib.Scan(); err != nil { // initial state: all torrents are candidates
		return err
	}
	loopCtx, cancel := context.WithCancel(ctx)
	e.annCtx, e.annStop = context.WithCancel(context.WithoutCancel(ctx))
	clear(e.pending)
	e.lastScan = e.clk.Now()
	e.lastFlush = e.lastScan
	e.mu.Lock()
	e.running = true
	e.cancel = cancel
	e.mu.Unlock()

	e.fill()

	tk := e.clk.NewTicker(housekeepingTick) // created here: an Advance right after Start is not lost
	stk := e.clk.NewTicker(scrapeTick)
	e.wg.Add(3)
	go func() {
		defer e.wg.Done()
		_ = e.disp.Run(loopCtx)
	}()
	go func() {
		defer e.wg.Done()
		e.loop(loopCtx, tk)
	}()
	go func() {
		defer e.wg.Done()
		e.scrapeLoop(loopCtx, stk)
	}()
	return nil
}

// Stop stops the engine: the control loop, then a "stopped" for each
// started torrent, in parallel (8 at most), within a global 10 s deadline on
// the injected clock. A mute tracker therefore never blocks beyond that; the returned
// error says so (ErrStopTimeout). No effect if the engine is not started.
func (e *Engine) Stop(ctx context.Context) error {
	e.lifeMu.Lock()
	defer e.lifeMu.Unlock()
	e.mu.Lock()
	if !e.running {
		e.mu.Unlock()
		return nil
	}
	e.running = false
	cancel := e.cancel
	e.mu.Unlock()

	cancel()
	e.wg.Wait() // the loop finishes the current operation then exits

	e.opMu.Lock()
	defer e.opMu.Unlock()
	clear(e.pending)
	err := e.retire(ctx, e.dropsFor(e.allSeeds(), ""))
	e.annStop()
	// Final flush, after the "stopped" events (retire already credited the counters).
	if ferr := e.st.Flush(); ferr != nil {
		e.log.Warn("state.json write failed", "err", ferr)
		err = errors.Join(err, ferr)
	}
	return err
}

func (e *Engine) loop(ctx context.Context, tk clock.Ticker) {
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C():
			e.tick(ctx)
		case <-e.wake:
			e.tick(ctx)
		}
	}
}

// opContext is the parent context of stops launched by the loop: detached
// from cancellation (a concurrent Stop does not interrupt a "stopped" in progress).
func opContext(ctx context.Context) context.Context { return context.WithoutCancel(ctx) }

// tick: periodic scan of torrents/, rotation rules, then flush of
// state.json if due (outside opMu and mu: the disk blocks nothing).
func (e *Engine) tick(ctx context.Context) {
	e.tickLocked(ctx)
	e.maybeFlush()
}

func (e *Engine) tickLocked(ctx context.Context) {
	e.opMu.Lock()
	defer e.opMu.Unlock()
	if ctx.Err() != nil || !e.Running() {
		return
	}
	e.collect()
	parent := opContext(ctx)
	if e.pause(parent) {
		clear(e.pending)
		return
	}
	if now := e.clk.Now(); now.Sub(e.lastScan) >= e.poll {
		e.lastScan = now
		e.scan(parent)
	}
	e.launchDue()
	e.rotate(parent)
}

// pause applies the scheduled pause: on entry, clean stop of all
// torrents ("stopped", without archiving); while it lasts, nothing starts
// (fill). On exit, the next tick resumes with a new "started".
// Returns true if a pause is in progress. opMu held.
func (e *Engine) pause(parent context.Context) bool {
	until, paused := e.pausedNow()
	if !paused {
		return false
	}
	seeds := e.allSeeds()
	if len(seeds) == 0 {
		return true
	}
	e.log.Info("scheduled pause: stopping torrents", "until", until)
	if err := e.retire(parent, e.dropsFor(seeds, "")); err != nil {
		e.log.Warn("pause: stop", "err", err)
	}
	return true
}

// maybeFlush writes state.json every FlushInterval (injected clock).
func (e *Engine) maybeFlush() {
	now := e.clk.Now()
	if now.Sub(e.lastFlush) < FlushInterval {
		return
	}
	e.lastFlush = now
	if err := e.st.Flush(); err != nil {
		e.log.Warn("state.json write failed", "err", err)
	}
}

// collectSeed credits to the store the session upload grown since the last
// credit. Only reads the counters, never modifies them (uploaded never decreases).
// opMu held (credits are thus serialized); call before
// Unregister, which erases the counters.
func (e *Engine) collectSeed(s *seed) {
	st := e.disp.Stats(bandwidth.Hash(s.t.InfoHash))
	cur := st.Uploaded
	prev := s.lastUp.Swap(cur)
	if d := cur - prev; d > 0 {
		e.st.AddUpload(s.t.InfoHash.Hex(), d, e.clk.Now())
	}
	if s.dl {
		e.collectDownload(s, st)
	}
}

// collectDownload credits to the store the simulated session download and the
// progress (size - left), then, at the first observation of left = 0,
// asks the announcer for the single `completed` (non-blocking). opMu held.
func (e *Engine) collectDownload(s *seed, st bandwidth.SeedStats) {
	e.st.AddDownload(s.t.InfoHash.Hex(), st.Downloaded-s.lastDown, s.t.Size-st.Left, e.clk.Now())
	s.lastDown = max(st.Downloaded, s.lastDown)
	if st.Left == 0 && !s.completeNotified {
		s.completeNotified = true
		s.ann.NotifyCompleted()
		e.log.Info("simulated download finished", "torrent", s.t.InfoHash.Hex())
	}
}

// collect credits the upload of all active torrents. opMu held.
func (e *Engine) collect() {
	for _, s := range e.allSeeds() {
		e.collectSeed(s)
	}
}

// totalUploaded: cumulative upload of the torrent (store + session share not yet credited).
func (e *Engine) totalUploaded(s *seed, sessionUploaded int64) int64 {
	return e.st.Torrent(s.t.InfoHash.Hex()).UploadedTotal + max(sessionUploaded-s.lastUp.Load(), 0)
}

// archive moves the torrent to archived/ and records it in the store.
func (e *Engine) archive(t *torrent.Torrent, reason string) error {
	if _, err := e.lib.Archive(t.InfoHash, reason); err != nil {
		return err
	}
	e.st.AddArchive(store.ArchiveEntry{Hash: t.InfoHash.Hex(), Name: t.Name, Reason: reason, At: e.clk.Now()})
	return nil
}

// scan applies the changes of torrents/: a disappeared file stops its torrent.
func (e *Engine) scan(parent context.Context) {
	ch, err := e.lib.Scan()
	if err != nil {
		e.log.Warn("torrents/ scan failed", "err", err)
		return
	}
	var drops []drop
	for _, h := range ch.Removed {
		e.mu.Lock()
		s := e.seeds[h]
		e.mu.Unlock()
		if s != nil {
			drops = append(drops, drop{s: s})
		}
	}
	if err := e.retire(parent, drops); err != nil {
		e.log.Warn("stopping deleted torrents", "err", err)
	}
	e.fill()
}

// rotate applies the rotation rules then fills the free slots.
func (e *Engine) rotate(parent context.Context) {
	e.mu.Lock()
	cfg := e.cfg
	seeds := e.sortedSeedsLocked()
	e.mu.Unlock()

	var drops []drop
	for _, s := range seeds {
		if reason := e.retireReason(cfg, s); reason != "" {
			drops = append(drops, drop{s: s, reason: reason})
		}
	}
	if err := e.retire(parent, drops); err != nil {
		e.log.Warn("rotation: stop", "err", err)
	}
	e.rotateIdle(parent, cfg, e.liveSeeds(seeds))
	e.fill()
}

// liveSeeds: the torrents of seeds still active (those retire did not remove).
func (e *Engine) liveSeeds(seeds []*seed) []*seed {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]*seed, 0, len(seeds))
	for _, s := range seeds {
		if e.seeds[s.t.InfoHash] == s {
			out = append(out, s)
		}
	}
	return out
}

// retireReason says whether the torrent must be archived: abandoned after failures, ratio
// reached (session or cumulative according to ratioScope), or swarm without leechers (except keepIdleTorrents).
func (e *Engine) retireReason(cfg config.Config, s *seed) string {
	st := s.ann.Snapshot()
	ratioBytes := e.disp.Stats(bandwidth.Hash(s.t.InfoHash)).Uploaded
	if cfg.RatioScope == config.RatioScopeTotal {
		ratioBytes = e.totalUploaded(s, ratioBytes)
	}
	switch {
	case s.failed.Load() || st.Phase == announce.PhaseFailed:
		return ReasonFailures
	case cfg.RatioTarget > 0 && s.t.Size > 0 &&
		float64(ratioBytes) >= cfg.RatioTarget*float64(s.t.Size) && !e.tooYoung(cfg, s, st):
		return ReasonRatio
	case !cfg.KeepIdleTorrents && st.Announced && st.Leechers == 0 && !e.downloading(s):
		return ReasonIdle
	}
	return ""
}

// tooYoung: the torrent still has leechers and has not run for minSession yet,
// so it is not stopped on its ratio target or rotated out. opMu or mu not needed.
func (e *Engine) tooYoung(cfg config.Config, s *seed, st announce.State) bool {
	minRun := time.Duration(cfg.MinSession)
	return minRun > 0 && st.Announced && st.Leechers > 0 && e.clk.Now().Sub(s.started) < minRun
}

// downloading: the torrent is still in simulated download (left > 0).
func (e *Engine) downloading(s *seed) bool {
	return s.dl && e.disp.Stats(bandwidth.Hash(s.t.InfoHash)).Left > 0
}

// drop designates a torrent to stop; non-empty reason: archive under that reason.
type drop struct {
	s      *seed
	reason string
}

func (e *Engine) dropsFor(seeds []*seed, reason string) []drop {
	out := make([]drop, len(seeds))
	for i, s := range seeds {
		out[i] = drop{s: s, reason: reason}
	}
	return out
}

// retire sends "stopped" to all torrents of drops (in parallel, 8 at
// most, 10 s in total), then forgets them (dispatcher, emulator) and archives those
// that have a reason. opMu held.
func (e *Engine) retire(parent context.Context, drops []drop) error {
	if len(drops) == 0 {
		return nil
	}
	ctx, release := timeoutContext(parent, e.clk, e.stopTimeout)
	items := make([]stopper, len(drops))
	for i, d := range drops {
		// No new bandwidth share during the shutdown.
		e.disp.UpdatePeers(bandwidth.Hash(d.s.t.InfoHash), 0, 0)
		items[i] = d.s.ann
	}
	errs := stopAll(ctx, items, maxParallelStops)
	timedOut := errors.Is(context.Cause(ctx), ErrStopTimeout)
	release()

	e.mu.Lock()
	emu := e.emu
	e.mu.Unlock()
	var all []error
	if timedOut {
		all = append(all, ErrStopTimeout)
	}
	for i, d := range drops {
		h := d.s.t.InfoHash
		if errs[i] != nil {
			all = append(all, fmt.Errorf("torrent %s: %w", h, errs[i]))
		}
		e.collectSeed(d.s)
		e.disp.Unregister(bandwidth.Hash(h))
		emu.Forget(h)
		e.mu.Lock()
		if e.seeds[h] == d.s {
			delete(e.seeds, h)
		}
		e.mu.Unlock()
		var sent int64
		if d.s.sent.Load() {
			sent = 1
		}
		e.publish(events.SeedStopped, h.Hex(), "", errText(errs[i]), sent)
		if d.reason != "" {
			if err := e.archive(d.s.t, d.reason); err != nil {
				e.log.Warn("archiving failed", "torrent", h.Hex(), "err", err)
				all = append(all, err)
			}
		}
	}
	return errors.Join(all...)
}

// fill starts torrents up to maxActiveTorrents (nothing during a scheduled
// pause). opMu held.
func (e *Engine) fill() {
	if _, paused := e.pausedNow(); paused {
		return
	}
	tried := make(map[torrent.InfoHash]bool)
	for {
		e.mu.Lock()
		free := e.cfg.MaxActiveTorrents - len(e.seeds) - len(e.pending)
		running := e.running
		sel := e.sel
		if sel == nil {
			sel = e.randSel
			if e.cfg.Selection == config.SelectionSwarm {
				sel = e.swarmSel
			}
		}
		var cands []*torrent.Torrent
		if running && free > 0 {
			for _, t := range e.lib.Torrents() {
				_, delayed := e.pending[t.InfoHash]
				if _, active := e.seeds[t.InfoHash]; !active && !delayed && !tried[t.InfoHash] {
					cands = append(cands, t)
				}
			}
		}
		e.mu.Unlock()
		if !running || free <= 0 || len(cands) == 0 {
			return
		}
		picks := sel.Pick(cands, free)
		if len(picks) == 0 {
			return
		}
		for _, t := range picks {
			tried[t.InfoHash] = true
			e.startOrDefer(t)
		}
	}
}

// startOrDefer starts t now, or after a random delay in [0, startSpread] so
// that torrents do not all announce `started` at the same instant. The delay
// comes from the engine's injectable source. opMu held.
func (e *Engine) startOrDefer(t *torrent.Torrent) {
	e.mu.Lock()
	spread := time.Duration(e.cfg.StartSpread)
	e.mu.Unlock()
	if spread <= 0 {
		e.launch(t)
		return
	}
	delay := time.Duration(e.rng.Int64N(int64(spread) + 1))
	if delay <= 0 {
		e.launch(t)
		return
	}
	e.pending[t.InfoHash] = e.clk.Now().Add(delay)
}

// launchDue launches the delayed torrents whose time has come, if they are
// still in the library, not active and a slot is free. opMu held.
func (e *Engine) launchDue() {
	if len(e.pending) == 0 {
		return
	}
	now := e.clk.Now()
	type due struct {
		h  torrent.InfoHash
		at time.Time
	}
	var ready []due
	for h, at := range e.pending {
		if !at.After(now) {
			ready = append(ready, due{h, at})
		}
	}
	slices.SortFunc(ready, func(a, b due) int {
		if c := a.at.Compare(b.at); c != 0 {
			return c
		}
		return bytes.Compare(a.h[:], b.h[:])
	})
	for _, d := range ready {
		delete(e.pending, d.h)
		e.mu.Lock()
		_, active := e.seeds[d.h]
		free := e.running && len(e.seeds) < e.cfg.MaxActiveTorrents
		e.mu.Unlock()
		if active || !free {
			continue
		}
		for _, t := range e.lib.Torrents() {
			if t.InfoHash == d.h {
				e.launch(t)
				break
			}
		}
	}
}

// launch starts t, or archives it if its cumulative ratio is already reached or if
// the start fails. opMu held.
func (e *Engine) launch(t *torrent.Torrent) {
	if e.ratioReached(t) {
		// Cumulative ratio already reached before starting: no useless "started".
		if aerr := e.archive(t, ReasonRatio); aerr != nil {
			e.log.Warn("archiving failed", "torrent", t.InfoHash.Hex(), "err", aerr)
		}
		return
	}
	if err := e.startSeed(t); err != nil {
		e.log.Warn("start impossible, torrent archived", "torrent", t.InfoHash.Hex(), "err", err)
		if aerr := e.archive(t, ReasonStartFailed); aerr != nil {
			e.log.Warn("archiving failed", "torrent", t.InfoHash.Hex(), "err", aerr)
		}
	}
}

// ratioReached: ratioScope=total and the persisted total already reaches the target.
func (e *Engine) ratioReached(t *torrent.Torrent) bool {
	e.mu.Lock()
	cfg := e.cfg
	e.mu.Unlock()
	return cfg.RatioScope == config.RatioScopeTotal && cfg.RatioTarget > 0 && t.Size > 0 &&
		float64(e.st.Torrent(t.InfoHash.Hex()).UploadedTotal) >= cfg.RatioTarget*float64(t.Size)
}

// statsSource feeds an announcer with the dispatcher counters (one instance per torrent).
type statsSource struct {
	d *bandwidth.Dispatcher
	h bandwidth.Hash
}

func (s statsSource) Stats() announce.Stats {
	st := s.d.Stats(s.h)
	return announce.Stats{Uploaded: st.Uploaded, Downloaded: st.Downloaded, Left: st.Left}
}

// startSeed creates and starts the announcer of t. opMu held.
func (e *Engine) startSeed(t *torrent.Torrent) error {
	e.mu.Lock()
	cfg, emu, ip := e.cfg, e.emu, e.ip
	e.seq++
	s := &seed{t: t, order: e.seq, started: e.clk.Now()}
	e.mu.Unlock()

	h := bandwidth.Hash(t.InfoHash)
	hexHash := t.InfoHash.Hex()
	// Simulated download: persisted progress; a torrent unknown to
	// state.json is only incomplete if the option is active at that moment.
	progress := t.Size
	if ts := e.st.Torrent(hexHash); ts.Progress != nil {
		progress = min(max(*ts.Progress, 0), t.Size)
	} else if cfg.SimulateDownload && !e.st.Known(hexHash) && t.Size > 0 {
		progress = 0
		e.st.SetProgress(hexHash, 0, e.clk.Now())
	}
	s.dl = progress < t.Size
	e.st.Touch(hexHash, e.clk.Now())
	ann, err := announce.New(t, announce.Deps{
		Emulator: emu,
		Trackers: e.mux.ForURL,
		Stats:    statsSource{d: e.disp, h: h},
		Clock:    e.clk,
		Rand:     e.newRand(),
		Events:   announce.SinkFunc(func(ev announce.Event) { e.onAnnounce(s, ev) }),
	}, announce.Options{
		Port: cfg.Port, PublicIP: ip, MaxConsecutiveFailures: cfg.MaxTrackerFailures, Logger: e.log,
	})
	if err != nil {
		return err
	}
	s.ann = ann
	e.disp.Register(h)
	e.disp.SetTorrentInfo(h, t.Size, 0)
	if s.dl {
		e.disp.SetProgress(h, t.Size, progress)
	}
	e.disp.ResetSession(h) // new session: counters restart from zero
	e.mu.Lock()
	e.seeds[t.InfoHash] = s
	e.mu.Unlock()
	if err := ann.Start(e.annCtx); err != nil {
		e.mu.Lock()
		delete(e.seeds, t.InfoHash)
		e.mu.Unlock()
		e.disp.Unregister(h)
		return err
	}
	e.mu.Lock()
	e.lastStarted = e.clk.Now()
	e.mu.Unlock()
	e.publish(events.SeedStarted, t.InfoHash.Hex(), "", t.Name, 0)
	return nil
}

// onAnnounce receives the events of an announcer (from its goroutine): only
// takes mu, never blocks and does not call back the announcer.
func (e *Engine) onAnnounce(s *seed, ev announce.Event) {
	h := s.t.InfoHash
	e.recordAnnounce(h, ev)
	switch v := ev.(type) {
	case announce.WillAnnounce:
		e.publish(events.AnnounceWill, h.Hex(), v.Tracker, v.Event.String(), v.Uploaded)
	case announce.Announced:
		if e.isCurrent(s) {
			// Raw seeders from the tracker: we subtract ourselves once (we are one of them); the dispatcher waits for the corrected value.
			// During simulated download we are a leecher, not a seeder: it is the leecher count we subtract ourselves from.
			seeders, leechers := max(v.Seeders-1, 0), v.Leechers
			downloading := e.downloading(s)
			if downloading {
				seeders, leechers = v.Seeders, max(v.Leechers-1, 0)
			}
			e.disp.UpdatePeers(bandwidth.Hash(h), seeders, leechers)
			e.disp.SetTorrentInfo(bandwidth.Hash(h), 0, v.Interval)
			e.cache.Set(h, seeders, leechers)
			if v.Leechers > 0 || downloading {
				s.idleSince.Store(0)
			} else {
				s.idleSince.CompareAndSwap(0, e.clk.Now().UnixNano())
			}
		}
		e.st.RecordAnnounce(h.Hex(), e.clk.Now())
		e.log.Debug("announce succeeded", "torrent", h.Hex(), "tracker", v.Tracker, "event", v.Event.String(), "seeders", v.Seeders, "leechers", v.Leechers)
		e.publish(events.AnnounceOK, h.Hex(), v.Tracker, v.Event.String(), int64(v.Leechers))
		if v.Leechers == 0 {
			e.nudge()
		}
	case announce.AnnounceFailed:
		e.st.RecordFailure(h.Hex(), e.clk.Now())
		e.publishError(events.AnnounceFailed, h.Hex(), v.Tracker, errText(v.Err), Classify(v.Err), int64(v.Consecutive))
	case announce.TooManyFailures:
		s.failed.Store(true)
		e.publish(events.AnnounceTooMany, h.Hex(), "", "", int64(v.Failures))
		e.nudge()
	case announce.Stopped:
		// seed.stopped is published by retire, once the torrent is removed from the state.
		s.sent.Store(v.Sent)
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return tracker.RedactText(err.Error())
}

func (e *Engine) isCurrent(s *seed) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.seeds[s.t.InfoHash] == s
}

// ApplyConfig applies cfg hot. Speeds: new model; profile, port or
// announced IP changed: "stopped" for all then restart with the new
// emulator; maxActiveTorrents reduced: stop the most recent ones, increased:
// start other torrents. Other settings take effect at the next
// rotation; maxTrackerFailures only applies to announcers created afterwards.
// On error (invalid configuration, profile not found), nothing changes.
func (e *Engine) ApplyConfig(cfg config.Config) error {
	if err := cfg.Validate(); err != nil {
		e.publishError(events.ConfigInvalid, "", "", err.Error(), Classify(err), 0)
		return err
	}
	ip, err := parseIP(cfg.AnnounceIP)
	if err != nil {
		e.publishError(events.ConfigInvalid, "", "", err.Error(), Classify(err), 0)
		return err
	}
	e.opMu.Lock()
	defer e.opMu.Unlock()

	e.mu.Lock()
	old, running := e.cfg, e.running
	e.mu.Unlock()

	profileChanged := cfg.Profile != old.Profile
	restart := profileChanged || cfg.Port != old.Port || cfg.AnnounceIP != old.AnnounceIP
	var emu *emulation.Emulator
	if profileChanged {
		if emu, err = e.newEmulator(cfg.Profile); err != nil {
			e.publishError(events.ConfigInvalid, "", "", err.Error(), Classify(err), 0)
			return err
		}
	}
	var model bandwidth.SpeedModel
	rates := cfg.UploadRateMin != old.UploadRateMin || cfg.UploadRateMax != old.UploadRateMax || cfg.SpeedModel != old.SpeedModel ||
		scheduleModelChanged(cfg.Schedule, old.Schedule)
	if rates {
		if model, err = e.newModel(cfg); err != nil {
			e.publishError(events.ConfigInvalid, "", "", err.Error(), Classify(err), 0)
			return err
		}
	}

	e.mu.Lock()
	e.cfg, e.ip = cfg, ip
	if emu != nil {
		e.emu = emu // running announcers keep the old one: their "stopped" carries the old peer_id
		e.applyScrapeProfile(emu.Profile())
	}
	e.mu.Unlock()
	if rates {
		e.disp.SetModel(model)
	}
	if cfg.SpeedModel != old.SpeedModel {
		if cfg.SpeedModel == config.SpeedModelSmooth {
			e.disp.SetNoise(e.newRand())
		} else {
			e.disp.SetNoise(nil)
		}
	}
	if cfg.Caps != old.Caps {
		e.disp.SetCaps(capsOf(cfg))
	}
	if cfg.StartRamp != old.StartRamp {
		e.disp.SetRamp(time.Duration(cfg.StartRamp))
	}
	if cfg.MinDownloadRate != old.MinDownloadRate || cfg.MaxDownloadRate != old.MaxDownloadRate {
		e.disp.SetDownloadRates(downloadRatesOf(cfg))
	}

	if running {
		parent := context.Background()
		switch {
		case restart:
			e.mu.Lock()
			seeds := e.sortedSeedsLocked()
			e.mu.Unlock()
			if err := e.retire(parent, e.dropsFor(seeds, "")); err != nil {
				e.log.Warn("configuration change: stop", "err", err)
			}
		default:
			e.mu.Lock()
			seeds := e.sortedSeedsLocked()
			e.mu.Unlock()
			if excess := len(seeds) - cfg.MaxActiveTorrents; excess > 0 {
				// most recent first
				if err := e.retire(parent, e.dropsFor(seeds[len(seeds)-excess:], "")); err != nil {
					e.log.Warn("configuration change: stop", "err", err)
				}
			}
		}
		e.fill()
	}
	e.publish(events.ConfigChanged, "", "", "", 0)
	return nil
}
