// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package h3

import (
	"cmp"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
)

// The response a client sees: its header section, informational responses,
// content, Content-Length and trailers, and that no response cut short ever
// looks complete.

// respond serves one handler and returns the response to one request.
func respond(t *testing.T, method string, h http.HandlerFunc) reply {
	t.Helper()
	var res reply
	bubble(t, func(t *testing.T, w *world) {
		w.start(h)
		c := w.dial(t)
		res = c.do(c.request(method, "/", nil, nil))
	})
	if res.status == 0 {
		t.FailNow()
	}
	return res
}

// TestHeaderSection fixes the header section at WriteHeader, whatever the
// handler does to its map before the section goes out.
func TestHeaderSection(t *testing.T) {
	res := respond(t, http.MethodGet, func(w http.ResponseWriter, _ *http.Request) {
		h := w.Header()
		h["X-Two"] = []string{"1", "2"}
		h.Set("X-Old", "old")
		h.Set("Connection", "close")
		w.WriteHeader(http.StatusAccepted)
		h.Set("X-Old", "new")
		h.Set("X-Late", "late")
		w.WriteHeader(http.StatusTeapot)
		_, _ = io.WriteString(w, "content")
	})
	if res.status != http.StatusAccepted || res.content != "content" {
		t.Errorf("status %d, content %q", res.status, res.content)
	}
	h := res.header
	if !slices.Equal(h["X-Two"], []string{"1", "2"}) || h.Get("X-Old") != "old" || h["X-Late"] != nil || h["Connection"] != nil {
		t.Errorf("header section %v", h)
	}
	if _, err := http.ParseTime(h.Get("Date")); err != nil {
		t.Errorf("Date: %v", err)
	}
}

// TestContentType sniffs the first content unless the handler decided the
// type, that there is none, or a content coding.
func TestContentType(t *testing.T) {
	const html = "<html><body></body></html>"
	for _, tt := range []struct {
		name string
		h    http.Header
		want []string
	}{
		{"sniffed", nil, []string{"text/html; charset=utf-8"}},
		{"set", http.Header{"Content-Type": {"text/plain"}}, []string{"text/plain"}},
		{"suppressed", http.Header{"Content-Type": nil}, nil},
		{"coded", http.Header{"Content-Encoding": {"br"}}, nil},
	} {
		for _, status := range []int{0, http.StatusCreated} {
			res := respond(t, http.MethodGet, func(w http.ResponseWriter, _ *http.Request) {
				for k, vs := range tt.h {
					w.Header()[k] = vs
				}
				if status != 0 {
					w.WriteHeader(status)
				}
				_, _ = io.WriteString(w, html)
			})
			if got := res.header["Content-Type"]; !slices.Equal(got, tt.want) {
				t.Errorf("%s, status %d: Content-Type %q, want %q", tt.name, status, got, tt.want)
			}
		}
	}
}

// TestResponseLength checks Content-Length: 0 where the handler wrote
// nothing, the declared value otherwise, and none under a status or for a
// request whose response has no content.
func TestResponseLength(t *testing.T) {
	for _, tt := range []struct {
		name, method string
		handler      http.HandlerFunc
		want         []string
	}{
		{"nothing written", http.MethodGet, func(http.ResponseWriter, *http.Request) {}, []string{"0"}},
		{"a status alone", http.MethodGet, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }, []string{"0"}},
		{"nothing written after a flush", http.MethodGet, func(w http.ResponseWriter, _ *http.Request) { w.(http.Flusher).Flush() }, nil},
		{"suppressed", http.MethodGet, func(w http.ResponseWriter, _ *http.Request) { w.Header()["Content-Length"] = nil }, nil},
		{"declared", http.MethodGet, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "2")
			ok(w, r)
		}, []string{"2"}},
		{"not a number", http.MethodGet, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "two")
			ok(w, r)
		}, nil},
		{"HEAD", http.MethodHead, func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("Content-Length", "1234") }, []string{"1234"}},
		{"HEAD without a length", http.MethodHead, func(http.ResponseWriter, *http.Request) {}, nil},
		{"204", http.MethodGet, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }, nil},
		{"304", http.MethodGet, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotModified) }, nil},
		{"304 with the length of the representation", http.MethodGet, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "1234")
			w.WriteHeader(http.StatusNotModified)
		}, []string{"1234"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := respond(t, tt.method, tt.handler).header["Content-Length"]; !slices.Equal(got, tt.want) {
				t.Errorf("Content-Length %q, want %q", got, tt.want)
			}
		})
	}
}

