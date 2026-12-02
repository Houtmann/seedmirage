package emulation

import (
	"embed"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"
)

//go:embed profiles/*.json
var embedded embed.FS

// embeddedEntry associates an embedded profile name with its family and version.
type embeddedEntry struct {
	name, family, version string
}

// embeddedSorted returns the embedded profiles sorted by family then by
// ascending semantic version. The family and version come from the profile
// itself (read and validated), not from the file name.
func embeddedSorted() ([]embeddedEntry, error) {
	ents, err := fs.ReadDir(embedded, "profiles")
	if err != nil {
		return nil, fmt.Errorf("embedded profiles: %w", err)
	}
	out := make([]embeddedEntry, 0, len(ents))
	for _, e := range ents {
		name := strings.TrimSuffix(e.Name(), ".json")
		p, err := LoadEmbedded(name)
		if err != nil {
			return nil, err
		}
		out = append(out, embeddedEntry{name: name, family: p.Family, version: p.Version})
	}
	slices.SortFunc(out, func(a, b embeddedEntry) int {
		if c := strings.Compare(a.family, b.family); c != 0 {
			return c
		}
		return CompareVersions(a.version, b.version)
	})
	return out, nil
}

// EmbeddedNames returns the names of the embedded profiles, sorted by family then
// by semantic version ("4.10.0" after "4.9.0"). On a read error
// (impossible as long as the tests pass), the list is empty.
func EmbeddedNames() []string {
	ents, err := embeddedSorted()
	if err != nil {
		return nil
	}
	names := make([]string, len(ents))
	for i, e := range ents {
		names[i] = e.name
	}
	return names
}

// LatestEmbedded returns the name of the most recent embedded profile (highest
// semantic version) of a family.
func LatestEmbedded(family string) (string, error) {
	ents, err := embeddedSorted()
	if err != nil {
		return "", err
	}
	for i := len(ents) - 1; i >= 0; i-- {
		if ents[i].family == family {
			return ents[i].name, nil
		}
	}
	return "", fmt.Errorf("no embedded profile for family %q", family)
}

// EmbeddedData returns the raw JSON content of an embedded profile (to
// install it as is in the clients/ folder).
func EmbeddedData(name string) ([]byte, error) {
	data, err := embedded.ReadFile("profiles/" + name + ".json")
	if err != nil {
		return nil, fmt.Errorf("embedded profile %q: %w", name, err)
	}
	return data, nil
}

// LoadEmbedded loads and validates an embedded profile (e.g. "qbittorrent-5.3.1").
func LoadEmbedded(name string) (*Profile, error) {
	data, err := EmbeddedData(name)
	if err != nil {
		return nil, err
	}
	p, err := Parse(data)
	if err != nil {
		return nil, err
	}
	if p.Name != name {
		return nil, fmt.Errorf("embedded profile %q: name %q differs from the file", name, p.Name)
	}
	return p, nil
}

// CompareVersions compares two dotted versions ("4.9.0", "3.00",
// "0.16.28") component by component, numerically: "4.10.0" > "4.9.0"
// and "3.00" == "3.0". A numeric component is lower than a
// non-numeric one; two non-numeric components are compared
// as text; a shorter version is padded with zeros.
// Returns -1, 0 or 1.
func CompareVersions(a, b string) int {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := range max(len(as), len(bs)) {
		x, y := "0", "0"
		if i < len(as) {
			x = as[i]
		}
		if i < len(bs) {
			y = bs[i]
		}
		xn, xerr := strconv.ParseUint(x, 10, 64)
		yn, yerr := strconv.ParseUint(y, 10, 64)
		var c int
		switch {
		case xerr == nil && yerr == nil:
			c = compareUint(xn, yn)
		case xerr == nil:
			c = -1
		case yerr == nil:
			c = 1
		default:
			c = strings.Compare(x, y)
		}
		if c != 0 {
			return c
		}
	}
	return 0
}

func compareUint(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}
