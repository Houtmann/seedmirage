package tracker

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"net"
	"net/url"
	"sync"
	"time"

	"seedmirage/internal/clock"
	"seedmirage/internal/emulation"
	"seedmirage/internal/torrent"
)

// BEP 15 protocol constants (all integers are big-endian).
const (
	udpProtocolID uint64 = 0x41727101980

	actionConnect  uint32 = 0
	actionAnnounce uint32 = 1
	actionScrape   uint32 = 2
	actionError    uint32 = 3

	udpEventNone      uint32 = 0
	udpEventCompleted uint32 = 1
	udpEventStarted   uint32 = 2
	udpEventStopped   uint32 = 3

	announceReqLen  = 98
	announceRespMin = 20
	scrapeEntryLen  = 12
	// MaxScrapeHashes: maximum number of hashes per scrape packet (BEP 15).
	MaxScrapeHashes = 74

	optionURLData byte = 2 // BEP 41

	// ConnectionIDTTL: validity duration of a connection id (BEP 15).
	ConnectionIDTTL = 60 * time.Second
	// DefaultUDPBaseTimeout: delay of the first wait (15 × 2^n s).
	DefaultUDPBaseTimeout = 15 * time.Second
	// DefaultUDPMaxRetries: retransmissions after the initial send (BEP 15: 8).
	DefaultUDPMaxRetries = 2

	maxUDPPacket = 65535
)

// ErrTimeout is no valid response from the tracker after all retransmissions
// (retryable error, as opposed to *FailureError).
var ErrTimeout = errors.New("tracker: timeout")

// UDPOptions configures a UDPClient. Zeros give the default values.
type UDPOptions struct {
	// Clock: clock for retransmissions and the connection id cache; default clock.Real().
	Clock clock.Clock
	// Rand: source of transaction ids; default a randomly seeded source.
	Rand *rand.Rand
	// BaseTimeout: wait before the first retransmission; default 15 s.
	BaseTimeout time.Duration
	// MaxRetries: retransmissions after the initial send (so 1+MaxRetries sends); default 2.
	MaxRetries int
	// Resolve replaces DNS resolution (tests).
	Resolve func(ctx context.Context, host string) ([]net.IP, error)
}

type connEntry struct {
	id      uint64
	expires time.Time
}

// UDPClient announces to and "scrapes" a UDP tracker (BEP 15, BEP 41 extension).
// One socket per call, connection id cached for 60 s per tracker. Safe for concurrent use.
type UDPClient struct {
	opts UDPOptions

	rngMu sync.Mutex
	rng   *rand.Rand

	mu    sync.Mutex
	conns map[string]connEntry
}

var _ Client = (*UDPClient)(nil)

// NewUDP creates a client.
func NewUDP(opts UDPOptions) *UDPClient {
	if opts.Clock == nil {
		opts.Clock = clock.Real()
	}
	if opts.BaseTimeout <= 0 {
		opts.BaseTimeout = DefaultUDPBaseTimeout
	}
	if opts.MaxRetries <= 0 {
		opts.MaxRetries = DefaultUDPMaxRetries
	}
	rng := opts.Rand
	if rng == nil {
		rng = rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64())) // #nosec G404 -- transaction id, not a secret
	}
	return &UDPClient{opts: opts, rng: rng, conns: make(map[string]connEntry)}
}

func (c *UDPClient) newTx() uint32 {
	c.rngMu.Lock()
	defer c.rngMu.Unlock()
	return c.rng.Uint32()
}

// Announce sends the announce (connect if needed, then announce v4).
func (c *UDPClient) Announce(ctx context.Context, u *url.URL, a emulation.Announce, p emulation.AnnounceParams) (*Response, error) {
	resp, err := c.announce(ctx, u, a, p)
	if err != nil {
		return nil, fmt.Errorf("announce %s: %w", RedactURL(u), err)
	}
	return resp, nil
}

// Scrape queries the tracker (in packets of at most 74 hashes).
func (c *UDPClient) Scrape(ctx context.Context, u *url.URL, hashes []torrent.InfoHash) (map[torrent.InfoHash]ScrapeStats, error) {
	out, err := c.scrape(ctx, u, hashes)
	if err != nil {
		return nil, fmt.Errorf("scrape %s: %w", RedactURL(u), err)
	}
	return out, nil
}

