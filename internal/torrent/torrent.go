// Package torrent reads .torrent files (v1, v2 and hybrid) and extracts the
// info_hash announced to trackers, the name, the size and the trackers by tier.
package torrent

import (
	"crypto/sha1" //nolint:gosec // SHA-1 mandated by BEP 3 for the info_hash
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"

	"seedmirage/internal/bencode"
)

// Sentinel errors.
var (
	// ErrInvalid: the file is not a usable .torrent.
	ErrInvalid = errors.New("torrent: invalid file")
	// ErrNoTracker: no usable http, https or udp tracker.
	ErrNoTracker = errors.New("torrent: no usable tracker")
)

// maxFileTreeDepth bounds the recursion over the v2 "file tree".
const maxFileTreeDepth = bencode.MaxDepth

// InfoHash is the 20-byte identifier announced to trackers.
type InfoHash [20]byte

// Hex returns the info_hash as lowercase hexadecimal.
func (h InfoHash) Hex() string { return hex.EncodeToString(h[:]) }

// String returns the info_hash as hexadecimal.
func (h InfoHash) String() string { return h.Hex() }

// Torrent is the useful view of a .torrent file.
type Torrent struct {
	// InfoHash is announced to trackers: SHA-1 of the info dict (v1, hybrid) or
	// SHA-256 truncated to 20 bytes (pure v2, BEP 52).
	InfoHash InfoHash
	// InfoHashV2 is the full SHA-256 for v2 and hybrid torrents.
	InfoHashV2 *[32]byte
	Name       string
	// Size is the total size in bytes, padding files included.
	Size    int64
	Private bool
	// Tiers are the trackers by tier (BEP 12), in file order, without duplicates.
	Tiers [][]string
	// Path is the file path, set by Load.
	Path string
}

// Load reads and parses a .torrent file.
func Load(path string) (*Torrent, error) {
	b, err := os.ReadFile(path) //nolint:gosec // path supplied by the caller (torrents/ folder)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	t, err := Parse(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	t.Path = path
	return t, nil
}

// Parse parses the contents of a .torrent file.
func Parse(b []byte) (*Torrent, error) {
	v, err := bencode.Decode(b)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	root, ok := v.(bencode.Dict)
	if !ok {
		return nil, fmt.Errorf("%w: root is not a dictionary", ErrInvalid)
	}
	info, ok := root.Dict("info")
	if !ok {
		return nil, fmt.Errorf("%w: missing info dictionary", ErrInvalid)
	}
	raw, ok := root.RawValue("info")
	if !ok || len(raw) == 0 {
		return nil, fmt.Errorf("%w: missing info dictionary", ErrInvalid)
	}

	t := &Torrent{}
	if name, ok := info.Bytes("name"); ok {
		t.Name = strings.ToValidUTF8(string(name), "�")
	}
	if p, ok := info.Int("private"); ok && p == 1 {
		t.Private = true
	}

	_, hasPieces := info.Bytes("pieces")
	version, _ := info.Int("meta version")
	pureV2 := version == 2 && !hasPieces

	sum1 := sha1.Sum(raw) //nolint:gosec // BEP 3
	t.InfoHash = sum1
	if version == 2 {
		sum2 := sha256.Sum256(raw)
		t.InfoHashV2 = &sum2
		if pureV2 {
			copy(t.InfoHash[:], sum2[:20])
		}
	}

	size, err := totalSize(info, pureV2)
	if err != nil {
		return nil, err
	}
	t.Size = size

	t.Tiers = trackers(root)
	if len(t.Tiers) == 0 {
		return nil, ErrNoTracker
	}
	return t, nil
}

func totalSize(info bencode.Dict, pureV2 bool) (int64, error) {
	if pureV2 {
		tree, ok := info.Dict("file tree")
		if !ok {
			return 0, fmt.Errorf("%w: missing file tree", ErrInvalid)
		}
		return treeSize(tree, 0)
	}
	if n, ok := info.Int("length"); ok {
		if n < 0 {
			return 0, fmt.Errorf("%w: negative length", ErrInvalid)
		}
		return n, nil
	}
	files, ok := info.List("files")
	if !ok {
		return 0, fmt.Errorf("%w: neither length nor files", ErrInvalid)
	}
	var total int64
	for i, f := range files {
		fd, ok := f.(bencode.Dict)
		if !ok {
			return 0, fmt.Errorf("%w: files[%d] is not a dictionary", ErrInvalid, i)
		}
		n, ok := fd.Int("length")
		if !ok || n < 0 {
			return 0, fmt.Errorf("%w: invalid files[%d].length", ErrInvalid, i)
		}
		if total > maxSize-n {
			return 0, fmt.Errorf("%w: total size out of range", ErrInvalid)
		}
		// Padding files (attr containing "p") are included: same as
		// qBittorrent and Transmission for `left`.
		total += n
	}
	return total, nil
}

const maxSize = int64(1<<63 - 1)

// treeSize sums the files of a BEP 52 "file tree": a file is
// a dictionary whose empty key "" holds {length, pieces root}.
func treeSize(tree bencode.Dict, depth int) (int64, error) {
	if depth > maxFileTreeDepth {
		return 0, fmt.Errorf("%w: file tree too deep", ErrInvalid)
	}
	var total int64
	for _, k := range tree.Keys {
		sub, ok := tree.Values[k].(bencode.Dict)
		if !ok {
			return 0, fmt.Errorf("%w: malformed file tree", ErrInvalid)
		}
		if k == "" {
			n, ok := sub.Int("length")
			if !ok || n < 0 {
				return 0, fmt.Errorf("%w: invalid v2 file length", ErrInvalid)
			}
			if total > maxSize-n {
				return 0, fmt.Errorf("%w: total size out of range", ErrInvalid)
			}
			total += n
			continue
		}
		n, err := treeSize(sub, depth+1)
		if err != nil {
			return 0, err
		}
		if total > maxSize-n {
			return 0, fmt.Errorf("%w: total size out of range", ErrInvalid)
		}
		total += n
	}
	return total, nil
}

// trackers builds the BEP 12 tiers: announce-list, otherwise [[announce]].
// URLs are never logged (they may contain a passkey).
func trackers(root bencode.Dict) [][]string {
	seen := map[string]bool{}
	var tiers [][]string
	add := func(tier []string) {
		if len(tier) > 0 {
			tiers = append(tiers, tier)
		}
	}
	accept := func(raw []byte) (string, bool) {
		s := strings.TrimSpace(string(raw))
		u, err := url.Parse(s)
		if err != nil || u.Host == "" {
			slog.Warn("tracker ignored: invalid URL")
			return "", false
		}
		switch strings.ToLower(u.Scheme) {
		case "http", "https", "udp":
		default:
			slog.Warn("tracker ignored: unsupported scheme", "scheme", u.Scheme)
			return "", false
		}
		if seen[s] {
			return "", false
		}
		seen[s] = true
		return s, true
	}

	if list, ok := root.List("announce-list"); ok {
		for _, t := range list {
			tl, ok := t.(bencode.List)
			if !ok {
				continue
			}
			var tier []string
			for _, e := range tl {
				if s, ok := e.(bencode.String); ok {
					if u, ok := accept(s); ok {
						tier = append(tier, u)
					}
				}
			}
			add(tier)
		}
		if len(tiers) > 0 {
			return tiers
		}
	}
	if a, ok := root.Bytes("announce"); ok {
		if u, ok := accept(a); ok {
			add([]string{u})
		}
	}
	return tiers
}
