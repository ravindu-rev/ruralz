// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"regexp"
	"slices"
	"testing"
	"time"

	"golang.org/x/net/http2"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/gateway/admin"
)

// Deadlines of docs/architecture/03-data-plane.md "Bounded resources"
// (targets) and the Route timeout of the /deadline/ Routes.
const (
	readHeaderTimeout = 10 * time.Second
	idleTimeout       = 120 * time.Second
	routeDeadline     = 10 * time.Second
	preRoutingWrite   = 5 * time.Second
	// routeGrace is how far past the Route deadline the body read and
	// response write deadlines lie, the pre-routing write deadline's 5 s,
	// so the Node writes the 504 the Route deadline produces.
	routeGrace = preRoutingWrite
	// expirySlack is how late an expiry may come (target).
	expirySlack = 2 * time.Second
	// deadlineWait bounds the wait for one expiry, a hang guard only.
	deadlineWait = idleTimeout + 30*time.Second
)

// TestTimeouts checks the deadlines of docs/architecture/03-data-plane.md
// "Bounded resources" in real time and in parallel, each expiry between its
// value and its value plus 2 s: ReadHeaderTimeout 10 s (which net/http also
// applies to the TLS handshake), IdleTimeout 120 s, the body read and
// response write deadlines (10 s from admission, then the Route timeout,
// here 10 s, plus 5 s), whose expiry resets the HTTP/2 stream or closes
// the HTTP/1.1 connection, the 504 RZ-UP-003 an Upstream that never
// answers gets at the Route timeout, and the 5 s pre-routing write
// deadline. The Go runtime enforces socket deadlines on the real clock in
// every build, so the controllable-clock build changes nothing here. The
// cases share a Node whose clock stands still, for a move of it would spend
// the budgets of every other case's request, such as the connectTimeout of
// a dial: the case that moves a clock has a Node of its own. Afterwards no
// request holds a pin: every blocked handler was freed. The test is not
// parallel with the suite's other tests: it runs before them, so no flood
// shares the machine with its real-time measurements, while its own cases
// run in parallel.
func TestTimeouts(t *testing.T) {
	g := startGateway(t, bundleOptions{routeTimeout: "10s"})
	moved := startGateway(t, bundleOptions{routeTimeout: "10s"})
	began := g.top.Now()
	t.Run("deadlines", func(t *testing.T) {
		for _, c := range []struct {
			name string
			run  func(t *testing.T, g *gateway)
		}{
			{"ReadHeaderTimeout/h1", func(t *testing.T, g *gateway) { caseHeaderTimeout(t, g, h1) }},
			{"ReadHeaderTimeout/h1tls", func(t *testing.T, g *gateway) { caseHeaderTimeout(t, g, h1TLS) }},
			{"ReadHeaderTimeout/tls-handshake", caseHandshakeTimeout},
			{"IdleTimeout/h1", func(t *testing.T, g *gateway) { caseIdleH1(t, g, h1) }},
			{"IdleTimeout/h1tls", func(t *testing.T, g *gateway) { caseIdleH1(t, g, h1TLS) }},
			{"IdleTimeout/h2c", func(t *testing.T, g *gateway) { caseIdleH2(t, g, h2c) }},
			{"IdleTimeout/h2", func(t *testing.T, g *gateway) { caseIdleH2(t, g, h2TLS) }},
			{"body-read/h1", func(t *testing.T, g *gateway) { caseBodyReadH1(t, g, h1) }},
			{"body-read/h1tls", func(t *testing.T, g *gateway) { caseBodyReadH1(t, g, h1TLS) }},
			{"body-read/h2c", func(t *testing.T, g *gateway) { caseBodyReadH2(t, g, h2c) }},
			{"body-read/h2", func(t *testing.T, g *gateway) { caseBodyReadH2(t, g, h2TLS) }},
			{"response-write/h1", func(t *testing.T, g *gateway) { caseWriteH1(t, g, h1) }},
			{"response-write/h1tls", func(t *testing.T, g *gateway) { caseWriteH1(t, g, h1TLS) }},
			{"response-write/h2c", func(t *testing.T, g *gateway) {
				caseWriteH2(t, g, h2c, "/deadline/"+bBig+"?size=67108864", routeDeadline+routeGrace)
			}},
			{"response-write/h2", func(t *testing.T, g *gateway) {
				caseWriteH2(t, g, h2TLS, "/deadline/"+bBig+"?size=67108864", routeDeadline+routeGrace)
			}},
			{"route-timeout", func(t *testing.T, _ *gateway) { caseRouteTimeout(t, moved) }},
			{"pre-routing-write/h2c", func(t *testing.T, g *gateway) { caseWriteH2(t, g, h2c, "/no-route", preRoutingWrite) }},
			{"pre-routing-write/h2", func(t *testing.T, g *gateway) { caseWriteH2(t, g, h2TLS, "/no-route", preRoutingWrite) }},
		} {
			t.Run(c.name, func(t *testing.T) {
				t.Parallel()
				c.run(t, g)
			})
		}
	})
	if now := g.top.Now(); g.top.TestClock() && !now.Equal(began) {
		t.Errorf("a case moved the clock of the Node the cases share by %v: that spends the budgets of their requests", now.Sub(began))
	}
	wantNoPins(t, g)
	wantNoPins(t, moved)
}

