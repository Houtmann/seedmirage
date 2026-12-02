package emulation

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"math/rand/v2"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"seedmirage/internal/clock"
)

var update = flag.Bool("update", false, "regenerate the golden files")

var t0 = time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)

// specialHash exercises the encoding: 0x00, 0x20, 0x7E, 0x80, 0xFF,
// alphanumerics and the punctuation where clients diverge.
var specialHash = [20]byte{
	0x00, 0x20, 0x7E, 0x80, 0xFF, 'a', 'Z', '5', '-', '_',
	'.', '~', '!', '*', '(', ')', '\'', '+', '%', '&',
}

func newEmu(t *testing.T, p *Profile, seed uint64) (*Emulator, *clock.Fake) {
	t.Helper()
	clk := clock.NewFake(t0)
	rng := rand.New(rand.NewPCG(seed, seed+1)) //nolint:gosec // fixed seed on purpose: deterministic tests
	e, err := New(p, clk, rng, Options{})
	if err != nil {
		t.Fatal(err)
	}
	return e, clk
}

func load(t *testing.T, name string) *Profile {
	t.Helper()
	p, err := LoadEmbedded(name)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// variant copies a profile (JSON round trip), modifies it and validates it.
func variant(t *testing.T, base *Profile, edit func(*Profile)) *Profile {
	t.Helper()
	data, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	p, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	edit(p)
	p.c = nil
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	return p
}

func formatGolden(a Announce) string {
	var b strings.Builder
	fmt.Fprintf(&b, "query: %s\n", a.RawQuery)
	for _, h := range a.Headers {
		fmt.Fprintf(&b, "header: %s: %s\n", h.Name, h.Value)
	}
	fmt.Fprintf(&b, "peer_id_hex: %s\n", hex.EncodeToString(a.PeerID))
	fmt.Fprintf(&b, "key: %s\n", a.Key)
	fmt.Fprintf(&b, "numwant: %d\n", a.Numwant)
	return b.String()
}

func checkGolden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", "golden", name+".txt")
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path) //nolint:gosec // path built by the test
	if err != nil {
		t.Fatalf("golden missing (run with -update): %v", err)
	}
	if string(want) != got {
		t.Errorf("%s: golden differs\n--- expected\n%s--- got\n%s", name, want, got)
	}
}

func TestGolden(t *testing.T) {
	steps := []struct {
		label string
		ev    Event
		up    int64
	}{
		{"started", EventStarted, 0},
		{"regular", EventNone, 1_500_000},
		{"completed", EventCompleted, 3_000_000},
		{"stopped", EventStopped, 4_200_000},
	}
	for _, name := range EmbeddedNames() {
		t.Run(name, func(t *testing.T) {
			e, _ := newEmu(t, load(t, name), 42)
			for _, s := range steps {
				a, err := e.BuildAnnounce(AnnounceParams{
					InfoHash: specialHash, Port: 51413, Uploaded: s.up, Left: 0, Event: s.ev,
				})
				if err != nil {
					t.Fatal(err)
				}
				checkGolden(t, name+"-"+s.label, formatGolden(a))
			}
			// Variant with addresses, trackerid and private torrent.
			e2, _ := newEmu(t, load(t, name), 43)
			a, err := e2.BuildAnnounce(AnnounceParams{
				InfoHash: specialHash, Port: 6881, Event: EventStarted, Left: 12345,
				PublicIP: netip.MustParseAddr("203.0.113.7"), Private: true, TrackerID: "tid:1 x",
			})
			if err != nil {
				t.Fatal(err)
			}
			checkGolden(t, name+"-started-ip", formatGolden(a))
		})
	}
}

