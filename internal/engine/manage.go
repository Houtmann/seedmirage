package engine

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	"seedmirage/internal/library"
	"seedmirage/internal/torrent"
)

// ReasonManual marks an archiving requested by the user (UI).
const ReasonManual = "manual"

// Errors of manual torrent management (re-exported from the
// library: the web layer only talks to the engine).
var (
	// ErrDuplicate: torrent already present (active, pending or archived).
	ErrDuplicate = library.ErrExists
	// ErrUnknownTorrent: no torrent with this info_hash in the requested state.
	ErrUnknownTorrent = library.ErrNotFound
	// ErrInvalidTorrent: the content is not a valid .torrent.
	ErrInvalidTorrent = library.ErrInvalid
	// ErrTorrentTooLarge: file larger than 10 MB.
	ErrTorrentTooLarge = library.ErrTooLarge
)

// AddResult describes an added torrent.
type AddResult struct {
	InfoHash string
	Name     string
	Size     int64
	// Started: the torrent took a free slot and has just started.
	Started bool
}

func parseHex(hash string) (torrent.InfoHash, error) {
	var h torrent.InfoHash
	b, err := hex.DecodeString(hash)
	if err != nil || len(b) != len(h) {
		return h, fmt.Errorf("info_hash %q: %w", hash, ErrUnknownTorrent)
	}
	copy(h[:], b)
	return h, nil
}

// AddTorrent adds a .torrent to the library (name cleaned by
// library.SanitizeName, never overwriting, duplicate refused) then starts the
// torrent if a slot is free.
func (e *Engine) AddTorrent(_ context.Context, name string, data []byte) (AddResult, error) {
	e.opMu.Lock()
	defer e.opMu.Unlock()
	t, err := e.lib.AddUpload(name, data)
	if err != nil {
		return AddResult{}, err
	}
	e.fill()
	e.mu.Lock()
	_, started := e.seeds[t.InfoHash]
	e.mu.Unlock()
	return AddResult{InfoHash: t.InfoHash.Hex(), Name: t.Name, Size: t.Size, Started: started}, nil
}

// ArchiveTorrent archives an active or pending torrent (reason "manual").
// An active torrent first receives its "stopped" (10 s at most).
func (e *Engine) ArchiveTorrent(ctx context.Context, hash string) error {
	h, err := parseHex(hash)
	if err != nil {
		return err
	}
	e.opMu.Lock()
	defer e.opMu.Unlock()
	t, ok := e.lib.Get(h)
	if !ok {
		return fmt.Errorf("archive %s: %w", hash, ErrUnknownTorrent)
	}
	e.mu.Lock()
	s := e.seeds[h]
	e.mu.Unlock()
	if s != nil {
		rerr := e.retire(opContext(ctx), []drop{{s: s, reason: ReasonManual}})
		if _, still := e.lib.Get(h); still {
			if rerr == nil {
				rerr = errors.New("archiving impossible")
			}
			return rerr
		}
		if rerr != nil { // archived, but "stopped" failed
			e.log.Warn("manual archiving: incomplete stop", "torrent", hash, "err", rerr)
		}
	} else if err := e.archive(t, ReasonManual); err != nil {
		return err
	}
	e.fill()
	return nil
}

// RestoreTorrent brings an archived torrent back into the library; it starts
// if a slot is free, otherwise it joins the candidates.
func (e *Engine) RestoreTorrent(_ context.Context, hash string) error {
	h, err := parseHex(hash)
	if err != nil {
		return err
	}
	e.opMu.Lock()
	defer e.opMu.Unlock()
	if _, err := e.lib.Restore(h); err != nil {
		return err
	}
	e.st.RemoveArchive(hash)
	e.fill()
	return nil
}

// DeleteArchived permanently deletes an archived torrent: file in
// archived/, archive entry in state.json and in-memory history
// (announces, tracker state). Cumulative upload counters are kept
// (the global total does not decrease).
func (e *Engine) DeleteArchived(_ context.Context, hash string) error {
	h, err := parseHex(hash)
	if err != nil {
		return err
	}
	e.opMu.Lock()
	defer e.opMu.Unlock()
	e.mu.Lock()
	_, active := e.seeds[h]
	e.mu.Unlock()
	if active {
		return fmt.Errorf("delete %s: %w", hash, ErrDuplicate)
	}
	ferr := e.lib.DeleteArchived(h)
	inState := e.st.RemoveArchive(hash)
	if ferr != nil && (!errors.Is(ferr, library.ErrNotFound) || !inState) {
		return ferr
	}
	e.mu.Lock()
	delete(e.hist, h)
	e.mu.Unlock()
	return nil
}