// TestWriteLimits refuses content where the response has none and past its
// Content-Length, and drops that of a HEAD response.
func TestWriteLimits(t *testing.T) {
	for _, status := range []int{http.StatusNoContent, http.StatusNotModified} {
		respond(t, http.MethodGet, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			if _, err := io.WriteString(w, "x"); !errors.Is(err, http.ErrBodyNotAllowed) {
				t.Errorf("Write under %d = %v, want http.ErrBodyNotAllowed", status, err)
			}
		})
	}
	res := respond(t, http.MethodGet, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "3")
		if n, err := io.WriteString(w, "abc"); n != 3 || err != nil {
			t.Errorf("Write = %d, %v", n, err)
		}
		if n, err := io.WriteString(w, "d"); n != 0 || !errors.Is(err, http.ErrContentLength) {
			t.Errorf("Write past Content-Length = %d, %v, want http.ErrContentLength", n, err)
		}
	})
	if res.content != "abc" {
		t.Errorf("content %q", res.content)
	}
	res = respond(t, http.MethodHead, func(w http.ResponseWriter, _ *http.Request) {
		if n, err := io.WriteString(w, "abc"); n != 3 || err != nil {
			t.Errorf("Write under HEAD = %d, %v", n, err)
		}
	})
	if res.content != "" {
		t.Errorf("a HEAD response has content %q", res.content)
	}
}

// TestInformational sends each 1xx response at once with the fields the
// handler's map holds then, but not those about content; 101 sends nothing.
func TestInformational(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.start(func(rw http.ResponseWriter, _ *http.Request) {
			h := rw.Header()
			h["Link"] = []string{"</a>; rel=preload", " </b>; rel=preload "}
			h.Set("X-Long", strings.Repeat("v", 300))
			h.Set("Content-Length", "2")
			h.Set("Trailer", "X-Sum")
			h.Set(http.TrailerPrefix+"X-Late", "1")
			h.Set("Keep-Alive", "timeout=5")
			h.Set("X-Bad", "a\r\nb")
			rw.WriteHeader(http.StatusEarlyHints)
			delete(h, "Link")
			time.Sleep(time.Second)
			rw.WriteHeader(http.StatusSwitchingProtocols)
			rw.WriteHeader(http.StatusProcessing)
			_, _ = io.WriteString(rw, "ok")
			rw.WriteHeader(http.StatusEarlyHints)
		})
		type hint struct {
			code int
			h    http.Header
		}
		var hints []hint
		var first time.Duration
		start := time.Now()
		c := w.dial(t)
		req := c.request(http.MethodGet, "/", nil, nil)
		res := c.do(req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
			Got1xxResponse: func(code int, h textproto.MIMEHeader) error {
				if hints == nil {
					first = time.Since(start)
				}
				hints = append(hints, hint{code, http.Header(h)})
				return nil
			},
		})))
		long := []string{strings.Repeat("v", 300)}
		want := []hint{
			{http.StatusEarlyHints, http.Header{"Link": {"</a>; rel=preload", "</b>; rel=preload"}, "X-Long": long}},
			{http.StatusProcessing, http.Header{"X-Long": long}},
		}
		if !reflect.DeepEqual(hints, want) {
			t.Errorf("informational responses %v, want %v", hints, want)
		}
		if first >= time.Second {
			t.Errorf("the first came after %v, with the response", first)
		}
		if res.status != http.StatusOK || res.content != "ok" || res.header["Link"] != nil {
			t.Errorf("the response is %d %q with %v", res.status, res.content, res.header)
		}
	})
}

