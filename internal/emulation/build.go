package emulation

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"seedmirage/internal/clock"
)

// Event is the event of an announce (BEP 3).
type Event uint8

// Announce events.
const (
	EventNone Event = iota // regular announce
	EventStarted
	EventStopped
	EventCompleted
)

// The short names required by the specification (emulation.None, etc.).
const (
	None      = EventNone
	Started   = EventStarted
	Stopped   = EventStopped
	Completed = EventCompleted
)

func (e Event) String() string {
	switch e {
	case EventStarted:
		return "started"
	case EventStopped:
		return "stopped"
	case EventCompleted:
		return "completed"
	default:
		return ""
	}
}

func (e Event) numwantKey() string {
	if e == EventNone {
		return "none"
	}
	return e.String()
}

// AnnounceParams is the announce state of a torrent.
type AnnounceParams struct {
	InfoHash   [20]byte
	Port       int
	Uploaded   int64
	Downloaded int64
	Left       int64
	Event      Event
	// PublicIP: address announced to the tracker; zero if unknown (ip/ipv4/ipv6 parameters omitted).
	PublicIP netip.Addr
	// Private: the .torrent "private" flag (some parameters are only sent for private torrents).
	Private bool
	// TrackerID: trackerid returned by the tracker in a previous announce, empty otherwise.
	TrackerID string
}

// Announce is the result of BuildAnnounce.
type Announce struct {
	// RawQuery is the already-encoded query, without the leading "?".
	RawQuery string
	// Headers in profile order, without Host.
	Headers []Header
	// PeerID (20 bytes) and Key: also used by UDP (BEP 15).
	PeerID  []byte
	Key     string
	Numwant int
	// UDPURLData: the UDP announce carries the BEP 41 URLData option (profile: udp.urlData).
	UDPURLData bool
}

// DefaultIdleTTL is the time without an announce after which the per-torrent state is forgotten.
const DefaultIdleTTL = 24 * time.Hour

// sweepEvery bounds the frequency of the idle-state sweep.
const sweepEvery = time.Minute

// Options configures an Emulator.
type Options struct {
	// IdleTTL: a torrent with no announce for longer than this loses its state
	// (torrent- or session-scoped peer_id/key). Defaults to DefaultIdleTTL.
	IdleTTL time.Duration
}

type torrentState struct {
	peerID   []byte
	peerIDAt time.Time // peer_id creation (expiry by TTLHours)
	key      string
	touched  time.Time
}

// Emulator produces the announces of a profile. Safe for concurrent use.
type Emulator struct {
	p     *Profile
	clk   clock.Clock
	ttl   time.Duration
	mu    sync.Mutex
	rng   *rand.Rand // protected by mu
	state map[[20]byte]*torrentState
	swept time.Time

	procPeerID []byte
	procKey    string
}

// New creates an emulator. rng is used under lock by the emulator alone.
func New(p *Profile, clk clock.Clock, rng *rand.Rand, opts Options) (*Emulator, error) {
	if p == nil || clk == nil || rng == nil {
		return nil, errors.New("emulation: profile, clock and random source are required")
	}
	if p.c == nil {
		if err := p.Validate(); err != nil {
			return nil, err
		}
	}
	if opts.IdleTTL <= 0 {
		opts.IdleTTL = DefaultIdleTTL
	}
	return &Emulator{
		p: p, clk: clk, rng: rng, ttl: opts.IdleTTL,
		state: make(map[[20]byte]*torrentState),
		swept: clk.Now(),
	}, nil
}

// Profile returns the emulated profile.
func (e *Emulator) Profile() *Profile { return e.p }

// Tracked returns the number of torrents whose state is kept.
func (e *Emulator) Tracked() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.state)
}

// Forget forgets the state of a torrent (deletion, archiving).
func (e *Emulator) Forget(infoHash [20]byte) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.state, infoHash)
}

