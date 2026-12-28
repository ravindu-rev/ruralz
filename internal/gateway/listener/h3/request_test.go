// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package h3

import (
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
)

// The request a handler sees: its fields, whether it has content, its
// content and trailers, and what the client's end of it does to the
// handler.

// frames joins HTTP/3 frames.
func frames(fs ...[]byte) []byte { return slices.Concat(fs...) }

// trailerFrame returns the HEADERS frame of a trailer section.
func trailerFrame(fields ...string) []byte {
	s := newSection()
	for field := range slices.Chunk(fields, 2) {
		s.add(field[0], field[1])
	}
	return s.frame()
}

func TestRequestFields(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		seen := make(chan *http.Request, 1)
		w.start(func(rw http.ResponseWriter, r *http.Request) {
			seen <- r
			ok(rw, r)
		})
		c := w.dial(t)
		c.do(c.request(http.MethodPost, "/a/b?c=d", strings.NewReader("abc"), http.Header{"X-Two": {"1", "2"}}))
		r := <-seen
		if r.Proto != "HTTP/3.0" || r.ProtoMajor != 3 || r.ProtoMinor != 0 {
			t.Errorf("protocol %q %d.%d", r.Proto, r.ProtoMajor, r.ProtoMinor)
		}
		if r.Method != http.MethodPost || r.Host != testHost || r.RequestURI != "/a/b?c=d" || r.URL.Path != "/a/b" || r.URL.RawQuery != "c=d" {
			t.Errorf("request %s %s %s", r.Method, r.Host, r.RequestURI)
		}
		if r.TLS == nil || r.TLS.ServerName != testHost || !r.TLS.HandshakeComplete {
			t.Errorf("TLS state %+v", r.TLS)
		}
		if r.RemoteAddr != "10.0.1.1:40001" || r.ContentLength != 3 || !slices.Equal(r.Header["X-Two"], []string{"1", "2"}) {
			t.Errorf("from %s, %d bytes, %q", r.RemoteAddr, r.ContentLength, r.Header)
		}
	})
}

// TestExtendedConnect shows the handler the request's HTTP version, not the
// :protocol quic-go puts in its place.
func TestExtendedConnect(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		seen := make(chan string, 1)
		w.start(func(rw http.ResponseWriter, r *http.Request) {
			seen <- r.Method + " " + r.Proto
			rw.WriteHeader(http.StatusNotFound)
		})
		s := newSection()
		for _, kv := range [][2]string{{":method", "CONNECT"}, {":protocol", "websocket"}, {":scheme", "https"}, {":authority", testHost}, {":path", "/"}} {
			s.add(kv[0], kv[1])
		}
		openRaw(t, w.raw(t), s.frame())
		if got := <-seen; got != "CONNECT HTTP/3.0" {
			t.Errorf("the handler saw %s", got)
		}
	})
}

