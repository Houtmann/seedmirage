package capture

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"seedmirage/internal/emulation"
)

// capturesDir: captures of real clients, reduced to the announces and anonymized by
// scripts/capture/reduce. One folder per verified embedded profile, named like the profile.
const capturesDir = "../emulation/testdata/captures"

// TestCapturedFixtures replays each real capture against the embedded profile of the same name (invariant 5):
// HTTP requests (Diff) and UDP announces (DiffUDP). The expected differences (captured client version different
// from the profile's, installation-dependent value) are listed in known-diffs.txt, one "field" per
// line (# for a comment); any other difference fails the test.
func TestCapturedFixtures(t *testing.T) {
	dirs, err := filepath.Glob(filepath.Join(capturesDir, "*"))
	if err != nil || len(dirs) == 0 {
		t.Skip("no capture in testdata/captures")
	}
	for _, dir := range dirs {
		name := filepath.Base(dir)
		t.Run(name, func(t *testing.T) {
			prof, err := emulation.LoadEmbedded(name)
			if err != nil {
				t.Fatalf("embedded profile %s: %v", name, err)
			}
			f, err := os.Open(filepath.Join(dir, RawFile)) //nolint:gosec // repository fixtures
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = f.Close() }()
			recs, err := ReadRecords(f)
			if err != nil {
				t.Fatal(err)
			}
			mb, err := os.ReadFile(filepath.Join(dir, ManifestFile)) //nolint:gosec // repository fixtures
			if err != nil {
				t.Fatal(err)
			}
			var man Manifest
			if err := json.Unmarshal(mb, &man); err != nil {
				t.Fatal(err)
			}
			opts := DiffOptions{URLData: "/announce"}
			// The profile deduced from the capture (same client version) replays the capture without any difference.
			if pb, err := os.ReadFile(filepath.Join(dir, "captured-profile.json")); err == nil { //nolint:gosec // repository fixtures
				cp, err := emulation.Parse(pb)
				if err != nil {
					t.Fatalf("captured-profile.json : %v", err)
				}
				// udp.key: the key alphabet deduced from a handful of UDP announces is too narrow to be checked.
				replay(t, cp, recs, man, opts, []string{"udp.key"}, map[string]bool{})
			}
			known := knownDiffs(t, dir)
			seen := map[string]bool{}
			nHTTP, nUDP := replay(t, prof, recs, man, opts, known, seen)
			if nHTTP == 0 {
				t.Error("no HTTP announce in the capture")
			}
			for _, k := range known {
				if !seen[k] {
					t.Errorf("expected difference %q never observed: remove the line from known-diffs.txt", k)
				}
			}
			t.Logf("%d HTTP announces, %d UDP, known differences: %v", nHTTP, nUDP, known)
		})
	}
}

func knownDiffs(t *testing.T, dir string) []string {
	t.Helper()
	f, err := os.Open(filepath.Join(dir, "known-diffs.txt")) //nolint:gosec // repository fixtures
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if l := strings.TrimSpace(sc.Text()); l != "" && !strings.HasPrefix(l, "#") {
			out = append(out, l)
		}
	}
	return out
}

// replay replays the records against prof and returns the number of HTTP and UDP announces;
// differences outside known are errors, those seen are noted in seen.
func replay(t *testing.T, prof *emulation.Profile, recs []Record, man Manifest, opts DiffOptions, known []string, seen map[string]bool) (nHTTP, nUDP int) {
	t.Helper()
	for i, r := range recs {
		o := opts
		var ms []Mismatch
		switch r.Transport {
		case TransportHTTP:
			nHTTP++
			h, err := parseHTTPObs(r)
			if err != nil {
				t.Fatal(err)
			}
			o.Private = man.PrivateFunc()(h.obs.ih)
			ms, err = Diff(prof, r, o)
			if err != nil {
				t.Fatalf("record %d : %v", i, err)
			}
		case TransportUDP:
			nUDP++
			a, _ := r.UDPAnnounce()
			o.Private = man.PrivateFunc()(a.InfoHash)
			var err error
			ms, err = DiffUDP(prof, r, o)
			if err != nil {
				t.Fatalf("record %d : %v", i, err)
			}
		}
		for _, m := range ms {
			seen[m.Field] = true
			if !slices.Contains(known, m.Field) {
				t.Errorf("%s, record %d (%s): unexpected difference %s", prof.Name, i, r.Transport, m)
			}
		}
	}
	return nHTTP, nUDP
}
