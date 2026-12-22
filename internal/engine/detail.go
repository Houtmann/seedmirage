package engine

import (
	"net/url"
	"time"

	"seedmirage/internal/announce"
	"seedmirage/internal/bandwidth"
	"seedmirage/internal/torrent"
	"seedmirage/internal/tracker"
)

// RecentAnnounces is size of the ring of latest announces kept per torrent.
const RecentAnnounces = 20

// Status is the state of a torrent as seen by the UI.
type Status string

// Torrent states.
const (
	StatusActive   Status = "active"
	StatusPending  Status = "pending"
	StatusArchived Status = "archived"
)

// AnnounceRecord is the result of an announce (succeeded or failed); Tracker
// is a redacted URL. Err is the raw error text: the caller
// cleans it before displaying it.
type AnnounceRecord struct {
	At          time.Time
	Event       string
	Tracker     string
	OK          bool
	Seeders     int
	Leechers    int
	Interval    time.Duration
	Err         string
	ErrInfo     ErrorInfo // code of Err
	Consecutive int
}

// TrackerStatus is state of a tracker of a tier (redacted URL).
type TrackerStatus struct {
	URL         string
	LastSuccess time.Time
	LastFailure time.Time
	LastError   string
	LastInfo    ErrorInfo // code of LastError
}

// PendingInfo describes a library torrent that is not active.
type PendingInfo struct {
	InfoHash      torrent.InfoHash
	Name          string
	Size          int64
	UploadedTotal int64
	// SwarmKnown: Seeders and Leechers come from the cache (scrape or recent announce).
	SwarmKnown bool
	Seeders    int
	Leechers   int
}

// ArchivedInfo describes an archived torrent. Size and Private are not known: the file left the library.
type ArchivedInfo struct {
	InfoHash      string // hexadecimal
	Name          string
	Reason        string
	At            time.Time
	UploadedTotal int64
}

// TorrentList groups all known torrents. Active: same content as
// Snapshot.Torrents; LastError filled for the list.
type TorrentList struct {
	Active   []TorrentInfo
	Pending  []PendingInfo
	Archived []ArchivedInfo // from most recent to oldest
}

// TorrentDetail is the detail of a torrent.
type TorrentDetail struct {
	Status   Status
	InfoHash string
	Name     string
	Size     int64
	Private  bool
	// Info: counters and announcer state (Status == StatusActive).
	Info *TorrentInfo
	// Tiers: trackers by tier (BEP 12) with their state; empty for an archived one.
	Tiers [][]TrackerStatus
	// Recent: the latest announces, from most recent to oldest.
	Recent          []AnnounceRecord
	UploadedTotal   int64
	DownloadedTotal int64
	FirstSeen       time.Time
	LastSeen        time.Time
	// Archive: filled for an archived torrent.
	Archive *ArchivedInfo
	// LastError: last announce error, empty after a success.
	LastError string
	LastInfo  ErrorInfo // code of LastError
}

// history: ring of a torrent's announces and per-tracker state (e.mu).
type history struct {
	ring     []AnnounceRecord // from oldest to most recent, RecentAnnounces at most
	trackers map[string]*TrackerStatus
	lastErr  string
	lastInfo ErrorInfo // code of lastErr
}

func (e *Engine) recordAnnounce(h torrent.InfoHash, ev announce.Event) {
	now := e.clk.Now()
	e.mu.Lock()
	defer e.mu.Unlock()
	hi := e.hist[h]
	if hi == nil {
		hi = &history{trackers: map[string]*TrackerStatus{}}
		e.hist[h] = hi
	}
	ts := func(u string) *TrackerStatus {
		t := hi.trackers[u]
		if t == nil {
			t = &TrackerStatus{URL: u}
			hi.trackers[u] = t
		}
		return t
	}
	var rec AnnounceRecord
	switch v := ev.(type) {
	case announce.Announced:
		e.countAnnounce(v.Tracker, true)
		rec = AnnounceRecord{At: now, Event: v.Event.String(), Tracker: v.Tracker, OK: true, Seeders: v.Seeders, Leechers: v.Leechers, Interval: v.Interval}
		t := ts(v.Tracker)
		t.LastSuccess, t.LastError, t.LastInfo = now, "", ErrorInfo{}
		hi.lastErr, hi.lastInfo = "", ErrorInfo{}
	case announce.AnnounceFailed:
		e.countAnnounce(v.Tracker, false)
		rec = AnnounceRecord{At: now, Tracker: v.Tracker, Err: errText(v.Err), ErrInfo: Classify(v.Err), Consecutive: v.Consecutive}
		t := ts(v.Tracker)
		t.LastFailure, t.LastError, t.LastInfo = now, rec.Err, rec.ErrInfo
		hi.lastErr, hi.lastInfo = rec.Err, rec.ErrInfo
	default:
		return
	}
	if len(hi.ring) == RecentAnnounces {
		copy(hi.ring, hi.ring[1:])
		hi.ring = hi.ring[:RecentAnnounces-1]
	}
	hi.ring = append(hi.ring, rec)
}

// infoOf builds the TorrentInfo of an active torrent (without holding mu).
func (e *Engine) infoOf(s *seed, speed int64) TorrentInfo {
	ds := e.disp.Stats(bandwidth.Hash(s.t.InfoHash))
	return TorrentInfo{
		InfoHash: s.t.InfoHash, Name: s.t.Name, Size: s.t.Size, Started: s.started,
		Uploaded: ds.Uploaded, UploadedTotal: e.totalUploaded(s, ds.Uploaded),
		Downloaded: ds.Downloaded, Left: ds.Left, Downloading: e.downloading(s), Speed: speed, Announce: s.ann.Snapshot(),
	}
}

