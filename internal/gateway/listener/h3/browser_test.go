// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package h3

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/admission"
)

// Responses that are whole before their requests are
// (docs/architecture/07-multi-protocol.md "HTTP/3").

const (
	chrome160  = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/160.0.0.0 Safari/537.36"
	chrome161  = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/161.0.0.0 Safari/537.36"
	firefox162 = "Mozilla/5.0 (X11; Linux x86_64; rv:162.0) Gecko/20100101 Firefox/162.0"
)

func TestSendsFirst(t *testing.T) {
	for _, tt := range []struct {
		name   string
		agents []string
		want   bool
	}{
		{"Chrome before the repair", []string{chrome160}, true},
		{"Chrome from the repair on", []string{chrome161}, false},
		{"Edge", []string{chrome160 + " Edg/160.0.0.0"}, true},
		{"Chrome without a window", []string{"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) HeadlessChrome/99.0.0.0 Safari/537.36"}, true},
		{"an Android app on Cronet", []string{"com.example.shop/7 (Linux; U; Android 16; en_US; Pixel 9; Build/BP2A; Cronet/160.0.8195.90)"}, true},
		{"one on a newer Cronet", []string{"com.example.shop/8 (Linux; U; Android 16; en_US; Pixel 9; Build/BP2A; Cronet/161.0.8219.9)"}, false},
		{"a version alone", []string{"Chrome/160"}, true},
		{"four digits", []string{"Chrome/1000.0"}, false},
		{"no version", []string{"Chrome/"}, false},
		{"another product", []string{"Chromebook/12"}, false},
		{"Firefox", []string{firefox162}, false},
		{"Chrome on an iPhone, which is WebKit", []string{"Mozilla/5.0 (iPhone; CPU iPhone OS 19_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) CriOS/160.0.8195.90 Mobile/15E148 Safari/604.1"}, false},
		{"no field", nil, false},
	} {
		if got := sendsFirst(http.Header{"User-Agent": tt.agents}); got != tt.want {
			t.Errorf("%s: sendsFirst = %v", tt.name, got)
		}
	}
}

// refuse returns a handler that sets the read deadlines that lie so far off,
// one after the other, and refuses the request without reading it. It sends
// the context of each request.
func refuse(deadlines ...time.Duration) (http.HandlerFunc, <-chan context.Context) {
	requests := make(chan context.Context, 1)
	return func(rw http.ResponseWriter, r *http.Request) {
		requests <- r.Context()
		for _, d := range deadlines {
			_ = http.NewResponseController(rw).SetReadDeadline(time.Now().Add(d))
		}
		rw.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(rw, "refused")
	}, requests
}

// TestEarlyResponse tells a client to stop sending once its response is
// whole, except one that would then never show the response: the Node takes
// its request in first.
func TestEarlyResponse(t *testing.T) {
	for _, tt := range []struct {
		name, agent string
		deadlines   []time.Duration
		stopped     bool
	}{
		{"a browser that sends first", chrome160, []time.Duration{5 * time.Second}, false},
		{"a deadline that only ended a read", chrome160, []time.Duration{5 * time.Second, -time.Hour}, false},
		{"no deadline", chrome160, nil, true},
		{"a repaired browser", chrome161, []time.Duration{5 * time.Second}, true},
		{"another browser", firefox162, []time.Duration{5 * time.Second}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bubble(t, func(t *testing.T, w *world) {
				h, _ := refuse(tt.deadlines...)
				w.start(h)
				c := w.dial(t)
				time.Sleep(time.Second)
				before, _, _ := counts(w.unreadAt(c.qc))
				rs := c.open(methodReport, "/", http.Header{"User-Agent": {tt.agent}})
				_, err := rs.Write(make([]byte, 4<<20))
				switch {
				case !tt.stopped && err != nil:
					t.Errorf("the request was stopped: %v", err)
				case tt.stopped:
					if code := streamCode(t, err); code != http3.ErrCodeNoError {
						t.Errorf("the client was stopped with %v, want H3_NO_ERROR", code)
					}
				}
				_ = rs.Close()
				if res, err := readReply(rs.ReadResponse()); err != nil || res.status != http.StatusForbidden || res.content != "refused" {
					t.Errorf("the response is %v, %v", res, err)
				}
				time.Sleep(time.Second)
				if after, _, _ := counts(w.unreadAt(c.qc)); after != before {
					t.Errorf("the unread request data takes %d bytes, %d before the request", after, before)
				}
			})
		})
	}
}

