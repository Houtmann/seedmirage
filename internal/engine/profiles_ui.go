package engine

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"seedmirage/internal/clock"
	"seedmirage/internal/emulation"
	"seedmirage/internal/errcode"
	"seedmirage/internal/events"
	"seedmirage/internal/releases"
)

// Errors of profile management ("Profiles" page).
var (
	// ErrProfileUnknown: no profile with this name.
	ErrProfileUnknown = errors.New("engine: unknown profile")
	// ErrProfileExists: a clients/<name>.json file already exists.
	ErrProfileExists = errors.New("engine: this profile already exists")
	// ErrProfileInvalid: the imported profile is rejected (the message lists the findings).
	ErrProfileInvalid = errors.New("engine: invalid profile")
)

// profileError is a rejected import: ErrProfileInvalid with its code.
type profileError struct {
	info ErrorInfo // Detail: the technical message, without the sentinel prefix
}

func (e *profileError) Error() string { return ErrProfileInvalid.Error() + ": " + e.info.Detail }

func (e *profileError) Unwrap() error { return ErrProfileInvalid }

func invalidProfile(info ErrorInfo, detail string) error {
	info.Detail = detail
	return &profileError{info: info}
}

// findingInfo is the code of a linter error.
func findingInfo(f emulation.Finding) ErrorInfo {
	switch {
	case f.Field == "schema":
		return ErrorInfo{Code: errcode.ProfileSchema}
	case f.Field != "":
		return ErrorInfo{Code: errcode.ProfileField, Arg: f.Field}
	case f.Code == emulation.CodeParse:
		return ErrorInfo{Code: errcode.ProfileJSON}
	}
	return ErrorInfo{Code: errcode.ProfileInvalid}
}

// MaxProfileSize bounds the size of an imported profile.
const MaxProfileSize = 1 << 20

var profileNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func validProfileName(name string) bool {
	return profileNameRe.MatchString(name) && !strings.Contains(name, "..") && len(name) <= 100
}

// ReleaseChecker queries the published client versions (releases.Checker).
type ReleaseChecker interface {
	Check(ctx context.Context, embedded []releases.Embedded) ([]releases.Outdated, error)
}

// ProfileJSON returns the JSON of a profile: clients/<name>.json, otherwise the embedded one.
func (e *Engine) ProfileJSON(name string) ([]byte, error) {
	if !validProfileName(name) {
		return nil, ErrProfileUnknown
	}
	if e.clientsDir != "" {
		if data, err := os.ReadFile(filepath.Join(e.clientsDir, name+".json")); err == nil { //nolint:gosec // validated name
			return data, nil
		}
	}
	data, err := emulation.EmbeddedData(name)
	if err != nil {
		return nil, ErrProfileUnknown
	}
	return data, nil
}

// PreviewHeader is a header line of the preview.
type PreviewHeader struct{ Name, Value string }

// ProfilePreview is the "started" request of a fictitious torrent.
type ProfilePreview struct {
	RequestLine string
	Headers     []PreviewHeader
}

// Example URL of the preview (without passkey).
const (
	previewHost = "tracker.example.org"
	previewPath = "/announce"
)

// ProfilePreview builds, through BuildAnnounce only, the "started" announce
// of a fictitious torrent (fixed seed: the output is stable).
func (e *Engine) ProfilePreview(name string) (ProfilePreview, error) {
	if !validProfileName(name) {
		return ProfilePreview{}, ErrProfileUnknown
	}
	p, err := e.load(name)
	if err != nil || p == nil {
		return ProfilePreview{}, ErrProfileUnknown
	}
	clk := clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	em, err := emulation.New(p, clk, rand.New(rand.NewPCG(1, 2)), emulation.Options{}) //nolint:gosec // fixed seed: stable preview
	if err != nil {
		return ProfilePreview{}, fmt.Errorf("preview %s: %w", p.Name, err)
	}
	var hash [20]byte
	for i := range byte(len(hash)) {
		hash[i] = 0x10 + i*13
	}
	a, err := em.BuildAnnounce(emulation.AnnounceParams{
		InfoHash: hash, Port: 51413, Left: 1 << 30, Event: emulation.EventStarted,
		PublicIP: netip.Addr{}, Private: true,
	})
	if err != nil {
		return ProfilePreview{}, fmt.Errorf("preview %s: %w", p.Name, err)
	}
	out := ProfilePreview{RequestLine: "GET " + previewPath + "?" + a.RawQuery + " HTTP/1.1"}
	hostDone := false
	for _, h := range a.Headers {
		if h.Name == "Host" && h.Value == emulation.HostPlaceholder {
			out.Headers = append(out.Headers, PreviewHeader{"Host", previewHost})
			hostDone = true
			continue
		}
		out.Headers = append(out.Headers, PreviewHeader{h.Name, h.Value})
	}
	if !hostDone {
		out.Headers = append([]PreviewHeader{{"Host", previewHost}}, out.Headers...)
	}
	return out, nil
}