// TestRequestContent finds out whether a request has content where its
// header section does not tell, waiting at most 200 ms and only where
// content is unusual.
func TestRequestContent(t *testing.T) {
	type sent struct {
		b     []byte
		after time.Duration
		end   bool
	}
	get, post := headers(http.MethodGet, "/"), headers(http.MethodPost, "/")
	empty := headers(http.MethodPost, "/", "content-length", "0", "trailer", "x-sum")
	tests := []struct {
		name   string
		sent   []sent
		length int64
		none   bool // the handler gets http.NoBody
		wait   time.Duration
		body   string
		sum    []string
	}{
		{"GET that ended", []sent{{b: get, end: true}}, 0, true, 0, "", nil},
		{"GET that ends late", []sent{{b: get}, {after: 100 * time.Millisecond, end: true}}, 0, true, 100 * time.Millisecond, "", nil},
		{"GET that does not end", []sent{{b: get}, {after: time.Second, end: true}}, -1, false, settleWait, "", nil},
		{"GET with content", []sent{{b: frames(get, data("abc")), end: true}}, -1, false, 0, "abc", nil},
		{"GET with late content", []sent{{b: get}, {b: data("abc"), after: time.Second, end: true}}, -1, false, settleWait, "abc", nil},
		{"HEAD that ended", []sent{{b: headers(http.MethodHead, "/"), end: true}}, 0, true, 0, "", nil},
		{"DELETE with a length", []sent{{b: frames(headers(http.MethodDelete, "/", "content-length", "3"), data("abc")), end: true}}, 3, false, 0, "abc", nil},
		{"POST that ended", []sent{{b: post, end: true}}, 0, true, 0, "", nil},
		{"POST that goes on", []sent{{b: post}, {b: data("abc"), after: time.Second, end: true}}, -1, false, 0, "abc", nil},
		{"POST with content", []sent{{b: frames(post, data("abc")), end: true}}, -1, false, 0, "abc", nil},
		{"length 0 that ended", []sent{{b: empty, end: true}}, 0, true, 0, "", nil},
		{"length 0 that does not end", []sent{{b: empty}}, 0, true, settleWait, "", nil},
		{"length 0 with an empty DATA frame", []sent{{b: frames(empty, data("")), end: true}}, 0, true, 0, "", nil},
		{"length 0 with trailers", []sent{{b: frames(empty, trailerFrame("x-sum", "7")), end: true}}, 0, true, 0, "", []string{"7"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bubble(t, func(t *testing.T, w *world) {
				type result struct {
					length int64
					none   bool
					at     time.Time
					body   string
					err    error
					sum    []string
				}
				got := make(chan result, 1)
				w.start(func(_ http.ResponseWriter, r *http.Request) {
					res := result{length: r.ContentLength, none: r.Body == http.NoBody, at: time.Now()}
					b, err := io.ReadAll(r.Body)
					res.body, res.err, res.sum = string(b), err, r.Trailer["X-Sum"]
					got <- res
				})
				qc := w.raw(t)
				time.Sleep(time.Second)
				start := time.Now().Add(latency)
				str := openRaw(t, qc, nil)
				for _, s := range tt.sent {
					time.Sleep(s.after)
					if _, err := str.Write(s.b); err != nil {
						t.Fatal(err)
					}
					if s.end {
						_ = str.Close()
					}
				}
				res := <-got
				if res.length != tt.length || res.none != tt.none {
					t.Errorf("ContentLength %d, no content %v; want %d, %v", res.length, res.none, tt.length, tt.none)
				}
				if wait := res.at.Sub(start); wait != tt.wait {
					t.Errorf("the handler waited %v, want %v", wait, tt.wait)
				}
				if res.err != nil || res.body != tt.body || !slices.Equal(res.sum, tt.sum) {
					t.Errorf("content %q, %v, trailer %q; want %q, %q", res.body, res.err, res.sum, tt.body, tt.sum)
				}
			})
		})
	}
}

// TestRequestThatNeedsNoHandler resets a request that proved malformed, or
// that its client gave up, before the handler sees it.
func TestRequestThatNeedsNoHandler(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		var calls atomic.Int32
		w.start(func(rw http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			ok(rw, r)
		})
		qc := w.raw(t)
		str := openRaw(t, qc, frames(headers(http.MethodPost, "/", "content-length", "0"), data("abc")))
		if code := resetCode(t, str); code != http3.ErrCodeMessageError {
			t.Errorf("content past a length of 0: reset with %v, want H3_MESSAGE_ERROR", code)
		}
		str = openRaw(t, qc, headers(http.MethodGet, "/"))
		time.Sleep(4 * latency)
		str.CancelWrite(quic.StreamErrorCode(http3.ErrCodeRequestCanceled))
		if code := resetCode(t, str); code != http3.ErrCodeInternalError {
			t.Errorf("a request given up: reset with %v, want H3_INTERNAL_ERROR", code)
		}
		if n := calls.Load(); n != 0 {
			t.Errorf("the handler ran %d times", n)
		}
	})
}

// TestRequestTrailers fills the announced trailer fields in once the
// content ended, in the map the handler holds since the request began, and
// drops one no Trailer field announced.
func TestRequestTrailers(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		type result struct {
			before, after http.Header
			body          string
		}
		got := make(chan result, 1)
		w.start(func(rw http.ResponseWriter, r *http.Request) {
			tr := r.Trailer
			res := result{before: maps.Clone(tr)}
			b, _ := io.ReadAll(r.Body)
			res.body, res.after = string(b), tr
			got <- res
			ok(rw, r)
		})
		str := openRaw(t, w.raw(t), frames(headers(http.MethodPost, "/", "trailer", "x-sum, x-unset"), data("abc"), data("def"),
			trailerFrame("x-sum", "1", "x-sum", "2", "x-surprise", "3")))
		_ = str.Close()
		res := <-got
		if want := (http.Header{"X-Sum": nil, "X-Unset": nil}); !reflect.DeepEqual(res.before, want) {
			t.Errorf("Trailer before the content = %v, want %v", res.before, want)
		}
		if want := (http.Header{"X-Sum": {"1", "2"}, "X-Unset": nil}); !reflect.DeepEqual(res.after, want) {
			t.Errorf("Trailer after the content = %v, want %v", res.after, want)
		}
		if res.body != "abcdef" {
			t.Errorf("content %q", res.body)
		}
	})
}

