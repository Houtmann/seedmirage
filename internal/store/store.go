// Package store persists the engine state in state.json: cumulative upload totals
// per torrent, hourly history (rolling 30 days, hours in UTC)
// and latest archives.
//
// Role with respect to the invariants: these totals only serve
// the UI, the statistics and the "total" target ratio. The `uploaded` counter
// sent to a tracker remains the session one and is never read here.
//
// Concurrency: Store is safe for concurrent use. Its lock is a
// leaf (no external call is made while held); the disk write is done
// on a copy, outside this lock.
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"

	"seedmirage/internal/clock"
)

// Limits and format version.
const (
	Version = 1
	// HistoryDays: rolling window of the hourly history.
	HistoryDays = 30
	// MaxArchived: number of archives kept (the most recent ones).
	MaxArchived = 500
)

// TorrentState is cumulative counters of a torrent (key: info_hash in hexadecimal).
type TorrentState struct {
	UploadedTotal   int64     `json:"uploadedTotal"`
	DownloadedTotal int64     `json:"downloadedTotal"`
	FirstSeen       time.Time `json:"firstSeen"`
	LastSeen        time.Time `json:"lastSeen"`
	Announces       int       `json:"announces"`
	Failures        int       `json:"failures"`
	// Progress: "downloaded" bytes of a torrent in simulated download;
	// nil (absent from the JSON) = complete torrent. The pointer is
	// never modified in place, only replaced: copies of the state
	// (clone) stay safe. Distinct from DownloadedTotal, the cumulative total for the UI.
	Progress *int64 `json:"progress,omitempty"`
}

// HourPoint is bytes sent during the UTC hour starting at Hour.
type HourPoint struct {
	Hour     time.Time `json:"hour"`
	Uploaded int64     `json:"uploaded"`
}

// ArchiveEntry is an archived torrent.
type ArchiveEntry struct {
	Hash   string    `json:"hash"`
	Name   string    `json:"name"`
	Reason string    `json:"reason"`
	At     time.Time `json:"at"`
}

// State is the content of state.json.
type State struct {
	Version  int                     `json:"version"`
	Torrents map[string]TorrentState `json:"torrents"`
	// Hourly: sorted by ascending hour.
	Hourly []HourPoint `json:"hourly"`
	// Archived: from oldest to most recent.
	Archived []ArchiveEntry `json:"archived"`
}

func newState() State {
	return State{Version: Version, Torrents: map[string]TorrentState{}}
}

// clone returns a deep copy.
func (s State) clone() State {
	c := State{Version: s.Version, Torrents: make(map[string]TorrentState, len(s.Torrents))}
	for k, v := range s.Torrents {
		c.Torrents[k] = v
	}
	c.Hourly = append([]HourPoint(nil), s.Hourly...)
	c.Archived = append([]ArchiveEntry(nil), s.Archived...)
	return c
}

// sanitize repairs a state read from disk (negative values, sorting, bounds).
func (s *State) sanitize(now time.Time) {
	if s.Version == 0 {
		s.Version = Version
	}
	if s.Torrents == nil {
		s.Torrents = map[string]TorrentState{}
	}
	for k, t := range s.Torrents {
		t.UploadedTotal = max(t.UploadedTotal, 0)
		t.DownloadedTotal = max(t.DownloadedTotal, 0)
		if t.Progress != nil {
			p := max(*t.Progress, 0)
			t.Progress = &p
		}
		s.Torrents[k] = t
	}
	raw := s.Hourly
	s.Hourly = nil
	for _, p := range raw {
		if p.Uploaded >= 0 {
			s.addHour(p.Hour.UTC().Truncate(time.Hour), p.Uploaded)
		}
	}
	s.prune(now)
}