func (c *UDPClient) announce(ctx context.Context, u *url.URL, a emulation.Announce, p emulation.AnnounceParams) (*Response, error) {
	s, err := c.open(ctx, u)
	if err != nil {
		return nil, err
	}
	defer s.close()
	key := udpKey(a.Key)
	var resp *Response
	err = s.exchangeAuth(ctx,
		func(connID uint64, tx uint32) []byte { return buildAnnounce(connID, tx, a, p, key, u) },
		func(action uint32, pkt []byte) bool {
			r, ok := decodeAnnounce(action, pkt)
			if ok {
				resp = r
			}
			return ok
		})
	if err != nil {
		s.forget()
		return nil, err
	}
	return resp, nil
}

func (c *UDPClient) scrape(ctx context.Context, u *url.URL, hashes []torrent.InfoHash) (map[torrent.InfoHash]ScrapeStats, error) {
	out := make(map[torrent.InfoHash]ScrapeStats, len(hashes))
	if len(hashes) == 0 {
		return out, nil
	}
	s, err := c.open(ctx, u)
	if err != nil {
		return nil, err
	}
	defer s.close()
	for start := 0; start < len(hashes); start += MaxScrapeHashes {
		end := min(start+MaxScrapeHashes, len(hashes))
		batch := hashes[start:end]
		var stats []ScrapeStats
		err := s.exchangeAuth(ctx,
			func(connID uint64, tx uint32) []byte { return buildScrape(connID, tx, batch) },
			func(action uint32, pkt []byte) bool {
				st, ok := decodeScrape(action, pkt, len(batch))
				if ok {
					stats = st
				}
				return ok
			})
		if err != nil {
			s.forget()
			return nil, err
		}
		for i, st := range stats {
			out[batch[i]] = st
		}
	}
	return out, nil
}

// udpKey converts the announce key: 8-character hexadecimal → uint32,
// otherwise FNV-32a of the string.
func udpKey(k string) uint32 {
	if len(k) == 8 {
		if b, err := hex.DecodeString(k); err == nil {
			return binary.BigEndian.Uint32(b)
		}
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(k))
	return h.Sum32()
}

func udpEvent(e emulation.Event) uint32 {
	switch e {
	case emulation.EventCompleted:
		return udpEventCompleted
	case emulation.EventStarted:
		return udpEventStarted
	case emulation.EventStopped:
		return udpEventStopped
	default:
		return udpEventNone
	}
}

func buildConnect(tx uint32) []byte {
	b := make([]byte, 16)
	binary.BigEndian.PutUint64(b[0:], udpProtocolID)
	binary.BigEndian.PutUint32(b[8:], actionConnect)
	binary.BigEndian.PutUint32(b[12:], tx)
	return b
}

func buildAnnounce(connID uint64, tx uint32, a emulation.Announce, p emulation.AnnounceParams, key uint32, u *url.URL) []byte {
	b := make([]byte, announceReqLen, announceReqLen+32)
	binary.BigEndian.PutUint64(b[0:], connID)
	binary.BigEndian.PutUint32(b[8:], actionAnnounce)
	binary.BigEndian.PutUint32(b[12:], tx)
	copy(b[16:36], p.InfoHash[:])
	copy(b[36:56], a.PeerID) // 20 octets bruts
	binary.BigEndian.PutUint64(b[56:], uint64(max(p.Downloaded, 0)))
	binary.BigEndian.PutUint64(b[64:], uint64(max(p.Left, 0)))
	binary.BigEndian.PutUint64(b[72:], uint64(max(p.Uploaded, 0)))
	binary.BigEndian.PutUint32(b[80:], udpEvent(p.Event))
	// b[84:88]: IP address, 0 = the sender's.
	binary.BigEndian.PutUint32(b[88:], key)
	numwant := uint32(0xFFFFFFFF) // -1: tracker default
	if a.Numwant >= 0 {           // 0 included: Transmission sends num_want = 0 for "stopped" (captured)
		numwant = uint32(min(a.Numwant, 1<<30)) // #nosec G115 -- bounded
	}
	binary.BigEndian.PutUint32(b[92:], numwant)
	binary.BigEndian.PutUint16(b[96:], uint16(max(min(p.Port, 65535), 0))) // #nosec G115 -- bounded
	if !a.UDPURLData {
		return b
	}
	return appendURLData(b, u)
}

