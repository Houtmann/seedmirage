package engine

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"seedmirage/internal/emulation"
)

// ProfileChoice is a profile selectable in the configuration.
type ProfileChoice struct {
	Name    string // value of Config.Profile
	Family  string
	Version string
	// Released: release date (YYYY-MM-DD), Source: manual | capture.
	Released string
	Source   string
	// Newest: most recent version of its family among the offered profiles.
	Newest bool
}

// ProfileChoices lists the usable profiles: those of the clients/ directory then
// the embedded ones absent from that directory. Sorted by family, then from newest
// to oldest. An unreadable or invalid file is ignored.
func (e *Engine) ProfileChoices() []ProfileChoice {
	seen := map[string]bool{}
	var out []ProfileChoice
	add := func(p *emulation.Profile) {
		if p == nil || seen[p.Name] {
			return
		}
		seen[p.Name] = true
		out = append(out, ProfileChoice{Name: p.Name, Family: p.Family, Version: p.Version, Released: p.Released, Source: p.Source})
	}
	if e.clientsDir != "" {
		files, _ := filepath.Glob(filepath.Join(e.clientsDir, "*.json"))
		for _, f := range files {
			name := strings.TrimSuffix(filepath.Base(f), ".json")
			data, err := os.ReadFile(f) //nolint:gosec // files of the clients/ directory
			if err != nil {
				continue
			}
			if p, err := emulation.Parse(data); err == nil && p.Name == name {
				add(p)
			}
		}
	}
	for _, name := range emulation.EmbeddedNames() {
		if p, err := emulation.LoadEmbedded(name); err == nil {
			add(p)
		}
	}
	slices.SortFunc(out, func(a, b ProfileChoice) int {
		if c := strings.Compare(a.Family, b.Family); c != 0 {
			return c
		}
		return emulation.CompareVersions(b.Version, a.Version)
	})
	for i := range out {
		// Sorted from newest to oldest within each family.
		out[i].Newest = i == 0 || out[i-1].Family != out[i].Family
	}
	return out
}
