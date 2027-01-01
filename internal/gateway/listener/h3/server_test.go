// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package h3

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// The Server: its bounds, the graceful and the immediate end of its
// connections, and what a failing handler does to a request.

// TestReadHeaderTimeout resets a stream whose header section is not
// complete 10 s after it opened, and no other stream of the connection.
func TestReadHeaderTimeout(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.start(ok)
		c := w.dial(t)
		whole := headers(http.MethodGet, "/")
		start := time.Now()
		str := openRaw(t, c.qc, whole[:len(whole)-1])
		time.Sleep(headerTimeout - time.Second)
		if body := c.get("/"); body != "ok" {
			t.Errorf("another request answers %q", body)
		}
		if code := resetCode(t, str); code != http3.ErrCodeRequestIncomplete {
			t.Errorf("reset with %v, want H3_REQUEST_INCOMPLETE", code)
		}
		within(t, "the reset came", time.Since(start), headerTimeout)
		c.get("/")
	})
}

// TestHeaderCeiling serves a header section 512 bytes below 256 KiB, counted
// as RFC 9114 section 4.2.2 counts it, and refuses one of a byte more with a
// plain 431 that no handler sees.
func TestHeaderCeiling(t *testing.T) {
	const ceiling = maxHeaderBytes - 512
	for _, tt := range []struct {
		name   string
		size   int
		status int
		calls  int32
	}{
		{"at the ceiling", ceiling, http.StatusOK, 1},
		{"a byte more", ceiling + 1, http.StatusRequestHeaderFieldsTooLarge, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bubble(t, func(t *testing.T, w *world) {
				var calls atomic.Int32
				w.start(func(rw http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					ok(rw, r)
				})
				c := w.dial(t)
				// Each field counts its name, its value and 32 bytes more; an
				// empty User-Agent keeps quic-go's own one out.
				value := tt.size
				for _, field := range []string{":methodGET", ":schemehttps", ":authority" + testHost, ":path/", "x-large"} {
					value -= len(field) + 32
				}
				rs := c.open(http.MethodGet, "/", http.Header{"User-Agent": {""}, "X-Large": {strings.Repeat("x", value)}})
				res, err := readReply(rs.ReadResponse())
				if err != nil {
					t.Fatalf("read the response: %v", err)
				}
				if res.status != tt.status || calls.Load() != tt.calls {
					t.Errorf("status %d after %d handler calls, want %d after %d", res.status, calls.Load(), tt.status, tt.calls)
				}
			})
		})
	}
}

// TestHandlersPerConnection has a client cancel responses as fast as it can
// while their handlers run on, done with the stream but not with their
// work: 32 handlers run at most, a request that waits for a slot runs once
// one is free, and one canceled while it waits never runs.
func TestHandlersPerConnection(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		var running, peak, calls atomic.Int32
		w.start(func(rw http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			n := running.Add(1)
			defer running.Add(-1)
			for {
				if p := peak.Load(); n <= p || peak.CompareAndSwap(p, n) {
					break
				}
			}
			ok(rw, r)
			if r.URL.Path != "/slow" {
				return
			}
			<-r.Context().Done()
			if _, err := io.WriteString(rw, "more"); err == nil {
				t.Error("a write on a canceled stream succeeded")
			}
			<-w.held
		})
		c := w.dial(t)
		for range 4 * MaxStreams {
			str := openRaw(t, c.qc, headers(http.MethodGet, "/slow"))
			_ = str.Close()
			time.Sleep(4 * latency)
			str.CancelRead(quic.StreamErrorCode(http3.ErrCodeRequestCanceled))
			time.Sleep(4 * latency)
		}
		if calls.Load() != MaxStreams || running.Load() != MaxStreams {
			t.Errorf("%d handlers ran, %d still do; want %d", calls.Load(), running.Load(), MaxStreams)
		}
		waiting := c.open(http.MethodGet, "/", nil)
		_ = waiting.Close()
		time.Sleep(time.Second)
		if calls.Load() != MaxStreams {
			t.Error("a request got past 32 running handlers")
		}
		w.release()
		if res, err := readReply(waiting.ReadResponse()); err != nil || res.status != http.StatusOK {
			t.Errorf("the request that waited got %v, %v", res, err)
		}
		if peak.Load() != MaxStreams {
			t.Errorf("%d handlers ran at once, want %d", peak.Load(), MaxStreams)
		}
	})
}

