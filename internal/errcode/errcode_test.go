package errcode

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net"
	"net/url"
	"os"
	"slices"
	"strconv"
	"syscall"
	"testing"
)

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func wrap(err error) error { return fmt.Errorf("announce x: %w", fmt.Errorf("connexion: %w", err)) }

func dial(err error) error { return wrap(&net.OpError{Op: "dial", Net: "tcp", Err: err}) }

func TestClassify(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want Info
	}{
		"nil":             {nil, Info{}},
		"deadline":        {wrap(context.DeadlineExceeded), Info{Code: Timeout}},
		"socket deadline": {wrap(os.ErrDeadlineExceeded), Info{Code: Timeout}},
		"net timeout":     {dial(timeoutErr{}), Info{Code: Timeout}},
		"url timeout":     {wrap(&url.Error{Op: "Get", URL: "x", Err: timeoutErr{}}), Info{Code: Timeout}},
		"dns":             {dial(&net.DNSError{Err: "no such host", Name: "h", IsNotFound: true}), Info{Code: DNS}},
		"dns timeout":     {dial(&net.DNSError{Err: "timeout", Name: "h", IsTimeout: true}), Info{Code: DNS}},
		"refused":         {dial(os.NewSyscallError("connect", syscall.ECONNREFUSED)), Info{Code: Refused}},
		"windows refused": {dial(os.NewSyscallError("connectex", wsaECONNREFUSED)), Info{Code: Refused}},
		"net unreachable": {dial(os.NewSyscallError("connect", syscall.ENETUNREACH)), Info{Code: Unreachable}},
		"no route":        {dial(os.NewSyscallError("connect", syscall.EHOSTUNREACH)), Info{Code: Unreachable}},
		"unknown CA":      {wrap(x509.UnknownAuthorityError{}), Info{Code: TLS}},
		"hostname":        {wrap(x509.HostnameError{Certificate: &x509.Certificate{}, Host: "h"}), Info{Code: TLS}},
		"expired":         {wrap(x509.CertificateInvalidError{Reason: x509.Expired}), Info{Code: TLS}},
		"verification":    {wrap(&tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}), Info{Code: TLS}},
		"record header":   {wrap(tls.RecordHeaderError{Msg: "not TLS"}), Info{Code: TLS}},
		"alert":           {wrap(&net.OpError{Op: "remote error", Err: errors.New("tls: handshake failure")}), Info{Code: TLS}},
		"status":          {wrap(&StatusError{Status: 503}), Info{Code: HTTPStatus, Arg: "503"}},
		"permission":      {wrap(&fs.PathError{Op: "open", Path: "x", Err: syscall.EACCES}), Info{Code: Permission}},
		"read only":       {wrap(&fs.PathError{Op: "open", Path: "x", Err: syscall.EROFS}), Info{Code: Permission}},
		"disk full":       {wrap(&fs.PathError{Op: "write", Path: "x", Err: syscall.ENOSPC}), Info{Code: DiskFull}},
		"other":           {errors.New("boom"), Info{}},
		"canceled":        {wrap(context.Canceled), Info{}},
	} {
		if got := Classify(tc.err); got != tc.want {
			t.Errorf("%s: Classify = %+v, want %+v", name, got, tc.want)
		}
	}
}

// TestAllListsEveryCode keeps All in step with the constants.
func TestAllListsEveryCode(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "errcode.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, sp := range gd.Specs {
			vs := sp.(*ast.ValueSpec)
			if id, ok := vs.Type.(*ast.Ident); !ok || id.Name != "Code" {
				continue
			}
			v, err := strconv.Unquote(vs.Values[0].(*ast.BasicLit).Value)
			if err != nil {
				t.Fatal(err)
			}
			n++
			if !slices.Contains(All(), Code(v)) {
				t.Errorf("All lacks %q", v)
			}
		}
	}
	if n != len(All()) {
		t.Errorf("%d constants, %d codes in All", n, len(All()))
	}
}
