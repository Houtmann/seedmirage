package capture

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"time"

	"seedmirage/internal/emulation"
)

// observation is an announce seen (HTTP or UDP) reduced to what concerns
// the client identity: torrent, event, peer_id (bytes) and key.
type observation struct {
	at     time.Time
	ih     [20]byte
	event  emulation.Event
	peerID []byte
	key    string
	hasKey bool
	udp    bool
}

// IdentityResult is what was deduced for the peer_id or the key.
type IdentityResult struct {
	// Prefix: literal bytes of the peer_id (empty for the key).
	Prefix []byte
	// Pattern: regexgen pattern of the random suffix (peer_id, without the checksum byte) or of the key.
	Pattern string
	// Checksum: "mod36" or "".
	Checksum string
	// Scope: deduced renewal scope (process, torrent, session).
	Scope string
	// ScopeConfidence: confidence in the scope alone; Confidence also takes
	// the prefix and the alphabet into account.
	ScopeConfidence Confidence
	Confidence      Confidence
	Samples         int
}

// scopeObs is a value (peer_id or key) seen for a torrent at a point in time.
type scopeObs struct {
	at    time.Time
	ih    [20]byte
	event emulation.Event
	value string
}

type start struct {
	at    time.Time
	ih    [20]byte
	value string
}

// waves groups session starts ("started" announce, or first
// announce seen for a torrent) into waves: two starts less than gap apart
// are in the same wave. A client restart makes a wave of all
// torrents; resuming a single torrent makes a wave of size 1.
func waves(starts []start, gap time.Duration) [][]start {
	var out [][]start
	for i, s := range starts {
		if i == 0 || s.at.Sub(starts[i-1].at) > gap {
			out = append(out, nil)
		}
		out[len(out)-1] = append(out[len(out)-1], s)
	}
	return out
}

// inferScope deduces the renewal scope of a value (peer_id or key)
// from how it changes between torrents, sessions and restarts.
//
//   - process: all the torrents of a same wave share the value;
//   - session: a torrent's value changes when it is stopped then restarted alone;
//   - torrent: it does not change on this isolated resume.
//
// Without an isolated resume in the capture, session cannot be ruled out: torrent
// is retained with medium or low confidence.
func inferScope(vs []scopeObs, gap time.Duration) (scope string, conf Confidence, note string) {
	type session struct{ value string }
	sessions := map[[20]byte][]*session{}
	var starts []start
	intra := false
	for _, o := range vs {
		ss := sessions[o.ih]
		if len(ss) == 0 || o.event == emulation.EventStarted {
			sessions[o.ih] = append(ss, &session{value: o.value})
			starts = append(starts, start{at: o.at, ih: o.ih, value: o.value})
			continue
		}
		if ss[len(ss)-1].value != o.value {
			intra = true
		}
	}
	if intra {
		return emulation.ScopeTorrent, ConfLow,
			"the value changes in the middle of an announce session: periodic or random renewal, not modeled (ttlHours to be filled in by hand)"
	}
	ws := waves(starts, gap)
	size := map[start]int{} // size of the wave of each start
	for _, w := range ws {
		for _, s := range w {
			size[s] = len(w)
		}
	}
	nT := len(sessions)

	multi, multiAllEqual := 0, true
	for _, w := range ws {
		if distinctIH(w) < 2 {
			continue
		}
		multi++
		for _, s := range w[1:] {
			if s.value != w[0].value {
				multiAllEqual = false
			}
		}
	}
	switch {
	case multi > 0 && multiAllEqual:
		return emulation.ScopeProcess, ConfHigh, ""
	case multi == 0 && nT >= 2:
		// Torrents added one by one: compare their first values.
		first := starts[0].value
		equal := true
		for _, s := range starts[1:] {
			if s.ih != starts[0].ih && s.value != first {
				equal = false
			}
		}
		if equal {
			return emulation.ScopeProcess, ConfMedium, "identical value for all torrents but no simultaneous announce observed"
		}
	}

	sessionEv, torrentEv, restartChanged := 0, 0, 0
	for ih, ss := range sessions {
		if len(ss) < 2 {
			continue
		}
		var mine []start
		for _, s := range starts {
			if s.ih == ih {
				mine = append(mine, s)
			}
		}
		for i := 1; i < len(mine) && i < len(ss); i++ {
			same := mine[i].value == mine[i-1].value
			isolated := size[mine[i]] == 1
			switch {
			case isolated && same:
				torrentEv++
			case isolated:
				sessionEv++
			case same:
				torrentEv++
			default:
				restartChanged++
			}
		}
	}
	switch {
	case sessionEv > 0 && torrentEv == 0:
		return emulation.ScopeSession, ConfHigh, ""
	case torrentEv > 0 && sessionEv == 0:
		return emulation.ScopeTorrent, ConfHigh, ""
	case sessionEv > 0:
		return emulation.ScopeTorrent, ConfLow, "contradictory behaviors between torrents (some renew on resume, others do not)"
	case restartChanged > 0:
		return emulation.ScopeTorrent, ConfMedium,
			"the value changes when the client restarts; without an isolated resume of a single torrent (pause then resume), the \"session\" scope cannot be ruled out"
	}
	return emulation.ScopeTorrent, ConfLow, "no torrent was started twice: torrent scope assumed, process and session not ruled out"
}