// ImportProfile validates (Lint) a JSON profile and writes it to clients/ without
// ever overwriting an existing file. Returns the profile name. The manifest
// clients/.embedded.json is not touched.
func (e *Engine) ImportProfile(data []byte) (string, error) {
	if e.clientsDir == "" {
		return "", errors.New("engine: clients/ directory unknown")
	}
	if len(data) > MaxProfileSize {
		return "", invalidProfile(ErrorInfo{Code: errcode.ProfileTooLarge}, "file too large (1 MB max)")
	}
	if fs := emulation.LintData(data); emulation.HasError(fs) {
		var msgs []string
		var info ErrorInfo
		for _, f := range fs {
			if f.Level == emulation.LevelError {
				if msgs == nil {
					info = findingInfo(f) // the first error gives the code
				}
				msgs = append(msgs, f.Message)
			}
		}
		return "", invalidProfile(info, strings.Join(msgs, "; "))
	}
	p, err := emulation.Parse(data)
	if err != nil {
		return "", invalidProfile(ErrorInfo{Code: errcode.ProfileInvalid}, err.Error())
	}
	if !validProfileName(p.Name) {
		return "", invalidProfile(ErrorInfo{Code: errcode.ProfileField, Arg: "name"},
			fmt.Sprintf("name %q rejected (letters, digits, \".\", \"_\", \"-\")", p.Name))
	}
	dest := filepath.Join(e.clientsDir, p.Name+".json")
	if _, err := os.Stat(dest); err == nil {
		return "", ErrProfileExists
	}
	tmp, err := os.CreateTemp(e.clientsDir, ".import-*")
	if err != nil {
		return "", fmt.Errorf("profile import: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("profile import: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("profile import: %w", err)
	}
	// Link refuses to overwrite: no window between the test and the write.
	if err := os.Link(tmp.Name(), dest); err != nil {
		if errors.Is(err, os.ErrExist) {
			return "", ErrProfileExists
		}
		return "", fmt.Errorf("profile import: %w", err)
	}
	e.bus.Publish(events.Event{Type: events.ConfigChanged})
	return p.Name, nil
}

// ReleaseNotice is a family whose latest stable version has no profile.
type ReleaseNotice struct {
	Family   string
	Latest   string
	Embedded string // most recent version available as a profile ("" : none)
	Source   string
}

// CheckReleases says which families have a stable version without a profile.
// On demand only: it is a network call. Families queried
// successfully are returned even if another failed (joined error).
func (e *Engine) CheckReleases(ctx context.Context) ([]ReleaseNotice, error) {
	e.relMu.Lock()
	if e.rel == nil {
		e.rel = releases.New(releases.Config{Clock: e.clk})
	}
	rel := e.rel
	e.relMu.Unlock()
	var have []releases.Embedded
	for _, c := range e.ProfileChoices() {
		have = append(have, releases.Embedded{Family: c.Family, Version: c.Version})
	}
	out, err := rel.Check(ctx, have)
	notices := make([]ReleaseNotice, len(out))
	for i, o := range out {
		notices[i] = ReleaseNotice{Family: o.Family, Latest: o.Latest, Embedded: o.Embedded, Source: o.Source}
	}
	return notices, err
}
