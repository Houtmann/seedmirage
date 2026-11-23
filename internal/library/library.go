// Package library manages the torrents/ directory: detection of additions,
// removals and modifications, archiving into archived/, atomic
// addition. Polling is driven by the caller (the engine calls Scan on its
// clock): the library has no goroutine.
package library

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"seedmirage/internal/clock"
	"seedmirage/internal/events"
	"seedmirage/internal/torrent"
)

// MaxTorrentSize is the maximum size of an accepted .torrent file.
const MaxTorrentSize = 10 << 20

// Sentinel errors.
var (
	// ErrExists: a torrent with the same info_hash is already in the library.
	ErrExists = errors.New("library: torrent already present")
	// ErrNotFound: no torrent with this info_hash.
	ErrNotFound = errors.New("library: torrent not found")
	// ErrBadName: file name rejected (separator, "..", empty).
	ErrBadName = errors.New("library: invalid file name")
	// ErrTooLarge: file larger than MaxTorrentSize.
	ErrTooLarge = errors.New("library: file too large")
	// ErrInvalid: content that is not a valid .torrent.
	ErrInvalid = errors.New("library: invalid .torrent")
)

// Options configures a Library.
type Options struct {
	// Dir is the watched directory (torrents/), ArchiveDir the archives one (torrents/archived/).
	Dir, ArchiveDir string
	Clock           clock.Clock
	// Bus receives torrent.added/removed/archived/invalid; optional.
	Bus    *events.Bus
	Logger *slog.Logger
}

// Changes is the result of a Scan: torrents that appeared (or whose info_hash
// changed) and info_hash values that disappeared.
type Changes struct {
	Added   []*torrent.Torrent
	Removed []torrent.InfoHash
}

// Empty reports the absence of change.
func (c Changes) Empty() bool { return len(c.Added) == 0 && len(c.Removed) == 0 }

type fileKey struct {
	size int64
	mod  int64 // UnixNano
}

type fileState struct {
	key   fileKey
	valid bool
	hash  torrent.InfoHash
}

type entry struct {
	t    *torrent.Torrent
	path string
}

// Library is the view on torrents/. Safe for concurrent use.
type Library struct {
	opts Options
	log  *slog.Logger

	mu       sync.Mutex
	files    map[string]fileState // path -> last known state
	byHash   map[torrent.InfoHash]entry
	reported map[string]fileKey // invalid files already reported
	pending  []*torrent.Torrent // added by Add/Restore, to report at the next Scan
}

// New prepares a library; no disk access before Scan.
func New(opts Options) (*Library, error) {
	if opts.Dir == "" || opts.ArchiveDir == "" || opts.Clock == nil {
		return nil, errors.New("library: directory, archive directory and clock are required")
	}
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Library{
		opts: opts, log: log,
		files:    make(map[string]fileState),
		byHash:   make(map[torrent.InfoHash]entry),
		reported: make(map[string]fileKey),
	}, nil
}

func (l *Library) publish(typ events.Type, hash, detail string) {
	l.opts.Bus.Publish(events.Event{Type: typ, At: l.opts.Clock.Now(), Torrent: hash, Detail: detail})
}

func isTorrentFile(name string) bool {
	return strings.HasSuffix(strings.ToLower(name), ".torrent") && !strings.HasPrefix(name, ".")
}