// appendURLData adds the BEP 41 URLData option (URL path + query, split
// into 255-byte blocks) when the URL has a path other than "/".
func appendURLData(b []byte, u *url.URL) []byte {
	ru := u.RequestURI()
	if ru == "" || ru == "/" {
		return b
	}
	for data := []byte(ru); len(data) > 0; {
		n := min(len(data), 255)
		b = append(b, optionURLData, byte(n)) // #nosec G115 -- n <= 255
		b = append(b, data[:n]...)
		data = data[n:]
	}
	return b
}

func buildScrape(connID uint64, tx uint32, hashes []torrent.InfoHash) []byte {
	b := make([]byte, 16, 16+20*len(hashes))
	binary.BigEndian.PutUint64(b[0:], connID)
	binary.BigEndian.PutUint32(b[8:], actionScrape)
	binary.BigEndian.PutUint32(b[12:], tx)
	for _, h := range hashes {
		b = append(b, h[:]...)
	}
	return b
}

// decodeHeader reads action and transaction id; ok=false if the packet is too short.
func decodeHeader(pkt []byte) (action, tx uint32, ok bool) {
	if len(pkt) < 8 {
		return 0, 0, false
	}
	return binary.BigEndian.Uint32(pkt[0:]), binary.BigEndian.Uint32(pkt[4:]), true
}

func decodeConnect(action uint32, pkt []byte) (uint64, bool) {
	if action != actionConnect || len(pkt) < 16 {
		return 0, false
	}
	return binary.BigEndian.Uint64(pkt[8:]), true
}

func decodeAnnounce(action uint32, pkt []byte) (*Response, bool) {
	if action != actionAnnounce || len(pkt) < announceRespMin {
		return nil, false
	}
	return &Response{
		Interval: time.Duration(binary.BigEndian.Uint32(pkt[8:])) * time.Second,
		Leechers: int(binary.BigEndian.Uint32(pkt[12:])),
		Seeders:  int(binary.BigEndian.Uint32(pkt[16:])),
	}, true
}

// decodeScrape expects at least n entries of 12 bytes (seeders, completed,
// leechers); the excess is ignored, a shorter packet is rejected.
func decodeScrape(action uint32, pkt []byte, n int) ([]ScrapeStats, bool) {
	if action != actionScrape || len(pkt) < 8+scrapeEntryLen*n {
		return nil, false
	}
	out := make([]ScrapeStats, n)
	for i := range out {
		o := 8 + i*scrapeEntryLen
		out[i] = ScrapeStats{
			Seeders:    int(binary.BigEndian.Uint32(pkt[o:])),
			Downloaded: int(binary.BigEndian.Uint32(pkt[o+4:])),
			Leechers:   int(binary.BigEndian.Uint32(pkt[o+8:])),
		}
	}
	return out, true
}

func decodeError(pkt []byte) *FailureError {
	reason := ""
	if len(pkt) > 8 {
		reason = string(pkt[8:])
	}
	if len(reason) > maxFailureReason {
		reason = reason[:maxFailureReason]
	}
	return &FailureError{Reason: reason}
}

// udpSession: a socket connected to a tracker, for the duration of a call.
type udpSession struct {
	c    *UDPClient
	addr string // cache key: host:port of the URL
	conn net.Conn
	pkts chan []byte
	done chan struct{}
	wg   sync.WaitGroup
}

func (c *UDPClient) open(ctx context.Context, u *url.URL) (*udpSession, error) {
	host := u.Hostname()
	port := u.Port()
	if host == "" || port == "" {
		return nil, fmt.Errorf("%w: host or port missing", ErrUnsupportedScheme)
	}
	ip, err := c.resolve(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("resolving %s: %w", host, err)
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "udp", net.JoinHostPort(ip.String(), port))
	if err != nil {
		return nil, fmt.Errorf("udp: %w", err)
	}
	s := &udpSession{
		c:    c,
		addr: net.JoinHostPort(host, port),
		conn: conn,
		pkts: make(chan []byte, 16),
		done: make(chan struct{}),
	}
	s.wg.Add(1)
	go s.readLoop()
	return s, nil
}

// resolve returns an IP address of the tracker, IPv4 preferred.
func (c *UDPClient) resolve(ctx context.Context, host string) (net.IP, error) {
	if ip := net.ParseIP(host); ip != nil {
		return ip, nil
	}
	var ips []net.IP
	var err error
	if c.opts.Resolve != nil {
		ips, err = c.opts.Resolve(ctx, host)
	} else {
		var addrs []net.IPAddr
		addrs, err = net.DefaultResolver.LookupIPAddr(ctx, host)
		for _, a := range addrs {
			ips = append(ips, a.IP)
		}
	}
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, errors.New("no address")
	}
	for _, ip := range ips {
		if ip.To4() != nil {
			return ip, nil
		}
	}
	return ips[0], nil
}

