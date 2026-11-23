package emulation

import (
	"fmt"
	"strings"
)

// Encode percent-encodes b byte by byte (never through a UTF-8
// string): only [0-9A-Za-z] and the bytes of enc.Keep are left as is,
// everything else becomes %XX with the profile's hexadecimal case.
func Encode(b []byte, enc Encoding) string {
	digits := "0123456789ABCDEF"
	if enc.Hex == "lower" {
		digits = "0123456789abcdef"
	}
	out := make([]byte, 0, len(b)*3)
	for _, c := range b {
		if isAlnum(c) || strings.IndexByte(enc.Keep, c) >= 0 {
			out = append(out, c)
			continue
		}
		out = append(out, '%', digits[c>>4], digits[c&0x0F])
	}
	return string(out)
}

// part is a template fragment: literal or variable.
type part struct {
	literal  string
	variable string // non-empty: variable "{name}"
	raw      bool   // "{name:raw}": inserted without encoding
}

type template []part

// parseTemplate splits "text{var}text{var:raw}". Braces cannot be
// escaped: a literal contains none.
func parseTemplate(s string) (template, error) {
	var t template
	for s != "" {
		i := strings.IndexAny(s, "{}")
		if i < 0 {
			t = append(t, part{literal: s})
			break
		}
		if s[i] == '}' {
			return nil, fmt.Errorf("template %q: \"}\" without \"{\"", s)
		}
		if i > 0 {
			t = append(t, part{literal: s[:i]})
		}
		j := strings.IndexByte(s[i:], '}')
		if j < 0 {
			return nil, fmt.Errorf("template %q: unclosed \"{\"", s)
		}
		name := s[i+1 : i+j]
		p := part{variable: name}
		if n, mod, ok := strings.Cut(name, ":"); ok {
			if mod != "raw" {
				return nil, fmt.Errorf("template %q: unknown modifier %q", s, mod)
			}
			p.variable, p.raw = n, true
		}
		if p.variable == "" || strings.ContainsAny(p.variable, "{") {
			return nil, fmt.Errorf("template %q: invalid variable name", s)
		}
		t = append(t, p)
		s = s[i+j+1:]
	}
	return t, nil
}
