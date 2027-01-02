// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package portlimit

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/portlimit/portlimittest"
)

// streams is an HTTP/2 server whose limits on the requests run on clk, and
// those on the connections on another clock, which stands still, with a
// client that takes window bytes of an answer it does not read.
type streams struct {
	clk *clocktest.Fake
	ln  *Listener
	url string
	*http.Client
	// returned receives the path of each request the server is done with.
	returned chan string
}

func serveStreams(t *testing.T, window int, h func(*clocktest.Fake) http.Handler) *streams {
	t.Helper()
	inner := portlimittest.NewListener(t)
	s := &streams{clk: clocktest.New(epoch()), ln: Listen(inner, Options{Clock: clocktest.New(epoch())}), returned: make(chan string, 8)}
	next := h(s.clk)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("the request came over %s", r.Proto)
		}
		defer func() { s.returned <- r.URL.Path }()
		next.ServeHTTP(w, r)
	}))
	_ = srv.Listener.Close()
	srv.Listener, srv.EnableHTTP2 = s.ln, true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	s.url, s.Client = srv.URL, srv.Client()
	tr, ok := s.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("the client's transport is a %T", s.Transport)
	}
	tr.DialContext = func(context.Context, string, string) (net.Conn, error) { return inner.Dial(t), nil }
	tr.HTTP2 = &http.HTTP2Config{MaxReceiveBufferPerStream: window}
	return s
}

// do sends a request, with a body that goes on until the returned function
// ends it when open is true.
func (s *streams) do(t *testing.T, path string, open bool) (portlimittest.Answer, error) {
	t.Helper()
	var body io.Reader
	method := http.MethodGet
	if open {
		r, w := io.Pipe()
		t.Cleanup(func() { _ = w.Close() })
		go func() { _, _ = w.Write([]byte("hell")) }()
		method, body = http.MethodPost, r
	}
	ctx, cancel := context.WithTimeout(t.Context(), portlimittest.Waiting)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, method, s.url+path, body)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := s.Do(req)
	if err == nil {
		t.Cleanup(func() { _ = resp.Body.Close() })
	}
	return portlimittest.Answer{Response: resp}, err
}

// get expects an answer with text.
func (s *streams) get(t *testing.T, path, text string) {
	t.Helper()
	resp, err := s.do(t, path, false)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	if b, err := io.ReadAll(resp.Body); err != nil || string(b) != text {
		t.Errorf("GET %s: %q, %v, want %q", path, b, err, text)
	}
}

// TestAnswerNobodyTakesHTTP2 resets the stream of an answer whose client
// takes nothing of it, whether the handler still writes, flushes or has
// returned, and leaves the other streams of the connection alone.
func TestAnswerNobodyTakesHTTP2(t *testing.T) {
	const window = 1 << 10
	failed := make(chan error, 1)
	s := serveStreams(t, window, limited(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/returns":
			_, _ = w.Write(make([]byte, 3*window))
		case "/writes":
			_, err := w.Write(make([]byte, 1<<20))
			failed <- err
		case "/flushes":
			_, _ = w.Write(make([]byte, 3*window))
			failed <- http.NewResponseController(w).Flush()
		default:
			_, _ = io.WriteString(w, "ok")
		}
	}))
	for _, path := range []string{"/returns", "/writes", "/flushes"} {
		resp, err := s.do(t, path, false)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		portlimittest.Due(t, s.clk, s.clk.Now().Add(StallTime))
		s.clk.Advance(StallTime - time.Second)
		s.get(t, "/other", "ok")
		if got := portlimittest.Receive(t, "the other request", s.returned); got != "/other" {
			t.Fatalf("%s ended before its time", got)
		}
		s.clk.Advance(time.Second)
		if got := portlimittest.Receive(t, "the end of "+path, s.returned); got != path {
			t.Fatalf("%s ended, want %s", got, path)
		}
		if path != "/returns" {
			if err := portlimittest.Receive(t, "the error of "+path, failed); err == nil {
				t.Errorf("%s: a write that nobody took succeeded", path)
			}
		}
		if b, err := io.ReadAll(resp.Body); err == nil || len(b) > window {
			t.Errorf("%s: the client reads %d bytes and %v, want the reset of its stream", path, len(b), err)
		}
		portlimittest.Idle(t, s.clk)
	}
	s.get(t, "/other", "ok")
	if n := s.ln.Open(); n != 1 {
		t.Errorf("%d connections are open, want the one of all requests", n)
	}
}

