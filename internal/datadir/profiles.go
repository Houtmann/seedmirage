package datadir

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"seedmirage/internal/emulation"
)

// EmbeddedManifest is the file in clients/ that records, for each installed
// embedded profile, the hash (hexadecimal SHA-256) of the installed content. It
// makes it possible to tell an intact profile (updated with the binary) from a
// profile modified by the user (never overwritten).
const EmbeddedManifest = ".embedded.json"

// InstallEmbeddedProfiles copies the embedded profiles into dir (clients/):
//   - absent: copied;
//   - present and identical to the embedded one: nothing to write;
//   - present, identical to what this program had installed there (manifest
//     hash) but different from the current embedded one: updated;
//   - present and different from both (modified by the user, or a file
//     we did not install): kept as is.
//
// Writes are atomic (temporary file then rename).
func InstallEmbeddedProfiles(dir string) error {
	names := emulation.EmbeddedNames()
	if len(names) == 0 {
		return errors.New("datadir: no embedded profile")
	}
	src := make(map[string][]byte, len(names))
	for _, n := range names {
		data, err := emulation.EmbeddedData(n)
		if err != nil {
			return fmt.Errorf("datadir: %w", err)
		}
		src[n+".json"] = data
	}
	return installProfiles(dir, src)
}

// installProfiles is InstallEmbeddedProfiles with an explicit source
// (file name -> content), for tests.
func installProfiles(dir string, src map[string][]byte) error {
	manifestPath := filepath.Join(dir, EmbeddedManifest)
	prev := readManifest(manifestPath)
	next := make(map[string]string, len(src))
	changed := len(prev) != len(src)

	for file, data := range src {
		want := hashHex(data)
		path := filepath.Join(dir, file)
		cur, err := os.ReadFile(path) //nolint:gosec // path = clients dir + embedded file name
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if err := writeFileAtomic(path, data, 0o600); err != nil {
				return fmt.Errorf("datadir: install %s: %w", file, err)
			}
			next[file] = want
		case err != nil:
			return fmt.Errorf("datadir: read %s: %w", file, err)
		default:
			have := hashHex(cur)
			switch {
			case have == want:
				next[file] = want // already up to date (or identical to a hand-copied profile)
			case prev[file] != "" && have == prev[file]:
				// Intact since our last installation: we update.
				if err := writeFileAtomic(path, data, 0o600); err != nil {
					return fmt.Errorf("datadir: update %s: %w", file, err)
				}
				next[file] = want
			default:
				// Modified by the user: kept. We keep the old
				// manifest entry to recognize a return to the original.
				if p, ok := prev[file]; ok {
					next[file] = p
				}
			}
		}
		if next[file] != prev[file] {
			changed = true
		}
	}
	if !changed {
		return nil
	}
	data, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return fmt.Errorf("datadir: manifest: %w", err)
	}
	if err := writeFileAtomic(manifestPath, append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("datadir: manifest: %w", err)
	}
	return nil
}

// readManifest reads the manifest; missing or unreadable: empty (no existing
// profile is then considered installed by us, so nothing is overwritten).
func readManifest(path string) map[string]string {
	data, err := os.ReadFile(path) //nolint:gosec // path = clients dir + constant
	if err != nil {
		return map[string]string{}
	}
	m := map[string]string{}
	if err := json.Unmarshal(data, &m); err != nil {
		return map[string]string{}
	}
	return m
}

func hashHex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// writeFileAtomic writes data to a temporary file in the same directory then
// renames it onto path.
func writeFileAtomic(path string, data []byte, perm os.FileMode) (err error) {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".tmp-"+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()
	if err = f.Chmod(perm); err != nil {
		return err
	}
	if _, err = f.Write(data); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
