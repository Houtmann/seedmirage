// Package emulation describes a BitTorrent client (profile) and builds, from
// a profile and an announce state, the query and headers of an HTTP
// announce, as well as the peer_id and the key (also used by UDP).
//
// The package does no I/O. The profile format is specific to seedmirage;
// each profile cites in "references" the client source code whose
// behavior it reproduces. See docs/profiles.md.
package emulation

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"regexp"
	"strings"
	"time"

	"seedmirage/internal/regexgen"
)

// SchemaVersion is the accepted profile format version.
const SchemaVersion = 1

// PeerIDLen is the length of a BitTorrent peer_id.
const PeerIDLen = 20

// Values of Profile.Source.
const (
	SourceManual  = "manual"
	SourceCapture = "capture"
)

// Renewal scopes ("renewal" field of the peer_id and the key).
const (
	// ScopeProcess: one value per process, shared by all torrents.
	ScopeProcess = "process"
	// ScopeTorrent: one value per torrent, kept as long as the torrent
	// is known to the emulator (until evicted for inactivity).
	ScopeTorrent = "torrent"
	// ScopeSession: one value per torrent, renewed at each "started"
	// announce (new announce session).
	ScopeSession = "session"
)

// Known peer_id transformations ("checksum" field).
const (
	// ChecksumMod36: the last byte completes the sum of the indices (in
	// "0-9a-z") of the random bytes so that it is zero modulo 36.
	ChecksumMod36 = "mod36"
)

// Conditions for omitting a query parameter ("omit" field).
const (
	OmitNoEvent       = "no-event"       // regular announce (no event)
	OmitNoIP          = "no-ip"          // PublicIP unknown
	OmitNoIPv4        = "no-ipv4"        // PublicIP absent or not IPv4
	OmitNoIPv6        = "no-ipv6"        // PublicIP absent or not IPv6
	OmitNoKey         = "no-key"         // the profile has no key
	OmitNoTrackerID   = "no-tracker-id"  // no trackerid received from the tracker
	OmitPublicTorrent = "public-torrent" // torrent without the "private" flag
)

var knownOmit = map[string]bool{
	OmitNoEvent: true, OmitNoIP: true, OmitNoIPv4: true, OmitNoIPv6: true,
	OmitNoKey: true, OmitNoTrackerID: true, OmitPublicTorrent: true,
}

// Template variables available in query values and their
// mandatory omission condition when the value may be missing.
var variableOmit = map[string]string{
	"info_hash":  "",
	"peer_id":    "",
	"port":       "",
	"uploaded":   "",
	"downloaded": "",
	"left":       "",
	"numwant":    "",
	"event":      OmitNoEvent,
	"ip":         OmitNoIP,
	"ipv4":       OmitNoIPv4,
	"ipv6":       OmitNoIPv6,
	"key":        OmitNoKey,
	"tracker_id": OmitNoTrackerID,
}

// Reference designates a client source file consulted to write the profile.
type Reference struct {
	// URL is a permalink (tag or commit in the URL, line range #Lx-Ly).
	URL string `json:"url"`
	// Note says what this reference justifies.
	Note string `json:"note"`
}

// Renewal says when a value (peer_id or key) is renewed.
type Renewal struct {
	Scope string `json:"scope"`
	// TTLHours (peer_id only, "torrent" scope): a torrent's peer_id
	// is renewed at the first announce after it reaches an age of TTLHours
	// hours. 0: no expiry. Transmission 3.00 (peer_id_ttl_hours).
	TTLHours int `json:"ttlHours,omitempty"`
	// TTLPublicOnly: expiry does not apply to private torrents
	// (their peer_id is never renewed by age). Requires TTLHours > 0.
	TTLPublicOnly bool `json:"ttlPublicOnly,omitempty"`
}

// PeerIDSpec describes peer_id generation: prefix + random suffix
// (+ optional checksum byte) = 20 bytes.
type PeerIDSpec struct {
	// Prefix: literal prefix. PrefixHex: same thing in hexadecimal, for
	// non-printable bytes (exclusive with Prefix).
	Prefix    string `json:"prefix,omitempty"`
	PrefixHex string `json:"prefixHex,omitempty"`
	// Suffix: pattern (regexgen) of the random suffix, without the optional checksum byte.
	Suffix string `json:"suffix"`
	// Checksum: optional named transformation (see ChecksumMod36).
	Checksum string  `json:"checksum,omitempty"`
	Renewal  Renewal `json:"renewal"`
}

