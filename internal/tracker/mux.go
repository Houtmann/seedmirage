package tracker

import (
	"context"
	"fmt"
	"net/url"

	"seedmirage/internal/emulation"
	"seedmirage/internal/torrent"
)

// Mux picks the client according to the URL scheme (http/https or udp).
// It implements Client itself.
type Mux struct {
	HTTP Client
	UDP  Client
}

var _ Client = (*Mux)(nil)

// NewMux assembles a Mux with the default clients.
func NewMux() *Mux {
	return &Mux{HTTP: NewHTTP(HTTPOptions{}), UDP: NewUDP(UDPOptions{})}
}

// ForURL returns the client for u's scheme; unknown scheme: a client whose
// every call fails with ErrUnsupportedScheme.
func (m *Mux) ForURL(u *url.URL) Client {
	if u != nil {
		switch u.Scheme {
		case "http", "https":
			return m.HTTP
		case "udp":
			return m.UDP
		}
	}
	return unsupportedClient{}
}

// Announce delegates to the scheme's client.
func (m *Mux) Announce(ctx context.Context, u *url.URL, a emulation.Announce, p emulation.AnnounceParams) (*Response, error) {
	return m.ForURL(u).Announce(ctx, u, a, p)
}

// Scrape delegates to the scheme's client.
func (m *Mux) Scrape(ctx context.Context, u *url.URL, hashes []torrent.InfoHash) (map[torrent.InfoHash]ScrapeStats, error) {
	return m.ForURL(u).Scrape(ctx, u, hashes)
}

type unsupportedClient struct{}

func (unsupportedClient) Announce(_ context.Context, u *url.URL, _ emulation.Announce, _ emulation.AnnounceParams) (*Response, error) {
	return nil, fmt.Errorf("announce %s: %w", RedactURL(u), ErrUnsupportedScheme)
}

func (unsupportedClient) Scrape(_ context.Context, u *url.URL, _ []torrent.InfoHash) (map[torrent.InfoHash]ScrapeStats, error) {
	return nil, fmt.Errorf("scrape %s: %w", RedactURL(u), ErrUnsupportedScheme)
}

// SetScrapeProfile applies the active profile's headers and info_hash
// encoding to HTTP scrapes (no effect if the HTTP client is not an *HTTPClient).
func (m *Mux) SetScrapeProfile(headers []emulation.Header, enc *emulation.Encoding) {
	if c, ok := m.HTTP.(*HTTPClient); ok {
		c.SetScrapeProfile(headers, enc)
	}
}