// addHour adds n to hour h (UTC, truncated), keeping Hourly sorted.
func (s *State) addHour(h time.Time, n int64) {
	i := len(s.Hourly)
	for i > 0 && s.Hourly[i-1].Hour.After(h) {
		i--
	}
	if i > 0 && s.Hourly[i-1].Hour.Equal(h) {
		s.Hourly[i-1].Uploaded = satAdd(s.Hourly[i-1].Uploaded, n)
		return
	}
	s.Hourly = append(s.Hourly, HourPoint{})
	copy(s.Hourly[i+1:], s.Hourly[i:])
	s.Hourly[i] = HourPoint{Hour: h, Uploaded: n}
}

// prune removes history older than 30 days before now and bounds the archives.
func (s *State) prune(now time.Time) {
	cut := now.UTC().Truncate(time.Hour).AddDate(0, 0, -HistoryDays)
	i := 0
	for i < len(s.Hourly) && s.Hourly[i].Hour.Before(cut) {
		i++
	}
	if i > 0 {
		s.Hourly = append([]HourPoint(nil), s.Hourly[i:]...)
	}
	if n := len(s.Archived); n > MaxArchived {
		s.Archived = append([]ArchiveEntry(nil), s.Archived[n-MaxArchived:]...)
	}
}

func satAdd(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

// Load reads path. Missing file: empty state. File unreadable as JSON:
// renamed path.corrupt-<UTC date>, warning, empty state. Any other
// I/O error is returned.
func Load(path string, clk clock.Clock, log *slog.Logger) (State, error) {
	if clk == nil {
		clk = clock.Real()
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	data, err := os.ReadFile(path) //nolint:gosec // path comes from the data directory layout
	if errors.Is(err, fs.ErrNotExist) {
		return newState(), nil
	}
	if err != nil {
		return State{}, fmt.Errorf("store load: %w", err)
	}
	st := newState()
	if err := json.Unmarshal(data, &st); err != nil {
		dest := path + ".corrupt-" + clk.Now().UTC().Format("20060102T150405Z")
		if rerr := os.Rename(path, dest); rerr != nil {
			return State{}, fmt.Errorf("store load: %s corrupt (%v) and not moved: %w", path, err, rerr)
		}
		log.Warn("state.json corrupt: set aside, empty state", "file", dest, "err", err)
		return newState(), nil
	}
	st.sanitize(clk.Now())
	return st, nil
}

// Store is the in-memory state plus its file. Empty Path: memory only.
type Store struct {
	path string
	clk  clock.Clock

	mu    sync.Mutex
	st    State
	dirty bool

	writeMu sync.Mutex // serializes disk writes
}

// Open loads path (see Load) and returns the Store. Empty path: no file.
func Open(path string, clk clock.Clock, log *slog.Logger) (*Store, error) {
	if clk == nil {
		clk = clock.Real()
	}
	s := &Store{path: path, clk: clk, st: newState()}
	if path != "" {
		st, err := Load(path, clk, log)
		if err != nil {
			return nil, err
		}
		s.st = st
	}
	return s, nil
}

// touchLocked returns the entry for hash (FirstSeen = at if new), LastSeen updated.
func (s *Store) touchLocked(hash string, at time.Time) TorrentState {
	t, ok := s.st.Torrents[hash]
	if !ok {
		t.FirstSeen = at
	}
	if at.After(t.LastSeen) {
		t.LastSeen = at
	}
	return t
}

// Touch records the torrent (session start).
func (s *Store) Touch(hash string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.st.Torrents[hash] = s.touchLocked(hash, at)
	s.dirty = true
}

// AddUpload adds delta bytes (> 0) to the torrent total and to the UTC hour of at.
func (s *Store) AddUpload(hash string, delta int64, at time.Time) {
	if delta <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.touchLocked(hash, at)
	t.UploadedTotal = satAdd(t.UploadedTotal, delta)
	s.st.Torrents[hash] = t
	s.st.addHour(at.UTC().Truncate(time.Hour), delta)
	s.st.prune(at)
	s.dirty = true
}

// Known reports whether the torrent is in the state (already seen by the engine).
func (s *Store) Known(hash string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.st.Torrents[hash]
	return ok
}

// SetProgress records the progress (bytes) of a torrent in simulated
// download, without touching the cumulative totals.
func (s *Store) SetProgress(hash string, progress int64, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.touchLocked(hash, at)
	p := max(progress, 0)
	t.Progress = &p
	s.st.Torrents[hash] = t
	s.dirty = true
}

// AddDownload adds delta bytes (≥ 0) to the torrent's downloaded total and sets
// its progress. No effect if the progress does not change and delta = 0.
func (s *Store) AddDownload(hash string, delta, progress int64, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.touchLocked(hash, at)
	if delta <= 0 && t.Progress != nil && *t.Progress == progress {
		return
	}
	t.DownloadedTotal = satAdd(t.DownloadedTotal, max(delta, 0))
	p := max(progress, 0)
	t.Progress = &p
	s.st.Torrents[hash] = t
	s.dirty = true
}

// RecordAnnounce counts a successful announce.
func (s *Store) RecordAnnounce(hash string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.touchLocked(hash, at)
	t.Announces++
	s.st.Torrents[hash] = t
	s.dirty = true
}

// RecordFailure counts a failed announce.
func (s *Store) RecordFailure(hash string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.touchLocked(hash, at)
	t.Failures++
	s.st.Torrents[hash] = t
	s.dirty = true
}

// AddArchive adds an archive (the latest 500 are kept).
func (s *Store) AddArchive(e ArchiveEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e.At = e.At.UTC()
	s.st.Archived = append(s.st.Archived, e)
	s.st.prune(e.At)
	s.dirty = true
}

// Torrent returns the cumulative counters of hash (zero if unknown).
func (s *Store) Torrent(hash string) TorrentState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st.Torrents[hash]
}

// TotalUploaded returns the sum of cumulative uploads of all torrents.
func (s *Store) TotalUploaded() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for _, t := range s.st.Torrents {
		n = satAdd(n, t.UploadedTotal)
	}
	return n
}