// wantNoPins checks that no request holds a snapshot of g's Node. A handler
// gives its pin back only after its client saw the request end, so the last
// ones get time to; a blocked handler never does.
func wantNoPins(t *testing.T, g *gateway) {
	t.Helper()
	held := heldSnapshots(t, g)
	for deadline := time.Now().Add(exchangeGuard); len(held) > 0 && time.Now().Before(deadline); held = heldSnapshots(t, g) {
		time.Sleep(10 * time.Millisecond)
	}
	for _, s := range held {
		t.Errorf("snapshot %s holds %d pins after every deadline expired: a blocked handler was not freed", s.Revision, s.Pins)
	}
}

// heldSnapshots returns the snapshots of g's Node that requests hold.
func heldSnapshots(t *testing.T, g *gateway) []adminapi.SnapshotInfo {
	t.Helper()
	snaps := struct {
		Snapshots []adminapi.SnapshotInfo `json:"snapshots"`
	}{}
	resp, err := g.node.Admin(guard(t, exchangeGuard), admin.PathSnapshots)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(resp.Body, &snaps); err != nil {
		t.Fatalf("/debug/snapshots %q: %v", resp.Body, err)
	}
	return slices.DeleteFunc(snaps.Snapshots, func(s adminapi.SnapshotInfo) bool { return s.Pins == 0 })
}

// wantExpiry fails t unless took lies within [value, value+expirySlack].
func wantExpiry(t testing.TB, what string, took, value time.Duration) {
	t.Helper()
	if took < value || took > value+expirySlack {
		t.Errorf("%s expired after %v, want between %v and %v", what, took.Round(time.Millisecond), value, value+expirySlack)
	}
}

// caseHeaderTimeout checks ReadHeaderTimeout: a request head that never
// ends closes the connection 10 s after it began.
func caseHeaderTimeout(t *testing.T, g *gateway, p proto) {
	start := time.Now()
	c := g.dialH1(t, p)
	defer c.close()
	c.write([]byte("GET " + upH1.path(bOK) + " HTTP/1.1\r\nHost: x\r\n"))
	closed := c.waitClosed(deadlineWait)
	if !closed {
		t.Fatalf("the connection stayed open %v with an unfinished request head", deadlineWait)
	}
	wantExpiry(t, "ReadHeaderTimeout", time.Since(start), readHeaderTimeout)
}

// caseHandshakeTimeout checks that net/http applies ReadHeaderTimeout to
// the TLS handshake: a client that never sends its ClientHello is closed
// 10 s after it connected.
func caseHandshakeTimeout(t *testing.T, g *gateway) {
	start := time.Now()
	c := dialTCP(t, g.addr(h1TLS))
	defer func() { _ = c.Close() }()
	_ = c.SetReadDeadline(time.Now().Add(deadlineWait))
	_, err := io.Copy(io.Discard, c)
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		t.Fatalf("the connection stayed open %v without a handshake", deadlineWait)
	}
	wantExpiry(t, "the TLS handshake deadline", time.Since(start), readHeaderTimeout)
}