// TestShutdown lets the request under way finish, refuses a later one, and
// closes each connection with H3_NO_ERROR once it carries no request.
func TestShutdown(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.start(func(rw http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/slow" {
				<-w.held
			}
			ok(rw, r)
		})
		idle, busy, client := w.raw(t), w.raw(t), w.dial(t)
		slow := openRaw(t, busy, headers(http.MethodPost, "/slow"))
		answer := client.open(http.MethodPost, "/slow", nil)
		time.Sleep(time.Second)

		start := time.Now()
		done := make(chan error, 1)
		go func() { done <- w.srv.Shutdown(t.Context()) }()
		if code := closeCode(t, idle); code != http3.ErrCodeNoError {
			t.Errorf("the idle connection closed with %v, want H3_NO_ERROR", code)
		}
		within(t, "the idle connection closed", time.Since(start), minQuiet)
		if code := resetCode(t, openRaw(t, busy, headers(http.MethodPost, "/"))); code != http3.ErrCodeRequestRejected {
			t.Errorf("a request after GOAWAY was reset with %v, want H3_REQUEST_REJECTED", code)
		}
		if _, err := client.h3.OpenRequestStream(t.Context()); err == nil {
			t.Error("quic-go's client got no GOAWAY")
		}
		time.Sleep(time.Minute)
		if busy.Context().Err() != nil || client.qc.Context().Err() != nil {
			t.Fatalf("a busy connection ended: %v, %v", context.Cause(busy.Context()), context.Cause(client.qc.Context()))
		}
		w.release()
		start = time.Now()
		if res, err := readReply(answer.ReadResponse()); err != nil || res.content != "ok" {
			t.Errorf("the request under way got %q, %v", res.content, err)
		}
		if _, err := io.Copy(io.Discard, slow); err != nil {
			t.Errorf("the request under way: %v", err)
		}
		if code := closeCode(t, busy); code != http3.ErrCodeNoError {
			t.Errorf("the busy connection closed with %v, want H3_NO_ERROR", code)
		}
		within(t, "the busy connection closed", time.Since(start), readTime)
		if err := <-done; err != nil {
			t.Errorf("Shutdown = %v", err)
		}
		for range 3 {
			if !<-w.served {
				t.Error("Serve reports a connection it served as refused")
			}
		}
	})
}

// TestShutdownLeavesTimeToRead keeps a connection open until 5 s after its last
// response, since its client loses with it what it has not read yet.
func TestShutdownLeavesTimeToRead(t *testing.T) {
	for _, tt := range []struct {
		name      string
		ago, want time.Duration
	}{
		{"just sent", 0, readTime},
		{"3 s ago", 3 * time.Second, readTime - 3*time.Second},
		{"a minute ago", time.Minute, minQuiet},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bubble(t, func(t *testing.T, w *world) {
				w.start(ok)
				c := w.raw(t)
				str := openRaw(t, c, headers(http.MethodGet, "/"))
				_ = str.Close()
				time.Sleep(time.Second)
				answered := time.Now().Add(-time.Second)
				time.Sleep(max(0, tt.ago-time.Second))
				start := time.Now()
				done := make(chan error, 1)
				go func() { done <- w.srv.Shutdown(t.Context()) }()
				if tt.ago == 0 {
					start = answered
				}
				if code := closeCode(t, c); code != http3.ErrCodeNoError {
					t.Errorf("closed with %v, want H3_NO_ERROR", code)
				}
				within(t, "the connection closed", time.Since(start), tt.want)
				if err := <-done; err != nil {
					t.Errorf("Shutdown = %v", err)
				}
			})
		})
	}
}

