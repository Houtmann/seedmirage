package capture

import (
	"fmt"
	"math/rand/v2"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"seedmirage/internal/clock"
	"seedmirage/internal/emulation"
	"seedmirage/internal/regexgen"
)

// Mismatch is a difference between what the profile would send and what the
// real client sent.
type Mismatch struct {
	// Field: request.proto, query.order, query.<param>, headers.order, headers.<name>, headers.host.
	Field string
	// Profile: what the profile produces (or expects); Capture: what was received.
	Profile string
	Capture string
}

func (m Mismatch) String() string {
	return fmt.Sprintf("%s: profile %q, capture %q", m.Field, m.Profile, m.Capture)
}

// DiffOptions specifies what the captured request does not say by itself.
type DiffOptions struct {
	// Private: the torrent carries the "private" flag.
	Private bool
	// PublicIP replaces the address deduced from the ip/ipv4/ipv6 parameters of the capture.
	PublicIP netip.Addr
	// URLData (DiffUDP): path + query of the tracker URL, sent as a BEP 41 option.
	URLData string
}

// Diff compares a captured HTTP request to the one the profile would produce for
// the same torrent, the same event and the same counters (invariant 5).
// Random values are neutralized: peer_id and key only have to
// respect the profile pattern (prefix, alphabet, checksum) and be
// encoded the way the profile encodes; everything else must be identical to the
// byte, parameter and header order included. An empty list means
// "identical up to randomness".
func Diff(p *emulation.Profile, rec Record, opts DiffOptions) ([]Mismatch, error) {
	req, err := rec.HTTP()
	if err != nil {
		return nil, err
	}
	h, err := parseHTTPObs(rec)
	if err != nil {
		return nil, err
	}
	num := func(name string) int64 {
		raw, ok := req.Param(name)
		if !ok {
			return 0
		}
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < 0 {
			return 0
		}
		return v
	}
	ap := emulation.AnnounceParams{
		InfoHash: h.obs.ih, Port: int(num("port")), Uploaded: num("uploaded"),
		Downloaded: num("downloaded"), Left: num("left"), Event: h.obs.event,
		Private: opts.Private, PublicIP: opts.PublicIP,
	}
	if ap.Port > 65535 {
		ap.Port = 0
	}
	if !ap.PublicIP.IsValid() {
		for _, name := range []string{"ip", "ipv4", "ipv6"} {
			if raw, ok := req.Param(name); ok {
				b, _ := PercentDecode(raw)
				if a, err := netip.ParseAddr(string(b)); err == nil {
					ap.PublicIP = a
					break
				}
			}
		}
	}
	if raw, ok := req.Param("trackerid"); ok {
		b, _ := PercentDecode(raw)
		ap.TrackerID = string(b)
	}
	clk := clock.NewFake(time.Unix(1_700_000_000, 0))
	em, err := emulation.New(p, clk, rand.New(rand.NewPCG(1, 2)), emulation.Options{}) //nolint:gosec // neutralized values
	if err != nil {
		return nil, err
	}
	ann, err := em.BuildAnnounce(ap)
	if err != nil {
		return nil, err
	}

	var out []Mismatch
	add := func(field, want, got string) { out = append(out, Mismatch{field, want, got}) }

	if req.Proto != "HTTP/1.1" {
		add("request.proto", "HTTP/1.1", req.Proto)
	}
	wantHost := slices.IndexFunc(p.Headers, func(h emulation.Header) bool { return strings.EqualFold(h.Name, "host") })
	if wantHost < 0 {
		wantHost = 0 // without a Host entry in the profile, the HTTP client writes it first
	}
	gotHost := slices.IndexFunc(req.Headers, func(h HTTPHeader) bool { return strings.EqualFold(h.Name, "host") })
	if gotHost != wantHost {
		add("headers.host", fmt.Sprintf("Host at position %d", wantHost+1), fmt.Sprintf("Host at position %d", gotHost+1))
	}

	// Parameters: order then values.
	var genNames, capNames []string
	genRaw := map[string]string{}
	for _, kv := range strings.Split(ann.RawQuery, "&") {
		n, v, _ := strings.Cut(kv, "=")
		if n == "" {
			continue
		}
		genNames = append(genNames, n)
		genRaw[n] = v
	}
	capRaw := map[string]string{}
	for _, q := range req.Params() {
		if _, dup := capRaw[q.Name]; dup {
			continue
		}
		capNames = append(capNames, q.Name)
		capRaw[q.Name] = q.Raw
	}
	if !slices.Equal(genNames, capNames) {
		add("query.order", strings.Join(genNames, "&"), strings.Join(capNames, "&"))
	}
	for _, prm := range p.Query {
		g, gok := genRaw[prm.Name]
		c, cok := capRaw[prm.Name]
		if !gok || !cok {
			continue // absence already reported by query.order
		}
		enc := p.Encoding
		if prm.Encoding != nil {
			enc = *prm.Encoding
		}
		switch prm.Value {
		case "{peer_id}", "{peer_id:raw}":
			if m := checkPeerID(p, c, enc); m != "" {
				add("query.peer_id", m, c)
			}
		case "{key}", "{key:raw}":
			if m := checkKey(p, c, enc); m != "" {
				add("query.key", m, c)
			}
		default:
			if g != c {
				add("query."+prm.Name, g, c)
			}
		}
	}

	// Headers: order, names (case included), values.
	var capHeaders []HTTPHeader
	for _, hd := range req.Headers {
		if !strings.EqualFold(hd.Name, "host") {
			capHeaders = append(capHeaders, hd)
		}
	}
	var genH, capH []string
	var genHeaders []emulation.Header
	for _, hd := range ann.Headers {
		if strings.EqualFold(hd.Name, "host") {
			continue
		}
		genHeaders = append(genHeaders, hd)
		genH = append(genH, hd.Name)
	}
	for _, hd := range capHeaders {
		capH = append(capH, hd.Name)
	}
	if !slices.Equal(genH, capH) {
		add("headers.order", strings.Join(genH, ", "), strings.Join(capH, ", "))
	}
	for _, g := range genHeaders {
		for _, c := range capHeaders {
			if c.Name == g.Name && c.Value != g.Value {
				add("headers."+g.Name, g.Value, c.Value)
			}
		}
	}
	return out, nil
}

