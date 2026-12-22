package engine

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"seedmirage/internal/announce"
	"seedmirage/internal/emulation"
	"seedmirage/internal/errcode"
	"seedmirage/internal/events"
	"seedmirage/internal/releases"
	"seedmirage/internal/tracker"
	"seedmirage/internal/trackertest"
	"seedmirage/internal/update"
)

// announceErr is the error of a real HTTP announce to a local server.
func announceErr(t *testing.T, rawURL string, opts tracker.HTTPOptions) error {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tracker.NewHTTP(opts).Announce(context.Background(), u, emulation.Announce{}, emulation.AnnounceParams{})
	if err == nil {
		t.Fatalf("%s: the announce succeeded", rawURL)
	}
	return fmt.Errorf("cycle: %w", err)
}

func TestClassifyRealErrors(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/redirect":
			http.Redirect(w, r, "http://other.invalid/announce", http.StatusFound)
		case "/garbage":
			_, _ = w.Write([]byte("<html>"))
		case "/failure":
			_, _ = w.Write([]byte("d14:failure reason25:unknown passkey=SECRET123e"))
		}
	})
	srv := httptest.NewServer(handler)
	defer srv.Close()
	tlsSrv := httptest.NewTLSServer(handler) // certificate unknown to the system
	defer tlsSrv.Close()
	closed := httptest.NewServer(handler)
	closed.Close()

	slow := func(context.Context, string, string) (net.Conn, error) { return nil, context.DeadlineExceeded }
	noHost := func(context.Context, string, string) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Err: &net.DNSError{Err: "no such host", Name: "x", IsNotFound: true}}
	}
	noRoute := func(context.Context, string, string) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ENETUNREACH)}
	}

	for name, tc := range map[string]struct {
		err  error
		want ErrorInfo
	}{
		"status":      {announceErr(t, srv.URL+"/status", tracker.HTTPOptions{}), ErrorInfo{Code: errcode.HTTPStatus, Arg: "503"}},
		"redirect":    {announceErr(t, srv.URL+"/redirect", tracker.HTTPOptions{}), ErrorInfo{Code: errcode.Redirect}},
		"garbage":     {announceErr(t, srv.URL+"/garbage", tracker.HTTPOptions{}), ErrorInfo{Code: errcode.BadResponse}},
		"failure":     {announceErr(t, srv.URL+"/failure", tracker.HTTPOptions{}), ErrorInfo{Code: errcode.TrackerFailure, Arg: "unknown passkey=REDACTED"}},
		"tls":         {announceErr(t, tlsSrv.URL+"/x", tracker.HTTPOptions{}), ErrorInfo{Code: errcode.TLS}},
		"not tls":     {announceErr(t, strings.Replace(srv.URL, "http:", "https:", 1), tracker.HTTPOptions{}), ErrorInfo{Code: errcode.TLS}},
		"refused":     {announceErr(t, closed.URL, tracker.HTTPOptions{}), ErrorInfo{Code: errcode.Refused}},
		"timeout":     {announceErr(t, "http://x.invalid/a", tracker.HTTPOptions{DialContext: slow}), ErrorInfo{Code: errcode.Timeout}},
		"dns":         {announceErr(t, "http://x.invalid/a", tracker.HTTPOptions{DialContext: noHost}), ErrorInfo{Code: errcode.DNS}},
		"unreachable": {announceErr(t, "http://x.invalid/a", tracker.HTTPOptions{DialContext: noRoute}), ErrorInfo{Code: errcode.Unreachable}},
		"scheme":      {announceErr(t, "ftp://x.invalid/a", tracker.HTTPOptions{}), ErrorInfo{Code: errcode.UnsupportedScheme}},
		"udp timeout": {fmt.Errorf("connect: %w", tracker.ErrTimeout), ErrorInfo{Code: errcode.Timeout}},
		"no address":  {fmt.Errorf("resolving h: %w", tracker.ErrNoAddress), ErrorInfo{Code: errcode.DNS}},
		"no tracker":  {fmt.Errorf("x: %w", announce.ErrNoTrackers), ErrorInfo{Code: errcode.NoTracker}},
		"running":     {fmt.Errorf("x: %w", ErrRunning), ErrorInfo{Code: errcode.EngineRunning}},
		"stop":        {fmt.Errorf("x: %w", ErrStopTimeout), ErrorInfo{Code: errcode.StopTimeout}},
		"update":      {fmt.Errorf("x: %w", update.ErrChecksum), ErrorInfo{Code: errcode.UpdateChecksum}},
		"unknown":     {errors.New("boom"), ErrorInfo{}},
		"nil":         {nil, ErrorInfo{}},
	} {
		if got := Classify(tc.err); got != tc.want {
			t.Errorf("%s: Classify(%v) = %+v, want %+v", name, tc.err, got, tc.want)
		}
	}
}

