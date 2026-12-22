// Package tracker contains the tracker clients (HTTP(S) here, UDP in udp.go).
package tracker

import (
	"context"
	"errors"
	"net/url"
	"time"

	"seedmirage/internal/emulation"
	"seedmirage/internal/torrent"
)

// Client announces to and "scrapes" a tracker.
type Client interface {
	Announce(ctx context.Context, u *url.URL, a emulation.Announce, p emulation.AnnounceParams) (*Response, error)
	Scrape(ctx context.Context, u *url.URL, hashes []torrent.InfoHash) (map[torrent.InfoHash]ScrapeStats, error)
}

// Response is the decoded response of an announce. Peers are ignored.
type Response struct {
	Interval    time.Duration
	MinInterval time.Duration
	Seeders     int
	Leechers    int
	TrackerID   string
	Warning     string
}

// ScrapeStats is the state of a swarm returned by a scrape.
type ScrapeStats struct {
	Seeders    int
	Leechers   int
	Downloaded int
	// MinRequestInterval: "min_request_interval" from the flags of the
	// HTTP response (the same for all entries of a response); 0 = not provided.
	MinRequestInterval time.Duration
}

// FailureError is a "failure reason" returned by the tracker: the response
// is valid, the error is application-level. Any other error is a
// transport or format error (retryable with backoff).
type FailureError struct {
	Reason string
}

func (e *FailureError) Error() string { return "tracker failure: " + e.Reason }

// Erreurs sentinelles.
var (
	// ErrScrapeUnsupported: the announce URL does not allow deriving the scrape URL.
	ErrScrapeUnsupported = errors.New("tracker: scrape not supported for this URL")
	// ErrBadResponse: unreadable response (invalid HTTP, compression or bencode).
	ErrBadResponse = errors.New("tracker: invalid response")
	// ErrRedirect: redirect refused (other host/scheme, too many hops, unexpected code).
	ErrRedirect = errors.New("tracker: redirect refused")
	// ErrUnsupportedScheme: URL scheme not handled by this client.
	ErrUnsupportedScheme = errors.New("tracker: unsupported scheme")
	// ErrNoAddress: the tracker host name resolves to no address.
	ErrNoAddress = errors.New("no address")
)