// TestFlush delivers what was written while the handler runs on.
func TestFlush(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.start(func(rw http.ResponseWriter, _ *http.Request) {
			rc := http.NewResponseController(rw)
			if err := rc.Flush(); err != nil {
				t.Errorf("Flush = %v", err)
			}
			if err := rc.EnableFullDuplex(); err != nil {
				t.Errorf("EnableFullDuplex = %v", err)
			}
			time.Sleep(time.Second)
			_, _ = io.WriteString(rw, "abc")
			time.Sleep(time.Second)
		})
		rs := w.dial(t).open(http.MethodGet, "/", nil)
		_ = rs.Close()
		start := time.Now()
		res, err := rs.ReadResponse()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		within(t, "the header section came", time.Since(start), 2*latency)
		b := make([]byte, 8)
		if n, err := res.Body.Read(b); string(b[:n]) != "abc" || err != nil {
			t.Errorf("read %q, %v", b[:n], err)
		}
		within(t, "the content came", time.Since(start), time.Second+2*latency)
		if _, err := res.Body.Read(b); !errors.Is(err, io.EOF) {
			t.Errorf("the response ended with %v", err)
		}
		within(t, "the end came", time.Since(start), 2*time.Second+2*latency)
	})
}

// TestResponseTrailers sends the trailer fields the handler announced or set
// under http.TrailerPrefix, without those a trailer section must not hold,
// for which quic-go's client would refuse the response.
func TestResponseTrailers(t *testing.T) {
	forbidden := []string{
		"Authorization", "Cache-Control", "Connection", "Content-Encoding", "Content-Length", "Content-Range", "Content-Type", "Expect",
		"Host", "If-Match", "Keep-Alive", "Max-Forwards", "Pragma", "Proxy-Authenticate", "Proxy-Authorization", "Proxy-Connection", "Range",
		"Realm", "Te", "Trailer", "Transfer-Encoding", "Upgrade", "Www-Authenticate",
	}
	handler := func(content string, status int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			h := w.Header()
			h["Trailer"] = []string{"X-Sum, x-unset", "X-Sum"}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, content)
			h["X-Sum"] = []string{"1", "2"}
			h[http.TrailerPrefix+"grpc-status"] = []string{"0"}
			h["X-Not-Announced"] = []string{"x"}
			for _, k := range forbidden {
				h[http.TrailerPrefix+k] = []string{"x"}
			}
		}
	}
	want := http.Header{"X-Sum": {"1", "2"}, "Grpc-Status": {"0"}}
	for _, content := range []string{"content", ""} {
		res := respond(t, http.MethodGet, handler(content, http.StatusOK))
		if !reflect.DeepEqual(res.trailer, want) || res.content != content {
			t.Errorf("content %q, trailer %v; want %q, %v", res.content, res.trailer, content, want)
		}
	}
	for _, tt := range []struct {
		method string
		status int
	}{{http.MethodHead, http.StatusOK}, {http.MethodGet, http.StatusNoContent}} {
		got := respond(t, tt.method, handler("", tt.status)).trailer
		if got["X-Sum"] != nil || got["Grpc-Status"] != nil {
			t.Errorf("%s with status %d: trailer %v on a response without content", tt.method, tt.status, got)
		}
	}
}

// readAll reads a response to its end.
func readAll(rs *http3.RequestStream) error {
	_, err := readReply(rs.ReadResponse())
	return err
}

