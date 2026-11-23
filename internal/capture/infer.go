package capture

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"seedmirage/internal/emulation"
)

// Confidence is the confidence level of a deduction.
type Confidence string

// Confidence levels.
const (
	ConfHigh   Confidence = "high"
	ConfMedium Confidence = "medium"
	ConfLow    Confidence = "low"
)

func (c Confidence) rank() int {
	switch c {
	case ConfHigh:
		return 2
	case ConfMedium:
		return 1
	}
	return 0
}

func minConf(a, b Confidence) Confidence {
	if b.rank() < a.rank() {
		return b
	}
	return a
}

// Finding is a deduction or an uncertainty, with its confidence. Findings
// with "high" confidence are confirmations; "medium" and "low"
// are the uncertainties of the report.
type Finding struct {
	Field      string
	Confidence Confidence
	Message    string
}

// Options configures the inference.
type Options struct {
	// Released: YYYY-MM-DD date written into the profile (default: date of the last record).
	Released string
	// Private says whether the torrent of an info_hash carries the "private" flag
	// (capture manifest). nil: the public-torrent omission rule is not deduced.
	Private func([20]byte) bool
	// WaveGap separates two waves of starts (default 30 s).
	WaveGap time.Duration
	// References: additional https URLs (client source) added to the profile.
	References []string
}

// Result is the result of an inference.
type Result struct {
	// Profile is nil when the capture contains no HTTP request.
	Profile  *emulation.Profile
	PeerID   IdentityResult
	Key      IdentityResult
	HasKey   bool
	Findings []Finding
	udpPkts  []UDPAnnounce // observed UDP announces (BEP 41 options)
	// Lint: findings of emulation.Lint on the deduced profile.
	Lint         []emulation.Finding
	HTTPRequests int
	UDPAnnounces int
}

// ErrNoAnnounce is the capture contains no usable announce.
var ErrNoAnnounce = errors.New("capture: no usable announce")

type httpObs struct {
	rec    Record
	req    HTTPRequest
	params []QueryParam
	obs    observation
}

func eventFromName(s string) (emulation.Event, bool) {
	switch s {
	case "":
		return emulation.EventNone, true
	case "started":
		return emulation.EventStarted, true
	case "stopped":
		return emulation.EventStopped, true
	case "completed":
		return emulation.EventCompleted, true
	}
	return emulation.EventNone, false
}

func numwantKey(e emulation.Event) string {
	if e == emulation.EventNone {
		return "none"
	}
	return e.String()
}

func parseHTTPObs(r Record) (httpObs, error) {
	req, err := r.HTTP()
	if err != nil {
		return httpObs{}, err
	}
	h := httpObs{rec: r, req: req, params: req.Params()}
	rawIH, ok := req.Param("info_hash")
	if !ok {
		return h, errors.New("no info_hash parameter")
	}
	ih, _ := PercentDecode(rawIH)
	if len(ih) != 20 {
		return h, fmt.Errorf("info_hash of %d bytes", len(ih))
	}
	rawPID, ok := req.Param("peer_id")
	if !ok {
		return h, errors.New("no peer_id parameter")
	}
	pid, _ := PercentDecode(rawPID)
	evName, _ := req.Param("event")
	ev, ok := eventFromName(evName)
	if !ok {
		return h, fmt.Errorf("unknown event %q", evName)
	}
	h.obs = observation{at: r.Time, event: ev, peerID: pid}
	copy(h.obs.ih[:], ih)
	if rawKey, ok := req.Param("key"); ok {
		k, _ := PercentDecode(rawKey)
		h.obs.key, h.obs.hasKey = string(k), true
	}
	return h, nil
}

// udpEvent converts the BEP 15 event (0 none, 1 completed, 2 started, 3 stopped).
func udpEvent(e uint32) emulation.Event {
	switch e {
	case 1:
		return emulation.EventCompleted
	case 2:
		return emulation.EventStarted
	case 3:
		return emulation.EventStopped
	}
	return emulation.EventNone
}