// BuildAnnounce builds the announce query and headers.
func (e *Emulator) BuildAnnounce(p AnnounceParams) (Announce, error) {
	if p.Port < 0 || p.Port > 65535 {
		return Announce{}, fmt.Errorf("announce %s: invalid port %d", e.p.Name, p.Port)
	}
	if p.Uploaded < 0 || p.Downloaded < 0 || p.Left < 0 {
		return Announce{}, fmt.Errorf("announce %s: negative counter", e.p.Name)
	}
	if p.Event > EventCompleted {
		return Announce{}, fmt.Errorf("announce %s: unknown event %d", e.p.Name, p.Event)
	}

	peerID, key, err := e.identity(p.InfoHash, p.Event, p.Private)
	if err != nil {
		return Announce{}, fmt.Errorf("announce %s: %w", e.p.Name, err)
	}
	numwant := e.p.Numwant[p.Event.numwantKey()]

	v := vars{p: p, peerID: peerID, key: key, numwant: numwant}
	var q strings.Builder
	for i, prm := range e.p.Query {
		if v.omitted(prm.Omit, e.p.Key != nil) {
			continue
		}
		if q.Len() > 0 {
			q.WriteByte('&')
		}
		q.WriteString(prm.Name)
		q.WriteByte('=')
		enc := e.p.Encoding
		if prm.Encoding != nil {
			enc = *prm.Encoding
		}
		for _, part := range e.p.c.values[i] {
			if part.variable == "" {
				q.WriteString(part.literal)
				continue
			}
			val := v.value(part.variable)
			if part.raw {
				q.Write(val)
			} else {
				q.WriteString(Encode(val, enc))
			}
		}
	}
	return Announce{
		RawQuery: q.String(),
		Headers:  append([]Header(nil), e.p.Headers...),
		PeerID:   peerID,
		Key:      key,
		Numwant:  numwant,

		UDPURLData: e.p.SendsUDPURLData(),
	}, nil
}

// vars supplies the value of template variables for an announce.
type vars struct {
	p       AnnounceParams
	peerID  []byte
	key     string
	numwant int
}

func (v vars) ipv4() netip.Addr {
	a := v.p.PublicIP.Unmap()
	if a.Is4() {
		return a
	}
	return netip.Addr{}
}

func (v vars) ipv6() netip.Addr {
	a := v.p.PublicIP
	if a.IsValid() && a.Is6() && !a.Is4In6() {
		return a.WithZone("")
	}
	return netip.Addr{}
}

func (v vars) omitted(conds []string, hasKey bool) bool {
	for _, c := range conds {
		switch c {
		case OmitNoEvent:
			if v.p.Event == EventNone {
				return true
			}
		case OmitNoIP:
			if !v.p.PublicIP.IsValid() {
				return true
			}
		case OmitNoIPv4:
			if !v.ipv4().IsValid() {
				return true
			}
		case OmitNoIPv6:
			if !v.ipv6().IsValid() {
				return true
			}
		case OmitNoKey:
			if !hasKey {
				return true
			}
		case OmitNoTrackerID:
			if v.p.TrackerID == "" {
				return true
			}
		case OmitPublicTorrent:
			if !v.p.Private {
				return true
			}
		}
	}
	return false
}

func (v vars) value(name string) []byte {
	switch name {
	case "info_hash":
		return v.p.InfoHash[:]
	case "peer_id":
		return v.peerID
	case "port":
		return strconv.AppendInt(nil, int64(v.p.Port), 10)
	case "uploaded":
		return strconv.AppendInt(nil, v.p.Uploaded, 10)
	case "downloaded":
		return strconv.AppendInt(nil, v.p.Downloaded, 10)
	case "left":
		return strconv.AppendInt(nil, v.p.Left, 10)
	case "numwant":
		return strconv.AppendInt(nil, int64(v.numwant), 10)
	case "event":
		return []byte(v.p.Event.String())
	case "key":
		return []byte(v.key)
	case "ip":
		return []byte(v.p.PublicIP.WithZone("").String())
	case "ipv4":
		return []byte(v.ipv4().String())
	case "ipv6":
		return []byte(v.ipv6().String())
	case "tracker_id":
		return []byte(v.p.TrackerID)
	}
	return nil // unreachable: Validate rejected unknown variables
}
