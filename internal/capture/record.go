// Package capture records the announces of a real BitTorrent client on a
// local tracker (HTTP and UDP) and deduces a seedmirage profile (schema 1) from them.
//
// Everything recorded is recorded without normalization: the HTTP request is
// kept line by line, in the order received, and the UDP packets as is.
// info_hash, peer_id and key are bytes: they never go through a
// string interpreted as UTF-8.
package capture

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"seedmirage/internal/trackertest"
)

// Transports of a Record.
const (
	TransportHTTP = "http"
	TransportUDP  = "udp"
)

// Record is a line of raw.jsonl: a received HTTP request or UDP packet.
type Record struct {
	Time      time.Time `json:"time"`
	Transport string    `json:"transport"`
	Remote    string    `json:"remote,omitempty"`

	// HTTP. Head is the reference: the request line and the raw headers
	// separated by CRLF (without the final empty line), in base64 because they may
	// contain non-UTF-8 bytes. Lines is only a readable copy.
	Head  string   `json:"head,omitempty"`
	Lines []string `json:"lines,omitempty"`

	// UDP: the datagram in hexadecimal.
	Packet string `json:"packet,omitempty"`
}

// FromHTTP converts a request of the fake tracker.
func FromHTTP(at time.Time, r trackertest.Request) Record {
	return Record{
		Time:      at,
		Transport: TransportHTTP,
		Remote:    r.RemoteAddr,
		Head:      base64.StdEncoding.EncodeToString([]byte(strings.Join(r.Lines, "\r\n"))),
		Lines:     append([]string(nil), r.Lines...),
	}
}

// FromUDP converts a datagram of the fake tracker.
func FromUDP(at time.Time, p trackertest.UDPPacket) Record {
	return Record{Time: at, Transport: TransportUDP, Packet: hex.EncodeToString(p.Raw)}
}

// HTTPHeader is a header as received.
type HTTPHeader struct{ Name, Value string }

// HTTPRequest is a recorded HTTP request, re-read without normalization.
type HTTPRequest struct {
	Method, RawURI, Proto string
	Path, RawQuery        string
	Headers               []HTTPHeader // in received order, Host included
}

// HTTP re-reads the recorded request.
func (r Record) HTTP() (HTTPRequest, error) {
	if r.Transport != TransportHTTP {
		return HTTPRequest{}, fmt.Errorf("record %q: not an HTTP request", r.Transport)
	}
	var head []byte
	if r.Head != "" {
		b, err := base64.StdEncoding.DecodeString(r.Head)
		if err != nil {
			return HTTPRequest{}, fmt.Errorf("head : %w", err)
		}
		head = b
	} else {
		head = []byte(strings.Join(r.Lines, "\r\n"))
	}
	lines := strings.Split(string(head), "\r\n")
	parts := strings.SplitN(lines[0], " ", 3)
	if len(parts) != 3 {
		return HTTPRequest{}, fmt.Errorf("invalid request line %q", lines[0])
	}
	req := HTTPRequest{Method: parts[0], RawURI: parts[1], Proto: parts[2]}
	req.Path, req.RawQuery, _ = strings.Cut(req.RawURI, "?")
	for _, l := range lines[1:] {
		if l == "" {
			continue
		}
		name, value, ok := strings.Cut(l, ":")
		if !ok {
			return HTTPRequest{}, fmt.Errorf("invalid header %q", l)
		}
		req.Headers = append(req.Headers, HTTPHeader{Name: name, Value: strings.TrimSpace(value)})
	}
	return req, nil
}

// QueryParam is a raw query parameter (undecoded value).
type QueryParam struct{ Name, Raw string }

// Params splits the raw query into parameters, in order. A parameter without
// "=" has an empty value.
func (r HTTPRequest) Params() []QueryParam {
	if r.RawQuery == "" {
		return nil
	}
	var out []QueryParam
	for _, kv := range strings.Split(r.RawQuery, "&") {
		n, v, _ := strings.Cut(kv, "=")
		out = append(out, QueryParam{Name: n, Raw: v})
	}
	return out
}