// Infer deduces a profile from the records (in order of reception). The
// result is usable even when the error is non-nil (partial report).
func Infer(recs []Record, opts Options) (*Result, error) {
	if opts.WaveGap <= 0 {
		opts.WaveGap = 30 * time.Second
	}
	res := &Result{}
	add := func(f Finding) { res.Findings = append(res.Findings, f) }

	var https []httpObs
	var all, udpObs []observation
	var udpPkts []UDPAnnounce
	for _, r := range recs {
		switch r.Transport {
		case TransportHTTP:
			h, err := parseHTTPObs(r)
			if err != nil {
				add(Finding{"http", ConfLow, "request ignored: " + err.Error()})
				continue
			}
			https = append(https, h)
			all = append(all, h.obs)
		case TransportUDP:
			a, ok := r.UDPAnnounce()
			if !ok {
				continue
			}
			o := observation{
				at: r.Time, ih: a.InfoHash, event: udpEvent(a.Event), udp: true,
				peerID: append([]byte(nil), a.PeerID[:]...),
				key:    fmt.Sprintf("%08X", a.Key), hasKey: true,
			}
			udpObs = append(udpObs, o)
			udpPkts = append(udpPkts, a)
			all = append(all, o)
		}
	}
	res.HTTPRequests, res.UDPAnnounces = len(https), len(udpObs)
	res.udpPkts = udpPkts
	if len(all) == 0 {
		return res, ErrNoAnnounce
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].at.Before(all[j].at) })
	sort.SliceStable(https, func(i, j int) bool { return https[i].obs.at.Before(https[j].obs.at) })

	coverage(all, add)

	peer, err := inferPeerID(all, opts.WaveGap, add)
	if err != nil {
		return res, err
	}
	res.PeerID = peer

	keyObs, hexKnown := udpObs, false
	if len(https) > 0 {
		keyObs, hexKnown = nil, true
		for _, h := range https {
			keyObs = append(keyObs, h.obs)
		}
	}
	res.Key, res.HasKey = inferKey(keyObs, opts.WaveGap, hexKnown, add)

	if len(https) == 0 {
		add(Finding{"query", ConfLow, "no HTTP request: only peer_id and key are deduced (no profile produced); add a torrent announced over HTTP"})
		return res, nil
	}
	p, err := buildProfile(res, https, opts, add)
	if err != nil {
		return res, err
	}
	res.Profile = p
	res.Lint = emulation.Lint(p)

	// Self-check: the profile replays each captured request up to randomness.
	bad := map[string]int{}
	for _, h := range https {
		ms, err := Diff(p, h.rec, DiffOptions{Private: opts.Private != nil && opts.Private(h.obs.ih)})
		if err != nil {
			bad["diff: "+err.Error()]++
			continue
		}
		for _, m := range ms {
			bad[m.Field]++
		}
	}
	if len(bad) == 0 {
		add(Finding{"selfcheck", ConfHigh, fmt.Sprintf("the deduced profile replays the %d captured HTTP requests (random differences neutralized)", len(https))})
	} else {
		fields := make([]string, 0, len(bad))
		for f, n := range bad {
			fields = append(fields, fmt.Sprintf("%s (%d)", f, n))
		}
		slices.Sort(fields)
		add(Finding{"selfcheck", ConfLow, "the deduced profile does not replay every captured request: " + strings.Join(fields, ", ")})
	}
	return res, nil
}

// mergeOrder merges name sequences into a common order: the longest
// serves as the base, missing names are inserted after their predecessor.
func mergeOrder(seqs [][]string) (order, conflicts []string) {
	base := 0
	for i, s := range seqs {
		if len(s) > len(seqs[base]) {
			base = i
		}
	}
	if len(seqs) == 0 {
		return nil, nil
	}
	order = slices.Clone(seqs[base])
	for _, s := range seqs {
		prev := -1
		for _, n := range s {
			idx := slices.Index(order, n)
			switch {
			case idx < 0:
				order = slices.Insert(order, prev+1, n)
				prev++
			case idx < prev:
				if !slices.Contains(conflicts, n) {
					conflicts = append(conflicts, n)
				}
			default:
				prev = idx
			}
		}
	}
	return order, conflicts
}