// checkPeerID checks that a captured peer_id (raw) has the shape of the profile and
// that it is encoded the way the profile would encode it. Returns the reason for the difference.
func checkPeerID(p *emulation.Profile, raw string, enc emulation.Encoding) string {
	b, ok := PercentDecode(raw)
	if !ok {
		return fmt.Sprintf("peer_id of %d bytes expected", emulation.PeerIDLen)
	}
	if m := checkPeerIDBytes(p, b); m != "" {
		return m
	}
	if got := emulation.Encode(b, enc); got != raw {
		return fmt.Sprintf("expected encoding %q", got)
	}
	return ""
}

// checkPeerIDBytes checks the shape of a peer_id (20 raw bytes): prefix,
// checksum, suffix.
func checkPeerIDBytes(p *emulation.Profile, b []byte) string {
	if len(b) != emulation.PeerIDLen {
		return fmt.Sprintf("peer_id of %d bytes expected", emulation.PeerIDLen)
	}
	prefix := []byte(p.PeerID.Prefix)
	if p.PeerID.PrefixHex != "" {
		prefix = nil
		for i := 0; i+1 < len(p.PeerID.PrefixHex); i += 2 {
			v, _ := strconv.ParseUint(p.PeerID.PrefixHex[i:i+2], 16, 8)
			prefix = append(prefix, byte(v))
		}
	}
	if len(b) < len(prefix) || string(b[:len(prefix)]) != string(prefix) {
		return fmt.Sprintf("expected prefix %q", prefix)
	}
	suffix := b[len(prefix):]
	if p.PeerID.Checksum == emulation.ChecksumMod36 {
		if !mod36Ok(suffix) {
			return "wrong mod36 checksum"
		}
		suffix = suffix[:len(suffix)-1]
	}
	if !regexgen.Matches(p.PeerID.Suffix, suffix) {
		return fmt.Sprintf("suffix outside the pattern %s", p.PeerID.Suffix)
	}
	return ""
}

func checkKey(p *emulation.Profile, raw string, enc emulation.Encoding) string {
	if p.Key == nil {
		return "the profile has no key"
	}
	b, _ := PercentDecode(raw)
	if !regexgen.Matches(p.Key.Pattern, b) {
		return fmt.Sprintf("key outside the pattern %s", p.Key.Pattern)
	}
	if got := emulation.Encode(b, enc); got != raw {
		return fmt.Sprintf("expected encoding %q", got)
	}
	return ""
}