func TestEmbeddedProfiles(t *testing.T) {
	names := EmbeddedNames()
	if len(names) < 2 {
		t.Fatalf("embedded profiles: %v", names)
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			p := load(t, name)
			e, _ := newEmu(t, p, 7)
			for _, ev := range []Event{EventNone, EventStarted, EventStopped, EventCompleted} {
				a, err := e.BuildAnnounce(AnnounceParams{
					InfoHash: specialHash, Port: 1, Event: ev,
					PublicIP: netip.MustParseAddr("2001:db8::1"), Private: true, TrackerID: "t",
				})
				if err != nil {
					t.Fatal(err)
				}
				if strings.ContainsAny(a.RawQuery, "{}") {
					t.Errorf("variable restante : %s", a.RawQuery)
				}
				if len(a.PeerID) != PeerIDLen {
					t.Errorf("peer_id of %d bytes", len(a.PeerID))
				}
				for _, h := range a.Headers {
					if strings.EqualFold(h.Name, "host") {
						t.Error("Host forbidden")
					}
				}
			}
			if len(p.References) == 0 {
				t.Error("references vides")
			}
		})
	}
}

func TestPeerIDAlwaysTwentyBytes(t *testing.T) {
	for _, name := range EmbeddedNames() {
		e, _ := newEmu(t, load(t, name), 9)
		for i := 0; i < 300; i++ {
			var ih [20]byte
			ih[0], ih[1] = byte(i), byte(i>>8)
			a, err := e.BuildAnnounce(AnnounceParams{InfoHash: ih, Port: 1, Event: EventStarted})
			if err != nil {
				t.Fatal(err)
			}
			if len(a.PeerID) != PeerIDLen {
				t.Fatalf("%s: peer_id of %d bytes", name, len(a.PeerID))
			}
		}
	}
}

func TestTransmissionChecksum(t *testing.T) {
	// Vectors: the completed sum is 0 modulo 36.
	cases := []struct {
		random string
		want   byte
	}{
		{"00000000000", '0'},
		{"10000000000", 'z'}, // 1 + 35 = 36
		{"zzzzzzzzzzz", 'b'}, // 11*35 = 385 = 10*36+25 -> 36-25 = 11 -> 'b'
	}
	for _, c := range cases {
		got, err := mod36Checksum([]byte(c.random))
		if err != nil || got != c.want {
			t.Errorf("mod36Checksum(%q) = %q, %v; expected %q", c.random, got, err, c.want)
		}
	}
	if _, err := mod36Checksum([]byte("A")); err == nil {
		t.Error("byte outside alphabet accepted")
	}

	e, _ := newEmu(t, load(t, "transmission-4.1.4"), 5)
	for i := 0; i < 500; i++ {
		var ih [20]byte
		ih[0], ih[1] = byte(i), byte(i>>8)
		a, err := e.BuildAnnounce(AnnounceParams{InfoHash: ih, Port: 1, Event: EventStarted})
		if err != nil {
			t.Fatal(err)
		}
		id := string(a.PeerID)
		if !strings.HasPrefix(id, "-TR4140-") {
			t.Fatalf("prefix: %q", id)
		}
		sum := 0
		for _, c := range []byte(id[8:]) { // 11 random + sum
			sum += strings.IndexByte(mod36Pool, c)
		}
		if sum%36 != 0 {
			t.Fatalf("wrong checksum for %q (sum %d)", id, sum)
		}
	}
}

func TestEncodeSpecialBytes(t *testing.T) {
	b := []byte{0x00, 0x20, 0x7E, 0x80, 0xFF, 'a', '-', '!', '\'', '%'}
	qb := load(t, "qbittorrent-5.3.1").Encoding
	tr := load(t, "transmission-4.1.4").Encoding
	if got, want := Encode(b, qb), "%00%20~%80%ffa-!%27%25"; got != want {
		t.Errorf("qbittorrent: %s, expected %s", got, want)
	}
	if got, want := Encode(b, tr), "%00%20~%80%FFa-%21%27%25"; got != want {
		t.Errorf("transmission: %s, expected %s", got, want)
	}
	// In a full announce, the info_hash is encoded byte by byte.
	e, _ := newEmu(t, load(t, "qbittorrent-5.3.1"), 1)
	a, _ := e.BuildAnnounce(AnnounceParams{InfoHash: specialHash, Port: 1})
	wantPrefix := "info_hash=%00%20~%80%ffaZ5-_.~!*()%27%2b%25%26&peer_id="
	if !strings.HasPrefix(a.RawQuery, wantPrefix) {
		t.Errorf("query : %s", a.RawQuery)
	}
}

