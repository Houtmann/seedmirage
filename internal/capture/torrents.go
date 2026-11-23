package capture

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"strconv"

	"seedmirage/internal/torrenttest"
)

// HardBytes are the "hard" info_hash bytes to encode that the
// capture tries to cover: those that differ from one client to another (stay
// raw or become %XX), plus control bytes and non-ASCII bytes.
var HardBytes = []byte{0x00, 0x20, '%', '+', '!', '\'', '(', ')', '*', '-', '.', '_', '~', 0x80, 0xFF}

// TorrentInfo describes a fake .torrent of the capture.
type TorrentInfo struct {
	File        string `json:"file"`
	Name        string `json:"name"`
	InfoHash    string `json:"infoHash"` // hexadecimal
	Length      int64  `json:"length"`
	Private     bool   `json:"private"`
	Transport   string `json:"transport"` // http | udp
	AnnounceURL string `json:"announceUrl"`
}

// Manifest is capture/manifest.json: the generated torrents.
type Manifest struct {
	Torrents []TorrentInfo `json:"torrents"`
}

// PrivateFunc returns the "is this torrent private?" function for Options.Private.
func (m Manifest) PrivateFunc() func([20]byte) bool {
	priv := map[[20]byte]bool{}
	for _, t := range m.Torrents {
		b, err := hex.DecodeString(t.InfoHash)
		if err != nil || len(b) != 20 {
			continue
		}
		var ih [20]byte
		copy(ih[:], b)
		priv[ih] = t.Private
	}
	return func(ih [20]byte) bool { return priv[ih] }
}

// ParseManifest re-reads manifest.json.
func ParseManifest(data []byte) (Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return Manifest{}, fmt.Errorf("manifest.json : %w", err)
	}
	return m, nil
}

// GeneratedTorrent is a .torrent ready to be written.
type GeneratedTorrent struct {
	Info TorrentInfo
	Data []byte
}

// TorrentConfig configures the generation.
type TorrentConfig struct {
	HTTP, UDP int
	// Host: "host:port" that the clients must reach (in the announce URLs).
	Host string
	Rand *rand.Rand
}

const candidatePool = 20000

func candidate(salt uint64, j int) torrenttest.Options {
	sizes := []int64{350 << 20, 1200 << 20, 700 << 20, 2300 << 20, 90 << 20, 4400 << 20}
	length := sizes[j%len(sizes)] + int64(j)*4096
	piece := int64(1 << 20)
	for length/piece > 32 {
		piece <<= 1
	}
	return torrenttest.Options{
		Name:        "seedmirage-capture-" + strconv.FormatUint(salt, 16) + "-" + strconv.Itoa(j),
		Length:      length,
		PieceLength: piece,
	}
}

func hardMask(ih [20]byte) uint32 {
	var m uint32
	for _, b := range ih {
		for i, h := range HardBytes {
			if b == h {
				m |= 1 << i
			}
		}
	}
	return m
}

// GenerateTorrents builds the fake .torrent files. The info_hash of the HTTP
// torrents are chosen (among 20,000 candidates, greedy) to cover as many
// HardBytes as possible all together: this is what makes it possible to deduce the encoding.
// The last HTTP torrent is private when there are at least two (some
// clients only send certain parameters for private torrents).
func GenerateTorrents(cfg TorrentConfig) ([]GeneratedTorrent, error) {
	if cfg.HTTP < 1 {
		return nil, fmt.Errorf("at least one HTTP torrent is required")
	}
	if cfg.UDP < 0 {
		return nil, fmt.Errorf("negative number of UDP torrents")
	}
	if cfg.Host == "" || cfg.Rand == nil {
		return nil, fmt.Errorf("announce host and random source are required")
	}
	salt := cfg.Rand.Uint64()
	// The private flag is in the info dictionary: it changes the info_hash.
	// The candidates are therefore hashed in both variants.
	var masks, masksP [candidatePool]uint32
	for j := range candidatePool {
		o := candidate(salt, j)
		masks[j] = hardMask(torrenttest.InfoHash(o))
		o.Private = true
		masksP[j] = hardMask(torrenttest.InfoHash(o))
	}
	used := map[int]bool{}
	var covered uint32
	// pick chooses an unused candidate: the best coverage gain if
	// greedy, otherwise the first free one.
	pick := func(greedy, private bool) int {
		ms := &masks
		if private {
			ms = &masksP
		}
		best, bestGain := -1, -1
		for j := range candidatePool {
			if used[j] {
				continue
			}
			gain := 0
			if greedy {
				for m := ms[j] &^ covered; m != 0; m &= m - 1 {
					gain++
				}
			}
			if gain > bestGain {
				best, bestGain = j, gain
			}
			if !greedy {
				break
			}
		}
		used[best] = true
		covered |= ms[best]
		return best
	}

	var out []GeneratedTorrent
	mk := func(j int, transport string, idx int, private bool) {
		o := candidate(salt, j)
		o.Private = private
		o.Announce = transport + "://" + cfg.Host + "/announce"
		ih := torrenttest.InfoHash(o)
		out = append(out, GeneratedTorrent{
			Info: TorrentInfo{
				File: fmt.Sprintf("capture-%02d-%s.torrent", idx, transport), Name: o.Name,
				InfoHash: hex.EncodeToString(ih[:]), Length: o.Length, Private: private,
				Transport: transport, AnnounceURL: o.Announce,
			},
			Data: torrenttest.Build(o),
		})
	}
	// The private torrent is chosen first: it has fewer useful candidates.
	privIdx := -1
	if cfg.HTTP >= 2 {
		privIdx = cfg.HTTP - 1
	}
	picked := make([]int, cfg.HTTP)
	if privIdx >= 0 {
		picked[privIdx] = pick(true, true)
	}
	for i := 0; i < cfg.HTTP; i++ {
		if i != privIdx {
			picked[i] = pick(true, false)
		}
	}
	for i := 0; i < cfg.HTTP; i++ {
		mk(picked[i], "http", i+1, i == privIdx)
	}
	for i := 0; i < cfg.UDP; i++ {
		mk(pick(false, false), "udp", i+1, false)
	}
	return out, nil
}