// Param returns the raw value of the first parameter name.
func (r HTTPRequest) Param(name string) (string, bool) {
	for _, p := range r.Params() {
		if p.Name == name {
			return p.Raw, true
		}
	}
	return "", false
}

// PercentDecode decodes %XX byte by byte. A malformed "%" is kept
// as is (ok = false).
func PercentDecode(s string) (b []byte, ok bool) {
	ok = true
	for i := 0; i < len(s); i++ {
		if s[i] != '%' {
			b = append(b, s[i])
			continue
		}
		if i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]) {
			b = append(b, unhex(s[i+1])<<4|unhex(s[i+2]))
			i += 2
			continue
		}
		ok = false
		b = append(b, '%')
	}
	return b, ok
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func unhex(c byte) byte {
	switch {
	case c >= '0' && c <= '9':
		return c - '0'
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10
	default:
		return c - 'A' + 10
	}
}

// UDPAnnounce is a decoded BEP 15 announce (raw bytes kept).
type UDPAnnounce struct {
	InfoHash, PeerID            [20]byte
	Downloaded, Left, Uploaded  int64
	Event                       uint32 // 0 none, 1 completed, 2 started, 3 stopped
	Key                         uint32
	Numwant                     int32
	Port                        uint16
	ConnectionID, TransactionID uint64
	// Options: bytes after the 98 fixed bytes (BEP 41 options), empty otherwise.
	Options []byte
}

// UDPAnnounce decodes an announce packet; ok = false for the other packets
// (connect, scrape, too-short packets).
func (r Record) UDPAnnounce() (UDPAnnounce, bool) {
	if r.Transport != TransportUDP {
		return UDPAnnounce{}, false
	}
	raw, err := hex.DecodeString(r.Packet)
	if err != nil || len(raw) < 98 || binary.BigEndian.Uint32(raw[8:]) != trackertest.UDPActionAnnounce {
		return UDPAnnounce{}, false
	}
	var a UDPAnnounce
	a.ConnectionID = binary.BigEndian.Uint64(raw[0:])
	a.TransactionID = uint64(binary.BigEndian.Uint32(raw[12:]))
	copy(a.InfoHash[:], raw[16:36])
	copy(a.PeerID[:], raw[36:56])
	a.Downloaded = int64(binary.BigEndian.Uint64(raw[56:])) //nolint:gosec // BEP 15 counter: signed 64 bits
	a.Left = int64(binary.BigEndian.Uint64(raw[64:]))       //nolint:gosec // BEP 15 counter: signed 64 bits
	a.Uploaded = int64(binary.BigEndian.Uint64(raw[72:]))   //nolint:gosec // BEP 15 counter: signed 64 bits
	a.Event = binary.BigEndian.Uint32(raw[80:])
	a.Key = binary.BigEndian.Uint32(raw[88:])
	a.Numwant = int32(binary.BigEndian.Uint32(raw[92:])) //nolint:gosec // signed num_want (-1 = default)
	a.Port = binary.BigEndian.Uint16(raw[96:])
	a.Options = append([]byte(nil), raw[98:]...)
	return a, true
}

// Writer writes the records as JSON lines, one line per record,
// written and flushed immediately (an interrupted capture stays readable). Safe for concurrent use.
type Writer struct {
	mu  sync.Mutex
	w   io.Writer
	err error
}

// NewWriter writes to w.
func NewWriter(w io.Writer) *Writer { return &Writer{w: w} }

// Write appends a record. The first write error is kept.
func (w *Writer) Write(r Record) {
	b, err := json.Marshal(r)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return
	}
	if err != nil {
		w.err = err
		return
	}
	_, w.err = w.w.Write(append(b, '\n'))
}

// Err returns the first write error.
func (w *Writer) Err() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}

// ReadRecords re-reads a raw.jsonl.
func ReadRecords(r io.Reader) ([]Record, error) {
	var out []Record
	br := bufio.NewReaderSize(r, 1<<16)
	for n := 1; ; n++ {
		line, err := br.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var rec Record
			if jerr := json.Unmarshal(line, &rec); jerr != nil {
				return nil, fmt.Errorf("raw.jsonl line %d: %w", n, jerr)
			}
			out = append(out, rec)
		}
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
	}
}
