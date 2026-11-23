package tracker

import (
	"net/url"
	"regexp"
	"strings"
)

const redacted = "REDACTED"

// minSecretSegment: length from which an alphanumeric path segment
// is considered a passkey.
const minSecretSegment = 16

var secretParams = map[string]bool{
	"passkey": true, "pk": true, "key": true, "authkey": true, "torrent_pass": true,
}

// RedactURL returns the URL without secrets, for logs and errors: userinfo
// password (removed), alphanumeric path segments of 16
// characters or more, values of the passkey, pk, key, authkey and
// torrent_pass parameters.
func RedactURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	var b strings.Builder
	if u.Scheme != "" {
		b.WriteString(u.Scheme)
		b.WriteString("://")
	}
	b.WriteString(u.Host)
	b.WriteString(redactPath(u.EscapedPath()))
	if u.RawQuery != "" {
		b.WriteByte('?')
		b.WriteString(redactQuery(u.RawQuery))
	}
	return b.String()
}

func redactPath(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		if len(s) >= minSecretSegment && isAlnum(s) {
			segs[i] = redacted
		}
	}
	return strings.Join(segs, "/")
}

func redactQuery(q string) string {
	parts := strings.Split(q, "&")
	for i, kv := range parts {
		name, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if dn, err := url.QueryUnescape(name); err == nil {
			name = dn
		}
		if secretParams[strings.ToLower(name)] {
			parts[i] = kv[:strings.IndexByte(kv, '=')+1] + redacted
		}
	}
	return strings.Join(parts, "&")
}

var (
	urlInText    = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://[^\s"'<>]+`)
	secretKV     = regexp.MustCompile(`(?i)\b(passkey|pk|key|authkey|torrent_pass|token)=[^&\s"'<>,;]+`)
	secretSegRaw = regexp.MustCompile(`/[A-Za-z0-9]{16,}`)
)

// RedactText masks the secrets of free text (error message, log
// line): URLs are rewritten by RedactURL, then any
// passkey/pk/key/authkey/torrent_pass/token=… parameter and any alphanumeric
// path segment of 16 characters or more ("/announce/<key>", even without a
// scheme) is replaced by REDACTED.
func RedactText(s string) string {
	s = urlInText.ReplaceAllStringFunc(s, func(m string) string {
		u, err := url.Parse(m)
		if err != nil || u.Host == "" {
			return "[url]"
		}
		return RedactURL(u)
	})
	s = secretKV.ReplaceAllString(s, "${1}="+redacted)
	return secretSegRaw.ReplaceAllString(s, "/"+redacted)
}

func isAlnum(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return true
}