// TestSlowAnswerHTTP2 sends an answer to its end whose client takes a piece
// of it in the time that a piece has, however long all of it takes.
func TestSlowAnswerHTTP2(t *testing.T) {
	want := bytes.Repeat([]byte("ab"), 2*pieceBytes)
	s := serveStreams(t, pieceBytes, limited(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(want) }))
	resp, err := s.do(t, "/", false)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 0, len(want))
	for range 3 {
		portlimittest.Due(t, s.clk, s.clk.Now().Add(StallTime))
		s.clk.Advance(StallTime - time.Second)
		piece := make([]byte, pieceBytes)
		if _, err := io.ReadFull(resp.Body, piece); err != nil {
			t.Fatalf("after %d bytes: %v", len(got), err)
		}
		got = append(got, piece...)
	}
	rest, err := io.ReadAll(resp.Body)
	if err != nil || !bytes.Equal(append(got, rest...), want) {
		t.Errorf("the client reads %d bytes and %v, want %d", len(got)+len(rest), err, len(want))
	}
	portlimittest.Idle(t, s.clk)
}

// TestBodyHTTP2 ends a late body with its stream alone, which the operation
// still answers, and lets an operation that reads none run at once.
func TestBodyHTTP2(t *testing.T) {
	more := make(chan struct{})
	op := func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/late":
			if _, err := io.ReadAll(r.Body); !errors.Is(err, ErrLate) || !BodyOf(r).Late() {
				t.Errorf("a late body reads %v", err)
			}
			w.WriteHeader(http.StatusBadRequest)
		case "/waits":
			w.(http.Flusher).Flush()
			<-more
			_, _ = io.WriteString(w, "ok")
		case "/left":
			_, _ = io.WriteString(w, "ok")
		}
	}
	s := serveStreams(t, 1<<16, func(clk *clocktest.Fake) http.Handler {
		mux := http.NewServeMux()
		mux.Handle("/", Limit(clk, http.HandlerFunc(op)))
		mux.Handle("/unread", Unread(clk, http.HandlerFunc(ok)))
		return mux
	})
	waits, err := s.do(t, "/waits", false)
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		resp portlimittest.Answer
		err  error
	}
	late := make(chan result, 1)
	go func() {
		resp, err := s.do(t, "/late", true)
		late <- result{resp, err}
	}()
	portlimittest.Due(t, s.clk, epoch().Add(BodyTime))
	s.clk.Advance(BodyTime)
	if got := portlimittest.Receive(t, "the answer to a late body", late); got.err != nil || got.resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("a late body: %+v", got)
	}
	close(more)
	if b, err := io.ReadAll(waits.Body); err != nil || string(b) != "ok" {
		t.Errorf("the other stream of the connection reads %q, %v", b, err)
	}
	for _, path := range []string{"/unread", "/left"} {
		resp, err := s.do(t, path, true)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if b, _ := io.ReadAll(resp.Body); resp.StatusCode != http.StatusOK || string(b) != "ok" {
			t.Errorf("%s: a body that goes on is answered %s %q", path, resp.Status, b)
		}
	}
	portlimittest.Idle(t, s.clk)
	if n := s.ln.Open(); n != 1 {
		t.Errorf("%d connections are open, want the one of all requests", n)
	}
}

// TestAnswerOfADeadline leaves a handler the deadlines of its connection.
func TestAnswerOfADeadline(t *testing.T) {
	r := serve(t, limited(func(w http.ResponseWriter, _ *http.Request) {
		if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(portlimittest.Waiting)); err != nil {
			t.Errorf("SetWriteDeadline: %v", err)
		}
		w.WriteHeader(http.StatusEarlyHints)
		_, _ = io.WriteString(w, "ok")
	}))
	c := r.dial(t)
	c.Send(post(5, "hello"))
	if resp := c.Answer(); resp.StatusCode != http.StatusEarlyHints {
		t.Errorf("the informational answer is %s", resp.Status)
	}
	if resp := c.Answer(); c.Text(resp) != "ok" {
		t.Errorf("the answer is %s", resp.Status)
	}
}
