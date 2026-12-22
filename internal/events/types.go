package events

import (
	"time"

	"seedmirage/internal/errcode"
)

// Type names a bus event.
type Type string

// Event types.
const (
	SeedStarted     Type = "seed.started"
	SeedStopped     Type = "seed.stopped"
	AnnounceWill    Type = "announce.will"
	AnnounceOK      Type = "announce.ok"
	AnnounceFailed  Type = "announce.failed"
	AnnounceTooMany Type = "announce.toomany"
	TorrentAdded    Type = "torrent.added"
	TorrentRemoved  Type = "torrent.removed"
	TorrentArchived Type = "torrent.archived"
	// TorrentInvalid: unreadable or duplicate .torrent file, reported once.
	TorrentInvalid Type = "torrent.invalid"
	SpeedChanged   Type = "speed.changed"
	ConfigChanged  Type = "config.changed"
	ConfigInvalid  Type = "config.invalid"
	// UpdateAvailable: a newer seedmirage release exists (Detail: its version).
	UpdateAvailable Type = "update.available"
	// UpdateProgress: step of the installation (Detail: stage, Torrent: unused).
	UpdateProgress Type = "update.progress"
)

// Event is a bus event. Unused fields keep their zero value.
type Event struct {
	Type Type
	At   time.Time
	// Torrent: info_hash in hexadecimal.
	Torrent string
	// Tracker: URL already passed through tracker.RedactURL.
	Tracker string
	// Detail: free text (archiving reason, error message, file name...).
	Detail string
	// Error: code of the error in Detail, zero when unclassified or not an error.
	Error errcode.Info
	// Value: numeric value specific to the type (speed.changed: total speed in bytes/s).
	Value int64
	// Dropped: number of events lost by this subscriber just before this one
	// (buffer full).
	Dropped int
}
