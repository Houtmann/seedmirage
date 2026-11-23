// Package trackertest provides a fake HTTP tracker for tests (and capture mode).
// It reads requests on a custom TCP listener in order to keep the raw
// lines: header order, exact query (%xx bytes intact).
package trackertest

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"time"
)

const maxHeaderLines = 100

// TB is the subset of testing.TB used by the fake trackers:
// *testing.T and *testing.B satisfy it, and capture mode (outside tests) can
// provide its own implementation without importing "testing".
type TB interface {
	Helper()
	Fatalf(format string, args ...any)
	Cleanup(func())
}

// Header is a header as received (raw name and value).
type Header struct {
	Name  string
	Value string
}

// Request is a received request, without any normalization.
type Request struct {
	Method   string
	RawURI   string // request target as sent (path + ?query)
	Path     string
	RawQuery string // without the '?', %xx bytes preserved
	Proto    string
	Headers  []Header // in order of reception
	// Lines: request line then raw header lines, without CRLF.
	Lines      []string
	Body       []byte
	RemoteAddr string
}

// HeaderValue returns the first value of the header name (case-insensitive).
func (r Request) HeaderValue(name string) string {
	for _, h := range r.Headers {
		if strings.EqualFold(h.Name, name) {
			return h.Value
		}
	}
	return ""
}

// HeaderNames returns the header names in received order.
func (r Request) HeaderNames() []string {
	names := make([]string, len(r.Headers))
	for i, h := range r.Headers {
		names[i] = h.Name
	}
	return names
}

// Response describes the response to send.
type Response struct {
	Status  int      // 0 = 200
	Headers []Header // additional headers
	Body    []byte
	// DeclaredLength: value of Content-Length if it must differ from len(Body)
	// (truncated body); 0 = len(Body).
	DeclaredLength int
	// Hang: never respond (simulates a timeout); the connection is closed when the tracker stops.
	Hang bool
	// Close: close the connection without responding.
	Close bool
}

// OK returns a standard bencoded response.
func OK(interval, complete, incomplete int) Response {
	return Response{Body: fmt.Appendf(nil, "d8:completei%de10:incompletei%de8:intervali%dee", complete, incomplete, interval)}
}

// Failure returns an HTTP 200 response carrying a "failure reason".
func Failure(reason string) Response {
	return Response{Body: fmt.Appendf(nil, "d14:failure reason%d:%se", len(reason), reason)}
}

// ServerError returns an HTTP 500.
func ServerError() Response {
	return Response{Status: http.StatusInternalServerError, Body: []byte("internal error")}
}

// Timeout returns a response that never comes.
func Timeout() Response { return Response{Hang: true} }

// HTTPTracker is a fake HTTP tracker.
type HTTPTracker struct {
	t  TB // nil outside tests (ListenHTTP): only WaitRequests uses it
	ln net.Listener

	mu      sync.Mutex
	reqs    []Request
	handler func(Request) Response
	changed chan struct{} // closed and replaced on each received request
	conns   map[net.Conn]struct{}
	closed  bool

	done chan struct{}
	wg   sync.WaitGroup
}

// NewHTTP starts a tracker on 127.0.0.1 (free port) stopped by t.Cleanup.
func NewHTTP(t TB) *HTTPTracker {
	t.Helper()
	h, err := ListenHTTP("127.0.0.1:0")
	if err != nil {
		t.Fatalf("trackertest: listen: %v", err)
		return nil
	}
	h.t = t
	t.Cleanup(h.Close)
	return h
}

// ListenHTTP starts a tracker on addr (capture mode, outside tests); the caller
// must call Close. The tracker answers interval=1800 by default.
func ListenHTTP(addr string) (*HTTPTracker, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	h := &HTTPTracker{
		ln:      ln,
		handler: func(Request) Response { return OK(1800, 10, 5) },
		changed: make(chan struct{}),
		conns:   make(map[net.Conn]struct{}),
		done:    make(chan struct{}),
	}
	h.wg.Add(1)
	go h.acceptLoop()
	return h, nil
}

// Close stops the tracker and waits for all its goroutines. Idempotent.
func (h *HTTPTracker) Close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	close(h.done)
	_ = h.ln.Close()
	for c := range h.conns {
		_ = c.Close()
	}
	h.mu.Unlock()
	h.wg.Wait()
}

// Addr returns "127.0.0.1:port".
func (h *HTTPTracker) Addr() string { return h.ln.Addr().String() }

// AnnounceURL returns the announce URL, without query.
func (h *HTTPTracker) AnnounceURL() string { return "http://" + h.Addr() + "/announce" }