// caseIdleH1 checks IdleTimeout on HTTP/1.1: a keep-alive connection that
// sends no request after its first closes 120 s after it went idle.
func caseIdleH1(t *testing.T, g *gateway, p proto) {
	c := g.dialH1(t, p)
	defer c.close()
	req := request{Target: upH1.path(bOK), Header: withCase(g.origin.newCase())}
	start := time.Now()
	c.write(req.h1Bytes(g.addr(p)))
	wantOK(t, c.read(guard(t, exchangeGuard), req.method()))
	closed := c.waitClosed(deadlineWait)
	if !closed {
		t.Fatalf("the idle connection stayed open %v", deadlineWait)
	}
	wantExpiry(t, "IdleTimeout", time.Since(start), idleTimeout)
}

// caseIdleH2 checks IdleTimeout on HTTP/2: a connection without streams
// after its first gets GOAWAY NO_ERROR and closes 120 s after it went
// idle.
func caseIdleH2(t *testing.T, g *gateway, p proto) {
	c := g.dialH2(t, p)
	defer c.close()
	start := time.Now()
	wantOK(t, c.roundTrip(guard(t, exchangeGuard), p, request{Target: upH1.path(bOK), Header: withCase(g.origin.newCase())}))
	ev, ok := c.waitEvent(guard(t, deadlineWait), func(e h2Event) bool { return e.Type == http2.FrameGoAway })
	if !ok {
		t.Fatalf("no GOAWAY on an idle connection: %v", ev.Err)
	}
	if ev.Code != http2.ErrCodeNo {
		t.Errorf("idle GOAWAY %v, want NO_ERROR", ev.Code)
	}
	wantExpiry(t, "IdleTimeout", ev.At.Sub(start), idleTimeout)
	wantConnEnd(t, c)
}

// caseBodyReadH1 checks the body read deadline on HTTP/1.1: a body that
// stops arriving is cut 5 s after the Route timeout, and the request aborts
// with the connection closed and no response.
func caseBodyReadH1(t *testing.T, g *gateway, p proto) {
	start := time.Now()
	c := g.dialH1(t, p)
	defer c.close()
	req := request{Method: http.MethodPost, Target: "/deadline-gated/" + bOK, Header: withCase(g.origin.newCase()), Body: make([]byte, 100)}
	c.write(append(req.h1Head(g.addr(p)), make([]byte, 10)...))
	r := c.read(guard(t, deadlineWait), req.method())
	took := time.Since(start)
	if r.Status != 0 {
		t.Errorf("response %v to a stalled body, want the connection closed without one", r)
	}
	wantExpiry(t, "the body read deadline", took, routeDeadline+routeGrace)
}

// caseBodyReadH2 checks the body read deadline on HTTP/2: a body that
// stops arriving resets its stream 5 s after the Route timeout, RST_STREAM
// on deadline expiry.
func caseBodyReadH2(t *testing.T, g *gateway, p proto) {
	start := time.Now()
	c := g.dialH2(t, p)
	defer c.close()
	id := c.newStream()
	req := request{Method: http.MethodPost, Target: "/deadline-gated/" + bOK, Header: withCase(g.origin.newCase()), Body: make([]byte, 100)}
	if err := c.writeHeaders(id, req.h2Fields(p, g.addr(p)), false); err != nil {
		t.Fatal(err)
	}
	if err := c.writeData(id, false, make([]byte, 10)); err != nil {
		t.Fatal(err)
	}
	r := c.collect(guard(t, deadlineWait), id)
	if !r.WasReset {
		t.Fatalf("response %v to a stalled body, want RST_STREAM", r)
	}
	wantExpiry(t, "the body read deadline", time.Since(start), routeDeadline+routeGrace)
}

// caseWriteH1 checks the response write deadline on HTTP/1.1: a client
// that stops reading a response larger than the socket buffers is cut 5 s
// after the Route timeout, the connection closed. The client must not read
// meanwhile, so the expiry is when the request's access record appears,
// which the Node writes as the request ends; the record's own duration is
// on the Node's clock, which the controllable-clock build holds still. The
// client keeps its default receive buffer, so draining what the kernel
// holds afterwards is quick.
func caseWriteH1(t *testing.T, g *gateway, p proto) {
	trace := newTraceID(t)
	nc := g.dial(t, p, "http/1.1")
	c := &h1Conn{t: t, c: nc, br: bufio.NewReader(nc)}
	defer c.close()
	req := request{Target: "/deadline/" + bBig + "?size=67108864", Header: withCase(g.origin.newCase(),
		[2]string{"Traceparent", "00-" + trace + "-00f067aa0ba902b7-00"})}
	start := time.Now()
	c.write(req.h1Bytes(g.addr(p)))
	re := regexp.MustCompile(`"msg":"access","trace_id":"` + trace + `"`)
	if _, err := g.node.Process().WaitOutput(guard(t, deadlineWait), re); err != nil {
		t.Fatalf("no access record of the stalled response: %v", err)
	}
	wantExpiry(t, "the response write deadline", time.Since(start), routeDeadline+routeGrace)
	if !c.waitClosed(exchangeGuard) {
		t.Error("the connection stayed open after the write deadline")
	}
}

