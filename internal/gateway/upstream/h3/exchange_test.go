// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package h3

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/quic-go/testutils/simnet"
)

// TestExchangeMessage: what a request and its response carry arrives, and
// nothing is added on the way.
func TestExchangeMessage(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		content := strings.Repeat("0123456789", 100_000)
		w.start(func(rw http.ResponseWriter, r *http.Request) {
			if r.Host != "api.example.org" || r.RequestURI != "/path%2Fraw?q=1" || r.ContentLength != -1 {
				t.Errorf("host %q, target %q, length %d", r.Host, r.RequestURI, r.ContentLength)
			}
			names := slices.Sorted(maps.Keys(r.Header))
			if got := strings.Join(names, " "); got != "Te X-Field" || r.Header.Get("X-Field") != "a" {
				t.Errorf("the server got the fields %s", got)
			}
			b, err := io.ReadAll(r.Body)
			if err != nil || string(b) != content {
				t.Errorf("the server read %d bytes, %v", len(b), err)
			}
			if got := r.Trailer.Get("X-Sum"); got != "42" {
				t.Errorf("the server got the trailer %q", got)
			}
			rw.Header().Set("X-Answer", "b")
			rw.Header().Set("Trailer", "X-End")
			rw.WriteHeader(http.StatusCreated)
			_, _ = rw.Write(b)
			rw.Header().Set("X-End", "over")
		})
		b, f := newFeed()
		req := w.request(t.Context(), http.MethodPost, "/path%2Fraw?q=1", b)
		req.Host = "api.example.org"
		req.Header = http.Header{"X-Field": {"a"}, "Te": {"trailers"}, "User-Agent": {""}}
		req.Trailer = http.Header{"X-Sum": nil}
		req.ContentLength = -1
		w.wg.Go(func() {
			for i := 0; i < len(content); i += 1000 {
				f.next <- content[i : i+1000]
			}
			req.Trailer.Set("X-Sum", "42")
			close(f.next)
		})
		res, err := w.pool.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(res.Body)
		if err != nil || string(got) != content {
			t.Errorf("read %d bytes, %v", len(got), err)
		}
		if err := res.Body.Close(); err != nil {
			t.Errorf("Close() = %v", err)
		}
		if res.StatusCode != http.StatusCreated || res.Header.Get("X-Answer") != "b" || res.Trailer.Get("X-End") != "over" {
			t.Errorf("status %d, header %v, trailer %v", res.StatusCode, res.Header, res.Trailer)
		}
		if res.Request != req || res.ContentLength != -1 || res.ProtoMajor != 3 {
			t.Errorf("request %p, want %p; length %d; %s", res.Request, req, res.ContentLength, res.Proto)
		}
		if n := b.closed.Load(); n != 1 {
			t.Errorf("the body was closed %d times, want once", n)
		}
	})
}

// TestExchangeWithoutContent: a response that carries no content by its method
// or status ends at once and keeps the length it declares.
func TestExchangeWithoutContent(t *testing.T) {
	tests := []struct {
		method   string
		status   int
		declared string
		length   int64
	}{
		{http.MethodHead, http.StatusOK, "1234", 1234},
		{http.MethodGet, http.StatusNotModified, "1234", 1234},
		{http.MethodGet, http.StatusNoContent, "", 0},
		{http.MethodGet, http.StatusOK, "0", 0},
	}
	bubble(t, func(t *testing.T, w *world) {
		w.start(func(rw http.ResponseWriter, r *http.Request) {
			status, _ := strconv.Atoi(r.Header.Get("X-Status"))
			if l := r.Header.Get("X-Length"); l != "" {
				rw.Header().Set("Content-Length", l)
			}
			rw.WriteHeader(status)
		})
		for _, tt := range tests {
			req := w.request(t.Context(), tt.method, "/", nil)
			req.Header.Set("X-Status", strconv.Itoa(tt.status))
			req.Header.Set("X-Length", tt.declared)
			r := w.send(req)
			if r.err != nil {
				t.Errorf("%s with status %d: %v", tt.method, tt.status, r.err)
				continue
			}
			if r.StatusCode != tt.status || r.body != "" || r.ContentLength != tt.length {
				t.Errorf("%s: status %d, content %q, length %d, want %d, none, %d", tt.method, r.StatusCode, r.body, r.ContentLength, tt.status, tt.length)
			}
		}
		if n := w.dials(); n != 1 {
			t.Errorf("%d dials, want 1", n)
		}
	})
}

