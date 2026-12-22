package engine

import (
	"errors"

	"seedmirage/internal/announce"
	"seedmirage/internal/errcode"
	"seedmirage/internal/releases"
	"seedmirage/internal/tracker"
	"seedmirage/internal/update"
)

// ErrorInfo and the codes below re-export errcode: the web layer translates
// them and only talks to the engine.
type ErrorInfo = errcode.Info

// ErrorCode identifies a kind of error.
type ErrorCode = errcode.Code

// ErrorCodes returns every code Classify and the engine states can carry.
func ErrorCodes() []ErrorCode { return errcode.All() }

// ErrorTakesArg reports whether the message of c has one argument.
func ErrorTakesArg(c ErrorCode) bool { return errcode.TakesArg(c) }

// Classify gives a stable code to err, the zero ErrorInfo when it has none
// (the caller then shows the text of the error).
func Classify(err error) ErrorInfo {
	var pe *profileError
	var fe *tracker.FailureError
	switch {
	case err == nil:
		return ErrorInfo{}
	case errors.As(err, &pe):
		return pe.info
	case errors.As(err, &fe): // the tracker's text is kept, without secrets
		return ErrorInfo{Code: errcode.TrackerFailure, Arg: tracker.RedactText(fe.Reason)}
	case errors.Is(err, ErrRunning):
		return ErrorInfo{Code: errcode.EngineRunning}
	case errors.Is(err, ErrStopTimeout):
		return ErrorInfo{Code: errcode.StopTimeout}
	case errors.Is(err, tracker.ErrRedirect):
		return ErrorInfo{Code: errcode.Redirect}
	case errors.Is(err, tracker.ErrUnsupportedScheme):
		return ErrorInfo{Code: errcode.UnsupportedScheme}
	case errors.Is(err, announce.ErrNoTrackers):
		return ErrorInfo{Code: errcode.NoTracker}
	}
	if info := update.Classify(err); info.Code != "" { // update, network and system errors
		return info
	}
	// Last: an invalid response may wrap a more precise network error.
	switch {
	case errors.Is(err, tracker.ErrTimeout):
		return ErrorInfo{Code: errcode.Timeout}
	case errors.Is(err, tracker.ErrNoAddress):
		return ErrorInfo{Code: errcode.DNS}
	case errors.Is(err, tracker.ErrBadResponse):
		return ErrorInfo{Code: errcode.BadResponse}
	}
	return ErrorInfo{}
}

// ReleaseError is the failure of the release check of one family.
type ReleaseError struct {
	Family string // "" when the failure is not tied to a family
	Info   ErrorInfo
	Detail string // full error text
}

// ReleaseErrors splits the joined error of CheckReleases.
func ReleaseErrors(err error) []ReleaseError {
	if err == nil {
		return nil
	}
	parts := []error{err}
	if j, ok := err.(interface{ Unwrap() []error }); ok { //nolint:errorlint // the errors.Join value itself
		parts = j.Unwrap()
	}
	out := make([]ReleaseError, 0, len(parts))
	for _, p := range parts {
		re := ReleaseError{Info: Classify(p), Detail: p.Error()}
		var fe *releases.FamilyError
		if errors.As(p, &fe) {
			re.Family = fe.Family
		}
		out = append(out, re)
	}
	return out
}