// caseWriteH2 checks a write deadline on HTTP/2: with a zero stream window
// the response's DATA cannot go out, and the stream resets when the
// deadline expires, RST_STREAM on deadline expiry: 5 s after the Route
// timeout for a matched Route, the 5 s pre-routing deadline for a request
// that matches none.
func caseWriteH2(t *testing.T, g *gateway, p proto, target string, deadline time.Duration) {
	start := time.Now()
	c := g.dialH2(t, p, h2Options{Settings: []http2.Setting{{ID: http2.SettingInitialWindowSize, Val: 0}}, NoWindowUpdate: true})
	defer c.close()
	id := c.newStream()
	if err := c.writeHeaders(id, request{Target: target, Header: withCase(g.origin.newCase())}.h2Fields(p, g.addr(p)), true); err != nil {
		t.Fatal(err)
	}
	r := c.collect(guard(t, deadlineWait), id)
	if !r.WasReset || r.Status == 0 {
		t.Fatalf("response %v, want response headers, then RST_STREAM", r)
	}
	wantExpiry(t, "the write deadline", time.Since(start), deadline)
}

// caseRouteTimeout checks the response a Route timeout produces: the
// origin holds each request, the attempt runs until the Route deadline, as
// the origin Upstreams make no retry, and the client gets 504 RZ-UP-003
// then, on HTTP/1.1 and HTTP/2, which the write deadline 5 s later leaves
// time to write, and no RST_STREAM. The Route deadline fires on the Node's
// clock and the socket deadlines on the real one, which a release build's
// one clock reaches together; on the controllable clock the case moves the
// Node's clock to the Route deadline once that much real time passed. The
// four requests go out together from this one case, their answers read on
// goroutines rather than in subtests, which the test's parallelism could
// start later, so the one move fires every request's deadline, none early.
func caseRouteTimeout(t *testing.T, g *gateway) {
	type outcome struct {
		p    proto
		r    *response
		took time.Duration
	}
	start := time.Now()
	ctx := guard(t, deadlineWait)
	out := make(chan outcome, 4)
	for _, p := range []proto{h1, h1TLS} {
		c := g.dialH1(t, p)
		defer c.close()
		req := request{Target: "/deadline/" + bHold, Header: withCase(g.origin.newCase())}
		c.write(req.h1Bytes(g.addr(p)))
		go func() {
			r := c.read(ctx, req.method())
			out <- outcome{p: p, r: r, took: time.Since(start)}
		}()
	}
	for _, p := range []proto{h2c, h2TLS} {
		c := g.dialH2(t, p)
		id := c.newStream()
		if err := c.writeHeaders(id, request{Target: "/deadline/" + bHold, Header: withCase(g.origin.newCase())}.h2Fields(p, g.addr(p)), true); err != nil {
			t.Fatal(err)
		}
		go func() {
			r := c.collect(ctx, id)
			out <- outcome{p: p, r: r, took: time.Since(start)}
		}()
	}
	if g.top.TestClock() {
		timer := time.NewTimer(time.Until(start.Add(routeDeadline)))
		select {
		case <-ctx.Done():
		case <-timer.C:
			if err := g.top.Advance(ctx, routeDeadline); err != nil {
				t.Errorf("advance the Node's clock to the Route deadline: %v", err)
			}
		}
		timer.Stop()
	}
	for range 4 {
		o := <-out
		t.Run(o.p.String(), func(t *testing.T) {
			if o.r.WasReset {
				t.Fatalf("response %v at the Route timeout, want 504 without RST_STREAM", o.r)
			}
			wantProblem(t, o.r, http.StatusGatewayTimeout, "RZ-UP-003")
			wantExpiry(t, "the Route timeout", o.took, routeDeadline)
		})
	}
}

// newTraceID returns a random W3C trace ID.
func newTraceID(t testing.TB) string {
	t.Helper()
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b[:])
}