// TestExchangeResponseTooLarge: a header section over the bound fails the
// request and leaves the connection to others.
func TestExchangeResponseTooLarge(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.start(func(rw http.ResponseWriter, r *http.Request) {
			if n, _ := strconv.Atoi(r.URL.Query().Get("n")); n > 0 {
				rw.Header().Set("X-Large", strings.Repeat("x", n))
			}
			ok(rw, r)
		})
		w.mustGet("/?n=" + strconv.Itoa(w.cfg.MaxResponseHeaderBytes-1<<10))
		if r := w.get("/?n=" + strconv.Itoa(w.cfg.MaxResponseHeaderBytes)); r.err == nil {
			t.Error("a response over the header bound was accepted")
		} else {
			wantHandshake(t, r.err, false)
		}
		w.mustGet("/")
		if n := w.dials(); n != 1 {
			t.Errorf("%d dials, want 1", n)
		}
	})
}

// TestExchangeHooks: the hooks of the caller run beside those of the pool.
func TestExchangeHooks(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.start(func(rw http.ResponseWriter, r *http.Request) {
			rw.Header().Set("Link", "</a.css>")
			rw.WriteHeader(http.StatusEarlyHints)
			rw.Header().Del("Link")
			_, _ = io.Copy(io.Discard, r.Body)
			ok(rw, r)
		})
		events := make(chan string, 8)
		ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
			GotConn:      func(httptrace.GotConnInfo) { events <- "conn" },
			WroteHeaders: func() { events <- "header" },
			WroteRequest: func(i httptrace.WroteRequestInfo) { events <- "request " + errText(i.Err) },
			Got1xxResponse: func(code int, h textproto.MIMEHeader) error {
				events <- strconv.Itoa(code) + " " + h.Get("Link")
				return nil
			},
		})
		b, f := newFeed()
		got := w.background(w.request(ctx, http.MethodPost, "/", b))
		time.Sleep(time.Second)
		close(f.next)
		if r := <-got; r.err != nil || r.body != "ok" || r.Header.Get("Link") != "" {
			t.Fatalf("got %q, %v", r.body, r.err)
		}
		for _, want := range []string{"conn", "header", "103 </a.css>", "request none"} {
			if got := <-events; got != want {
				t.Errorf("the hooks tell %q, want %q", got, want)
			}
		}
	})
}

// errText names an error, or its absence.
func errText(err error) string {
	if err == nil {
		return "none"
	}
	return err.Error()
}

// TestExchangeMethods: every method reaches the server as it is, those among
// them that quic-go would turn into others.
func TestExchangeMethods(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.start(ok)
		methods := []string{http3.MethodGet0RTT, http3.MethodHead0RTT, http.MethodDelete, "PROPFIND"}
		for _, m := range methods {
			if r := w.send(w.request(t.Context(), m, "/", nil)); r.err != nil || r.body != "ok" {
				t.Errorf("%s: got %q, %v", m, r.body, r.err)
			}
		}
		for i, got := range w.requests() {
			if want := methods[i] + " /"; got != want {
				t.Errorf("the server got %s, want %s", got, want)
			}
		}
	})
}

// TestExchangeUnsendable: a request quic-go cannot put on the wire fails at
// once instead of waiting for its context to end.
func TestExchangeUnsendable(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.start(ok)
		w.mustGet("/")
		b := newBody(strings.NewReader("content"))
		req := w.request(t.Context(), http.MethodPost, "/", b)
		req.Header.Set("X-Field", "a\nb")
		start := time.Now()
		if r := w.send(req); r.err == nil || !strings.Contains(r.err.Error(), "X-Field") {
			t.Errorf("got %q, %v, want an error about the field", r.body, r.err)
		}
		if took := time.Since(start); took != 0 {
			t.Errorf("failed after %v, want at once", took)
		}
		if n := b.closed.Load(); n != 1 {
			t.Errorf("the body was closed %d times, want once", n)
		}
		w.mustGet("/")
		if n := w.dials(); n != 1 {
			t.Errorf("%d dials, want 1", n)
		}
	})
}

