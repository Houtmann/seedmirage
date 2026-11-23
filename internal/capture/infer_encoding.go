package capture

import (
	"fmt"
	"slices"
	"strings"

	"seedmirage/internal/emulation"
)

// encEvidence is what a set of raw values (already seen in the
// query) says about the client's percent-encoding.
type encEvidence struct {
	raw        map[byte]bool // non-alphanumeric bytes seen as is
	encoded    map[byte]bool // non-alphanumeric bytes seen as %XX
	encAlnum   map[byte]bool // alphanumerics seen as %XX (not representable)
	upper      bool          // an A-F hexadecimal digit seen in a %XX
	lower      bool          // an a-f hexadecimal digit seen in a %XX
	samples    int
	malformed  bool
	rawInvalid map[byte]bool // raw bytes impossible in a URL (space, >= 0x7F, control)
}

func newEvidence() *encEvidence {
	return &encEvidence{
		raw: map[byte]bool{}, encoded: map[byte]bool{}, encAlnum: map[byte]bool{},
		rawInvalid: map[byte]bool{},
	}
}

func isAlnumByte(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

// add analyzes a raw value (as received).
func (e *encEvidence) add(rawValue string) {
	e.samples++
	for i := 0; i < len(rawValue); i++ {
		c := rawValue[i]
		if c == '%' {
			if i+2 >= len(rawValue) || !isHex(rawValue[i+1]) || !isHex(rawValue[i+2]) {
				e.malformed = true
				continue
			}
			b := unhex(rawValue[i+1])<<4 | unhex(rawValue[i+2])
			for _, h := range rawValue[i+1 : i+3] {
				switch {
				case h >= 'A' && h <= 'F':
					e.upper = true
				case h >= 'a' && h <= 'f':
					e.lower = true
				}
			}
			if isAlnumByte(b) {
				e.encAlnum[b] = true
			} else {
				e.encoded[b] = true
			}
			i += 2
			continue
		}
		switch {
		case isAlnumByte(c):
		case c <= 0x20 || c >= 0x7F:
			e.rawInvalid[c] = true
		default:
			e.raw[c] = true
		}
	}
}

// compatible: the two sets of evidence can come from the same encoder.
func (e *encEvidence) compatible(o *encEvidence) bool {
	for b := range e.raw {
		if o.encoded[b] {
			return false
		}
	}
	for b := range e.encoded {
		if o.raw[b] {
			return false
		}
	}
	if (e.upper && o.lower) || (e.lower && o.upper) {
		return false
	}
	return true
}

func (e *encEvidence) merge(o *encEvidence) {
	for b := range o.raw {
		e.raw[b] = true
	}
	for b := range o.encoded {
		e.encoded[b] = true
	}
	for b := range o.encAlnum {
		e.encAlnum[b] = true
	}
	for b := range o.rawInvalid {
		e.rawInvalid[b] = true
	}
	e.upper = e.upper || o.upper
	e.lower = e.lower || o.lower
	e.samples += o.samples
	e.malformed = e.malformed || o.malformed
}

// selfConsistent: a same byte seen both raw and encoded, or both
// hexadecimal cases, in a same parameter.
func (e *encEvidence) selfConsistent() bool { return e.compatible(e) }

// encoding converts the evidence into the profile's "encoding" block, and lists the
// printable non-alphanumeric ASCII bytes never observed (neither raw nor
// encoded): the profile encodes them by default, which the capture did not prove.
func (e *encEvidence) encoding() (enc emulation.Encoding, hexKnown bool, unseen []byte) {
	keep := make([]byte, 0, len(e.raw))
	for b := range e.raw {
		keep = append(keep, b)
	}
	slices.Sort(keep)
	enc.Keep = string(keep)
	enc.Hex = "upper"
	switch {
	case e.lower && !e.upper:
		enc.Hex = "lower"
		hexKnown = true
	case e.upper:
		hexKnown = true
	}
	for b := byte(0x21); b < 0x7F; b++ {
		if isAlnumByte(b) || b == '%' {
			continue
		}
		if !e.raw[b] && !e.encoded[b] {
			unseen = append(unseen, b)
		}
	}
	return enc, hexKnown, unseen
}

func bytesList(bs []byte) string {
	var sb strings.Builder
	for i, b := range bs {
		if i > 0 {
			sb.WriteByte(' ')
		}
		fmt.Fprintf(&sb, "%q", string(rune(b)))
	}
	return sb.String()
}