// Snapshot returns a copy of the state.
func (s *Store) Snapshot() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st.clone()
}

// Flush writes the state to disk if it changed since the last write
// (atomic write, on a copy, outside the state lock). No effect if
// the path is empty.
func (s *Store) Flush() error {
	if s.path == "" {
		return nil
	}
	s.mu.Lock()
	if !s.dirty {
		s.mu.Unlock()
		return nil
	}
	s.st.prune(s.clk.Now())
	cp := s.st.clone()
	s.dirty = false
	s.mu.Unlock()

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := Save(s.path, cp); err != nil {
		s.mu.Lock()
		s.dirty = true
		s.mu.Unlock()
		return err
	}
	return nil
}

// Save writes st atomically: temporary file in the same directory, fsync,
// rename, fsync of the directory. Mode 0600.
func Save(path string, st State) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("store save: %w", err)
	}
	data = append(data, '\n')
	if err := writeFileAtomic(path, data, 0o600); err != nil {
		return fmt.Errorf("store save %s: %w", path, err)
	}
	return nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) (err error) {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".tmp-"+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()
	if err = f.Chmod(perm); err != nil {
		return err
	}
	if _, err = f.Write(data); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmp, path); err != nil {
		return err
	}
	// Best effort: some platforms cannot sync a directory.
	if d, derr := os.Open(dir); derr == nil { //nolint:gosec // directory derived from the target path
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// RemoveArchive removes from the archives list every entry for hash
// (restore or permanent deletion) and reports whether there were any. The
// torrent's cumulative counters (Torrents) and the hourly history are kept:
// the global upload total must not decrease.
func (s *Store) RemoveArchive(hash string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := make([]ArchiveEntry, 0, len(s.st.Archived))
	for _, a := range s.st.Archived {
		if a.Hash != hash {
			kept = append(kept, a)
		}
	}
	if len(kept) == len(s.st.Archived) {
		return false
	}
	s.st.Archived = kept
	s.dirty = true
	return true
}