// Scan rereads the directory and returns what changed since the previous Scan.
// Invalid files are ignored and reported once (torrent.invalid);
// they are reported again only if their size or date changes.
func (l *Library) Scan() (Changes, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	entries, err := os.ReadDir(l.opts.Dir)
	if err != nil {
		return Changes{}, fmt.Errorf("library: reading %s: %w", l.opts.Dir, err)
	}
	ch := Changes{Added: l.pending}
	l.pending = nil

	seen := make(map[string]bool, len(entries))
	for _, de := range entries {
		if !de.Type().IsRegular() || !isTorrentFile(de.Name()) {
			continue
		}
		path := filepath.Join(l.opts.Dir, de.Name())
		info, err := de.Info()
		if err != nil {
			continue // disappeared meanwhile: handled at the next pass
		}
		seen[path] = true
		l.scanFile(path, fileKey{size: info.Size(), mod: info.ModTime().UnixNano()}, &ch)
	}
	var gone []string
	for path, st := range l.files {
		if !seen[path] {
			gone = append(gone, path)
			if st.valid {
				ch.Removed = append(ch.Removed, st.hash)
			}
		}
	}
	for _, path := range gone {
		if st := l.files[path]; st.valid {
			delete(l.byHash, st.hash)
			l.publish(events.TorrentRemoved, st.hash.Hex(), filepath.Base(path))
		}
		delete(l.files, path)
		delete(l.reported, path)
	}
	sort.Slice(ch.Added, func(i, j int) bool { return lessTorrent(ch.Added[i], ch.Added[j]) })
	sort.Slice(ch.Removed, func(i, j int) bool { return string(ch.Removed[i][:]) < string(ch.Removed[j][:]) })
	return ch, nil
}

// scanFile handles a present file; l.mu is held.
func (l *Library) scanFile(path string, key fileKey, ch *Changes) {
	prev, known := l.files[path]
	if known && prev.key == key {
		return
	}
	// drop the previous identity of this path (modification or replacement)
	dropPrev := func() {
		if known && prev.valid {
			delete(l.byHash, prev.hash)
			ch.Removed = append(ch.Removed, prev.hash)
			l.publish(events.TorrentRemoved, prev.hash.Hex(), filepath.Base(path))
		}
	}
	invalid := func(why string) {
		dropPrev()
		l.files[path] = fileState{key: key}
		if l.reported[path] != key {
			l.reported[path] = key
			l.log.Warn("torrent ignored", "file", filepath.Base(path), "reason", why)
			l.publish(events.TorrentInvalid, "", filepath.Base(path)+": "+why)
		}
	}
	if key.size > MaxTorrentSize {
		invalid(ErrTooLarge.Error())
		return
	}
	t, err := torrent.Load(path)
	if err != nil {
		invalid(err.Error())
		return
	}
	if other, dup := l.byHash[t.InfoHash]; dup && other.path != path {
		invalid("duplicate of " + filepath.Base(other.path))
		return
	}
	if known && prev.valid && prev.hash == t.InfoHash { // same torrent, file touched
		l.byHash[t.InfoHash] = entry{t: t, path: path}
		l.files[path] = fileState{key: key, valid: true, hash: t.InfoHash}
		return
	}
	dropPrev()
	l.byHash[t.InfoHash] = entry{t: t, path: path}
	l.files[path] = fileState{key: key, valid: true, hash: t.InfoHash}
	delete(l.reported, path)
	ch.Added = append(ch.Added, t)
	l.publish(events.TorrentAdded, t.InfoHash.Hex(), filepath.Base(path))
}

func lessTorrent(a, b *torrent.Torrent) bool {
	if a.Name != b.Name {
		return a.Name < b.Name
	}
	return string(a.InfoHash[:]) < string(b.InfoHash[:])
}

// Torrents returns the known torrents, sorted by name then info_hash.
func (l *Library) Torrents() []*torrent.Torrent {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]*torrent.Torrent, 0, len(l.byHash))
	for _, e := range l.byHash {
		out = append(out, e.t)
	}
	sort.Slice(out, func(i, j int) bool { return lessTorrent(out[i], out[j]) })
	return out
}

// Get returns the torrent with info_hash h.
func (l *Library) Get(h torrent.InfoHash) (*torrent.Torrent, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.byHash[h]
	return e.t, ok
}