// TestExchangeBodyFails: a request whose body cannot be read to its end fails
// with the reason, whether the response has begun or not, and the server sees
// it cut.
func TestExchangeBodyFails(t *testing.T) {
	for _, begun := range []bool{false, true} {
		t.Run("response begun: "+strconv.FormatBool(begun), func(t *testing.T) {
			bubble(t, func(t *testing.T, w *world) {
				cut := make(chan error, 1)
				w.start(func(rw http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodGet {
						ok(rw, r)
						return
					}
					if begun {
						_, _ = io.WriteString(rw, "begin")
						_ = http.NewResponseController(rw).Flush()
					}
					_, err := io.ReadAll(r.Body)
					cut <- err
				})
				broken := errors.New("the client's body broke")
				b, f := newFeed()
				f.err = broken
				f.next <- "content"
				got := w.background(w.request(t.Context(), http.MethodPost, "/", b))
				time.Sleep(time.Second)
				start := time.Now()
				close(f.next)
				r := <-got
				if !errors.Is(r.err, broken) || time.Since(start) != 0 {
					t.Errorf("failed after %v with %v, want the body's error at once", time.Since(start), r.err)
				}
				if want := map[bool]string{true: "begin"}[begun]; r.body != want {
					t.Errorf("read %q of the response, want %q", r.body, want)
				}
				if err := <-cut; err == nil {
					t.Error("the server took the request as complete")
				}
				if n := b.closed.Load(); n != 1 {
					t.Errorf("the body was closed %d times, want once", n)
				}
				w.mustGet("/")
				if n := w.dials(); n != 1 {
					t.Errorf("%d dials, want 1", n)
				}
			})
		})
	}
}

// lateDone is a context whose end shows on Done later than on Err, as it does
// for a goroutine that has to wait for a processor.
type lateDone struct {
	context.Context
	done chan struct{}
}

func (c *lateDone) Done() <-chan struct{} { return c.done }

// TestExchangeAnsweredAfterItsBodyFailed: a server may answer the part of a
// request that it got before the body failed. The request fails with the body's
// error all the same, also when the answer is there before quic-go has seen the
// end of the exchange.
func TestExchangeAnsweredAfterItsBodyFailed(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		answered := make(chan error, 1)
		w.start(func(rw http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				_, err := io.ReadAll(r.Body)
				answered <- err
			}
			ok(rw, r)
		})
		w.mustGet("/")
		broken := errors.New("the client's body broke")
		b, f := newFeed()
		f.err = broken
		f.next <- "content"
		g, err := w.pool.place(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		x := newExchange(w.pool, g, w.request(t.Context(), http.MethodPost, "/", b), b)
		late := &lateDone{Context: x.Context, done: make(chan struct{})}
		x.Context = late
		time.AfterFunc(time.Second, func() { close(f.next) })
		if resp, err := x.roundTrip(); resp != nil || !errors.Is(err, broken) { //nolint:bodyclose // there is no response.
			t.Errorf("roundTrip() = %v, %v, want the body's error alone", resp, err)
		}
		if err := <-answered; err == nil {
			t.Error("the server took the request as complete")
		}
		close(late.done)
		if n := w.taken(); n != 0 {
			t.Errorf("%d places taken, want 0", n)
		}
		if n := b.closed.Load(); n != 1 {
			t.Errorf("the body was closed %d times, want once", n)
		}
		w.mustGet("/after")
		if n := w.dials(); n != 1 {
			t.Errorf("%d dials, want 1", n)
		}
	})
}

// taken returns how many places the pool's connections have taken.
func (w *world) taken() int {
	synctest.Wait()
	w.pool.mu.Lock()
	defer w.pool.mu.Unlock()
	n := 0
	for _, m := range w.pool.members {
		n += m.placed
	}
	return n
}

// TestExchangeEarlyResponse: a response that ends before its request does ends
// the request's body, also one that waits for its next bytes, and gives the
// connection back.
func TestExchangeEarlyResponse(t *testing.T) {
	for _, held := range []bool{false, true} {
		t.Run("server reads on: "+strconv.FormatBool(held), func(t *testing.T) {
			bubble(t, func(t *testing.T, w *world) {
				g := newGate(t)
				rest := make(chan error, 1)
				w.raw(func(str *quic.Stream) {
					b := make([]byte, 1<<10)
					if _, err := str.Read(b); err != nil {
						t.Error(err)
					}
					_, _ = str.Write(rawOK())
					_ = str.Close()
					if !held {
						str.CancelRead(quic.StreamErrorCode(http3.ErrCodeNoError))
						return
					}
					<-g.ch
					_, err := io.Copy(io.Discard, str)
					rest <- err
				})
				b, f := newFeed()
				f.next <- "content"
				r := <-w.background(w.request(t.Context(), http.MethodPost, "/", b))
				if r.err != nil || r.StatusCode != http.StatusOK {
					t.Fatalf("got %v", r.err)
				}
				synctest.Wait()
				if n := b.closed.Load(); n != 1 {
					t.Errorf("the body was closed %d times, want once", n)
				}
				if n := w.taken(); n != 0 {
					t.Errorf("%d places taken, want 0", n)
				}
				g.open()
				if held {
					var se *quic.StreamError
					if err := <-rest; !errors.As(err, &se) || http3.ErrCode(se.ErrorCode) != http3.ErrCodeRequestCanceled {
						t.Errorf("the server read the request to %v, want a reset with H3_REQUEST_CANCELLED", err) //nolint:misspell // RFC 9114 spells it with two letters l.
					}
				}
				time.Sleep(2 * uploadGrace)
				if n := w.open(); n != 1 {
					t.Errorf("%d connections open, want 1", n)
				}
			})
		})
	}
}