// TestCutResponse resets the stream of a response that could not be written
// whole, whichever part is missing: less content than its Content-Length
// says, or a header section, content or trailer section for which the
// client's window left no room until the write deadline.
func TestCutResponse(t *testing.T) {
	large := strings.Repeat("x", 64<<10)
	tests := []struct {
		name    string
		handler func(t *testing.T, w http.ResponseWriter)
	}{
		{"content below its length", func(_ *testing.T, w http.ResponseWriter) {
			w.Header().Set("Content-Length", "10")
			_, _ = io.WriteString(w, "abc")
		}},
		{"content", func(t *testing.T, w http.ResponseWriter) {
			if _, err := io.WriteString(w, large); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Errorf("Write = %v, want the deadline", err)
			}
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(time.Hour))
			if _, err := io.WriteString(w, "x"); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Errorf("a later Write = %v, want the deadline that passed", err)
			}
			if err := http.NewResponseController(w).Flush(); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Errorf("a later Flush = %v, want the deadline that passed", err)
			}
		}},
		{"header section", func(t *testing.T, w http.ResponseWriter) {
			w.Header().Set("X-Large", large)
			if err := http.NewResponseController(w).Flush(); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Errorf("Flush = %v, want the deadline", err)
			}
		}},
		{"header section at the end", func(_ *testing.T, w http.ResponseWriter) { w.Header().Set("X-Large", large) }},
		{"trailer section", func(_ *testing.T, w http.ResponseWriter) {
			_, _ = io.WriteString(w, "ok")
			w.Header().Set(http.TrailerPrefix+"X-Large", large)
		}},
		{"informational response", func(t *testing.T, w http.ResponseWriter) {
			w.Header().Set("Link", large)
			w.WriteHeader(http.StatusEarlyHints)
			delete(w.Header(), "Link")
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(time.Hour))
			if _, err := io.WriteString(w, "ok"); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Errorf("Write after half a frame = %v, want the deadline that passed", err)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bubble(t, func(t *testing.T, w *world) {
				w.start(func(rw http.ResponseWriter, _ *http.Request) {
					if err := http.NewResponseController(rw).SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
						t.Errorf("SetWriteDeadline = %v", err)
					}
					tt.handler(t, rw)
				})
				const window = 4 << 10
				c := w.dialWith(t, &quic.Config{InitialStreamReceiveWindow: window, MaxStreamReceiveWindow: window})
				rs := c.open(http.MethodGet, "/", nil)
				_ = rs.Close()
				time.Sleep(5 * time.Second)
				if code := streamCode(t, readAll(rs)); code != http3.ErrCodeInternalError {
					t.Errorf("reset with %v, want H3_INTERNAL_ERROR", code)
				}
			})
		})
	}
}

// TestShortResponse waits for a client that gives credit for a few bytes
// only, on the stream or on the connection, though quic-go takes a response
// shorter than a packet off the handler at once: a client that reads in time
// gets it whole, one that does not has the stream reset at the write
// deadline, and a Flush lasts as long and tells the handler which it was.
func TestShortResponse(t *testing.T) {
	const (
		window   = 16
		reads    = 500 * time.Millisecond
		deadline = time.Second
	)
	clients := []struct {
		name string
		cfg  quic.Config
	}{
		{"stream window", quic.Config{InitialStreamReceiveWindow: window, MaxStreamReceiveWindow: window}},
		{"connection window", quic.Config{InitialConnectionReceiveWindow: window, MaxConnectionReceiveWindow: window}},
	}
	tests := []struct {
		name, method, body, trailer string
		status                      int
		flush                       bool
		handler                     http.HandlerFunc
	}{
		{name: "content", body: "ok", handler: ok},
		{name: "no content", status: http.StatusNoContent, handler: func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}},
		{name: "HEAD", method: http.MethodHead, handler: ok},
		{name: "trailer section", body: "ok", trailer: "1", handler: func(w http.ResponseWriter, r *http.Request) {
			ok(w, r)
			w.Header().Set(http.TrailerPrefix+"X-Sum", "1")
		}},
		{name: "flushed header section", flush: true, handler: func(http.ResponseWriter, *http.Request) {}},
		{name: "flushed content", body: "ok", flush: true, handler: ok},
	}
	for _, c := range clients {
		for _, tt := range tests {
			// exchange serves one request and returns its stream once the
			// client let the given time pass without reading.
			exchange := func(t *testing.T, w *world, idle, lasts time.Duration, want error) *http3.RequestStream {
				w.start(func(rw http.ResponseWriter, r *http.Request) {
					start := time.Now()
					rc := http.NewResponseController(rw)
					_ = rc.SetWriteDeadline(start.Add(deadline))
					tt.handler(rw, r)
					if !tt.flush {
						return
					}
					if err := rc.Flush(); !errors.Is(err, want) {
						t.Errorf("Flush = %v, want %v", err, want)
					}
					within(t, "the Flush returned", time.Since(start), lasts)
				})
				rs := w.dialWith(t, &c.cfg).open(cmp.Or(tt.method, http.MethodGet), "/", nil)
				_ = rs.Close()
				time.Sleep(idle)
				return rs
			}
			t.Run(c.name+"/"+tt.name+"/read in time", func(t *testing.T) {
				bubble(t, func(t *testing.T, w *world) {
					rs := exchange(t, w, reads, reads, nil)
					res, err := readReply(rs.ReadResponse())
					if err != nil || res.content != tt.body || res.status != cmp.Or(tt.status, http.StatusOK) {
						t.Errorf("the response is %d %q, %v", res.status, res.content, err)
					}
					if got := res.trailer.Get("X-Sum"); got != tt.trailer {
						t.Errorf("the trailer is %q, want %q", got, tt.trailer)
					}
				})
			})
			t.Run(c.name+"/"+tt.name+"/not read", func(t *testing.T) {
				bubble(t, func(t *testing.T, w *world) {
					rs := exchange(t, w, deadline+4*latency, deadline, os.ErrDeadlineExceeded)
					if code := streamCode(t, readAll(rs)); code != http3.ErrCodeInternalError {
						t.Errorf("reset with %v, want H3_INTERNAL_ERROR", code)
					}
				})
			})
		}
	}
}