func TestAnnounceErrorCodeSetThenCleared(t *testing.T) {
	trk := trackertest.NewHTTP(t)
	h := newHarness(t, nil)
	a := h.torrent("a", trk)
	trk.Respond(func(trackertest.Request) trackertest.Response { return trackertest.Failure("overloaded") })
	h.start()
	ev := h.wait("announce.failed", is(events.AnnounceFailed, a))
	want := ErrorInfo{Code: errcode.TrackerFailure, Arg: "overloaded"}
	if ev.Error != want {
		t.Errorf("event code = %+v", ev.Error)
	}
	d, _ := h.eng.TorrentDetail(a.Hex())
	if d.LastInfo != want || d.Tiers[0][0].LastInfo != want || d.Recent[0].ErrInfo != want {
		t.Errorf("detail codes: %+v", d)
	}
	if l := h.eng.Torrents(); l.Active[0].LastInfo != want {
		t.Errorf("list code = %+v", l.Active[0].LastInfo)
	}
	trk.Respond(func(trackertest.Request) trackertest.Response { return trackertest.OK(1800, 1, 1) })
	h.clk.BlockUntil(waiters)
	h.clk.Advance(time.Hour)
	h.wait("announce.ok", is(events.AnnounceOK, a))
	d, _ = h.eng.TorrentDetail(a.Hex())
	if d.LastError != "" || d.LastInfo != (ErrorInfo{}) || d.Tiers[0][0].LastInfo != (ErrorInfo{}) {
		t.Errorf("a success must clear the code: %+v", d)
	}
}

func TestImportProfileCodes(t *testing.T) {
	e, _ := newProfilesEngine(t, nil)
	base, err := emulation.EmbeddedData("qbittorrent-5.3.1")
	if err != nil {
		t.Fatal(err)
	}
	valid := string(base)
	for name, tc := range map[string]struct {
		data string
		code ErrorCode
		arg  string
	}{
		"not json":     {"{", errcode.ProfileJSON, ""},
		"wrong type":   {`{"schema":"one"}`, errcode.ProfileSchema, ""},
		"wrong schema": {strings.Replace(valid, `"schema": 1`, `"schema": 2`, 1), errcode.ProfileSchema, ""},
		"released":     {strings.Replace(valid, `"released": "`, `"released": "x`, 1), errcode.ProfileField, "released"},
		"bad name":     {strings.Replace(valid, `"qbittorrent-5.3.1"`, `"../evil"`, 1), errcode.ProfileField, "name"},
		"oversized":    {strings.Repeat(" ", MaxProfileSize+1), errcode.ProfileTooLarge, ""},
	} {
		_, err := e.ImportProfile([]byte(tc.data))
		got := Classify(err)
		if !errors.Is(err, ErrProfileInvalid) || got.Code != tc.code || got.Arg != tc.arg || got.Detail == "" {
			t.Errorf("%s: err %v, info %+v", name, err, got)
		}
		if strings.Contains(got.Detail, "engine:") {
			t.Errorf("%s: detail has the sentinel prefix: %q", name, got.Detail)
		}
	}
}

func TestReleaseErrors(t *testing.T) {
	err := errors.Join(
		&releases.FamilyError{Family: "deluge", Err: &errcode.StatusError{Status: 403}},
		&releases.FamilyError{Family: "rtorrent", Err: errors.New("no stable version tag")},
	)
	got := ReleaseErrors(err)
	if len(got) != 2 || got[0].Family != "deluge" || got[0].Info.Arg != "403" || got[1].Info.Code != "" ||
		got[1].Detail != "rtorrent: no stable version tag" {
		t.Errorf("ReleaseErrors = %+v", got)
	}
	if ReleaseErrors(nil) != nil {
		t.Error("nil error")
	}
}