// TestContentAgainstItsLength ends the read of content that is not what
// Content-Length says, and resets the stream with H3_MESSAGE_ERROR.
func TestContentAgainstItsLength(t *testing.T) {
	for _, tt := range []struct {
		name, length string
		want         error
	}{
		{"shorter", "10", io.ErrUnexpectedEOF},
		{"longer", "2", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bubble(t, func(t *testing.T, w *world) {
				got := make(chan error, 1)
				w.start(func(_ http.ResponseWriter, r *http.Request) {
					_, err := io.ReadAll(r.Body)
					got <- err
					panic(http.ErrAbortHandler)
				})
				str := openRaw(t, w.raw(t), frames(headers(http.MethodPost, "/", "content-length", tt.length), data("abc")))
				_ = str.Close()
				if err := <-got; err == nil || tt.want != nil && !errors.Is(err, tt.want) {
					t.Errorf("the read ended with %v, want %v", err, tt.want)
				}
				if code := resetCode(t, str); code != http3.ErrCodeMessageError {
					t.Errorf("reset with %v, want H3_MESSAGE_ERROR", code)
				}
			})
		})
	}
}

// TestDeclaredContentWaitsForItsEnd gives the handler the last of a declared
// length once the stream ended behind it, and never the whole of it when more
// content follows, however late: an Upstream would take that request for
// complete.
func TestDeclaredContentWaitsForItsEnd(t *testing.T) {
	head := headers(http.MethodPost, "/", "content-length", "6", "trailer", "x-sum")
	for _, tt := range []struct {
		name string
		// first is sent at once and then a second later; end ends the stream
		// with then.
		first, then []byte
		end         bool
		want        string
		err         error
		at          time.Duration
		sum         []string
	}{
		{"ends at once", nil, nil, true, "abcdef", nil, time.Second, nil},
		{"ends with the content", frames(data("abc"), data("def")), nil, true, "abcdef", nil, time.Second, nil},
		{"ends after trailers", data("abcdef"), trailerFrame("x-sum", "7"), true, "abcdef", nil, time.Second, []string{"7"}},
		{"more in the same frame", data("abcdefg"), nil, true, "", nil, 0, nil},
		{"more in a later frame", data("abcdef"), data("g"), true, "", nil, time.Second, nil},
		{"never ends", data("abcdef"), nil, false, "", os.ErrDeadlineExceeded, 5 * time.Second, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bubble(t, func(t *testing.T, w *world) {
				type result struct {
					body string
					err  error
					at   time.Time
					sum  []string
				}
				got := make(chan result, 1)
				w.start(func(rw http.ResponseWriter, r *http.Request) {
					_ = http.NewResponseController(rw).SetReadDeadline(time.Now().Add(5 * time.Second))
					b, err := io.ReadAll(r.Body)
					got <- result{string(b), err, time.Now(), r.Trailer["X-Sum"]}
				})
				str := openRaw(t, w.raw(t), frames(head, tt.first))
				start := time.Now()
				time.Sleep(time.Second)
				then := tt.then
				if tt.first == nil {
					then = data("abcdef")
				}
				if _, err := str.Write(then); err != nil && tt.want != "" {
					t.Fatal(err)
				}
				if tt.end {
					_ = str.Close()
				}
				res := <-got
				within(t, "the handler had the end", res.at.Sub(start), tt.at)
				switch {
				case tt.want != "":
					if res.err != nil || res.body != tt.want || !slices.Equal(res.sum, tt.sum) {
						t.Errorf("content %q, %v, trailer %q; want %q, %q", res.body, res.err, res.sum, tt.want, tt.sum)
					}
				case res.err == nil || len(res.body) >= 6 || tt.err != nil && !errors.Is(res.err, tt.err):
					t.Errorf("content %q, %v; want less than the 6 bytes declared and an error (%v)", res.body, res.err, tt.err)
				}
			})
		})
	}
}