// KeySpec describes the announce key: a regexgen pattern (e.g. "[0-9A-F]{8}").
type KeySpec struct {
	Pattern string  `json:"pattern"`
	Renewal Renewal `json:"renewal"`
}

// Encoding describes the percent-encoding applied to variables.
type Encoding struct {
	// Keep: bytes not encoded in addition to [0-9A-Za-z] (printable ASCII, without '%').
	Keep string `json:"keep"`
	// Hex: case of the hexadecimal digits, "upper" or "lower".
	Hex string `json:"hex"`
}

// Param is a query parameter. Value is a template: literal text
// and variables "{name}" (encoded according to Encoding) or "{name:raw}" (inserted as is).
type Param struct {
	Name  string   `json:"name"`
	Value string   `json:"value"`
	Omit  []string `json:"omit,omitempty"`
	// Encoding overrides the profile encoding for the variables of this
	// parameter (clients that encode their values with several functions).
	Encoding *Encoding `json:"encoding,omitempty"`
}

// HostPlaceholder is the value of the "Host" entry of headers: it fixes the
// position of Host among the headers (the HTTP client writes the host of the announce
// URL). Without a Host entry, it is written first.
const HostPlaceholder = "{host}"

// Header is an HTTP header with a fixed value. "Host" is added by the HTTP client:
// it comes first, unless an entry {name: "Host", value: "{host}"} is in the list.
type Header struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// UDPSpec describes the particularities of the client's UDP announce (BEP 15).
type UDPSpec struct {
	// URLData: the client attaches the BEP 41 "URLData" option (path and query of the tracker
	// URL) to the announce. Absent: true. libtorrent sends it; Transmission does not (confirmed by capture).
	URLData *bool `json:"urlData,omitempty"`
}

// SendsUDPURLData reports whether the UDP announce carries the BEP 41 URLData option.
func (p *Profile) SendsUDPURLData() bool {
	return p.UDP == nil || p.UDP.URLData == nil || *p.UDP.URLData
}

// TimingSpec describes how the client schedules its regular announces from the
// tracker's interval. Every field is optional; a profile without a timing block
// keeps the announcer's own defaults. The announcer never goes below the
// tracker's `min interval` whatever this block says (it only raises floors).
type TimingSpec struct {
	// MinIntervalSeconds: floor the client applies to the tracker's `interval`
	// (libtorrent: min_announce_interval, 300 s). 0 = no client floor.
	MinIntervalSeconds int `json:"minIntervalSeconds,omitempty"`
	// DefaultIntervalSeconds: interval used when the tracker gives none
	// (Transmission: 600 s). 0 = the announcer's default.
	DefaultIntervalSeconds int `json:"defaultIntervalSeconds,omitempty"`
	// JitterSeconds: symmetric random spread (±) added to the interval.
	// Absent = the announcer's default spread; 0 = none (the real clients
	// listed here announce exactly on schedule).
	JitterSeconds *int `json:"jitterSeconds,omitempty"`
}

// Limits of TimingSpec values.
const (
	maxTimingMinInterval = 3600
	maxTimingDefault     = 7200
	maxTimingJitter      = 300
)

func (t *TimingSpec) validate() error {
	if t == nil {
		return nil
	}
	if t.MinIntervalSeconds < 0 || t.MinIntervalSeconds > maxTimingMinInterval {
		return fmt.Errorf("timing.minIntervalSeconds %d outside [0, %d]", t.MinIntervalSeconds, maxTimingMinInterval)
	}
	if t.DefaultIntervalSeconds < 0 || t.DefaultIntervalSeconds > maxTimingDefault {
		return fmt.Errorf("timing.defaultIntervalSeconds %d outside [0, %d]", t.DefaultIntervalSeconds, maxTimingDefault)
	}
	if t.DefaultIntervalSeconds > 0 && t.DefaultIntervalSeconds < t.MinIntervalSeconds {
		return errors.New("timing.defaultIntervalSeconds < minIntervalSeconds")
	}
	if t.JitterSeconds != nil && (*t.JitterSeconds < 0 || *t.JitterSeconds > maxTimingJitter) {
		return fmt.Errorf("timing.jitterSeconds %d outside [0, %d]", *t.JitterSeconds, maxTimingJitter)
	}
	return nil
}

