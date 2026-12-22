// Package errcode gives stable codes to the errors shown to the user, so that
// the interface can translate them without reading their English text. A code
// is computed while the error is still an error value (errors.Is / errors.As).
// The package is a leaf: it knows the standard library only.
package errcode

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io/fs"
	"net"
	"os"
	"runtime"
	"slices"
	"strconv"
	"syscall"
)

// Code identifies a kind of error; "" means unclassified.
type Code string

// The codes.
const (
	// Network and system, classified by Classify.
	Timeout     Code = "timeout"
	DNS         Code = "dns"
	Refused     Code = "refused"
	Unreachable Code = "unreachable"
	TLS         Code = "tls"
	HTTPStatus  Code = "http-status" // Arg: the status code
	Permission  Code = "permission"
	DiskFull    Code = "disk-full"

	// Trackers.
	Redirect          Code = "redirect"
	BadResponse       Code = "bad-response"
	UnsupportedScheme Code = "unsupported-scheme"
	NoTracker         Code = "no-tracker"
	TrackerFailure    Code = "tracker-failure" // Arg: the tracker's own text

	// Engine.
	EngineRunning Code = "engine-running"
	StopTimeout   Code = "stop-timeout"

	// Updates.
	UpdateChecksum     Code = "update-checksum"
	UpdateNoChecksum   Code = "update-no-checksum"
	UpdateNoExecutable Code = "update-no-executable"
	UpdateTooLarge     Code = "update-too-large"
	UpdateForeignHost  Code = "update-foreign-host"
	UpdateBadArchive   Code = "update-bad-archive"
	UpdateBusy         Code = "update-busy"
	UpdateBlocked      Code = "update-blocked"
	UpdateNone         Code = "update-none"

	// Profile import.
	ProfileJSON     Code = "profile-json"
	ProfileSchema   Code = "profile-schema"
	ProfileField    Code = "profile-field" // Arg: the field name
	ProfileTooLarge Code = "profile-too-large"
	ProfileInvalid  Code = "profile-invalid"
)

var all = []Code{
	Timeout, DNS, Refused, Unreachable, TLS, HTTPStatus, Permission, DiskFull,
	Redirect, BadResponse, UnsupportedScheme, NoTracker, TrackerFailure,
	EngineRunning, StopTimeout,
	UpdateChecksum, UpdateNoChecksum, UpdateNoExecutable, UpdateTooLarge, UpdateForeignHost, UpdateBadArchive,
	UpdateBusy, UpdateBlocked, UpdateNone,
	ProfileJSON, ProfileSchema, ProfileField, ProfileTooLarge, ProfileInvalid,
}

// All returns every code.
func All() []Code { return slices.Clone(all) }

// TakesArg reports whether the message of c has one argument (Info.Arg).
func TakesArg(c Code) bool { return c == HTTPStatus || c == TrackerFailure || c == ProfileField }

// Info is a classified error. The zero value means unclassified.
type Info struct {
	Code Code
	// Arg is the argument of the message, when TakesArg(Code).
	Arg string
	// Detail is an optional technical detail (English), shown after the message.
	Detail string
}

// StatusError is an unexpected HTTP status.
type StatusError struct{ Status int }

func (e *StatusError) Error() string { return "HTTP " + strconv.Itoa(e.Status) }

// Windows error numbers that syscall does not map to its portable constants.
const (
	wsaENETDOWN     = syscall.Errno(10050)
	wsaENETUNREACH  = syscall.Errno(10051)
	wsaECONNREFUSED = syscall.Errno(10061)
	wsaEHOSTUNREACH = syscall.Errno(10065)
	winDiskFull     = syscall.Errno(112)
	winHandleFull   = syscall.Errno(39)
)

func isAny(err error, targets ...error) bool {
	return slices.ContainsFunc(targets, func(t error) bool { return errors.Is(err, t) })
}

// Classify recognizes network, HTTP status and file system errors; the zero
// Info for anything else. A failed DNS lookup or TLS check may also report a
// timeout: the specific causes are tested before the generic one.
func Classify(err error) Info {
	if err == nil {
		return Info{}
	}
	var status *StatusError
	var dns *net.DNSError
	switch {
	case errors.As(err, &status):
		return Info{Code: HTTPStatus, Arg: strconv.Itoa(status.Status)}
	case errors.As(err, &dns):
		return Info{Code: DNS}
	case isAny(err, syscall.ECONNREFUSED, wsaECONNREFUSED):
		return Info{Code: Refused}
	case isAny(err, syscall.ENETUNREACH, syscall.EHOSTUNREACH, syscall.ENETDOWN, wsaENETDOWN, wsaENETUNREACH, wsaEHOSTUNREACH):
		return Info{Code: Unreachable}
	case isTLS(err):
		return Info{Code: TLS}
	case isTimeout(err):
		return Info{Code: Timeout}
	case isAny(err, fs.ErrPermission, syscall.EROFS):
		return Info{Code: Permission}
	case isAny(err, syscall.ENOSPC, syscall.EDQUOT), runtime.GOOS == "windows" && isAny(err, winDiskFull, winHandleFull):
		return Info{Code: DiskFull}
	}
	return Info{}
}

func isTimeout(err error) bool {
	if isAny(err, context.DeadlineExceeded, os.ErrDeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func isTLS(err error) bool {
	var (
		unknown  x509.UnknownAuthorityError
		hostname x509.HostnameError
		invalid  x509.CertificateInvalidError
		roots    x509.SystemRootsError
		verify   *tls.CertificateVerificationError
		record   tls.RecordHeaderError
		op       *net.OpError
	)
	if errors.As(err, &unknown) || errors.As(err, &hostname) || errors.As(err, &invalid) ||
		errors.As(err, &roots) || errors.As(err, &verify) || errors.As(err, &record) {
		return true
	}
	// A TLS alert is reported by crypto/tls as a *net.OpError with these operations.
	return errors.As(err, &op) && (op.Op == "remote error" || op.Op == "local error")
}
