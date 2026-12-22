package web

import (
	"net/http"
	"strings"

	"seedmirage/internal/engine"
	"seedmirage/internal/i18n"
	"seedmirage/internal/tracker"
)

// cleanError removes the secrets from a part of an error message.
func cleanError(msg string) string { return sanitizeError(tracker.RedactText(msg)) }

// errorText is an error as shown in lang: the translated message of its code,
// followed by the technical detail when it has one; raw (cleaned) when the
// error is unclassified.
func errorText(lang i18n.Lang, info engine.ErrorInfo, raw string) string {
	if info.Code == "" {
		return sanitizeError(raw)
	}
	key := "error." + string(info.Code)
	var msg string
	if engine.ErrorTakesArg(info.Code) {
		msg = i18n.T(lang, key, cleanError(info.Arg))
	} else {
		msg = i18n.T(lang, key)
	}
	if info.Detail != "" {
		msg = i18n.T(lang, "common.withDetail", msg, cleanError(info.Detail))
	}
	return msg
}

// releaseErrorText is the failure of the release check, one part per client
// family; the text of the error as is when no part is classified.
func releaseErrorText(lang i18n.Lang, err error) string {
	parts := engine.ReleaseErrors(err)
	classified := false
	out := make([]string, len(parts))
	for i, p := range parts {
		if p.Info.Code == "" {
			out[i] = sanitizeError(p.Detail)
			continue
		}
		classified = true
		out[i] = errorText(lang, p.Info, p.Detail)
		if p.Family != "" {
			out[i] = i18n.T(lang, "common.withDetail", familyLabel(p.Family), out[i])
		}
	}
	if !classified {
		return sanitizeError(err.Error())
	}
	return strings.Join(out, " · ")
}

// httpError answers with the plain text message of key in the language of r.
func (s *Server) httpError(w http.ResponseWriter, r *http.Request, status int, key string) {
	http.Error(w, i18n.T(s.langOf(r), key), status)
}