// TestExchangeStuckUpload: a server that answers and neither takes nor refuses
// the rest of the request loses the connection after a while, but not before
// the other requests on it are answered.
func TestExchangeStuckUpload(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.quic.InitialStreamReceiveWindow = 1 << 10
		w.quic.MaxStreamReceiveWindow = 1 << 10
		g := newGate(t)
		end := newGate(t)
		first := true
		w.raw(func(str *quic.Stream) {
			if _, err := str.Read(make([]byte, 1)); err != nil {
				t.Error(err)
			}
			if first {
				first = false
				_, _ = str.Write(rawOK())
				_ = str.Close()
				<-end.ch
				return
			}
			<-g.ch
			_, _ = str.Write(rawOK())
			_ = str.Close()
		})
		b := newBody(bytes.NewReader(make([]byte, 1<<20)))
		if r := w.send(w.request(t.Context(), http.MethodPost, "/", b)); r.err != nil {
			t.Fatal(r.err)
		}
		if n := b.closed.Load(); n != 1 {
			t.Errorf("the body was closed %d times, want once", n)
		}
		if n := w.taken(); n != 1 {
			t.Errorf("%d places taken, want the one of the request that is stuck", n)
		}
		held := w.background(w.request(t.Context(), http.MethodGet, "/", nil))
		time.Sleep(2 * uploadGrace)
		w.pool.mu.Lock()
		members := len(w.pool.members)
		w.pool.mu.Unlock()
		if n := w.open(); n != 1 || members != 0 {
			t.Errorf("%d connections open and %d take requests, want 1 and 0", n, members)
		}
		g.open()
		if r := <-held; r.err != nil {
			t.Errorf("the other request ended with %v", r.err)
		}
		if n := w.open(); n != 0 {
			t.Errorf("%d connections open, want 0", n)
		}
	})
}

// TestExchangeClosedEarly: closing a response before its end resets the stream,
// both halves of it while the request is not complete, and leaves the
// connection to others.
func TestExchangeClosedEarly(t *testing.T) {
	for _, uploading := range []bool{false, true} {
		t.Run("request unfinished: "+strconv.FormatBool(uploading), func(t *testing.T) {
			bubble(t, func(t *testing.T, w *world) {
				reads := make(chan error, 1)
				w.start(func(rw http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodGet {
						ok(rw, r)
						return
					}
					_, _ = io.WriteString(rw, "begin")
					_ = http.NewResponseController(rw).Flush()
					_, err := io.ReadAll(r.Body)
					<-r.Context().Done()
					reads <- err
				})
				b, f := newFeed()
				f.next <- "content"
				if !uploading {
					close(f.next)
				}
				res, err := w.pool.RoundTrip(w.request(t.Context(), http.MethodPost, "/", b))
				if err != nil {
					t.Fatal(err)
				}
				if _, err := io.ReadFull(res.Body, make([]byte, 5)); err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Second)
				for range 2 {
					if err := res.Body.Close(); err != nil {
						t.Errorf("Close() = %v", err)
					}
				}
				if err := <-reads; (err != nil) != uploading {
					t.Errorf("the server read the request to %v", err)
				}
				if _, err := res.Body.Read(make([]byte, 1)); err == nil || errors.Is(err, io.EOF) {
					t.Errorf("Read after Close = %v, want an error", err)
				}
				if n := w.taken(); n != 0 || b.closed.Load() != 1 {
					t.Errorf("%d places taken, want 0; the body was closed %d times, want once", n, b.closed.Load())
				}
				w.mustGet("/")
				if n := w.dials(); n != 1 {
					t.Errorf("%d dials, want 1", n)
				}
			})
		})
	}
}