func distinctIH(w []start) int {
	seen := map[[20]byte]bool{}
	for _, s := range w {
		seen[s.ih] = true
	}
	return len(seen)
}

// classPattern writes the set of observed bytes as a regexgen class.
// An alphanumeric group (0-9, a-z, A-Z) observed in more than 75% is taken
// whole; otherwise only the bytes seen are listed (e.g. hexadecimal a-f). Any
// byte outside printable ASCII makes it take the whole \x00-\xff range.
func classPattern(set map[byte]bool) string {
	for b := range set {
		if b <= 0x20 || b >= 0x7F {
			return `[\x00-\xff]`
		}
	}
	full := map[byte]bool{}
	for b := range set {
		full[b] = true
	}
	for _, g := range [][2]byte{{'0', '9'}, {'a', 'z'}, {'A', 'Z'}} {
		seen, total := 0, int(g[1]-g[0])+1
		for b := g[0]; b <= g[1]; b++ {
			if set[b] {
				seen++
			}
		}
		if seen*4 >= total*3 {
			for b := g[0]; b <= g[1]; b++ {
				full[b] = true
			}
		}
	}
	bs := make([]byte, 0, len(full))
	for b := range full {
		bs = append(bs, b)
	}
	slices.Sort(bs)
	var sb strings.Builder
	sb.WriteByte('[')
	for i := 0; i < len(bs); {
		j := i
		for j+1 < len(bs) && bs[j+1] == bs[j]+1 {
			j++
		}
		if j-i >= 2 {
			sb.WriteString(classChar(bs[i]) + "-" + classChar(bs[j]))
		} else {
			for k := i; k <= j; k++ {
				sb.WriteString(classChar(bs[k]))
			}
		}
		i = j + 1
	}
	sb.WriteByte(']')
	return sb.String()
}

