package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"seedmirage/internal/engine"
	"seedmirage/internal/errcode"
	"seedmirage/internal/events"
	"seedmirage/internal/i18n"
)

func TestEveryErrorCodeHasAMessage(t *testing.T) {
	for _, c := range engine.ErrorCodes() {
		for _, l := range i18n.Supported() {
			key := "error." + string(c)
			if !i18n.Has(l, key) {
				t.Errorf("%s: missing %s", l, key)
				continue
			}
			if got := strings.Contains(i18n.T(l, key), "%s"); got != engine.ErrorTakesArg(c) {
				t.Errorf("%s: %s: placeholder %v, takes an argument %v", l, key, got, !got)
			}
			if msg := errorText(l, engine.ErrorInfo{Code: c, Arg: "x", Detail: "d"}, "raw"); strings.Contains(msg, "%!") || strings.HasPrefix(msg, "error.") {
				t.Errorf("%s: %s renders %q", l, c, msg)
			}
		}
	}
}

func TestTorrentPageShowsTranslatedErrors(t *testing.T) {
	env := newTorrentsEnv(t)
	hash := hashN(1).Hex()
	leak := "http://tracker.example:6969/announce/" + secret + "?passkey=" + secret
	d := env.be.details[hash]
	timeout := engine.ErrorInfo{Code: errcode.Timeout}
	d.LastError, d.LastInfo = "announce "+leak+": context deadline exceeded", timeout
	d.Recent = []engine.AnnounceRecord{
		{Tracker: leak, Err: "tracker failure: Torrent not registered", ErrInfo: engine.ErrorInfo{Code: errcode.TrackerFailure, Arg: "Torrent not registered " + leak}},
		{Tracker: leak, Err: "announce: HTTP 503", ErrInfo: engine.ErrorInfo{Code: errcode.HTTPStatus, Arg: "503"}},
	}
	env.be.details[hash] = d

	for lang, want := range map[string][]string{
		"es": {"tiempo de espera agotado", "el tracker ha respondido: Torrent not registered [url]", "código de estado HTTP inesperado 503"},
		"de": {"Zeitüberschreitung", "Antwort des Trackers: Torrent not registered [url]", "unerwarteter HTTP-Status 503"},
	} {
		resp := env.request(t.Context(), t, http.MethodGet, "/torrents/"+hash, true, map[string]string{"Accept-Language": lang})
		html := body(t, resp)
		for _, w := range want {
			if !strings.Contains(html, w) {
				t.Errorf("%s: page lacks %q", lang, w)
			}
		}
		if strings.Contains(html, secret) || strings.Contains(html, "deadline exceeded") {
			t.Errorf("%s: passkey or raw error on the page", lang)
		}
	}

	toast, ok := toastFor(i18n.DE, events.Event{Type: events.AnnounceFailed, Detail: "raw " + leak, Error: timeout})
	if !ok || toast.Text != "Announce fehlgeschlagen: Zeitüberschreitung" {
		t.Errorf("toast = %+v", toast)
	}
}

func TestHTTPErrorsFollowTheLanguage(t *testing.T) {
	e := newSetEnv(t)
	for lang, want := range map[string]string{
		"en": "forbidden: missing or invalid CSRF token",
		"es": "prohibido: token CSRF ausente o no válido",
		"de": "verboten: CSRF-Token fehlt oder ist ungültig",
	} {
		r := httptest.NewRequest("POST", "/lang", nil)
		r.Host = "127.0.0.1:7070"
		r.Header.Set("Accept-Language", lang)
		r.AddCookie(&http.Cookie{Name: SessionCookie, Value: e.srv.auth.sessionValue()}) //nolint:gosec // test cookie
		got := httptest.NewRecorder()
		e.h.ServeHTTP(got, r)
		if got.Code != http.StatusForbidden || strings.TrimSpace(got.Body.String()) != want ||
			got.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
			t.Errorf("%s: %d %q %q", lang, got.Code, got.Body.String(), got.Header().Get("Content-Type"))
		}
	}
}