// reserve creates an empty file named name in dir without ever overwriting an
// existing one: on collision, tries "name-1.torrent", "name-2.torrent"...
// Returns the reserved path.
func reserve(dir, name string) (string, error) {
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 0; i < 100000; i++ {
		cand := name
		if i > 0 {
			cand = fmt.Sprintf("%s-%d%s", stem, i, ext)
		}
		path := filepath.Join(dir, cand)
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // dir set by the configuration, name cleaned
		if err == nil {
			return path, f.Close()
		}
		if !errors.Is(err, fs.ErrExist) {
			return "", fmt.Errorf("library: reserving %s: %w", path, err)
		}
	}
	return "", errors.New("library: too many name collisions")
}

// Archive moves the file of h to archived/ (suffix -1, -2... on
// collision, never overwriting). The torrent leaves the library without
// appearing in the Removed of the next Scan. Returns the archive path.
func (l *Library) Archive(h torrent.InfoHash, reason string) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.byHash[h]
	if !ok {
		return "", fmt.Errorf("archive %s: %w", h, ErrNotFound)
	}
	dest, err := reserve(l.opts.ArchiveDir, filepath.Base(e.path))
	if err != nil {
		return "", fmt.Errorf("archive %s: %w", h, err)
	}
	if err := os.Rename(e.path, dest); err != nil {
		_ = os.Remove(dest)
		return "", fmt.Errorf("archive %s: %w", h, err)
	}
	delete(l.byHash, h)
	delete(l.files, e.path)
	delete(l.reported, e.path)
	l.publish(events.TorrentArchived, h.Hex(), reason)
	return dest, nil
}

// Restore brings the torrent with info_hash h back from archived/ to torrents/; it is
// reported in Added by the next Scan.
func (l *Library) Restore(h torrent.InfoHash) (*torrent.Torrent, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.byHash[h]; ok {
		return nil, fmt.Errorf("restore %s: %w", h, ErrExists)
	}
	entries, err := os.ReadDir(l.opts.ArchiveDir)
	if err != nil {
		return nil, fmt.Errorf("library: reading %s: %w", l.opts.ArchiveDir, err)
	}
	for _, de := range entries {
		if !de.Type().IsRegular() || !isTorrentFile(de.Name()) {
			continue
		}
		src := filepath.Join(l.opts.ArchiveDir, de.Name())
		t, err := torrent.Load(src)
		if err != nil || t.InfoHash != h {
			continue
		}
		dest, err := reserve(l.opts.Dir, de.Name())
		if err != nil {
			return nil, fmt.Errorf("restore %s: %w", h, err)
		}
		if err := os.Rename(src, dest); err != nil {
			_ = os.Remove(dest)
			return nil, fmt.Errorf("restore %s: %w", h, err)
		}
		t.Path = dest
		l.register(t, dest)
		return t, nil
	}
	return nil, fmt.Errorf("restore %s: %w", h, ErrNotFound)
}

// register records a file the library has just written; l.mu is held.
func (l *Library) register(t *torrent.Torrent, path string) {
	var key fileKey
	if info, err := os.Stat(path); err == nil {
		key = fileKey{size: info.Size(), mod: info.ModTime().UnixNano()}
	}
	l.byHash[t.InfoHash] = entry{t: t, path: path}
	l.files[path] = fileState{key: key, valid: true, hash: t.InfoHash}
	l.pending = append(l.pending, t)
	l.publish(events.TorrentAdded, t.InfoHash.Hex(), filepath.Base(path))
}