func classChar(b byte) string {
	switch b {
	case '\\', ']', '[', '^', '-':
		return `\` + string(rune(b))
	}
	return string(rune(b))
}

// confForAlphabet: confidence in the deduced alphabet, according to the number of bytes
// observed per distinct character.
func confForAlphabet(samples, distinct int) Confidence {
	switch {
	case distinct == 0:
		return ConfLow
	case samples >= 5*distinct:
		return ConfHigh
	case samples >= 2*distinct:
		return ConfMedium
	}
	return ConfLow
}

// azureusLike: "-XXnnnn-" over 8 bytes (the most widespread fingerprint convention).
func azureusLike(b []byte) bool {
	if len(b) < 8 || b[0] != '-' || b[7] != '-' {
		return false
	}
	for _, c := range b[1:7] {
		if !isAlnumByte(c) {
			return false
		}
	}
	return true
}

func commonPrefix(ids [][]byte) int {
	n := len(ids[0])
	for _, id := range ids[1:] {
		i := 0
		for i < n && i < len(id) && id[i] == ids[0][i] {
			i++
		}
		n = i
	}
	return n
}

const mod36Pool = "0123456789abcdefghijklmnopqrstuvwxyz"

// mod36Ok checks Transmission's checksum: the sum of the indices
// (in 0-9a-z) of all the suffix bytes, checksum byte included, is
// zero modulo 36.
func mod36Ok(suffix []byte) bool {
	total := 0
	for _, b := range suffix {
		i := strings.IndexByte(mod36Pool, b)
		if i < 0 {
			return false
		}
		total += i
	}
	return total%36 == 0
}

// inferPeerID deduces prefix, suffix pattern, checksum and scope.
func inferPeerID(obs []observation, gap time.Duration, add func(Finding)) (IdentityResult, error) {
	var res IdentityResult
	var ids [][]byte
	var vs []scopeObs
	for _, o := range obs {
		if len(o.peerID) != emulation.PeerIDLen {
			add(Finding{"peerId", ConfLow, fmt.Sprintf("peer_id of %d bytes ignored (20 expected)", len(o.peerID))})
			continue
		}
		vs = append(vs, scopeObs{o.at, o.ih, o.event, string(o.peerID)})
		if !slices.ContainsFunc(ids, func(x []byte) bool { return bytes.Equal(x, o.peerID) }) {
			ids = append(ids, o.peerID)
		}
	}
	if len(ids) == 0 {
		return res, fmt.Errorf("no 20-byte peer_id in the capture")
	}
	res.Samples = len(ids)

	plen := commonPrefix(ids)
	conf := ConfHigh
	switch {
	case azureusLike(ids[0]) && plen >= 8:
		if plen > 8 {
			add(Finding{"peerId.prefix", ConfMedium, fmt.Sprintf("common prefix of %d bytes, 8 kept (\"-XXnnnn-\" fingerprint); the rest is assumed random", plen)})
		}
		plen = 8
	case len(ids) < 3:
		conf = ConfLow
		add(Finding{"peerId.prefix", ConfLow, fmt.Sprintf("only %d distinct peer_id(s): the %d-byte prefix may contain randomness", len(ids), plen)})
	default:
		conf = ConfMedium
		add(Finding{"peerId.prefix", ConfMedium, fmt.Sprintf("no \"-XXnnnn-\" fingerprint: prefix = common part (%d bytes) of the %d peer_ids", plen, len(ids))})
	}
	res.Prefix = append([]byte(nil), ids[0][:plen]...)

	// mod36 checksum: true for all peer_ids and alphabet 0-9a-z.
	region := func(id []byte) []byte { return id[plen:] }
	res.Checksum = ""
	if len(ids) >= 2 && plen < emulation.PeerIDLen-1 {
		all := true
		for _, id := range ids {
			if !mod36Ok(region(id)) {
				all = false
				break
			}
		}
		if all {
			res.Checksum = emulation.ChecksumMod36
		}
	}
	set := map[byte]bool{}
	samples := 0
	for _, id := range ids {
		r := region(id)
		if res.Checksum != "" {
			r = r[:len(r)-1]
		}
		for _, b := range r {
			set[b] = true
			samples++
		}
	}
	n := emulation.PeerIDLen - plen
	if res.Checksum != "" {
		n--
	}
	if n <= 0 {
		return res, fmt.Errorf("peer_id entirely fixed (%d common bytes): nothing to draw", plen)
	}
	res.Pattern = fmt.Sprintf("%s{%d}", classPattern(set), n)
	aconf := confForAlphabet(samples, len(set))
	if strings.HasPrefix(res.Pattern, `[\x00-\xff]`) {
		aconf = confForAlphabet(samples, 256/4) // arbitrary bytes: hard to verify
	}
	conf = minConf(conf, aconf)
	if aconf != ConfHigh {
		add(Finding{"peerId.suffix", aconf, fmt.Sprintf("suffix alphabet deduced from %d bytes (%d distinct characters): %s; complete with more torrents if needed", samples, len(set), res.Pattern)})
	}

	var note string
	res.Scope, res.ScopeConfidence, note = inferScope(vs, gap)
	res.Confidence = minConf(res.ScopeConfidence, conf)
	if note != "" {
		add(Finding{"peerId.renewal", res.ScopeConfidence, note})
	}
	return res, nil
}

// inferKey deduces the pattern and scope of the key. hexCaseKnown = false when
// the values come from UDP (32-bit integer, unknown case).
func inferKey(obs []observation, gap time.Duration, hexCaseKnown bool, add func(Finding)) (IdentityResult, bool) {
	var vs []scopeObs
	var vals []string
	for _, o := range obs {
		if !o.hasKey {
			continue
		}
		vs = append(vs, scopeObs{o.at, o.ih, o.event, o.key})
		if !slices.Contains(vals, o.key) {
			vals = append(vals, o.key)
		}
	}
	if len(vs) == 0 {
		return IdentityResult{}, false
	}
	var res IdentityResult
	res.Samples = len(vals)
	minLen, maxLen := len(vals[0]), len(vals[0])
	set := map[byte]bool{}
	samples := 0
	for _, v := range vals {
		minLen, maxLen = min(minLen, len(v)), max(maxLen, len(v))
		for i := 0; i < len(v); i++ {
			set[v[i]] = true
			samples++
		}
	}
	length := fmt.Sprintf("{%d}", minLen)
	if minLen != maxLen {
		length = fmt.Sprintf("{%d,%d}", minLen, maxLen)
		add(Finding{"key", ConfMedium, fmt.Sprintf("variable key length (%d to %d)", minLen, maxLen)})
	}
	res.Pattern = classPattern(set) + length
	res.Confidence = confForAlphabet(samples, len(set))
	if !hexCaseKnown {
		res.Pattern = fmt.Sprintf("[0-9A-F]{%d}", minLen)
		res.Confidence = ConfLow
		add(Finding{"key.pattern", ConfLow, "key seen only over UDP (32-bit integer): hexadecimal case and alphabet not observable, [0-9A-F] assumed"})
	} else if res.Confidence != ConfHigh {
		add(Finding{"key.pattern", res.Confidence, fmt.Sprintf("key alphabet deduced from %d values: %s", len(vals), res.Pattern)})
	}
	var note string
	res.Scope, res.ScopeConfidence, note = inferScope(vs, gap)
	res.Confidence = minConf(res.Confidence, res.ScopeConfidence)
	if note != "" {
		add(Finding{"key.renewal", res.ScopeConfidence, note})
	}
	return res, true
}
