package emulation

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Levels of a Finding.
const (
	// LevelError: the profile is unusable or betrays the client.
	LevelError = "error"
	// LevelWarn: the profile is valid but atypical for its family.
	LevelWarn = "warn"
)

// Linter rule codes.
const (
	CodeParse          = "parse"            // unreadable JSON or unknown field
	CodeInvalid        = "invalid"          // Validate failure (validation rules)
	CodeHostHeader     = "host-header"      // Host header in the profile
	CodeDuplicateParam = "duplicate-param"  // duplicate query parameter
	CodeNoUserAgent    = "no-user-agent"    // no User-Agent header
	CodeUAVersion      = "ua-version"       // User-Agent without the profile version
	CodePeerIDPrefix   = "peerid-prefix"    // peer_id prefix inconsistent with the version
	CodeNumwant        = "numwant-atypical" // unusual numwant for the family
	CodeAcceptEncoding = "accept-encoding"  // unusual Accept-Encoding for the family
	CodeAcceptDecode   = "accept-decode"    // advertised coding the HTTP client cannot decode
	CodeOutdated       = "outdated"         // many more recent versions embedded
)

// MaxVersionsBehind is a profile is flagged "outdated" when at least this
// number of embedded profiles of the same family are more recent than it.
const MaxVersionsBehind = 2

// Finding is a linter finding.
type Finding struct {
	Level   string
	Code    string
	Message string
	// Field is the profile field at fault, "" when unknown.
	Field string
}

func (f Finding) String() string { return fmt.Sprintf("%s %s: %s", f.Level, f.Code, f.Message) }

// HasError reports whether any of the findings is an error.
func HasError(fs []Finding) bool {
	return slices.ContainsFunc(fs, func(f Finding) bool { return f.Level == LevelError })
}

// familyTraits describes what is known about a client family to judge the
// consistency of a profile. Unknown families (captures of clients not
// covered) only get the generic rules.
type familyTraits struct {
	// prefix computes the expected peer_id prefix for a version
	// (ok = false: the version cannot be computed, rule skipped).
	// nil: the prefix does not depend on the client version.
	prefix func(version string) (string, bool)
	// numwant: usual values none, started, completed, stopped.
	numwant [4]int
	// acceptEncoding: usual value of the header ("": the family does not send one).
	acceptEncoding string
}

var families = map[string]familyTraits{
	"qbittorrent":  {prefix: versionPrefix("-qB", "0-"), numwant: [4]int{200, 200, 200, 0}, acceptEncoding: "gzip"},
	"deluge":       {prefix: versionPrefix("-DE", "s-"), numwant: [4]int{200, 200, 200, 0}, acceptEncoding: "gzip"},
	"transmission": {prefix: versionPrefix("-TR", "0-"), numwant: [4]int{80, 80, 80, 0}, acceptEncoding: "deflate, gzip"},
	// rTorrent: the prefix is libtorrent's, not rTorrent's.
	"rtorrent": {numwant: [4]int{-1, -1, -1, -1}, acceptEncoding: "deflate, gzip"},
}

// versionPrefix builds the "<start><three digits><end>" computation: the first
// three components of the version, each on one digit ("3.00" → 3, 0,
// 0). A component outside 0-9 (Transmission 4.x switches to base 62 past 9)
// makes the computation impossible.
func versionPrefix(start, end string) func(string) (string, bool) {
	return func(version string) (string, bool) {
		parts := strings.Split(version, ".")
		var sb strings.Builder
		sb.WriteString(start)
		for i := range 3 {
			d := 0
			if i < len(parts) {
				v, err := strconv.Atoi(parts[i])
				if err != nil || v < 0 || v > 9 {
					return "", false
				}
				d = v
			}
			sb.WriteByte(byte('0' + d))
		}
		sb.WriteString(end)
		return sb.String(), true
	}
}

// LintData decodes a JSON profile (unknown fields rejected) and passes it to Lint.
// Unreadable JSON gives a single "parse" finding.
func LintData(data []byte) []Finding {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var p Profile
	if err := dec.Decode(&p); err != nil {
		f := Finding{Level: LevelError, Code: CodeParse, Message: err.Error()}
		var te *json.UnmarshalTypeError
		if errors.As(err, &te) {
			f.Field = te.Field
		}
		return []Finding{f}
	}
	return Lint(&p)
}

