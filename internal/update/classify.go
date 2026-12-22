package update

import (
	"errors"

	"seedmirage/internal/errcode"
)

var errTooManyRedirects = errors.New("too many redirects")

// badResponse marks an unusable answer of the releases API without changing its text.
type badResponse struct{ err error }

func (e badResponse) Error() string { return e.err.Error() }
func (e badResponse) Unwrap() error { return e.err }

// Classify gives a stable code to an error of this package, or to the network
// or system error it wraps; the zero Info for anything else.
func Classify(err error) errcode.Info {
	for _, s := range []struct {
		err  error
		code errcode.Code
	}{
		{ErrChecksum, errcode.UpdateChecksum},
		{ErrNoChecksum, errcode.UpdateNoChecksum},
		{ErrNoExecutable, errcode.UpdateNoExecutable},
		{ErrTooLarge, errcode.UpdateTooLarge},
		{ErrForeignHost, errcode.UpdateForeignHost},
		{ErrBadArchive, errcode.UpdateBadArchive},
		{ErrBusy, errcode.UpdateBusy},
		{ErrBlocked, errcode.UpdateBlocked},
		{ErrNoUpdate, errcode.UpdateNone},
		{errTooManyRedirects, errcode.Redirect},
	} {
		if errors.Is(err, s.err) {
			return errcode.Info{Code: s.code}
		}
	}
	if info := errcode.Classify(err); info.Code != "" {
		return info
	}
	if errors.As(err, &badResponse{}) {
		return errcode.Info{Code: errcode.BadResponse}
	}
	return errcode.Info{}
}