// TestExchangeCanceled: the end of the caller's context ends the exchange with
// its cause, before the response and within it.
func TestExchangeCanceled(t *testing.T) {
	for _, begun := range []bool{false, true} {
		t.Run("response begun: "+strconv.FormatBool(begun), func(t *testing.T) {
			bubble(t, func(t *testing.T, w *world) {
				ended := make(chan struct{}, 1)
				w.start(func(rw http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/" {
						ok(rw, r)
						return
					}
					if begun {
						_, _ = io.WriteString(rw, "begin")
						_ = http.NewResponseController(rw).Flush()
					}
					<-r.Context().Done()
					ended <- struct{}{}
				})
				why := errors.New("the client left")
				ctx, cancel := context.WithCancelCause(t.Context())
				b, f := newFeed()
				f.next <- "content"
				got := w.background(w.request(ctx, http.MethodPost, "/wait", b))
				time.Sleep(time.Second)
				start := time.Now()
				cancel(why)
				r := <-got
				if !errors.Is(r.err, why) || time.Since(start) != 0 {
					t.Errorf("ended after %v with %v, want the cause at once", time.Since(start), r.err)
				}
				<-ended
				if n := w.taken(); n != 0 || b.closed.Load() != 1 {
					t.Errorf("%d places taken, want 0; the body was closed %d times, want once", n, b.closed.Load())
				}
				w.mustGet("/")
				if n := w.dials(); n != 1 {
					t.Errorf("%d dials, want 1", n)
				}
			})
		})
	}
}

// TestExchangeOutlivesItsContext: a context that ends with the response does
// not take back a request that is still on its way to a server that answered
// before it read all of it.
func TestExchangeOutlivesItsContext(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		const rounds = 20
		answer := make(chan struct{})
		read := make(chan string)
		w.raw(func(str *quic.Stream) {
			if _, err := str.Read(make([]byte, 1)); err != nil {
				t.Error(err)
			}
			<-answer
			_, _ = str.Write(rawOK())
			_ = str.Close()
			b, err := io.ReadAll(str)
			read <- string(b) + " " + errText(err)
		})
		for range rounds {
			ctx, cancel := context.WithCancel(t.Context())
			b, f := newFeed()
			req := w.request(ctx, http.MethodPost, "/", b)
			sent := make(chan struct{})
			req = req.WithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
				WroteRequest: func(httptrace.WroteRequestInfo) { close(sent) },
			}))
			got := w.background(req)
			time.Sleep(100 * time.Millisecond)
			// The content and the end of the request get lost on their way.
			w.router.dropping(func(p simnet.Packet) bool { return p.To.String() == w.addr.String() })
			f.next <- "content"
			close(f.next)
			<-sent
			synctest.Wait()
			answer <- struct{}{}
			if r := <-got; r.err != nil {
				t.Fatal(r.err)
			}
			cancel()
			synctest.Wait()
			w.router.dropping(nil)
			if got := <-read; !strings.HasSuffix(got, "content none") {
				t.Fatalf("the server read %q, want the whole request", got)
			}
		}
	})
}

// TestExchangeHeaderStopped: a server that refuses a request before it took
// the whole header gives its answer, and the body, never sent, is closed.
func TestExchangeHeaderStopped(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.quic.InitialStreamReceiveWindow = 1 << 10
		w.quic.MaxStreamReceiveWindow = 1 << 10
		w.raw(func(str *quic.Stream) {
			if _, err := str.Read(make([]byte, 1)); err != nil {
				t.Error(err)
			}
			str.CancelRead(quic.StreamErrorCode(http3.ErrCodeNoError))
			time.Sleep(time.Second)
			_, _ = str.Write(rawOK())
			_ = str.Close()
		})
		b := newBody(strings.NewReader("content"))
		req := w.request(t.Context(), http.MethodPost, "/", b)
		req.Header.Set("X-Large", strings.Repeat("x", 8<<10))
		if r := w.send(req); r.err != nil || r.StatusCode != http.StatusOK {
			t.Fatalf("got %v, want the server's answer", r.err)
		}
		if n := w.taken(); n != 0 || b.closed.Load() != 1 {
			t.Errorf("%d places taken, want 0; the body was closed %d times, want once", n, b.closed.Load())
		}
		time.Sleep(2 * uploadGrace)
		if n := w.open(); n != 1 {
			t.Errorf("%d connections open, want 1", n)
		}
	})
}
