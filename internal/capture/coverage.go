package capture

import (
	"fmt"
	"strings"
)

// coverage reports the hard bytes (HardBytes) absent from the captured
// info_hash values: their encoding is then not proved by the capture.
func coverage(obs []observation, add func(Finding)) {
	seen := map[byte]bool{}
	torrents := map[[20]byte]bool{}
	for _, o := range obs {
		torrents[o.ih] = true
		for _, b := range o.ih {
			seen[b] = true
		}
	}
	var missing []byte
	for _, b := range HardBytes {
		if !seen[b] {
			missing = append(missing, b)
		}
	}
	if len(missing) == 0 {
		add(Finding{"coverage.info_hash", ConfHigh, fmt.Sprintf("all %d hard bytes are present in the %d captured info_hash values", len(HardBytes), len(torrents))})
		return
	}
	add(Finding{"coverage.info_hash", ConfMedium, fmt.Sprintf("hard bytes absent from the %d captured info_hash values (encoding not proved for them): %s", len(torrents), hexList(missing))})
}

func hexList(bs []byte) string {
	parts := make([]string, len(bs))
	for i, b := range bs {
		parts[i] = fmt.Sprintf("0x%02X", b)
	}
	return strings.Join(parts, " ")
}