// Lint checks a profile: Validate rules, then consistency with what
// is known of its family. Errors make the profile unusable or
// distinguishable from the real client; warnings flag a valid
// but atypical profile.
func Lint(p *Profile) []Finding {
	if p == nil {
		return []Finding{{Level: LevelError, Code: CodeInvalid, Message: "nil profile"}}
	}
	var out []Finding
	add := func(level, code, format string, a ...any) {
		out = append(out, Finding{Level: level, Code: code, Message: fmt.Sprintf(format, a...)})
	}

	// Targeted rules first: they give a precise code; Validate then
	// does not report the same defect a second time.
	specific := false
	seenParam := map[string]bool{}
	for _, q := range p.Query {
		if seenParam[q.Name] {
			add(LevelError, CodeDuplicateParam, "duplicate query parameter %q", q.Name)
			out[len(out)-1].Field = "query"
			specific = true
		}
		seenParam[q.Name] = true
	}
	for _, h := range p.Headers {
		if strings.EqualFold(h.Name, "host") && h.Value != HostPlaceholder {
			add(LevelError, CodeHostHeader, "the Host header is added by the HTTP client: only the entry with value %q (position of Host) is allowed in the profile", HostPlaceholder)
			out[len(out)-1].Field = "headers"
			specific = true
		}
	}
	if !specific {
		if err := p.Validate(); err != nil {
			add(LevelError, CodeInvalid, "%v", err)
			var fe *FieldError
			if errors.As(err, &fe) {
				out[len(out)-1].Field = fe.Field
			}
		}
	}

	traits, known := families[p.Family]

	ua, hasUA := headerValue(p.Headers, "User-Agent")
	switch {
	case !hasUA:
		add(LevelWarn, CodeNoUserAgent, "no User-Agent header")
	case p.Version != "" && !strings.Contains(ua, p.Version):
		add(LevelError, CodeUAVersion, "User-Agent %q does not contain the profile version %q", ua, p.Version)
		out[len(out)-1].Field = "headers.User-Agent"
	}

	if known && traits.prefix != nil {
		if want, ok := traits.prefix(p.Version); ok {
			if got, ok := peerIDPrefix(p.PeerID); ok && !strings.HasPrefix(got, want) {
				add(LevelError, CodePeerIDPrefix, "peer_id prefix %q: %q expected for %s %s", got, want, p.Family, p.Version)
				out[len(out)-1].Field = "peerId"
			}
		}
	}

	if known {
		var got [4]int
		complete := true
		for i, k := range numwantKeys {
			v, ok := p.Numwant[k]
			if !ok {
				complete = false
			}
			got[i] = v
		}
		if complete && got != traits.numwant {
			add(LevelWarn, CodeNumwant, "numwant %v (none, started, completed, stopped): %v usual for %s", got, traits.numwant, p.Family)
		}
	}

	if ae, has := headerValue(p.Headers, "Accept-Encoding"); has {
		for _, c := range strings.Split(ae, ",") {
			c, _, _ = strings.Cut(c, ";")
			c = strings.ToLower(strings.TrimSpace(c))
			if c != "" && c != "gzip" && c != "deflate" && c != "identity" {
				add(LevelWarn, CodeAcceptDecode, "Accept-Encoding advertises %q, which the HTTP client cannot decode", c)
			}
		}
		if known && ae != traits.acceptEncoding {
			if traits.acceptEncoding == "" {
				add(LevelWarn, CodeAcceptEncoding, "Accept-Encoding %q advertised although %s does not send one", ae, p.Family)
			} else {
				add(LevelWarn, CodeAcceptEncoding, "Accept-Encoding %q: %q usual for %s", ae, traits.acceptEncoding, p.Family)
			}
		}
	} else if known && traits.acceptEncoding != "" {
		add(LevelWarn, CodeAcceptEncoding, "Accept-Encoding absent: %q usual for %s", traits.acceptEncoding, p.Family)
	}

	if n := newerEmbedded(p); n >= MaxVersionsBehind {
		add(LevelWarn, CodeOutdated, "%d more recent versions of %s are embedded", n, p.Family)
	}
	return out
}

func headerValue(hs []Header, name string) (string, bool) {
	for _, h := range hs {
		if strings.EqualFold(h.Name, name) {
			return h.Value, true
		}
	}
	return "", false
}

// peerIDPrefix returns the literal peer_id prefix (text or hexadecimal).
func peerIDPrefix(s PeerIDSpec) (string, bool) {
	if s.PrefixHex != "" {
		b, err := hex.DecodeString(s.PrefixHex)
		return string(b), err == nil
	}
	return s.Prefix, true
}

// newerEmbedded counts the embedded profiles of the same family whose
// version is strictly greater than that of p.
func newerEmbedded(p *Profile) int {
	ents, err := embeddedSorted()
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range ents {
		if e.family == p.Family && CompareVersions(e.version, p.Version) > 0 {
			n++
		}
	}
	return n
}