// Torrents returns all known torrents: active, pending, archived.
func (e *Engine) Torrents() TorrentList {
	e.mu.Lock()
	seeds := e.sortedSeedsLocked()
	errs := make(map[torrent.InfoHash]string, len(e.hist))
	infos := make(map[torrent.InfoHash]ErrorInfo, len(e.hist))
	for h, hi := range e.hist {
		errs[h], infos[h] = hi.lastErr, hi.lastInfo
	}
	e.mu.Unlock()

	speeds := e.disp.Speeds()
	var out TorrentList
	active := make(map[torrent.InfoHash]bool, len(seeds))
	for _, s := range seeds {
		active[s.t.InfoHash] = true
		ti := e.infoOf(s, speeds[bandwidth.Hash(s.t.InfoHash)])
		ti.LastError, ti.LastInfo = errs[s.t.InfoHash], infos[s.t.InfoHash]
		out.Active = append(out.Active, ti)
	}
	for _, t := range e.lib.Torrents() {
		if active[t.InfoHash] {
			continue
		}
		p := PendingInfo{InfoHash: t.InfoHash, Name: t.Name, Size: t.Size, UploadedTotal: e.st.Torrent(t.InfoHash.Hex()).UploadedTotal}
		if st, ok := e.cache.Get(t.InfoHash); ok {
			p.SwarmKnown, p.Seeders, p.Leechers = true, st.Seeders, st.Leechers
		}
		out.Pending = append(out.Pending, p)
	}
	state := e.st.Snapshot()
	for i := len(state.Archived) - 1; i >= 0; i-- {
		a := state.Archived[i]
		out.Archived = append(out.Archived, ArchivedInfo{InfoHash: a.Hash, Name: a.Name, Reason: a.Reason, At: a.At, UploadedTotal: state.Torrents[a.Hash].UploadedTotal})
	}
	return out
}

// redactTiers returns a torrent's tiers with redacted URLs.
func redactTiers(tiers [][]string) [][]string {
	out := make([][]string, len(tiers))
	for i, tier := range tiers {
		for _, raw := range tier {
			if u, err := url.Parse(raw); err == nil {
				out[i] = append(out[i], tracker.RedactURL(u))
			}
		}
	}
	return out
}

// TorrentDetail returns the detail of the torrent with info_hash hash (lowercase
// hexadecimal); ok is false if it is neither active, nor in the library, nor archived.
func (e *Engine) TorrentDetail(hash string) (TorrentDetail, bool) {
	var d TorrentDetail
	var tiers [][]string
	var ih torrent.InfoHash
	e.mu.Lock()
	var seed *seed
	for h, s := range e.seeds {
		if h.Hex() == hash {
			seed, ih = s, h
			break
		}
	}
	e.mu.Unlock()

	switch {
	case seed != nil:
		d.Status = StatusActive
		d.InfoHash, d.Name, d.Size, d.Private = hash, seed.t.Name, seed.t.Size, seed.t.Private
		tiers = seed.t.Tiers
		info := e.infoOf(seed, e.disp.Speeds()[bandwidth.Hash(ih)])
		d.Info = &info
	default:
		t, ok := e.libraryByHex(hash)
		if ok {
			d.Status = StatusPending
			d.InfoHash, d.Name, d.Size, d.Private = hash, t.Name, t.Size, t.Private
			tiers = t.Tiers
			ih = t.InfoHash
			break
		}
		state := e.st.Snapshot()
		found := false
		for i := len(state.Archived) - 1; i >= 0; i-- {
			if a := state.Archived[i]; a.Hash == hash {
				d.Status, d.InfoHash, d.Name = StatusArchived, hash, a.Name
				d.Archive = &ArchivedInfo{InfoHash: hash, Name: a.Name, Reason: a.Reason, At: a.At, UploadedTotal: state.Torrents[hash].UploadedTotal}
				found = true
				break
			}
		}
		if !found {
			return TorrentDetail{}, false
		}
	}

	ts := e.st.Torrent(hash)
	d.UploadedTotal, d.DownloadedTotal, d.FirstSeen, d.LastSeen = ts.UploadedTotal, ts.DownloadedTotal, ts.FirstSeen, ts.LastSeen
	if d.Info != nil {
		d.UploadedTotal = d.Info.UploadedTotal
	}

	e.mu.Lock()
	hi := e.hist[ih]
	red := redactTiers(tiers)
	d.Tiers = make([][]TrackerStatus, len(red))
	for i, tier := range red {
		for _, u := range tier {
			st := TrackerStatus{URL: u}
			if hi != nil && hi.trackers[u] != nil {
				st = *hi.trackers[u]
			}
			d.Tiers[i] = append(d.Tiers[i], st)
		}
	}
	if hi != nil {
		d.LastError, d.LastInfo = hi.lastErr, hi.lastInfo
		for i := len(hi.ring) - 1; i >= 0; i-- {
			d.Recent = append(d.Recent, hi.ring[i])
		}
	}
	e.mu.Unlock()
	return d, true
}

func (e *Engine) libraryByHex(hash string) (*torrent.Torrent, bool) {
	ts := e.lib.Torrents()
	for _, t := range ts {
		if t.InfoHash.Hex() == hash {
			return t, true
		}
	}
	return nil, false
}
