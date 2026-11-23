package announce

import (
	"time"

	"seedmirage/internal/emulation"
	"seedmirage/internal/torrent"
)

// Event is an event emitted by an announcer. The Tracker fields are
// always URLs passed through tracker.RedactURL.
type Event interface{ isEvent() }

// Sink receives the events, synchronously from the announcer's
// goroutine: Emit must neither block nor call back into the announcer.
type Sink interface{ Emit(Event) }

// SinkFunc adapts a function to a Sink.
type SinkFunc func(Event)

// Emit implements Sink.
func (f SinkFunc) Emit(ev Event) { f(ev) }

// WillAnnounce precedes each request sent to a tracker.
type WillAnnounce struct {
	Torrent  torrent.InfoHash
	Tracker  string
	Event    emulation.Event
	Uploaded int64
}

// Announced signals a successful announce. Seeders and Leechers are the raw values from the tracker.
type Announced struct {
	Torrent  torrent.InfoHash
	Tracker  string
	Event    emulation.Event
	Seeders  int
	Leechers int
	Interval time.Duration
}

// AnnounceFailed signals an announce cycle where all trackers failed.
// Consecutive counts the consecutive failed cycles.
type AnnounceFailed struct { //nolint:revive // name imposed by the specification
	Torrent     torrent.InfoHash
	Tracker     string
	Err         error
	Consecutive int
}

// TooManyFailures signals that the announcer gives up after too many consecutive failures.
type TooManyFailures struct {
	Torrent  torrent.InfoHash
	Failures int
}

// Stopped signals that the announcer has finished. Sent indicates whether a "stopped" was
// sent (Err is its possible error).
type Stopped struct {
	Torrent torrent.InfoHash
	Sent    bool
	Err     error
}

func (WillAnnounce) isEvent()    {}
func (Announced) isEvent()       {}
func (AnnounceFailed) isEvent()  {}
func (TooManyFailures) isEvent() {}
func (Stopped) isEvent()         {}