var variableOfParam = map[string]string{
	"info_hash": "info_hash", "peer_id": "peer_id", "port": "port", "uploaded": "uploaded",
	"downloaded": "downloaded", "left": "left", "numwant": "numwant", "event": "event",
	"key": "key", "ip": "ip", "ipv4": "ipv4", "ipv6": "ipv6", "trackerid": "tracker_id",
}

// mandatoryOmit: omission the format requires for a variable that may be missing.
var mandatoryOmit = map[string]string{
	"event": emulation.OmitNoEvent, "ip": emulation.OmitNoIP, "ipv4": emulation.OmitNoIPv4,
	"ipv6": emulation.OmitNoIPv6, "trackerid": emulation.OmitNoTrackerID,
}

type paramStat struct {
	name    string
	present []bool
	raws    []string // raw value per request where the parameter is present
}

func buildProfile(res *Result, https []httpObs, opts Options, add func(Finding)) (*emulation.Profile, error) {
	n := len(https)

	// Order and presence of the parameters.
	seqs := make([][]string, n)
	dupSeen := false
	for i, h := range https {
		seen := map[string]bool{}
		for _, p := range h.params {
			if seen[p.Name] {
				dupSeen = true
				continue
			}
			seen[p.Name] = true
			seqs[i] = append(seqs[i], p.Name)
		}
	}
	if dupSeen {
		add(Finding{"query", ConfLow, "parameter repeated within a request: only the first occurrence is taken into account"})
	}
	order, conflicts := mergeOrder(seqs)
	if len(conflicts) > 0 {
		add(Finding{"query.order", ConfLow, "inconsistent parameter order between requests for: " + strings.Join(conflicts, ", ")})
	} else {
		add(Finding{"query.order", ConfHigh, "parameter order: " + strings.Join(order, ", ")})
	}
	stats := make(map[string]*paramStat, len(order))
	for _, name := range order {
		st := &paramStat{name: name, present: make([]bool, n)}
		for i, h := range https {
			if v, ok := h.req.Param(name); ok {
				st.present[i] = true
				st.raws = append(st.raws, v)
			}
		}
		stats[name] = st
	}

	// Encoding: evidence per parameter, grouped by compatible encoder.
	rawIP := map[string]bool{}
	type group struct {
		names []string
		ev    *encEvidence
	}
	var groups []*group
	for _, name := range []string{"info_hash", "peer_id", "key", "ip", "ipv4", "ipv6"} {
		st := stats[name]
		if st == nil {
			continue
		}
		ev := newEvidence()
		for _, v := range st.raws {
			if (name == "ip" || name == "ipv4" || name == "ipv6") && strings.Contains(v, ":") {
				rawIP[name] = true
			}
			ev.add(v)
		}
		if rawIP[name] {
			continue
		}
		if !ev.selfConsistent() {
			add(Finding{"encoding." + name, ConfLow, "same byte seen raw and encoded, or two hexadecimal cases, in parameter " + name})
		}
		placed := false
		for _, g := range groups {
			if g.ev.compatible(ev) && ev.compatible(g.ev) {
				g.ev.merge(ev)
				g.names = append(g.names, name)
				placed = true
				break
			}
		}
		if !placed {
			groups = append(groups, &group{names: []string{name}, ev: ev})
		}
	}
	prof := &emulation.Profile{Schema: emulation.SchemaVersion, Source: emulation.SourceCapture}
	groupEnc := map[string]*emulation.Encoding{}
	var global *group
	for _, g := range groups {
		if slices.Contains(g.names, "peer_id") {
			global = g
		}
	}
	if global == nil && len(groups) > 0 {
		global = groups[0]
	}
	if global == nil {
		return nil, errors.New("no usable encoded parameter (info_hash, peer_id)")
	}
	for _, g := range groups {
		enc, hexKnown, unseen := g.ev.encoding()
		label := strings.Join(g.names, "+")
		if g == global {
			prof.Encoding = enc
		} else {
			e := enc
			for _, nm := range g.names {
				groupEnc[nm] = &e
			}
		}
		add(Finding{"encoding." + label, confForAlphabet(g.ev.samples, 4), fmt.Sprintf("unencoded bytes: %q, hexadecimal %s", enc.Keep, enc.Hex)})
		if !hexKnown {
			add(Finding{"encoding." + label + ".hex", ConfLow, "no alphabetic hexadecimal digit in a %XX: upper case assumed"})
		}
		if len(g.ev.encAlnum) > 0 {
			add(Finding{"encoding." + label, ConfLow, "the client encodes alphanumeric characters: not representable in the format"})
		}
		if len(g.ev.rawInvalid) > 0 {
			add(Finding{"encoding." + label, ConfLow, "raw bytes not valid in a URL (space, control or >= 0x7F): not representable"})
		}
		if g.ev.malformed {
			add(Finding{"encoding." + label, ConfLow, "malformed % sequence observed"})
		}
		if len(unseen) > 0 {
			add(Finding{"encoding." + label + ".keep", ConfMedium, fmt.Sprintf("printable bytes never observed (neither raw nor encoded), hence encoded by default in the profile: %s", bytesList(unseen))})
		}
	}

	// Query parameters.
	numwantObserved := stats["numwant"] != nil
	for _, name := range order {
		st := stats[name]
		count := 0
		for _, ok := range st.present {
			if ok {
				count++
			}
		}
		prm := emulation.Param{Name: name}
		varName, known := variableOfParam[name]
		if name == "key" && !res.HasKey {
			known = false
		}
		if known {
			prm.Value = "{" + varName + "}"
			if rawIP[name] {
				prm.Value = "{" + varName + ":raw}"
			}
			if e := groupEnc[name]; e != nil {
				prm.Encoding = e
			}
			if slices.Contains([]string{"port", "uploaded", "downloaded", "left", "numwant"}, name) {
				for _, v := range st.raws {
					if _, err := strconv.ParseInt(v, 10, 64); err != nil {
						add(Finding{"query." + name, ConfLow, fmt.Sprintf("non-decimal value %q", v)})
						break
					}
				}
			}
		} else {
			first := st.raws[0]
			for _, v := range st.raws[1:] {
				if v != first {
					add(Finding{"query." + name, ConfLow, fmt.Sprintf("unrecognized variable value (%q then %q): the first is kept as a fixed value", first, v)})
					break
				}
			}
			if strings.ContainsAny(first, "{}") {
				add(Finding{"query." + name, ConfLow, fmt.Sprintf("value %q with braces: not representable, parameter ignored", first)})
				continue
			}
			prm.Value = first
		}
		omit, ok := omitFor(st, mandatoryOmit[name], https, opts)
		if !ok {
			add(Finding{"query." + name, ConfLow, fmt.Sprintf("irregular presence (%d requests out of %d) not explained by the event or the private flag: always emitted", count, n)})
		} else if count < n && len(omit) > 0 {
			add(Finding{"query." + name, ConfMedium, fmt.Sprintf("absent from %d request(s) out of %d: omission %v", n-count, n, omit)})
		}
		prm.Omit = omit
		prof.Query = append(prof.Query, prm)
	}

	// key.
	if res.HasKey {
		prof.Key = &emulation.KeySpec{Pattern: res.Key.Pattern, Renewal: emulation.Renewal{Scope: res.Key.Scope}}
	}
	prof.PeerID = emulation.PeerIDSpec{Suffix: res.PeerID.Pattern, Checksum: res.PeerID.Checksum, Renewal: emulation.Renewal{Scope: res.PeerID.Scope}}
	if printable(res.PeerID.Prefix) {
		prof.PeerID.Prefix = string(res.PeerID.Prefix)
	} else {
		prof.PeerID.PrefixHex = fmt.Sprintf("%x", res.PeerID.Prefix)
	}

	buildNumwant(prof, stats, https, numwantObserved, add)
	headerAnalysis(prof, https, add)
	udpAnalysis(prof, res.udpPkts, add)

	// Client identity.
	ua, _ := headerOf(prof.Headers, "User-Agent")
	family, version, conf, note := deduceClient(ua, res.PeerID.Prefix)
	if family == "" {
		return nil, errors.New("client family and version not found (neither User-Agent nor recognizable peer_id prefix)")
	}
	add(Finding{"client", conf, fmt.Sprintf("family %s, version %s (%s)", family, version, note)})
	prof.Family, prof.Version, prof.Name = family, version, family+"-"+version
	prof.Released = opts.Released
	if prof.Released == "" {
		last := https[len(https)-1].rec.Time
		prof.Released = last.UTC().Format(time.DateOnly)
	}
	prof.References = referencesFor(family, version, opts.References)
	if len(opts.References) == 0 && referenceURL(family, version) == "" {
		add(Finding{"references", ConfLow, "family without a known source: provisional reference, to be replaced by the client source code (--reference)"})
	}
	var weak []string
	for _, f := range res.Findings {
		if f.Confidence == ConfLow {
			weak = append(weak, f.Field)
		}
	}
	prof.Notes = fmt.Sprintf("Profile deduced by `seedmirage capture` from %d HTTP request(s) and %d UDP packet(s); released is the capture date, not the client release date.", res.HTTPRequests, res.UDPAnnounces)
	if len(weak) > 0 {
		prof.Notes += " Uncertain deductions: " + strings.Join(dedupe(weak), ", ") + " (see report.md)."
	}
	if err := prof.Validate(); err != nil {
		return nil, fmt.Errorf("invalid deduced profile: %w", err)
	}
	return prof, nil
}