// TestClientEndsRequest ends the request's context, and a read or write of
// the handler, when the client resets the request, stops reading the
// response, or closes the connection.
func TestClientEndsRequest(t *testing.T) {
	const code = quic.StreamErrorCode(http3.ErrCodeRequestCanceled)
	for _, tt := range []struct {
		name string
		end  func(*quic.Conn, *quic.Stream)
		// what the handler does until the client ends the request.
		use func(http.ResponseWriter, *http.Request) error
	}{
		{
			"reset while the content is read", func(_ *quic.Conn, s *quic.Stream) { s.CancelWrite(code) },
			func(_ http.ResponseWriter, r *http.Request) error { _, err := io.Copy(io.Discard, r.Body); return err },
		},
		{
			"stop while the response is written", func(_ *quic.Conn, s *quic.Stream) { s.CancelRead(code) },
			func(w http.ResponseWriter, _ *http.Request) error {
				for {
					if _, err := w.Write(make([]byte, 1000)); err != nil {
						return err
					}
					time.Sleep(time.Second)
				}
			},
		},
		{
			"stop while the handler waits", func(_ *quic.Conn, s *quic.Stream) { s.CancelRead(code) },
			func(_ http.ResponseWriter, r *http.Request) error { <-r.Context().Done(); return r.Context().Err() },
		},
		{
			"close while the handler waits", func(c *quic.Conn, _ *quic.Stream) { _ = c.CloseWithError(0x100, "") },
			func(_ http.ResponseWriter, r *http.Request) error { <-r.Context().Done(); return r.Context().Err() },
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bubble(t, func(t *testing.T, w *world) {
				type result struct {
					err, ctx error
				}
				got := make(chan result, 1)
				w.start(func(rw http.ResponseWriter, r *http.Request) {
					err := tt.use(rw, r)
					time.Sleep(time.Millisecond)
					got <- result{err, r.Context().Err()}
					panic(http.ErrAbortHandler)
				})
				qc := w.raw(t)
				str := openRaw(t, qc, frames(headers(http.MethodPost, "/"), data("abc")))
				time.Sleep(10 * time.Second)
				tt.end(qc, str)
				if res := <-got; res.err == nil || !errors.Is(res.ctx, context.Canceled) {
					t.Errorf("the handler's call ended with %v and its context with %v", res.err, res.ctx)
				}
			})
		})
	}
}

// TestReadDeadline ends the read of content that does not come at the
// deadline http.ResponseController set, wherever it was moved to while the
// read waits, and leaves the response to the handler.
func TestReadDeadline(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.start(func(rw http.ResponseWriter, r *http.Request) {
			rc := http.NewResponseController(rw)
			start := time.Now()
			if err := rc.SetReadDeadline(start.Add(time.Second)); err != nil {
				t.Errorf("SetReadDeadline = %v", err)
			}
			go func() {
				time.Sleep(500 * time.Millisecond)
				_ = rc.SetReadDeadline(start.Add(3 * time.Second))
			}()
			b := make([]byte, 8)
			if n, err := r.Body.Read(b); n != 3 || err != nil {
				t.Errorf("Read = %d, %v; want the content that came", n, err)
			}
			if _, err := r.Body.Read(b); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Errorf("Read = %v, want the deadline", err)
			}
			within(t, "the read ended", time.Since(start), 3*time.Second)
			_ = rc.SetReadDeadline(time.Now().Add(time.Hour))
			if _, err := r.Body.Read(b); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Errorf("a later Read = %v, want the deadline that passed", err)
			}
			rw.WriteHeader(http.StatusRequestTimeout)
		})
		c := w.dial(t)
		rs := c.open(methodReport, "/", nil)
		if _, err := rs.Write([]byte("abc")); err != nil {
			t.Fatal(err)
		}
		if res, err := readReply(rs.ReadResponse()); err != nil || res.status != http.StatusRequestTimeout {
			t.Errorf("the response is %v, %v", res, err)
		}
	})
}

