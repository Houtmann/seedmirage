package engine

import (
	"net/url"
	"sort"
	"time"

	"seedmirage/internal/config"
)

const (
	// SpeedSampleEvery is the sampling period of the global speed ring.
	SpeedSampleEvery = 5 * time.Second
	// SpeedRingSize is 10 minutes at one point every 5 s.
	SpeedRingSize = 120
	// TopN is size of the ranking of torrents by cumulative upload.
	TopN = 10
)

// SpeedPoint is a sample of the global speed (bytes/s).
type SpeedPoint struct {
	At    time.Time
	Speed int64
}

// HourPoint holds the bytes sent during the UTC hour starting at Hour.
type HourPoint struct {
	Hour     time.Time
	Uploaded int64
}

// TopTorrent is one line of the ranking by cumulative upload.
type TopTorrent struct {
	InfoHash      string // hexadecimal
	Name          string
	UploadedTotal int64
	Status        Status
}

// TrackerStat counts the announces of a tracker (host only) since startup.
type TrackerStat struct {
	Host      string
	Announces int // succeeded + failed
	Failures  int
}

// FailureRate is share of failed announces, in [0 ; 1] (0 without announces).
func (t TrackerStat) FailureRate() float64 {
	if t.Announces <= 0 {
		return 0
	}
	return float64(t.Failures) / float64(t.Announces)
}

// Stats groups what the statistics page displays (excluding live speed: SpeedHistory).
type Stats struct {
	// Hourly: persisted hourly history, by ascending UTC hour (hours without upload absent).
	Hourly []HourPoint
	Top    []TopTorrent
	// Trackers: since process startup (not persisted), by host.
	Trackers []TrackerStat
	// RatioUploaded / RatioSize: numerator and denominator of the global ratio
	// according to RatioScope (see globalRatio).
	RatioUploaded int64
	RatioSize     int64
	RatioScope    string
}

type trackerCount struct{ announces, failures int }

// speedRing: ring of global speed samples (e.statMu).
type speedRing struct {
	pts  []SpeedPoint // from oldest to most recent
	last time.Time
}

// add adds the sample if at least SpeedSampleEvery has elapsed since the previous one.
func (r *speedRing) add(at time.Time, speed int64) {
	if !r.last.IsZero() && at.Sub(r.last) < SpeedSampleEvery {
		return
	}
	r.last = at
	if len(r.pts) == SpeedRingSize {
		copy(r.pts, r.pts[1:])
		r.pts = r.pts[:SpeedRingSize-1]
	}
	r.pts = append(r.pts, SpeedPoint{At: at, Speed: speed})
}

// sampleSpeed records the global speed (called by the dispatcher callback, injected clock).
func (e *Engine) sampleSpeed(total int64) {
	now := e.clk.Now()
	e.statMu.Lock()
	e.speeds.add(now, total)
	e.statMu.Unlock()
}

// SpeedHistory returns the speed samples of the last 10 minutes, from the
// oldest to the most recent. The dispatcher callback is only called when
// speeds change: if the last sample is too old and the
// engine is running, the current speed is sampled here (continuous series).
func (e *Engine) SpeedHistory() []SpeedPoint {
	e.mu.Lock()
	running := e.running
	e.mu.Unlock()
	if running {
		var total int64
		for _, v := range e.disp.Speeds() {
			total += v
		}
		e.sampleSpeed(total) // no effect if the last sample is less than 5 s old
	}
	e.statMu.Lock()
	defer e.statMu.Unlock()
	return append([]SpeedPoint(nil), e.speeds.pts...)
}

// countAnnounce counts a tracker announce (redacted URL): ok=false for a failure.
func (e *Engine) countAnnounce(trackerURL string, ok bool) {
	host := trackerHost(trackerURL)
	e.statMu.Lock()
	defer e.statMu.Unlock()
	c := e.trk[host]
	if c == nil {
		c = &trackerCount{}
		e.trk[host] = c
	}
	c.announces++
	if !ok {
		c.failures++
	}
}

// trackerHost extracts the host (without port or path: the passkey never appears there).
func trackerHost(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Hostname() != "" {
		return u.Hostname()
	}
	return "unknown"
}

// Stats returns the statistics for the UI.
func (e *Engine) Stats() Stats {
	list := e.Torrents()
	e.mu.Lock()
	scope := e.cfg.RatioScope
	e.mu.Unlock()
	var s Stats
	for _, h := range e.st.Snapshot().Hourly {
		s.Hourly = append(s.Hourly, HourPoint{Hour: h.Hour, Uploaded: h.Uploaded})
	}
	s.Top = topTorrents(list, TopN)
	s.RatioUploaded, s.RatioSize = globalRatio(list, scope)
	s.RatioScope = scope
	e.statMu.Lock()
	for host, c := range e.trk {
		s.Trackers = append(s.Trackers, TrackerStat{Host: host, Announces: c.announces, Failures: c.failures})
	}
	e.statMu.Unlock()
	sortTrackers(s.Trackers)
	return s
}

// sortTrackers: most announces first, then by host.
func sortTrackers(ts []TrackerStat) {
	sort.Slice(ts, func(i, j int) bool {
		if ts[i].Announces != ts[j].Announces {
			return ts[i].Announces > ts[j].Announces
		}
		return ts[i].Host < ts[j].Host
	})
}

// topTorrents ranks active, pending and archived torrents by decreasing
// cumulative upload (ties: name then info_hash), at most n, those without upload excluded.
func topTorrents(l TorrentList, n int) []TopTorrent {
	var all []TopTorrent
	for _, t := range l.Active {
		all = append(all, TopTorrent{InfoHash: t.InfoHash.Hex(), Name: t.Name, UploadedTotal: t.UploadedTotal, Status: StatusActive})
	}
	for _, t := range l.Pending {
		all = append(all, TopTorrent{InfoHash: t.InfoHash.Hex(), Name: t.Name, UploadedTotal: t.UploadedTotal, Status: StatusPending})
	}
	for _, t := range l.Archived {
		all = append(all, TopTorrent{InfoHash: t.InfoHash, Name: t.Name, UploadedTotal: t.UploadedTotal, Status: StatusArchived})
	}
	out := all[:0]
	for _, t := range all {
		if t.UploadedTotal > 0 {
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.UploadedTotal != b.UploadedTotal {
			return a.UploadedTotal > b.UploadedTotal
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.InfoHash < b.InfoHash
	})
	if len(out) > n {
		out = out[:n]
	}
	return out
}

// globalRatio returns the upload and cumulative size of active and
// pending torrents (archived ones no longer have a known size). With ratioScope=total
// the upload is the persisted total; otherwise (session) the upload of the current session.
func globalRatio(l TorrentList, scope string) (uploaded, size int64) {
	for _, t := range l.Active {
		size += t.Size
		if scope == config.RatioScopeTotal {
			uploaded += t.UploadedTotal
		} else {
			uploaded += t.Uploaded
		}
	}
	for _, t := range l.Pending {
		size += t.Size
		if scope == config.RatioScopeTotal {
			uploaded += t.UploadedTotal
		}
	}
	return uploaded, size
}