func dedupe(s []string) []string {
	var out []string
	for _, x := range s {
		if !slices.Contains(out, x) {
			out = append(out, x)
		}
	}
	return out
}

func printable(b []byte) bool {
	for _, c := range b {
		if c < 0x20 || c >= 0x7F {
			return false
		}
	}
	return len(b) > 0
}

func headerOf(hs []emulation.Header, name string) (string, bool) {
	for _, h := range hs {
		if strings.EqualFold(h.Name, name) {
			return h.Value, true
		}
	}
	return "", false
}

// omitFor deduces the omission rules of a parameter from its presence.
// mandatory is the omission required by the format for its variable (may be missing
// without our knowing why: unknown IP address, trackerid not received).
func omitFor(st *paramStat, mandatory string, https []httpObs, opts Options) (omit []string, ok bool) {
	n := len(https)
	absent := func(i int) bool { return !st.present[i] }
	nAbsent := 0
	for i := range n {
		if absent(i) {
			nAbsent++
		}
	}
	finish := func(extra []string) []string {
		if mandatory != "" && !slices.Contains(extra, mandatory) {
			extra = append(extra, mandatory)
		}
		return extra
	}
	if nAbsent == 0 {
		return finish(nil), true
	}
	type cand struct {
		names []string
		pred  func(h httpObs) bool
	}
	noEvent := func(h httpObs) bool { return h.obs.event == emulation.EventNone }
	public := func(h httpObs) bool { return opts.Private != nil && !opts.Private(h.obs.ih) }
	cands := []cand{{nil, func(httpObs) bool { return false }}, {[]string{emulation.OmitNoEvent}, noEvent}}
	if opts.Private != nil {
		cands = append(cands,
			cand{[]string{emulation.OmitPublicTorrent}, public},
			cand{[]string{emulation.OmitPublicTorrent, emulation.OmitNoEvent}, func(h httpObs) bool { return public(h) || noEvent(h) }})
	}
	bestCovered := -1
	var best []string
	for _, c := range cands {
		implies, covered, exact := true, 0, true
		for i, h := range https {
			e := c.pred(h)
			if e && !absent(i) {
				implies = false
			}
			if e && absent(i) {
				covered++
			}
			if e != absent(i) {
				exact = false
			}
		}
		if mandatory == "" && !exact {
			continue
		}
		if mandatory != "" && !implies {
			continue
		}
		if covered > bestCovered {
			bestCovered, best = covered, c.names
		}
	}
	if bestCovered < 0 {
		return finish(nil), false
	}
	return finish(slices.Clone(best)), true
}