// TestBodyClose ends a read under way and every later one when the body is
// closed or the handler returns, and no deadline set later revives it.
func TestBodyClose(t *testing.T) {
	for _, tt := range []struct {
		name  string
		close bool
	}{{"closed by the handler", true}, {"handler returned", false}} {
		t.Run(tt.name, func(t *testing.T) {
			bubble(t, func(t *testing.T, w *world) {
				first, second := make(chan error, 1), make(chan error, 1)
				w.start(func(rw http.ResponseWriter, r *http.Request) {
					rc := http.NewResponseController(rw)
					go func() {
						_, err := r.Body.Read(make([]byte, 1))
						first <- err
						_, err = r.Body.Read(make([]byte, 1))
						second <- err
					}()
					time.Sleep(time.Second)
					if tt.close {
						if err := r.Body.Close(); err != nil {
							t.Errorf("Close = %v", err)
						}
						if err := rc.SetReadDeadline(time.Now().Add(time.Hour)); err != nil {
							t.Errorf("SetReadDeadline after Close = %v", err)
						}
						<-w.held
					}
				})
				c := w.dial(t)
				start := time.Now()
				rs := c.open(methodReport, "/", nil)
				if err := <-first; !errors.Is(err, http.ErrBodyReadAfterClose) {
					t.Errorf("the read under way ended with %v", err)
				}
				within(t, "it ended", time.Since(start), time.Second)
				if err := <-second; !errors.Is(err, http.ErrBodyReadAfterClose) {
					t.Errorf("a later read = %v", err)
				}
				w.release()
				if err := readAll(rs); err != nil {
					t.Errorf("the response: %v", err)
				}
			})
		})
	}
}

// TestUnreadContent answers a request whose content the handler does not
// read: the client gets the whole response, and learns with H3_NO_ERROR
// that it can stop sending.
func TestUnreadContent(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.start(ok)
		c := w.dial(t)
		rs := c.open(methodReport, "/", nil)
		_, err := rs.Write(make([]byte, 4<<20))
		if code := streamCode(t, err); code != http3.ErrCodeNoError {
			t.Errorf("the client was stopped with %v, want H3_NO_ERROR", code)
		}
		if res, err := readReply(rs.ReadResponse()); err != nil || res.content != "ok" {
			t.Errorf("the response is %q, %v", res.content, err)
		}
	})
}

// TestExpectContinue sends 100 Continue as the handler first reads the
// content, never once the final status went out, and hides the field from
// the handler, whatever it expects.
func TestExpectContinue(t *testing.T) {
	read := func(w http.ResponseWriter, r *http.Request) { _, _ = io.Copy(w, r.Body) }
	for _, tt := range []struct {
		name, expect string
		length       string
		handler      http.HandlerFunc
		status       int
		continued    bool
	}{
		{"the handler reads", "100-continue", "3", read, http.StatusOK, true},
		{"unknown length", "100-Continue", "", read, http.StatusOK, true},
		{"the handler refuses", "100-continue", "3", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }, http.StatusUnauthorized, false},
		{"the handler answers first", "100-continue", "3", func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "first")
			_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(time.Second))
			_, _ = io.Copy(io.Discard, r.Body)
		}, http.StatusOK, false},
		{"another expectation", "something", "3", read, http.StatusOK, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bubble(t, func(t *testing.T, w *world) {
				w.start(func(rw http.ResponseWriter, r *http.Request) {
					if v, ok := r.Header["Expect"]; ok {
						t.Errorf("the handler sees Expect: %q", v)
					}
					tt.handler(rw, r)
				})
				c := w.dial(t)
				fields := http.Header{"Expect": {tt.expect}}
				pr, pw := io.Pipe()
				defer func() { _ = pw.Close() }()
				var codes []int
				req := c.request(http.MethodPut, "/", pr, fields)
				if tt.length != "" {
					req.ContentLength = int64(len("abc"))
				}
				req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
					Got1xxResponse: func(code int, _ textproto.MIMEHeader) error {
						codes = append(codes, code)
						go func() {
							_, _ = io.WriteString(pw, "abc")
							_ = pw.Close()
						}()
						return nil
					},
				}))
				if !tt.continued && tt.status == http.StatusOK && tt.expect != "100-continue" {
					go func() {
						time.Sleep(time.Second)
						_, _ = io.WriteString(pw, "abc")
						_ = pw.Close()
					}()
				}
				res := c.do(req)
				if res.status != tt.status {
					t.Errorf("status %d, want %d", res.status, tt.status)
				}
				if tt.continued != slices.Equal(codes, []int{http.StatusContinue}) || !tt.continued && len(codes) > 0 {
					t.Errorf("informational responses %v, want 100: %v", codes, tt.continued)
				}
				if tt.continued && res.content != "abc" {
					t.Errorf("the handler read %q", res.content)
				}
			})
		})
	}
}