// TestInformationalPastDeadline goes on with the response when an
// informational one did not go out at all.
func TestInformationalPastDeadline(t *testing.T) {
	res := respond(t, http.MethodGet, func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		_ = rc.SetWriteDeadline(time.Now().Add(-time.Second))
		w.WriteHeader(http.StatusEarlyHints)
		_ = rc.SetWriteDeadline(time.Now().Add(time.Second))
		ok(w, r)
	})
	if res.status != http.StatusOK || res.content != "ok" {
		t.Errorf("the response is %d %q", res.status, res.content)
	}
}

// TestWriteDeadlineMoves lets another goroutine move the deadline of a write
// that waits for the client.
func TestWriteDeadlineMoves(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		done := make(chan struct{})
		w.start(func(rw http.ResponseWriter, _ *http.Request) {
			defer close(done)
			rc := http.NewResponseController(rw)
			start := time.Now()
			_ = rc.SetWriteDeadline(start.Add(time.Hour))
			go func() {
				time.Sleep(time.Second)
				_ = rc.SetWriteDeadline(start.Add(2 * time.Second))
			}()
			if _, err := rw.Write(make([]byte, 1<<20)); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Errorf("Write = %v, want the deadline", err)
			}
			within(t, "the write ended", time.Since(start), 2*time.Second)
		})
		const window = 4 << 10
		c := w.dialWith(t, &quic.Config{InitialStreamReceiveWindow: window, MaxStreamReceiveWindow: window})
		_ = c.open(http.MethodGet, "/", nil).Close()
		<-done
	})
}

// TestWriterAfterHandler fails every use of the ResponseWriter once the
// handler returned.
func TestWriterAfterHandler(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		kept := make(chan http.ResponseWriter, 1)
		w.start(func(rw http.ResponseWriter, r *http.Request) {
			ok(rw, r)
			kept <- rw
		})
		if body := w.dial(t).get("/"); body != "ok" {
			t.Fatalf("the response is %q", body)
		}
		rw := <-kept
		rc := http.NewResponseController(rw)
		rw.WriteHeader(http.StatusEarlyHints)
		_, werr := rw.Write([]byte("x"))
		for what, err := range map[string]error{
			"Write": werr, "Flush": rc.Flush(),
			"SetReadDeadline": rc.SetReadDeadline(time.Time{}), "SetWriteDeadline": rc.SetWriteDeadline(time.Time{}),
		} {
			if !errors.Is(err, errOver) {
				t.Errorf("%s after the handler returned = %v, want errOver", what, err)
			}
		}
	})
}