func buildNumwant(prof *emulation.Profile, stats map[string]*paramStat, https []httpObs, observed bool, add func(Finding)) {
	prof.Numwant = map[string]int{"none": -1, "started": -1, "completed": -1, "stopped": -1}
	if !observed {
		add(Finding{"numwant", ConfHigh, "no numwant parameter in the HTTP announces: -1 (tracker default)"})
		return
	}
	st := stats["numwant"]
	vals := map[string]int{}
	for i := range https {
		if !st.present[i] {
			add(Finding{"numwant", ConfLow, "numwant absent from some announces and not others: not representable, emitted everywhere"})
			break
		}
	}
	for _, h := range https {
		raw, ok := h.req.Param("numwant")
		if !ok {
			continue
		}
		v, err := strconv.Atoi(raw)
		if err != nil || v < -1 {
			continue
		}
		k := numwantKey(h.obs.event)
		if old, seen := vals[k]; seen && old != v {
			add(Finding{"numwant." + k, ConfLow, fmt.Sprintf("variable numwant for event %q (%d then %d): %d kept", k, old, v, old)})
			continue
		}
		vals[k] = v
	}
	fill := func(k string, from ...string) {
		if _, ok := vals[k]; ok {
			add(Finding{"numwant." + k, ConfHigh, fmt.Sprintf("numwant %d observed", vals[k])})
			return
		}
		for _, f := range from {
			if v, ok := vals[f]; ok {
				vals[k] = v
				add(Finding{"numwant." + k, ConfLow, fmt.Sprintf("event %q not observed: value of %q (%d) reused", k, f, v)})
				return
			}
		}
		vals[k] = 0
		add(Finding{"numwant." + k, ConfLow, fmt.Sprintf("event %q not observed: 0 assumed", k)})
	}
	// Order: what is observed first, missing ones copy a neighbor.
	for _, k := range []string{"started", "none", "completed", "stopped"} {
		switch k {
		case "started":
			fill(k, "none", "completed")
		case "none":
			fill(k, "started", "completed")
		case "completed":
			fill(k, "started", "none")
		case "stopped":
			fill(k, "none", "started")
		}
	}
	for k, v := range vals {
		prof.Numwant[k] = v
	}
}