// cleanName validates and normalizes a file name provided from outside.
func cleanName(name string) (string, error) {
	if name == "" || name != filepath.Base(name) || strings.ContainsAny(name, `/\`+"\x00") ||
		strings.Contains(name, "..") || strings.HasPrefix(name, ".") {
		return "", fmt.Errorf("%w: %q", ErrBadName, name)
	}
	if !isTorrentFile(name) {
		name += ".torrent"
	}
	return name, nil
}

// Add writes data (a .torrent) to torrents/ atomically (temporary file
// then rename). Refused if the info_hash already exists; never
// overwrites a file with the same name (suffix -1, -2...). The torrent is
// reported in Added by the next Scan.
func (l *Library) Add(name string, data []byte) (*torrent.Torrent, error) {
	name, err := cleanName(name)
	if err != nil {
		return nil, err
	}
	if len(data) > MaxTorrentSize {
		return nil, ErrTooLarge
	}
	t, err := torrent.Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.byHash[t.InfoHash]; ok {
		return nil, fmt.Errorf("add %s: %w", t.InfoHash, ErrExists)
	}
	if len(l.archivedPaths(t.InfoHash)) > 0 {
		return nil, fmt.Errorf("add %s: %w (archived)", t.InfoHash, ErrExists)
	}
	tmp, err := os.CreateTemp(l.opts.Dir, ".tmp-add-*")
	if err != nil {
		return nil, fmt.Errorf("library: add: %w", err)
	}
	tmpName := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, fmt.Errorf("library: add: %w", err)
	}
	dest, err := reserve(l.opts.Dir, name)
	if err != nil {
		return nil, err
	}
	if err := os.Rename(tmpName, dest); err != nil {
		_ = os.Remove(dest)
		return nil, fmt.Errorf("library: add: %w", err)
	}
	ok = true
	t.Path = dest
	l.register(t, dest)
	return t, nil
}

// AddUpload adds a .torrent received from outside (browser upload): the name
// is cleaned by SanitizeName, defaulting to "<info_hash>.torrent". Same
// guarantees as Add.
func (l *Library) AddUpload(rawName string, data []byte) (*torrent.Torrent, error) {
	name := SanitizeName(rawName)
	if name == "" {
		t, err := torrent.Parse(data)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		name = t.InfoHash.Hex() + ".torrent"
	}
	return l.Add(name, data)
}

// archivedPaths returns the files in archived/ that contain torrent h.
func (l *Library) archivedPaths(h torrent.InfoHash) []string {
	entries, err := os.ReadDir(l.opts.ArchiveDir)
	if err != nil {
		return nil
	}
	var out []string
	for _, de := range entries {
		if !de.Type().IsRegular() || !isTorrentFile(de.Name()) {
			continue
		}
		path := filepath.Join(l.opts.ArchiveDir, de.Name())
		if t, err := torrent.Load(path); err == nil && t.InfoHash == h {
			out = append(out, path)
		}
	}
	return out
}

// DeleteArchived permanently deletes from archived/ the file(s) of
// torrent h. ErrNotFound if there are none; ErrExists if h is in the
// library (never deletes an active or pending torrent).
func (l *Library) DeleteArchived(h torrent.InfoHash) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.byHash[h]; ok {
		return fmt.Errorf("delete %s: %w", h, ErrExists)
	}
	paths := l.archivedPaths(h)
	if len(paths) == 0 {
		return fmt.Errorf("delete %s: %w", h, ErrNotFound)
	}
	var errs []error
	for _, p := range paths {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("delete %s: %w", h, err)
	}
	return nil
}

// maxNameStem bounds the length of the name (without extension) produced by SanitizeName.
const maxNameStem = 100

// SanitizeName turns a file name provided from outside (browser
// upload) into a safe name: no path, any character outside [A-Za-z0-9._ -]
// replaced by "_", never ".." nor a leading dot. Returns "" if nothing
// usable remains (Add then uses "<info_hash>.torrent").
func SanitizeName(raw string) string {
	if i := strings.LastIndexAny(raw, `/\`); i >= 0 {
		raw = raw[i+1:]
	}
	var sb strings.Builder
	for _, r := range raw {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == ' ', r == '-':
			sb.WriteRune(r)
		default:
			sb.WriteByte('_')
		}
	}
	name, ext := sb.String(), ""
	if strings.HasSuffix(strings.ToLower(name), ".torrent") {
		name, ext = name[:len(name)-len(".torrent")], ".torrent"
	}
	name = strings.TrimLeft(name, ". ")
	for strings.Contains(name, "..") {
		name = strings.ReplaceAll(name, "..", "_")
	}
	name = strings.Trim(name[:min(len(name), maxNameStem)], ". ")
	if name == "" {
		return ""
	}
	if ext == "" {
		ext = ".torrent"
	}
	return name + ext
}