// TestShutdownLateReader lets a client that reads its response only seconds
// after it came, and after the Server began to shut down, have all of it.
func TestShutdownLateReader(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		body := strings.Repeat("0123456789abcdef", 4<<10)
		w.start(func(rw http.ResponseWriter, _ *http.Request) {
			<-w.held
			_, _ = io.WriteString(rw, body)
		})
		c := w.dial(t)
		rs := c.open(http.MethodGet, "/", nil)
		_ = rs.Close()
		time.Sleep(time.Second)
		done := make(chan error, 1)
		go func() { done <- w.srv.Shutdown(t.Context()) }()
		time.Sleep(time.Second)
		w.release()
		time.Sleep(readTime - time.Second)
		if res, err := readReply(rs.ReadResponse()); err != nil || res.content != body {
			t.Errorf("the client read %d bytes, %v; want the %d of the response", len(res.content), err, len(body))
		}
		if err := <-done; err != nil {
			t.Errorf("Shutdown = %v", err)
		}
	})
}

// TestShutdownDeadline closes what is left once the context is done,
// without waiting for its handlers.
func TestShutdownDeadline(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		canceled := make(chan struct{})
		w.start(func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
			close(canceled)
			<-w.held
		})
		c := w.dial(t)
		rs := c.open(http.MethodGet, "/", nil)
		_ = rs.Close()
		time.Sleep(time.Second)
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		start := time.Now()
		if err := w.srv.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Shutdown = %v, want its context's error", err)
		}
		within(t, "Shutdown returned", time.Since(start), 20*time.Second)
		if code := closeCode(t, c.qc); code != http3.ErrCodeNoError {
			t.Errorf("closed with %v, want H3_NO_ERROR", code)
		}
		<-canceled
	})
}

// TestClose closes every connection at once, without waiting for handlers.
func TestClose(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.start(func(http.ResponseWriter, *http.Request) { <-w.held })
		c := w.dial(t)
		_ = c.open(http.MethodGet, "/", nil).Close()
		time.Sleep(time.Second)
		start := time.Now()
		if err := w.srv.Close(); err != nil {
			t.Errorf("Close = %v", err)
		}
		if took := time.Since(start); took != 0 {
			t.Errorf("Close took %v", took)
		}
		if code := closeCode(t, c.qc); code != http3.ErrCodeNoError {
			t.Errorf("closed with %v, want H3_NO_ERROR", code)
		}
	})
}

// TestServeRefusal gives a connection back untouched once the Server is
// leaving, so that another one can serve it.
func TestServeRefusal(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.opts.Handler = http.HandlerFunc(ok)
		leaving := NewServer(w.opts)
		w.srv = NewServer(w.opts)
		// A Server that never served anything has nothing to refuse with.
		w.listen()
		first := make(chan struct{})
		w.wg.Go(func() {
			c, err := w.ep.Accept()
			if err != nil {
				return
			}
			w.wg.Go(func() { leaving.Serve(c) })
			close(first)
			if c, err = w.ep.Accept(); err != nil {
				return
			}
			if leaving.Serve(c) {
				t.Error("a Server that is leaving took a connection")
			}
			w.served <- w.srv.Serve(c)
		})
		w.dial(t).get("/")
		<-first
		if err := leaving.Shutdown(t.Context()); err != nil {
			t.Fatalf("Shutdown = %v", err)
		}
		if body := w.dial(t).get("/"); body != "ok" {
			t.Errorf("the other Server answers %q", body)
		}
	})
}