// udpAnalysis deduces whether the client attaches the BEP 41 option (URLData) to its UDP announces.
func udpAnalysis(prof *emulation.Profile, pkts []UDPAnnounce, add func(Finding)) {
	if len(pkts) == 0 {
		return
	}
	with := 0
	for _, a := range pkts {
		if len(a.Options) > 0 {
			with++
		}
	}
	switch {
	case with == len(pkts):
		add(Finding{"udp.urlData", ConfHigh, fmt.Sprintf("BEP 41 URLData option present in the %d UDP announce(s)", len(pkts))})
	case with == 0:
		off := false
		prof.UDP = &emulation.UDPSpec{URLData: &off}
		add(Finding{"udp.urlData", ConfHigh, fmt.Sprintf("no BEP 41 option in the %d UDP announce(s): udp.urlData = false", len(pkts))})
	default:
		add(Finding{"udp.urlData", ConfLow, fmt.Sprintf("BEP 41 option in %d UDP announce(s) out of %d: true by default", with, len(pkts))})
	}
}

func headerAnalysis(prof *emulation.Profile, https []httpObs, add func(Finding)) {
	n := len(https)
	prof.Headers = []emulation.Header{}
	var seqs [][]string
	// hostAt: number of headers (Host excluded) that precede Host; -1 while unknown.
	hostAt, hostVaries := -1, false
	for _, h := range https {
		var seq []string
		for _, hd := range h.req.Headers {
			if strings.EqualFold(hd.Name, "host") {
				if hostAt >= 0 && hostAt != len(seq) {
					hostVaries = true
				}
				if hostAt < 0 {
					hostAt = len(seq)
				}
				continue
			}
			seq = append(seq, hd.Name)
		}
		seqs = append(seqs, seq)
		if h.req.Proto != "HTTP/1.1" {
			add(Finding{"request.proto", ConfMedium, fmt.Sprintf("HTTP version %q: the seedmirage HTTP client speaks HTTP/1.1", h.req.Proto)})
		}
		if h.req.Method != "GET" {
			add(Finding{"request.method", ConfMedium, fmt.Sprintf("method %q: only GET is reproduced", h.req.Method)})
		}
	}
	if hostVaries {
		add(Finding{"headers.host", ConfLow, "Host position varies between requests: the first is kept"})
	}
	order, conflicts := mergeOrder(seqs)
	if len(conflicts) > 0 {
		add(Finding{"headers.order", ConfLow, "inconsistent header order between requests for: " + strings.Join(conflicts, ", ")})
	}
	for _, name := range order {
		var vals []string
		count := 0
		for _, h := range https {
			for _, hd := range h.req.Headers {
				if hd.Name == name {
					vals = append(vals, hd.Value)
					count++
					break
				}
			}
		}
		if count < n {
			add(Finding{"headers." + name, ConfLow, fmt.Sprintf("header present in %d request(s) out of %d: ignored", count, n)})
			continue
		}
		for _, v := range vals[1:] {
			if v != vals[0] {
				add(Finding{"headers." + name, ConfLow, fmt.Sprintf("variable value (%q then %q): the first is kept", vals[0], v)})
				break
			}
		}
		prof.Headers = append(prof.Headers, emulation.Header{Name: name, Value: vals[0]})
	}
	if hostAt > 0 {
		// Host is not first: the profile fixes its position (HostPlaceholder).
		at := min(hostAt, len(prof.Headers))
		host := emulation.Header{Name: "Host", Value: emulation.HostPlaceholder}
		prof.Headers = slices.Insert(prof.Headers, at, host)
		add(Finding{"headers.host", ConfHigh, fmt.Sprintf("Host at position %d: Host {host} entry added to the profile", at+1)})
	}
	add(Finding{"headers", ConfHigh, fmt.Sprintf("%d header(s) in received order", len(prof.Headers))})
}