// Respond replaces the response generator (default: interval=1800, complete=10, incomplete=5).
func (h *HTTPTracker) Respond(fn func(Request) Response) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.handler = fn
}

// Requests returns a copy of the received requests, in order of arrival.
func (h *HTTPTracker) Requests() []Request {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]Request, len(h.reqs))
	for i, r := range h.reqs {
		out[i] = r.clone()
	}
	return out
}

// WaitRequests waits until at least n requests have been received; fails the test after timeout.
// To be called from the test goroutine.
func (h *HTTPTracker) WaitRequests(n int, timeout time.Duration) []Request {
	h.t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		h.mu.Lock()
		count, ch := len(h.reqs), h.changed
		h.mu.Unlock()
		if count >= n {
			return h.Requests()
		}
		select {
		case <-ch:
		case <-deadline.C:
			h.t.Fatalf("trackertest: %d request(s) received out of %d expected after %v", count, n, timeout)
			return nil
		}
	}
}

func (r Request) clone() Request {
	r.Headers = append([]Header(nil), r.Headers...)
	r.Lines = append([]string(nil), r.Lines...)
	r.Body = append([]byte(nil), r.Body...)
	return r
}

func (h *HTTPTracker) acceptLoop() {
	defer h.wg.Done()
	for {
		c, err := h.ln.Accept()
		if err != nil {
			return
		}
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			_ = c.Close()
			return
		}
		h.conns[c] = struct{}{}
		h.wg.Add(1)
		h.mu.Unlock()
		go h.serve(c)
	}
}

func (h *HTTPTracker) serve(c net.Conn) {
	defer h.wg.Done()
	defer func() {
		_ = c.Close()
		h.mu.Lock()
		delete(h.conns, c)
		h.mu.Unlock()
	}()
	br := bufio.NewReader(c)
	for {
		req, err := readRequest(br)
		if err != nil {
			return
		}
		req.RemoteAddr = c.RemoteAddr().String()

		h.mu.Lock()
		h.reqs = append(h.reqs, req.clone())
		close(h.changed)
		h.changed = make(chan struct{})
		handler := h.handler
		h.mu.Unlock()

		resp := handler(req)
		if resp.Hang {
			<-h.done
			return
		}
		if resp.Close {
			return
		}
		if err := writeResponse(c, resp); err != nil {
			return
		}
		if strings.EqualFold(req.HeaderValue("Connection"), "close") {
			return
		}
	}
}

// readRequest reads a request while keeping the raw lines.
func readRequest(br *bufio.Reader) (Request, error) {
	tp := textproto.NewReader(br)
	line, err := tp.ReadLine()
	if err != nil {
		return Request{}, err
	}
	parts := strings.SplitN(line, " ", 3)
	if len(parts) != 3 {
		return Request{}, fmt.Errorf("invalid request line %q", line)
	}
	req := Request{Method: parts[0], RawURI: parts[1], Proto: parts[2], Lines: []string{line}}
	req.Path, req.RawQuery, _ = strings.Cut(req.RawURI, "?")
	for {
		l, err := tp.ReadLine()
		if err != nil {
			return Request{}, err
		}
		if l == "" {
			break
		}
		if len(req.Headers) >= maxHeaderLines {
			return Request{}, errors.New("too many headers")
		}
		req.Lines = append(req.Lines, l)
		name, value, ok := strings.Cut(l, ":")
		if !ok {
			return Request{}, fmt.Errorf("invalid header %q", l)
		}
		req.Headers = append(req.Headers, Header{Name: name, Value: strings.TrimSpace(value)})
	}
	if cl := req.HeaderValue("Content-Length"); cl != "" {
		n, err := strconv.ParseInt(cl, 10, 64)
		if err != nil || n < 0 || n > 1<<20 {
			return Request{}, fmt.Errorf("invalid Content-Length %q", cl)
		}
		req.Body = make([]byte, n)
		if _, err := io.ReadFull(br, req.Body); err != nil {
			return Request{}, err
		}
	}
	return req, nil
}

func writeResponse(w io.Writer, r Response) error {
	status := r.Status
	if status == 0 {
		status = http.StatusOK
	}
	var b strings.Builder
	fmt.Fprintf(&b, "HTTP/1.1 %d %s\r\n", status, http.StatusText(status))
	b.WriteString("Content-Type: text/plain\r\n")
	for _, h := range r.Headers {
		fmt.Fprintf(&b, "%s: %s\r\n", h.Name, h.Value)
	}
	n := len(r.Body)
	if r.DeclaredLength > 0 {
		n = r.DeclaredLength
	}
	fmt.Fprintf(&b, "Content-Length: %d\r\n\r\n", n)
	b.Write(r.Body)
	_, err := io.WriteString(w, b.String())
	return err
}
