package datadir

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"seedmirage/internal/emulation"
)

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // test: path under t.TempDir()
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func manifest(t *testing.T, dir string) map[string]string {
	t.Helper()
	m := map[string]string{}
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(dir, EmbeddedManifest))), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestInstallEmbeddedProfilesFresh(t *testing.T) {
	dir := t.TempDir()
	if err := InstallEmbeddedProfiles(dir); err != nil {
		t.Fatal(err)
	}
	m := manifest(t, dir)
	names := emulation.EmbeddedNames()
	if len(names) < 5 || len(m) != len(names) {
		t.Fatalf("%d profiles, manifest of %d entries", len(names), len(m))
	}
	for _, n := range names {
		want, err := emulation.EmbeddedData(n)
		if err != nil {
			t.Fatal(err)
		}
		got := readFile(t, filepath.Join(dir, n+".json"))
		if got != string(want) {
			t.Errorf("%s: installed content differs from the embedded one", n)
		}
		if m[n+".json"] != hashHex(want) {
			t.Errorf("%s: wrong manifest hash", n)
		}
		// The installed file is a valid profile.
		if _, err := emulation.Parse([]byte(got)); err != nil {
			t.Errorf("%s : %v", n, err)
		}
	}
	// No leftover temporary file.
	ents, _ := os.ReadDir(dir)
	if len(ents) != len(names)+1 {
		t.Errorf("%d files in clients/, expected %d", len(ents), len(names)+1)
	}
}

func TestInstallIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	if err := InstallEmbeddedProfiles(dir); err != nil {
		t.Fatal(err)
	}
	mpath := filepath.Join(dir, EmbeddedManifest)
	before, err := os.Stat(mpath)
	if err != nil {
		t.Fatal(err)
	}
	if err := InstallEmbeddedProfiles(dir); err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(mpath)
	if !after.ModTime().Equal(before.ModTime()) {
		t.Error("manifest rewritten without change")
	}
}

// Profile installed by a previous version and not modified: updated.
func TestInstallUpdatesUnmodifiedProfile(t *testing.T) {
	dir := t.TempDir()
	v1 := []byte(`{"v":1}`)
	v2 := []byte(`{"v":2}`)
	if err := installProfiles(dir, map[string][]byte{"a.json": v1}); err != nil {
		t.Fatal(err)
	}
	if err := installProfiles(dir, map[string][]byte{"a.json": v2}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(dir, "a.json")); got != string(v2) {
		t.Errorf("unmodified profile not updated: %s", got)
	}
	if manifest(t, dir)["a.json"] != hashHex(v2) {
		t.Error("manifest not updated")
	}
}

// Profile modified by the user: never overwritten, neither now nor later.
func TestInstallKeepsUserModifiedProfile(t *testing.T) {
	dir := t.TempDir()
	v1, v2, v3 := []byte(`{"v":1}`), []byte(`{"v":2}`), []byte(`{"v":3}`)
	if err := installProfiles(dir, map[string][]byte{"a.json": v1, "b.json": v1}); err != nil {
		t.Fatal(err)
	}
	mine := []byte(`{"v":"mine"}`)
	if err := os.WriteFile(filepath.Join(dir, "a.json"), mine, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, v := range [][]byte{v2, v3} {
		if err := installProfiles(dir, map[string][]byte{"a.json": v, "b.json": v}); err != nil {
			t.Fatal(err)
		}
		if got := readFile(t, filepath.Join(dir, "a.json")); got != string(mine) {
			t.Fatalf("modified profile overwritten: %s", got)
		}
		// The neighboring unmodified profile keeps being updated.
		if got := readFile(t, filepath.Join(dir, "b.json")); got != string(v) {
			t.Fatalf("unmodified profile not updated: %s", got)
		}
	}
}

// A file of the same name that we did not install (no manifest entry) is never overwritten.
func TestInstallKeepsForeignFile(t *testing.T) {
	dir := t.TempDir()
	mine := []byte(`{"v":"mine"}`)
	if err := os.WriteFile(filepath.Join(dir, "a.json"), mine, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := installProfiles(dir, map[string][]byte{"a.json": []byte(`{"v":1}`)}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(dir, "a.json")); got != string(mine) {
		t.Errorf("foreign file overwritten: %s", got)
	}
	if _, ok := manifest(t, dir)["a.json"]; ok {
		t.Error("foreign file recorded in the manifest")
	}
}

// An unreadable manifest is ignored: nothing is overwritten, everything missing is copied.
func TestInstallCorruptManifest(t *testing.T) {
	dir := t.TempDir()
	if err := installProfiles(dir, map[string][]byte{"a.json": []byte(`{"v":1}`)}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, EmbeddedManifest), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := installProfiles(dir, map[string][]byte{"a.json": []byte(`{"v":2}`), "b.json": []byte(`{"v":2}`)}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(dir, "a.json")); got != `{"v":1}` {
		t.Errorf("a.json overwritten: %s", got)
	}
	if got := readFile(t, filepath.Join(dir, "b.json")); got != `{"v":2}` {
		t.Errorf("b.json not installed: %s", got)
	}
}

// A profile that is no longer embedded leaves the manifest but its file remains.
func TestInstallDropsRemovedProfileFromManifest(t *testing.T) {
	dir := t.TempDir()
	if err := installProfiles(dir, map[string][]byte{"a.json": []byte("1"), "gone.json": []byte("1")}); err != nil {
		t.Fatal(err)
	}
	if err := installProfiles(dir, map[string][]byte{"a.json": []byte("1")}); err != nil {
		t.Fatal(err)
	}
	if _, ok := manifest(t, dir)["gone.json"]; ok {
		t.Error("stale entry kept")
	}
	if _, err := os.Stat(filepath.Join(dir, "gone.json")); err != nil {
		t.Errorf("file deleted: %v", err)
	}
}

// Ensure installs the embedded profiles into clients/ and the config points to the most recent qBittorrent.
func TestEnsureInstallsProfilesAndDefaultProfile(t *testing.T) {
	root := filepath.Join(t.TempDir(), "data")
	l, err := Ensure(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range emulation.EmbeddedNames() {
		if _, err := os.Stat(filepath.Join(l.Clients, n+".json")); err != nil {
			t.Errorf("%s not installed: %v", n, err)
		}
	}
	latest, err := emulation.LatestEmbedded("qbittorrent")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(l.Clients, latest+".json")); err != nil {
		t.Errorf("default profile %s missing from clients/: %v", latest, err)
	}
	if got := readFile(t, l.Config); !strings.Contains(got, `"profile": "`+latest+`"`) {
		t.Errorf("config.json : %s", got)
	}
}