// TestHandlerPanic resets the stream of a handler that panics, so a client
// never takes what it got as a complete response. http.ErrAbortHandler says
// nothing in the log; any other panic does, with its type and its stack and
// without its value, which may hold a part of the request.
func TestHandlerPanic(t *testing.T) {
	for _, tt := range []struct {
		name   string
		value  any
		flush  bool
		logged bool
	}{
		{"abort before the response", http.ErrAbortHandler, false, false},
		{"abort in the response", http.ErrAbortHandler, true, false},
		{"another panic", "boom", true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bubble(t, func(t *testing.T, w *world) {
				w.start(func(rw http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/fine" {
						ok(rw, r)
						return
					}
					_, _ = io.WriteString(rw, "part")
					if !tt.flush {
						panic(tt.value)
					}
					time.Sleep(time.Second)
					panic(tt.value)
				})
				c := w.dial(t)
				rs := c.open(http.MethodGet, "/", nil)
				_ = rs.Close()
				if code := streamCode(t, readAll(rs)); code != http3.ErrCodeInternalError {
					t.Errorf("reset with %v, want H3_INTERNAL_ERROR", code)
				}
				if body := c.get("/fine"); body != "ok" {
					t.Errorf("the next request on the connection answers %q", body)
				}
				var rec struct {
					Level, Stack string
					PanicType    string `json:"panic_type"`
				}
				line := w.logs.String()
				if !tt.logged {
					if line != "" {
						t.Errorf("logged %s", line)
					}
					return
				}
				if err := json.Unmarshal([]byte(line), &rec); err != nil {
					t.Fatalf("%v: %s", err, line)
				}
				if rec.Level != "ERROR" || rec.PanicType != "string" || !strings.Contains(rec.Stack, "server_test.go") || strings.Contains(line, "boom") {
					t.Errorf("logged %s", line)
				}
			})
		})
	}
}

// TestPanicOfATimer closes the connection whose timer panics, as a bug in the
// end of its quiet time has it, and no other one; the log has the stack.
func TestPanicOfATimer(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		clk := goroutinetest.NewClock(clock.Real())
		w.opts.Clock = clk
		w.start(ok)
		keptAlive := &quic.Config{KeepAlivePeriod: 15 * time.Second, MaxIdleTimeout: time.Hour}
		c := w.dialWith(t, keptAlive)
		time.Sleep(idleTimeout - time.Second)
		other := w.dialWith(t, keptAlive)
		// The timer reads the clock for a request whose header section is
		// still coming in.
		whole := headers(http.MethodGet, "/")
		openRaw(t, c.qc, whole[:len(whole)-1])
		other.get("/")
		time.Sleep(10 * latency)
		clk.Break()
		if code := closeCode(t, c.qc); code != http3.ErrCodeNoError {
			t.Errorf("closed with %v, want H3_NO_ERROR", code)
		}
		if body := other.get("/"); body != "ok" {
			t.Errorf("the other connection answers %q", body)
		}
		s := w.logs.String()
		if strings.Count(s, "HTTP/3 connection panicked") != 1 || !strings.Contains(s, `"panic_type":"string"`) || !strings.Contains(s, goroutinetest.Place) {
			t.Errorf("want one record with the stack of the place, got:\n%s", s)
		}
		goroutinetest.NoValue(t, "the log", s)
	})
}

// TestLogHoldsNoRequest keeps quic-go's debug records, which name each
// request's host and target, out of the log.
func TestLogHoldsNoRequest(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.start(ok)
		w.dial(t).get("/secret?token=1")
		if s := w.logs.String(); s != "" {
			t.Errorf("logged %s", s)
		}
	})
}

// TestClientWithoutUniStreams closes a connection whose client allows the
// server no control stream, which HTTP/3 needs.
func TestClientWithoutUniStreams(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.start(ok)
		qc := w.rawWith(t, &quic.Config{MaxIncomingUniStreams: -1})
		if code := closeCode(t, qc); code != http3.ErrCodeGeneralProtocolError {
			t.Errorf("closed with %v, want H3_GENERAL_PROTOCOL_ERROR", code)
		}
		if !<-w.served {
			t.Error("Serve reports the connection as refused")
		}
	})
}