// Profile is a BitTorrent client profile ("schema" 1 format).
type Profile struct {
	Schema     int         `json:"schema"`
	Name       string      `json:"name"` // <family>-<version>
	Family     string      `json:"family"`
	Version    string      `json:"version"`
	Released   string      `json:"released"` // YYYY-MM-DD
	Source     string      `json:"source"`   // manual | capture
	Notes      string      `json:"notes,omitempty"`
	References []Reference `json:"references"`

	PeerID   PeerIDSpec     `json:"peerId"`
	Key      *KeySpec       `json:"key,omitempty"`
	Encoding Encoding       `json:"encoding"`
	Query    []Param        `json:"query"`
	Headers  []Header       `json:"headers"`
	UDP      *UDPSpec       `json:"udp,omitempty"`
	Timing   *TimingSpec    `json:"timing,omitempty"`
	Numwant  map[string]int `json:"numwant"` // none, started, completed, stopped

	c *compiled // filled by Validate
}

type compiled struct {
	prefix []byte
	suffix *regexgen.Generator
	key    *regexgen.Generator
	values []template // one per Query parameter
}

// numwantKeys are the mandatory keys of Profile.Numwant.
var numwantKeys = []string{"none", "started", "completed", "stopped"}

// Parse decodes and validates a JSON profile. Unknown fields are rejected:
// a profile is a contract.
func Parse(data []byte) (*Profile, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var p Profile
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("profile: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("profile: data after the JSON object")
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	return &p, nil
}

var (
	nameRe     = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	versionRe  = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._+-]*$`)
	paramNameR = regexp.MustCompile(`^[A-Za-z0-9_.\-]+$`)
	headerName = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")
)

// FieldError is a validation failure tied to a profile field.
type FieldError struct {
	Field string
	err   error
}

func (e *FieldError) Error() string { return e.err.Error() }

// Unwrap returns the cause.
func (e *FieldError) Unwrap() error { return e.err }

// Validate checks the profile's consistency and prepares its generators.
func (p *Profile) Validate() error {
	if p == nil {
		return errors.New("profile: nil")
	}
	fail := func(field, format string, a ...any) error {
		return &FieldError{Field: field, err: fmt.Errorf("profile %q: %s", p.Name, fmt.Sprintf(format, a...))}
	}
	if p.Schema != SchemaVersion {
		return fail("schema", "schema %d not supported (expected %d)", p.Schema, SchemaVersion)
	}
	if !nameRe.MatchString(p.Family) || !versionRe.MatchString(p.Version) {
		return fail("family/version", "invalid family %q or version %q", p.Family, p.Version)
	}
	if p.Name != p.Family+"-"+p.Version {
		return fail("name", "name must be <family>-<version> (%q)", p.Family+"-"+p.Version)
	}
	if _, err := time.Parse(time.DateOnly, p.Released); err != nil {
		return fail("released", "released %q: expected YYYY-MM-DD", p.Released)
	}
	if p.Source != SourceManual && p.Source != SourceCapture {
		return fail("source", "source %q: expected manual or capture", p.Source)
	}
	if len(p.References) == 0 {
		return fail("references", "references empty: cite the client source code")
	}
	for i, r := range p.References {
		if !strings.HasPrefix(r.URL, "https://") || r.Note == "" {
			return fail("references", "references[%d]: https url and note are required", i)
		}
	}

	c := &compiled{}
	if err := p.validatePeerID(c); err != nil {
		return fail("peerId", "%v", err)
	}
	if err := p.validateKey(c); err != nil {
		return fail("key", "%v", err)
	}
	if err := validateEncoding(p.Encoding); err != nil {
		return fail("encoding", "%v", err)
	}
	if err := p.validateQuery(c); err != nil {
		return fail("query", "%v", err)
	}
	if err := p.validateHeaders(); err != nil {
		return fail("headers", "%v", err)
	}
	if err := p.Timing.validate(); err != nil {
		return fail("timing", "%v", err)
	}
	for _, k := range numwantKeys {
		v, ok := p.Numwant[k]
		if !ok {
			return fail("numwant."+k, "numwant.%s missing", k)
		}
		if v < -1 {
			// -1: tracker default value (no numwant parameter over HTTP, -1 over UDP).
			return fail("numwant."+k, "numwant.%s < -1", k)
		}
	}
	if len(p.Numwant) != len(numwantKeys) {
		return fail("numwant", "numwant: allowed keys %v", numwantKeys)
	}
	p.c = c
	return nil
}

func validScope(s string) bool {
	return s == ScopeProcess || s == ScopeTorrent || s == ScopeSession
}

func (p *Profile) validatePeerID(c *compiled) error {
	s := p.PeerID
	if s.Prefix != "" && s.PrefixHex != "" {
		return errors.New("peerId: prefix and prefixHex are mutually exclusive")
	}
	c.prefix = []byte(s.Prefix)
	if s.PrefixHex != "" {
		b, err := hex.DecodeString(s.PrefixHex)
		if err != nil {
			return fmt.Errorf("peerId.prefixHex: %w", err)
		}
		c.prefix = b
	}
	if !validScope(s.Renewal.Scope) {
		return fmt.Errorf("unknown peerId.renewal.scope %q", s.Renewal.Scope)
	}
	if s.Renewal.TTLHours < 0 {
		return errors.New("peerId.renewal.ttlHours < 0")
	}
	if s.Renewal.TTLHours > 0 && s.Renewal.Scope != ScopeTorrent {
		return errors.New("peerId.renewal.ttlHours requires the torrent scope")
	}
	if s.Renewal.TTLPublicOnly && s.Renewal.TTLHours == 0 {
		return errors.New("peerId.renewal.ttlPublicOnly requires ttlHours")
	}
	if s.Checksum != "" && s.Checksum != ChecksumMod36 {
		return fmt.Errorf("unknown peerId.checksum %q", s.Checksum)
	}
	g, err := regexgen.Compile(s.Suffix)
	if err != nil {
		return fmt.Errorf("peerId.suffix: %w", err)
	}
	c.suffix = g
	// The length must be fixed: checked over several draws.
	r := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // shape check, not a secret
	for range 64 {
		id, err := buildPeerID(c, s, r)
		if err != nil {
			return fmt.Errorf("peerId: %w", err)
		}
		if len(id) != PeerIDLen {
			return fmt.Errorf("peerId: %d bytes instead of %d", len(id), PeerIDLen)
		}
	}
	return nil
}

func (p *Profile) validateKey(c *compiled) error {
	if p.Key == nil {
		return nil
	}
	if !validScope(p.Key.Renewal.Scope) {
		return fmt.Errorf("unknown key.renewal.scope %q", p.Key.Renewal.Scope)
	}
	if p.Key.Renewal.TTLHours != 0 || p.Key.Renewal.TTLPublicOnly {
		return errors.New("key.renewal: ttlHours and ttlPublicOnly only apply to the peer_id")
	}
	g, err := regexgen.Compile(p.Key.Pattern)
	if err != nil {
		return fmt.Errorf("key.pattern: %w", err)
	}
	r := rand.New(rand.NewPCG(3, 4)) //nolint:gosec // shape check, not a secret
	for range 16 {
		if len(g.Generate(r)) == 0 {
			return errors.New("key.pattern produces an empty string")
		}
	}
	c.key = g
	return nil
}

func validateEncoding(enc Encoding) error {
	if enc.Hex != "upper" && enc.Hex != "lower" {
		return fmt.Errorf("encoding.hex %q: expected upper or lower", enc.Hex)
	}
	for i := 0; i < len(enc.Keep); i++ {
		b := enc.Keep[i]
		if b <= 0x20 || b >= 0x7F || b == '%' || isAlnum(b) {
			return fmt.Errorf("encoding.keep: byte 0x%02X forbidden", b)
		}
	}
	return nil
}

func (p *Profile) validateQuery(c *compiled) error {
	if len(p.Query) == 0 {
		return errors.New("empty query")
	}
	seen := map[string]bool{}
	hasInfoHash := false
	for i, q := range p.Query {
		if !paramNameR.MatchString(q.Name) {
			return fmt.Errorf("query[%d]: invalid name %q", i, q.Name)
		}
		if seen[q.Name] {
			return fmt.Errorf("query[%d]: duplicate parameter %q", i, q.Name)
		}
		seen[q.Name] = true
		omit := map[string]bool{}
		for _, o := range q.Omit {
			if !knownOmit[o] {
				return fmt.Errorf("query[%d] (%s): unknown omission %q", i, q.Name, o)
			}
			omit[o] = true
		}
		if q.Encoding != nil {
			if err := validateEncoding(*q.Encoding); err != nil {
				return fmt.Errorf("query[%d] (%s): %w", i, q.Name, err)
			}
		}
		t, err := parseTemplate(q.Value)
		if err != nil {
			return fmt.Errorf("query[%d] (%s): %w", i, q.Name, err)
		}
		for _, part := range t {
			if part.variable == "" {
				continue
			}
			need, ok := variableOmit[part.variable]
			if !ok {
				return fmt.Errorf("query[%d] (%s): unknown variable {%s}", i, q.Name, part.variable)
			}
			if part.variable == "key" && p.Key == nil && !omit[OmitNoKey] {
				return fmt.Errorf("query[%d] (%s): {key} without a key section requires the %q omission", i, q.Name, OmitNoKey)
			}
			if need != "" && part.variable != "key" && !omit[need] {
				return fmt.Errorf("query[%d] (%s): {%s} requires the %q omission", i, q.Name, part.variable, need)
			}
			if part.variable == "info_hash" && part.raw {
				return fmt.Errorf("query[%d] (%s): {info_hash:raw} forbidden", i, q.Name)
			}
		}
		if q.Name == "info_hash" {
			hasInfoHash = true
		}
		c.values = append(c.values, t)
	}
	if !hasInfoHash {
		return errors.New("query: info_hash parameter required")
	}
	return nil
}

func (p *Profile) validateHeaders() error {
	seen := map[string]bool{}
	for i, h := range p.Headers {
		if !headerName.MatchString(h.Name) {
			return fmt.Errorf("headers[%d]: invalid name %q", i, h.Name)
		}
		l := strings.ToLower(h.Name)
		if l == "host" && h.Value != HostPlaceholder {
			return fmt.Errorf("headers[%d]: Host is added by the HTTP client (value %q to set its position)", i, HostPlaceholder)
		}
		if seen[l] {
			return fmt.Errorf("headers[%d]: duplicate %q", i, h.Name)
		}
		seen[l] = true
		if strings.ContainsAny(h.Value, "\r\n") {
			return fmt.Errorf("headers[%d]: line break forbidden", i)
		}
	}
	return nil
}

// buildPeerID draws a peer_id according to the specification.
func buildPeerID(c *compiled, s PeerIDSpec, r *rand.Rand) ([]byte, error) {
	id := append([]byte(nil), c.prefix...)
	suffix := c.suffix.Generate(r)
	id = append(id, suffix...)
	if s.Checksum == ChecksumMod36 {
		last, err := mod36Checksum(suffix)
		if err != nil {
			return nil, err
		}
		id = append(id, last)
	}
	return id, nil
}

const mod36Pool = "0123456789abcdefghijklmnopqrstuvwxyz"

// mod36Checksum computes the byte that completes to 0 (modulo 36) the sum of the
// indices of the bytes of random in mod36Pool.
func mod36Checksum(random []byte) (byte, error) {
	total := 0
	for _, b := range random {
		i := strings.IndexByte(mod36Pool, b)
		if i < 0 {
			return 0, fmt.Errorf("checksum mod36: byte 0x%02X outside %q", b, mod36Pool)
		}
		total += i
	}
	return mod36Pool[(36-total%36)%36], nil
}

func isAlnum(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}