func TestOmissionRules(t *testing.T) {
	qb := load(t, "qbittorrent-5.3.1")
	tr := load(t, "transmission-4.1.4")
	has := func(a Announce, name string) bool {
		for _, kv := range strings.Split(a.RawQuery, "&") {
			if strings.HasPrefix(kv, name+"=") {
				return true
			}
		}
		return false
	}
	build := func(p *Profile, ap AnnounceParams) Announce {
		e, _ := newEmu(t, p, 3)
		ap.Port = 1
		a, err := e.BuildAnnounce(ap)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	v4 := netip.MustParseAddr("192.0.2.1")
	v6 := netip.MustParseAddr("2001:db8::2")

	for _, p := range []*Profile{qb, tr} {
		t.Run(p.Name, func(t *testing.T) {
			// event: absent for a regular announce, present otherwise.
			if has(build(p, AnnounceParams{}), "event") {
				t.Error("event present on a regular announce")
			}
			for _, ev := range []Event{EventStarted, EventStopped, EventCompleted} {
				if !has(build(p, AnnounceParams{Event: ev}), "event") {
					t.Errorf("event missing for %v", ev)
				}
			}
			// ip/ipv4/ipv6 absent when PublicIP is unknown.
			a := build(p, AnnounceParams{Private: true})
			for _, n := range []string{"ip", "ipv4", "ipv6"} {
				if has(a, n) {
					t.Errorf("%s present without PublicIP", n)
				}
			}
			// IPv4 PublicIP: ipv6 absent; IPv6: ipv4 absent.
			// "ip": qBittorrent only (Transmission 4.1.4 only sends ipv4/ipv6, confirmed by capture).
			wantIP := p.Family == "qbittorrent"
			a = build(p, AnnounceParams{PublicIP: v4, Private: true})
			if !has(a, "ipv4") || has(a, "ipv6") || has(a, "ip") != wantIP {
				t.Errorf("IPv4 : %s", a.RawQuery)
			}
			a = build(p, AnnounceParams{PublicIP: v6, Private: true})
			if has(a, "ipv4") || !has(a, "ipv6") || has(a, "ip") != wantIP {
				t.Errorf("IPv6 : %s", a.RawQuery)
			}
			if !strings.Contains(a.RawQuery, "ipv6=2001%3a") && !strings.Contains(a.RawQuery, "ipv6=2001%3A") {
				t.Errorf("ipv6 not encoded: %s", a.RawQuery)
			}
			// trackerid only if known.
			if has(build(p, AnnounceParams{}), "trackerid") || !has(build(p, AnnounceParams{TrackerID: "x"}), "trackerid") {
				t.Error("trackerid rule")
			}
		})
	}
	// qBittorrent only sends ipv4/ipv6 for a private torrent.
	if a := build(qb, AnnounceParams{PublicIP: v4, Private: false}); has(a, "ipv4") || !has(a, "ip") {
		t.Errorf("torrent public : %s", a.RawQuery)
	}
	// Transmission: trackerid not encoded ({:raw}).
	a := build(tr, AnnounceParams{TrackerID: "a b%", PublicIP: v4})
	if !strings.Contains(a.RawQuery, "&trackerid=a b%&") || !strings.HasSuffix(a.RawQuery, "&ipv4=192.0.2.1") {
		t.Errorf("raw : %s", a.RawQuery)
	}
	if !strings.Contains(build(qb, AnnounceParams{TrackerID: "a b%"}).RawQuery, "trackerid=a%20b%25") {
		t.Error("qBittorrent must encode trackerid")
	}

	// key absent: profile without a key section; the key parameter is omitted.
	noKey := variant(t, qb, func(p *Profile) {
		p.Key = nil
		for i := range p.Query {
			if p.Query[i].Name == "key" {
				p.Query[i].Omit = []string{OmitNoKey}
			}
		}
	})
	a = build(noKey, AnnounceParams{Event: EventStarted})
	if has(a, "key") || a.Key != "" {
		t.Errorf("key present: %s / %q", a.RawQuery, a.Key)
	}
	a = build(qb, AnnounceParams{})
	if !has(a, "key") || len(a.Key) != 8 {
		t.Errorf("key attendue : %s / %q", a.RawQuery, a.Key)
	}
}

func TestRenewalScopes(t *testing.T) {
	base := load(t, "qbittorrent-5.3.1")
	ihA, ihB := [20]byte{1}, [20]byte{2}
	call := func(e *Emulator, ih [20]byte, ev Event) Announce {
		a, err := e.BuildAnnounce(AnnounceParams{InfoHash: ih, Port: 1, Event: ev})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	withScope := func(peer, key string) *Profile {
		return variant(t, base, func(p *Profile) {
			p.PeerID.Renewal.Scope = peer
			p.Key.Renewal.Scope = key
		})
	}

	t.Run("torrent", func(t *testing.T) {
		e, _ := newEmu(t, withScope(ScopeTorrent, ScopeTorrent), 11)
		a1, a2 := call(e, ihA, EventStarted), call(e, ihA, EventNone)
		a3 := call(e, ihA, EventStarted) // a new started does not renew
		b := call(e, ihB, EventStarted)
		if !bytes.Equal(a1.PeerID, a2.PeerID) || !bytes.Equal(a1.PeerID, a3.PeerID) || a1.Key != a2.Key || a1.Key != a3.Key {
			t.Error("unstable values for the same torrent")
		}
		if bytes.Equal(a1.PeerID, b.PeerID) || a1.Key == b.Key {
			t.Error("two torrents share peer_id or key")
		}
	})
	t.Run("process", func(t *testing.T) {
		e, _ := newEmu(t, withScope(ScopeProcess, ScopeProcess), 12)
		a, b := call(e, ihA, EventStarted), call(e, ihB, EventStarted)
		if !bytes.Equal(a.PeerID, b.PeerID) || a.Key != b.Key {
			t.Error("the process scope must share peer_id and key")
		}
	})
	t.Run("session", func(t *testing.T) {
		e, _ := newEmu(t, withScope(ScopeSession, ScopeSession), 13)
		s1, r1 := call(e, ihA, EventStarted), call(e, ihA, EventNone)
		c1, st := call(e, ihA, EventCompleted), call(e, ihA, EventStopped)
		if !bytes.Equal(s1.PeerID, r1.PeerID) || !bytes.Equal(s1.PeerID, c1.PeerID) || !bytes.Equal(s1.PeerID, st.PeerID) || s1.Key != st.Key {
			t.Error("unstable values inside a session")
		}
		s2 := call(e, ihA, EventStarted)
		if bytes.Equal(s1.PeerID, s2.PeerID) || s1.Key == s2.Key {
			t.Error("a started must renew peer_id and key")
		}
	})
	t.Run("mixte", func(t *testing.T) {
		e, _ := newEmu(t, withScope(ScopeProcess, ScopeTorrent), 14)
		a, b := call(e, ihA, EventStarted), call(e, ihB, EventStarted)
		if !bytes.Equal(a.PeerID, b.PeerID) || a.Key == b.Key {
			t.Error("expected peer_id process, key torrent")
		}
	})
}

func TestIdleEviction(t *testing.T) {
	e, clk := newEmu(t, load(t, "qbittorrent-5.3.1"), 21)
	ihA, ihB := [20]byte{1}, [20]byte{2}
	call := func(ih [20]byte) Announce {
		a, err := e.BuildAnnounce(AnnounceParams{InfoHash: ih, Port: 1})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	a0, _ := call(ihA), call(ihB)
	if e.Tracked() != 2 {
		t.Fatalf("suivis : %d", e.Tracked())
	}
	// A announces regularly; B stays silent.
	for i := 0; i < 5; i++ {
		clk.Advance(10 * time.Hour)
		a := call(ihA)
		if !bytes.Equal(a.PeerID, a0.PeerID) || a.Key != a0.Key {
			t.Fatalf("A (active) changed identity at iteration %d", i)
		}
	}
	if e.Tracked() != 1 {
		t.Fatalf("B (inactive for 50 h) should have been evicted: %d tracked", e.Tracked())
	}
	// A inactive longer than the TTL: evicted, new identity on return.
	clk.Advance(DefaultIdleTTL + time.Hour)
	b := call(ihB)
	if e.Tracked() != 1 {
		t.Fatalf("inactive A should have been evicted: %d tracked", e.Tracked())
	}
	_ = b
	a1 := call(ihA)
	if bytes.Equal(a1.PeerID, a0.PeerID) && a1.Key == a0.Key {
		t.Error("identity kept after eviction")
	}
	e.Forget(ihA)
	if e.Tracked() != 1 {
		t.Errorf("Forget : %d suivis", e.Tracked())
	}
}

func TestCustomIdleTTL(t *testing.T) {
	clk := clock.NewFake(t0)
	rng := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // fixed seed on purpose: deterministic tests
	e, err := New(load(t, "qbittorrent-5.3.1"), clk, rng, Options{IdleTTL: 2 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.BuildAnnounce(AnnounceParams{InfoHash: [20]byte{9}, Port: 1}); err != nil {
		t.Fatal(err)
	}
	clk.Advance(3 * time.Hour)
	if _, err := e.BuildAnnounce(AnnounceParams{InfoHash: [20]byte{8}, Port: 1}); err != nil {
		t.Fatal(err)
	}
	if e.Tracked() != 1 {
		t.Errorf("suivis : %d", e.Tracked())
	}
}

func TestDeterministicWithSeed(t *testing.T) {
	p := load(t, "transmission-4.1.4")
	e1, _ := newEmu(t, p, 99)
	e2, _ := newEmu(t, p, 99)
	ap := AnnounceParams{InfoHash: specialHash, Port: 1, Event: EventStarted}
	a1, _ := e1.BuildAnnounce(ap)
	a2, _ := e2.BuildAnnounce(ap)
	if a1.RawQuery != a2.RawQuery {
		t.Error("same seed, different requests")
	}
}

func TestConcurrentBuild(t *testing.T) {
	e, clk := newEmu(t, load(t, "qbittorrent-5.3.1"), 77)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				ih := [20]byte{byte(g & 0xFF), byte(i % 5)} //nolint:gosec // g < 8
				ev := EventNone
				if i%7 == 0 {
					ev = EventStarted
				}
				a, err := e.BuildAnnounce(AnnounceParams{InfoHash: ih, Port: 1, Event: ev})
				if err != nil || len(a.PeerID) != PeerIDLen {
					t.Errorf("announce: %v", err)
					return
				}
				if i%50 == 0 {
					clk.Advance(time.Hour)
				}
				_ = e.Tracked()
			}
		}()
	}
	wg.Wait()
}

func TestBuildAnnounceRejectsBadParams(t *testing.T) {
	e, _ := newEmu(t, load(t, "qbittorrent-5.3.1"), 1)
	bad := []AnnounceParams{
		{Port: -1}, {Port: 70000}, {Uploaded: -1}, {Downloaded: -1}, {Left: -1}, {Event: 9},
	}
	for _, ap := range bad {
		if _, err := e.BuildAnnounce(ap); err == nil {
			t.Errorf("%+v accepted", ap)
		}
	}
}

func TestAnnounceHeadersAreCopies(t *testing.T) {
	e, _ := newEmu(t, load(t, "qbittorrent-5.3.1"), 1)
	a, _ := e.BuildAnnounce(AnnounceParams{Port: 1})
	a.Headers[0].Value = "changed"
	b, _ := e.BuildAnnounce(AnnounceParams{Port: 1})
	if b.Headers[0].Value == "changed" {
		t.Error("the profile headers were modified")
	}
}

// udp.urlData: libtorrent sends the BEP 41 option, Transmission does not (captures).
func TestUDPURLDataFlag(t *testing.T) {
	for name, want := range map[string]bool{"qbittorrent-5.3.1": true, "deluge-2.2.0": true, "transmission-4.1.4": false} {
		p, err := LoadEmbedded(name)
		if err != nil {
			t.Fatal(err)
		}
		e, _ := newEmu(t, p, 3)
		a, err := e.BuildAnnounce(AnnounceParams{Port: 1})
		if err != nil {
			t.Fatal(err)
		}
		if a.UDPURLData != want || p.SendsUDPURLData() != want {
			t.Errorf("%s: UDPURLData = %v, expected %v", name, a.UDPURLData, want)
		}
	}
}
