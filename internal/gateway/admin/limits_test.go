// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package admin

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/tap"
	"github.com/ravindu-rev/ruralz/internal/portlimit"
	"github.com/ravindu-rev/ruralz/internal/portlimit/portlimittest"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

func epoch() time.Time { return time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC) }

// servePipes runs s on connections that are pipes until the test ends.
func servePipes(t *testing.T, s *Server) *portlimittest.Listener {
	t.Helper()
	ln := portlimittest.NewListener(t)
	done := make(chan error, 1)
	go func() { done <- s.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel() // Shutdown at once: the test is over.
		_ = s.Shutdown(ctx)
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("Serve = %v, want http.ErrServerClosed", err)
		}
	})
	return ln
}

// request is an HTTP/1.1 request of the operator with a body of length bytes.
func request(method, path string, length string) string {
	return method + " " + path + " HTTP/1.1\r\nHost: node\r\nAuthorization: Bearer " + operatorToken + "\r\nContent-Length: " + length + "\r\n\r\n"
}

// TestLateBody closes the connection of a request whose body is not there 10 s
// after its header, runs no endpoint for it, and gives its place back.
func TestLateBody(t *testing.T) {
	clk := clocktest.New(epoch())
	f := newFixture(t, func(c *Config) {
		c.Clock = clk
		c.Upstreams = http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the endpoint ran") })
	})
	c := portlimittest.NewClient(t, servePipes(t, f.srv).Dial(t))
	c.Send(request("GET", PathUpstreams, "5") + "hell")
	portlimittest.Due(t, clk, epoch().Add(10*time.Second))
	clk.Advance(10*time.Second - time.Nanosecond)
	if n := f.srv.limiter.Open(); n != 1 {
		t.Fatalf("%d connections are open before the time is over, want 1", n)
	}
	clk.Advance(time.Nanosecond)
	c.Closed()
	portlimittest.Eventually(t, "the place of the connection", func() bool { return f.srv.limiter.Open() == 0 })
}

// TestLateMessage fails the body of /test/messages that is not there 10 s after
// its header, which the endpoint then answers, and closes the connection after the
// answer.
func TestLateMessage(t *testing.T) {
	clk, failed := clocktest.New(epoch()), make(chan error, 1)
	f := newFixture(t, func(c *Config) {
		c.Clock = clk
		c.TestMessages = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, err := io.Copy(io.Discard, r.Body)
			failed <- err
			w.WriteHeader(http.StatusBadRequest)
		})
	})
	c := portlimittest.NewClient(t, servePipes(t, f.srv).Dial(t))
	c.Send(request("POST", PathTestMessages, "5") + "hell")
	portlimittest.Due(t, clk, epoch().Add(10*time.Second))
	clk.Advance(10 * time.Second)
	if resp := c.Answer(); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("the answer is %d, want the endpoint's", resp.StatusCode)
	}
	if err := <-failed; !errors.Is(err, portlimit.ErrLate) {
		t.Errorf("the endpoint reads %v, want ErrLate", err)
	}
	portlimittest.Eventually(t, "the place of the connection", func() bool { return f.srv.limiter.Open() == 0 })
}

// TestLateBodyHTTP2 answers a request over HTTP/2 whose body goes on, which
// belongs to its stream alone, and the next one of the connection.
func TestLateBodyHTTP2(t *testing.T) {
	f := newTLSFixture(t)
	ln := servePipes(t, f.srv)
	clientTLS, err := pki.ClientTLS(f.ca, f.client)
	if err != nil {
		t.Fatal(err)
	}
	c := &http.Client{Transport: &http.Transport{
		TLSClientConfig: clientTLS, ForceAttemptHTTP2: true,
		DialContext: func(context.Context, string, string) (net.Conn, error) { return ln.Dial(t), nil },
	}}
	defer c.CloseIdleConnections()
	for _, tt := range []struct {
		path string
		want int
	}{{PathUpstreams, http.StatusOK}, {"/unknown", http.StatusNotFound}} {
		body, more := io.Pipe()
		defer func() { _ = more.Close() }()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://127.0.0.1"+tt.path, body)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatalf("GET %s with a body that goes on: %v", tt.path, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != tt.want || resp.ProtoMajor != 2 {
			t.Errorf("GET %s with a body that goes on = %d over HTTP/%d, want %d over HTTP/2", tt.path, resp.StatusCode, resp.ProtoMajor, tt.want)
		}
	}
	if n := f.srv.limiter.Open(); n != 1 {
		t.Errorf("%d connections are open, want the one of both requests", n)
	}
}

// TestTapOutlivesItsBody streams /tap past the time of the request's body.
func TestTapOutlivesItsBody(t *testing.T) {
	clk := clocktest.New(epoch())
	f := newFixture(t, func(c *Config) { c.Clock = clk })
	c := portlimittest.NewClient(t, servePipes(t, f.srv).Dial(t))
	c.Send(request("GET", PathTap+"?sample=1", "5") + "hello")
	resp := c.Answer()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != tap.ContentType {
		t.Fatalf("tap = %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	for range 2 {
		portlimittest.Idle(t, clk)
		clk.Advance(time.Hour)
		f.hub.Publish(0, &tap.Event{Listener: "public", Protocol: "http1", Route: "orders", Method: "GET", Path: "/orders", Status: 200})
		b := make([]byte, 1)
		var line strings.Builder
		for b[0] != '\n' {
			if _, err := io.ReadFull(resp.Body, b); err != nil {
				t.Fatalf("the stream ended after %q: %v", line.String(), err)
			}
			line.WriteByte(b[0])
		}
		if !strings.Contains(line.String(), `"route":"orders"`) {
			t.Fatalf("line %q", line.String())
		}
	}
}

// TestAnswerNobodyTakes ends a connection whose client takes nothing of its
// answer, and gives its place back.
func TestAnswerNobodyTakes(t *testing.T) {
	clk, served := clocktest.New(epoch()), make(chan struct{})
	f := newFixture(t, func(c *Config) {
		c.Clock = clk
		c.Metrics = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			close(served)
			_, _ = w.Write(make([]byte, 1<<20))
		})
	})
	c := portlimittest.NewClient(t, servePipes(t, f.srv).Dial(t))
	c.Send(request("GET", PathMetrics, "0"))
	portlimittest.Receive(t, "the endpoint", served)
	portlimittest.Due(t, clk, epoch().Add(portlimit.StallTime))
	clk.Advance(portlimit.StallTime - time.Nanosecond)
	if n := f.srv.limiter.Open(); n != 1 {
		t.Fatalf("%d connections are open before the time is over, want 1", n)
	}
	clk.Advance(time.Nanosecond)
	portlimittest.Eventually(t, "the place of the connection", func() bool { return f.srv.limiter.Open() == 0 })
}