var uaRe = regexp.MustCompile(`^([^/\s]+)[/\s]+([0-9A-Za-z][0-9A-Za-z._+-]*)`)

var peerCodeFamily = map[string]string{
	"qB": "qbittorrent", "TR": "transmission", "DE": "deluge", "UT": "utorrent", "BI": "biglybt",
}

func normalizeFamily(s string) string {
	s = strings.ToLower(s)
	s = strings.NewReplacer("µ", "u", "μ", "u").Replace(s)
	var sb strings.Builder
	for _, r := range s {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

func base62Digit(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'z':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'Z':
		return int(c-'A') + 36
	}
	return -1
}

// deduceClient deduces family and version from the User-Agent, failing that from the peer_id prefix.
func deduceClient(ua string, prefix []byte) (family, version string, conf Confidence, note string) {
	if m := uaRe.FindStringSubmatch(ua); m != nil {
		if f := normalizeFamily(m[1]); f != "" {
			return f, m[2], ConfHigh, "User-Agent " + strconv.Quote(ua)
		}
	}
	if azureusLike(prefix) {
		if f, ok := peerCodeFamily[string(prefix[1:3])]; ok {
			var parts []string
			for _, c := range prefix[3:6] {
				d := base62Digit(c)
				if d < 0 {
					return "", "", ConfLow, ""
				}
				parts = append(parts, strconv.Itoa(d))
			}
			return f, strings.Join(parts, "."), ConfLow, "peer_id prefix " + strconv.Quote(string(prefix)) + ", no usable User-Agent"
		}
	}
	return "", "", ConfLow, ""
}

func referenceURL(family, version string) string {
	switch family {
	case "qbittorrent":
		return "https://github.com/qbittorrent/qBittorrent/releases/tag/release-" + version
	case "transmission":
		return "https://github.com/transmission/transmission/releases/tag/" + version
	case "deluge":
		return "https://github.com/deluge-torrent/deluge/releases/tag/deluge-" + version
	case "rtorrent":
		return "https://github.com/rakshasa/rtorrent/releases/tag/v" + version
	case "biglybt":
		return "https://github.com/BiglySoftware/BiglyBT/releases/tag/v" + version
	}
	return ""
}

func referencesFor(family, version string, extra []string) []emulation.Reference {
	var refs []emulation.Reference
	if u := referenceURL(family, version); u != "" {
		refs = append(refs, emulation.Reference{URL: u, Note: "captured client version; the capture (raw.jsonl) is authoritative, the source code remains to be cited line by line"})
	}
	for _, u := range extra {
		refs = append(refs, emulation.Reference{URL: u, Note: "client source given with --reference"})
	}
	if len(refs) == 0 {
		refs = append(refs, emulation.Reference{
			URL:  "https://example.invalid/a-completer",
			Note: "capture without a cited source: to be replaced by the client source code (tag, file, lines)",
		})
	}
	return refs
}