// TestEarlyResponseBeforeRouting shows such a browser the answers that the
// Node gives without a Route, as at its in-flight ceiling: the upload has the
// time that those leave it.
func TestEarlyResponseBeforeRouting(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		limiter := admission.NewPreRouting(1, clock.Real())
		w.start(func(rw http.ResponseWriter, _ *http.Request) {
			limiter.Do(http.NewResponseController(rw), func() { http.Error(rw, "full", http.StatusServiceUnavailable) })
		})
		rs := w.dial(t).open(methodReport, "/", http.Header{"User-Agent": {chrome160}})
		start := time.Now()
		for range 3 {
			time.Sleep(time.Second)
			if _, err := rs.Write(make([]byte, 1<<20)); err != nil {
				t.Fatalf("the upload was stopped after %v: %v", time.Since(start), err)
			}
		}
		_ = rs.Close()
		if res, err := readReply(rs.ReadResponse()); err != nil || res.status != http.StatusServiceUnavailable || res.content != "full\n" {
			t.Errorf("the response is %v, %v", res, err)
		}
	})
}

// TestResponsePastReadDeadline keeps the response to a request that was out in
// time: the handler did not read it, and returned past the deadline for that.
func TestResponsePastReadDeadline(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		h, _ := refuse(time.Second)
		w.start(func(rw http.ResponseWriter, r *http.Request) {
			h(rw, r)
			time.Sleep(2 * time.Second)
		})
		c := w.dial(t)
		res := c.do(c.request(http.MethodPost, "/", strings.NewReader("abc"), http.Header{"User-Agent": {chrome160}}))
		if res.status != http.StatusForbidden || res.content != "refused" {
			t.Errorf("the response is %v", res)
		}
	})
}

// TestEarlyResponseToSlowRequest ends the wait of a browser whose request is
// not out by the deadline of its content: the stream is reset, which the
// browser reports as an error, and one that gave up has its response ended.
func TestEarlyResponseToSlowRequest(t *testing.T) {
	const deadline = 5 * time.Second
	for _, tt := range []struct {
		name string
		// act is what the client does after a second.
		act  func(*http3.RequestStream)
		ends time.Duration
		// reset is set where the response has no clean end.
		reset bool
	}{
		{"it goes on too slowly", func(rs *http3.RequestStream) { _, _ = rs.Write(make([]byte, 1000)) }, deadline, true},
		{"it gives up", func(rs *http3.RequestStream) { rs.CancelWrite(quic.StreamErrorCode(http3.ErrCodeRequestCanceled)) }, time.Second, false},
		{"it is done", func(rs *http3.RequestStream) { _ = rs.Close() }, time.Second, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bubble(t, func(t *testing.T, w *world) {
				h, requests := refuse(deadline)
				w.start(h)
				rs := w.dial(t).open(methodReport, "/", http.Header{"User-Agent": {chrome160}})
				start := time.Now()
				if _, err := rs.Write(make([]byte, 100<<10)); err != nil {
					t.Fatal(err)
				}
				res, err := rs.ReadResponse()
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = res.Body.Close() }()
				content := make([]byte, len("refused"))
				if _, err := io.ReadFull(res.Body, content); err != nil || string(content) != "refused" {
					t.Errorf("the content is %q, %v", content, err)
				}
				within(t, "the content came", time.Since(start), 0)
				if err := (<-requests).Err(); err == nil {
					t.Error("the context of the request goes on after its handler")
				}
				time.Sleep(time.Second - time.Since(start))
				tt.act(rs)
				_, err = io.Copy(io.Discard, res.Body)
				within(t, "the response ended", time.Since(start), tt.ends)
				switch {
				case !tt.reset && err != nil:
					t.Errorf("the response ended with %v", err)
				case tt.reset:
					if code := streamCode(t, err); code != http3.ErrCodeRequestCanceled {
						t.Errorf("the response was reset with %v, want the code of a request given up", code)
					}
					_, err := rs.Write(make([]byte, 1))
					if code := streamCode(t, err); code != http3.ErrCodeRequestCanceled {
						t.Errorf("the client was stopped with %v, want the code of a request given up", code)
					}
				}
			})
		})
	}
}