// readLoop reads the socket until it is closed (close()) and forwards copies.
func (s *udpSession) readLoop() {
	defer s.wg.Done()
	buf := make([]byte, maxUDPPacket)
	for {
		n, err := s.conn.Read(buf)
		if err != nil {
			return
		}
		pkt := append([]byte(nil), buf[:n]...)
		select {
		case s.pkts <- pkt:
		case <-s.done:
			return
		default: // queue full: packet dropped, as on the network
		}
	}
}

// close closes the socket (which interrupts the read) and waits for the goroutine.
func (s *udpSession) close() {
	close(s.done)
	_ = s.conn.Close()
	s.wg.Wait()
}

// forget drops this tracker's connection id (after a failure).
func (s *udpSession) forget() {
	s.c.mu.Lock()
	delete(s.c.conns, s.addr)
	s.c.mu.Unlock()
}

// connectionID returns the cached connection id if it is under 60 s old, otherwise negotiates one.
func (s *udpSession) connectionID(ctx context.Context) (uint64, error) {
	now := s.c.opts.Clock.Now()
	s.c.mu.Lock()
	e, ok := s.c.conns[s.addr]
	s.c.mu.Unlock()
	if ok && now.Before(e.expires) {
		return e.id, nil
	}
	var id uint64
	err := s.exchange(ctx, buildConnect, func(action uint32, pkt []byte) bool {
		v, ok := decodeConnect(action, pkt)
		if ok {
			id = v
		}
		return ok
	})
	if err != nil {
		return 0, fmt.Errorf("connect: %w", err)
	}
	s.c.mu.Lock()
	s.c.conns[s.addr] = connEntry{id: id, expires: s.c.opts.Clock.Now().Add(ConnectionIDTTL)}
	s.c.mu.Unlock()
	return id, nil
}

// exchange sends the request built with a random transaction id and waits for
// a valid response (see run).
func (s *udpSession) exchange(ctx context.Context, build func(tx uint32) []byte, decode func(action uint32, pkt []byte) bool) error {
	tx := s.c.newTx()
	req := build(tx)
	return s.run(ctx, func(context.Context) ([]byte, uint32, error) { return req, tx, nil }, decode)
}

// exchangeAuth is exchange for requests that carry a connection id
// (announce, scrape): before each send and retransmission, an expired id is
// renegotiated (connect) and the packet rebuilt with a new transaction id,
// since an id older than 60 s would be refused by the tracker.
func (s *udpSession) exchangeAuth(ctx context.Context, build func(connID uint64, tx uint32) []byte, decode func(action uint32, pkt []byte) bool) error {
	var (
		req  []byte
		tx   uint32
		last uint64
		have bool
	)
	return s.run(ctx, func(ctx context.Context) ([]byte, uint32, error) {
		id, err := s.connectionID(ctx)
		if err != nil {
			return nil, 0, err
		}
		if !have || id != last {
			last, have = id, true
			tx = s.c.newTx()
			req = build(id, tx)
		}
		return req, tx, nil
	}, decode)
}

// run sends the packet provided by prepare then waits for a valid response.
// Responses that are too short, from another transaction id or malformed: ignored.
// Action 3: *FailureError. Without a response, retransmission after 15 × 2^n s
// (n = 0..MaxRetries) then ErrTimeout. decode returns true if the response is accepted.
func (s *udpSession) run(ctx context.Context, prepare func(context.Context) ([]byte, uint32, error), decode func(action uint32, pkt []byte) bool) error {
	clk := s.c.opts.Clock
	for attempt := 0; attempt <= s.c.opts.MaxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		req, tx, err := prepare(ctx)
		if err != nil {
			return err
		}
		if _, err := s.conn.Write(req); err != nil {
			return fmt.Errorf("udp: %w", err)
		}
		timer := clk.NewTimer(s.c.opts.BaseTimeout << attempt)
	wait:
		for {
			select {
			case pkt := <-s.pkts:
				action, rtx, ok := decodeHeader(pkt)
				if !ok || rtx != tx {
					continue
				}
				if action == actionError {
					timer.Stop()
					return decodeError(pkt)
				}
				if decode(action, pkt) {
					timer.Stop()
					return nil
				}
			case <-timer.C():
				break wait
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			}
		}
	}
	return ErrTimeout
}
