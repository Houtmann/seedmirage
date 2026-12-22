package engine

import (
	"sort"
	"time"

	"seedmirage/internal/announce"
	"seedmirage/internal/bandwidth"
	"seedmirage/internal/config"
	"seedmirage/internal/torrent"
)

// TorrentInfo describes an active torrent.
type TorrentInfo struct {
	InfoHash torrent.InfoHash
	Name     string
	Size     int64
	Started  time.Time
	// Uploaded: bytes sent during the session; Speed: current bytes/s.
	Uploaded int64
	// UploadedTotal: cumulative upload (all sessions, persisted); used by the UI
	// and the stats, never sent to the tracker.
	UploadedTotal int64
	// Downloaded: "downloaded" bytes during the session (simulated
	// download); Left: bytes remaining (0 = complete).
	Downloaded int64
	Left       int64
	// Downloading: simulated download in progress (Left > 0).
	Downloading bool
	// LastError: last announce error (filled by Torrents only).
	LastError string
	LastInfo  ErrorInfo // code of LastError
	Speed     int64
	// Announce: announcer state (tracker, raw swarm, interval, failures...).
	Announce announce.State
}

// Snapshot is a picture of the engine for the UI.
type Snapshot struct {
	Running bool
	Config  config.Config
	// Torrents: active ones, from oldest to most recent start.
	Torrents []TorrentInfo
	// Speed: global speed in bytes/s; Library: torrents known to the library.
	Speed   int64
	Library int
	// UploadedTotal: cumulative upload of all torrents, including those no longer active.
	UploadedTotal int64
	// PausedUntil: end of the current scheduled pause (schedule time);
	// zero = no pause.
	PausedUntil time.Time
}

// Snapshot returns the current state; never blocks on a lifecycle operation in progress.
func (e *Engine) Snapshot() Snapshot {
	e.mu.Lock()
	snap := Snapshot{Running: e.running, Config: e.cfg}
	seeds := e.sortedSeedsLocked()
	e.mu.Unlock()
	if until, paused := snap.Config.Schedule.PausedAt(e.clk.Now()); paused {
		snap.PausedUntil = until
	}

	speeds := e.disp.Speeds()
	snap.Library = len(e.lib.Torrents())
	snap.Torrents = make([]TorrentInfo, 0, len(seeds))
	snap.UploadedTotal = e.st.TotalUploaded()
	for _, s := range seeds {
		h := bandwidth.Hash(s.t.InfoHash)
		sp := speeds[h]
		snap.Speed += sp
		ds := e.disp.Stats(h)
		up := ds.Uploaded
		total := e.totalUploaded(s, up)
		snap.UploadedTotal += total - e.st.Torrent(s.t.InfoHash.Hex()).UploadedTotal // session share not yet credited
		snap.Torrents = append(snap.Torrents, TorrentInfo{
			InfoHash: s.t.InfoHash, Name: s.t.Name, Size: s.t.Size, Started: s.started,
			Uploaded: up, UploadedTotal: total, Downloaded: ds.Downloaded, Left: ds.Left, Downloading: e.downloading(s), Speed: sp, Announce: s.ann.Snapshot(),
		})
	}
	return snap
}

// sortedSeedsLocked returns the active torrents in start order; mu held.
func (e *Engine) sortedSeedsLocked() []*seed {
	out := make([]*seed, 0, len(e.seeds))
	for _, s := range e.seeds {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].order < out[j].order })
	return out
}

func (e *Engine) allSeeds() []*seed {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.sortedSeedsLocked()
}
