package update

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"syscall"
	"testing"

	"seedmirage/internal/errcode"
)

func TestClassify(t *testing.T) {
	wrap := func(err error) error { return fmt.Errorf("x.tar.gz: %w", err) }
	for _, tc := range []struct {
		err  error
		want errcode.Code
	}{
		{wrap(ErrChecksum), errcode.UpdateChecksum},
		{wrap(ErrNoChecksum), errcode.UpdateNoChecksum},
		{wrap(ErrNoExecutable), errcode.UpdateNoExecutable},
		{wrap(ErrTooLarge), errcode.UpdateTooLarge},
		{wrap(ErrForeignHost), errcode.UpdateForeignHost},
		{wrap(ErrBadArchive), errcode.UpdateBadArchive},
		{ErrBusy, errcode.UpdateBusy},
		{ErrBlocked, errcode.UpdateBlocked},
		{ErrNoUpdate, errcode.UpdateNone},
		{wrap(errTooManyRedirects), errcode.Redirect},
		{badResponse{errors.New("unreadable response")}, errcode.BadResponse},
		{wrap(&net.OpError{Op: "dial", Err: &net.DNSError{Err: "no such host"}}), errcode.DNS},
		{wrap(context.DeadlineExceeded), errcode.Timeout},
		{wrap(&fs.PathError{Op: "rename", Path: "x", Err: syscall.EACCES}), errcode.Permission},
		{errors.New("boom"), ""},
	} {
		if got := Classify(tc.err).Code; got != tc.want {
			t.Errorf("Classify(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

func TestCheckerStateCarriesTheCode(t *testing.T) {
	status := http.StatusBadGateway
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"tag_name":"v1.0.0"}`))
	}))
	defer srv.Close()
	c := New(Config{Version: "1.0.0", URL: srv.URL})
	c.CheckNow(context.Background())
	if st := c.State(); st.ErrInfo != (errcode.Info{Code: errcode.HTTPStatus, Arg: "502"}) || st.Err != "HTTP 502" {
		t.Errorf("state = %+v", st)
	}
	status = http.StatusOK
	c.CheckNow(context.Background())
	if st := c.State(); st.Err != "" || st.ErrInfo != (errcode.Info{}) {
		t.Errorf("a success must clear the error and its code: %+v", st)
	}
}
