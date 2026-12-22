// Package releases queries the public release APIs of BitTorrent clients
// to tell which families have a newer stable version than the embedded
// profiles. This is the only network code of this feature:
// internal/emulation stays pure. No token, generic User-Agent, results
// cached for an hour (injectable clock).
package releases

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"seedmirage/internal/clock"
	"seedmirage/internal/emulation"
	"seedmirage/internal/errcode"
)

const (
	// DefaultBaseURL is the public GitHub API.
	DefaultBaseURL = "https://api.github.com"
	// CacheTTL is the validity duration of a response.
	CacheTTL = time.Hour
	// UserAgent is deliberately generic.
	UserAgent = "seedmirage-release-check"

	maxBody = 4 << 20
)

// Embedded is an embedded profile: family and version.
type Embedded struct {
	Family  string
	Version string
}

// Outdated says that a family has a stable version without a profile.
type Outdated struct {
	Family string
	// Latest is the latest published stable version.
	Latest string
	// Embedded is the most recent embedded version ("": no profile).
	Embedded string
	// Source is the queried URL.
	Source string
	// ReleaseURL is the client's public releases page (human-readable).
	ReleaseURL string
}

type kind int

const (
	kindLatestRelease kind = iota // GET /repos/{repo}/releases/latest
	kindTags                      // GET /repos/{repo}/tags: highest stable version
)

type source struct {
	family string
	repo   string
	kind   kind
	// tag extracts the version (group 1) from a stable version tag name.
	tag *regexp.Regexp
}

// pageURL returns the repository's releases web page (tags for repositories without releases).
func (s source) pageURL() string {
	if s.kind == kindTags {
		return "https://github.com/" + s.repo + "/tags"
	}
	return "https://github.com/" + s.repo + "/releases/latest"
}

var sources = []source{
	{"qbittorrent", "qbittorrent/qBittorrent", kindLatestRelease, regexp.MustCompile(`^release-([0-9]+(?:\.[0-9]+)*)$`)},
	{"transmission", "transmission/transmission", kindLatestRelease, regexp.MustCompile(`^v?([0-9]+(?:\.[0-9]+)*)$`)},
	{"biglybt", "BiglySoftware/BiglyBT", kindLatestRelease, regexp.MustCompile(`^v?([0-9]+(?:\.[0-9]+)*)$`)},
	{"rtorrent", "rakshasa/rtorrent", kindLatestRelease, regexp.MustCompile(`^v?([0-9]+(?:\.[0-9]+)*)$`)},
	{"deluge", "deluge-torrent/deluge", kindTags, regexp.MustCompile(`^deluge-([0-9]+(?:\.[0-9]+)*)$`)},
}

// Config configures a Checker.
type Config struct {
	// BaseURL: API root (default DefaultBaseURL); a fake server in tests.
	BaseURL string
	// HTTPClient: default http.DefaultClient.
	HTTPClient *http.Client
	// Clock: default clock.Real().
	Clock clock.Clock
}

// Checker queries the release APIs and caches the responses.
type Checker struct {
	base   string
	client *http.Client
	clk    clock.Clock

	mu    sync.Mutex
	cache map[string]cached // per family
}

type cached struct {
	latest  string
	source  string
	fetched time.Time
}

// New creates a Checker.
func New(cfg Config) *Checker {
	c := &Checker{base: strings.TrimRight(cfg.BaseURL, "/"), client: cfg.HTTPClient, clk: cfg.Clock, cache: map[string]cached{}}
	if c.base == "" {
		c.base = DefaultBaseURL
	}
	if c.client == nil {
		c.client = http.DefaultClient
	}
	if c.clk == nil {
		c.clk = clock.Real()
	}
	return c
}

// Check returns the families whose latest stable version is newer
// than the family's most recent embedded profile (or has no profile).
// If a family cannot be queried, the others are still
// returned, and the (joined) error describes the failures.
func (c *Checker) Check(ctx context.Context, embedded []Embedded) ([]Outdated, error) {
	best := map[string]string{}
	for _, e := range embedded {
		if v, ok := best[e.Family]; !ok || emulation.CompareVersions(e.Version, v) > 0 {
			best[e.Family] = e.Version
		}
	}
	var out []Outdated
	var errs []error
	for _, s := range sources {
		latest, src, err := c.latest(ctx, s)
		if err != nil {
			errs = append(errs, &FamilyError{Family: s.family, Err: err})
			continue
		}
		have := best[s.family]
		if have == "" || emulation.CompareVersions(latest, have) > 0 {
			out = append(out, Outdated{Family: s.family, Latest: latest, Embedded: have, Source: src, ReleaseURL: s.pageURL()})
		}
	}
	slices.SortFunc(out, func(a, b Outdated) int { return strings.Compare(a.Family, b.Family) })
	return out, errors.Join(errs...)
}

func (c *Checker) latest(ctx context.Context, s source) (version, src string, err error) {
	c.mu.Lock()
	hit, ok := c.cache[s.family]
	c.mu.Unlock()
	if ok && c.clk.Since(hit.fetched) < CacheTTL {
		return hit.latest, hit.source, nil
	}

	switch s.kind {
	case kindTags:
		src = c.base + "/repos/" + s.repo + "/tags?per_page=100"
	default:
		src = c.base + "/repos/" + s.repo + "/releases/latest"
	}
	body, err := c.get(ctx, src)
	if err != nil {
		return "", "", err
	}
	version, err = parse(s, body)
	if err != nil {
		return "", "", err
	}
	c.mu.Lock()
	c.cache[s.family] = cached{latest: version, source: src, fetched: c.clk.Now()}
	c.mu.Unlock()
	return version, src, nil
}

func (c *Checker) get(ctx context.Context, rawURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", UserAgent)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, &errcode.StatusError{Status: resp.StatusCode}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, fmt.Errorf("reading: %w", err)
	}
	return body, nil
}

func parse(s source, body []byte) (string, error) {
	switch s.kind {
	case kindTags:
		var tags []struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(body, &tags); err != nil {
			return "", fmt.Errorf("unreadable response: %w", err)
		}
		best := ""
		for _, t := range tags {
			if m := s.tag.FindStringSubmatch(t.Name); m != nil && (best == "" || emulation.CompareVersions(m[1], best) > 0) {
				best = m[1]
			}
		}
		if best == "" {
			return "", errors.New("no stable version tag")
		}
		return best, nil
	default:
		var rel struct {
			Tag        string `json:"tag_name"`
			Draft      bool   `json:"draft"`
			Prerelease bool   `json:"prerelease"`
		}
		if err := json.Unmarshal(body, &rel); err != nil {
			return "", fmt.Errorf("unreadable response: %w", err)
		}
		if rel.Draft || rel.Prerelease {
			return "", errors.New("the latest release is not stable")
		}
		m := s.tag.FindStringSubmatch(rel.Tag)
		if m == nil {
			return "", fmt.Errorf("unrecognized tag %q", rel.Tag)
		}
		return m[1], nil
	}
}

// FamilyError is the failure of the check of one client family.
type FamilyError struct {
	Family string
	Err    error
}

func (e *FamilyError) Error() string { return e.Family + ": " + e.Err.Error() }

// Unwrap returns the cause.
func (e *FamilyError) Unwrap() error { return e.Err }
