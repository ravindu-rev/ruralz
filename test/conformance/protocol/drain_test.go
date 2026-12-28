// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"golang.org/x/net/http2"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/gateway/drain"
	"github.com/ravindu-rev/ruralz/internal/gateway/listener"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// drainDoc is the document of the Drain's listener shutdown.
const drainDoc = "docs/architecture/03-data-plane.md#sources-last-known-good-and-drain"

const (
	// drainRouteTimeout is the Route timeout of the Drain's held requests,
	// beyond shardsDown.
	drainRouteTimeout = "60s"
	// shardsDown is when the last server shard has shut down, counted from
	// the stop signal: the end of the jitter window, 10 s before the Drain
	// deadline ends what is left.
	shardsDown = drain.AcceptWindow + drain.JitterWindow
)

// TestDrain checks one GOAWAY at Drain, the HTTP/2 and HTTP/3 frames case of
// docs/engineering/03-testing-and-quality-strategy.md "Conformance
// suites", with the rest of the listener shutdown that
// docs/architecture/03-data-plane.md "Sources, Last-Known-Good and Drain"
// states: within the 10 s jitter window after the Node stops accepting,
// each server shard's Shutdown sends one GOAWAY NO_ERROR on each of its
// HTTP/2 connections, whose last stream ID covers the streams in flight,
// which then complete before the connection closes; it closes its idle
// HTTP/1.1 connections, and a busy HTTP/1.1 connection gets Connection:
// close on its next response. HTTP/3 connections fare as drainH3 states.
// One idle HTTP/1.1 connection per shard proves every shard shut down
// before the held requests answer: the listener hands connections to its
// shards round-robin. The Node then exits 0. The Drain runs on the Node
// clock: the test moves it to the end of the jitter window at once and
// holds it there, so neither the Route timeout nor the Drain deadline ends
// a held request, however long the connections take to close.
func TestDrain(t *testing.T) {
	t.Parallel()
	needsTestClock(t)
	t.Logf("rule: %s", drainDoc)
	// The held requests take the /deadline/ Routes with a timeout beyond
	// the jitter window, which the test moves the Node clock through.
	g := startGateway(t, bundleOptions{routeTimeout: drainRouteTimeout})
	ctx := guard(t, deadlineWait)

	// A busy HTTP/1.1 connection: a request the origin holds.
	busy := g.dialH1(t, h1)
	defer busy.close()
	busyCase := g.origin.newCase()
	busyReq := request{Target: "/deadline/" + bHold, Header: withCase(busyCase)}
	busy.write(busyReq.h1Bytes(g.addr(h1)))
	// One idle keep-alive connection per shard of the listener web.
	idle := make([]*h1Conn, listener.Shards)
	defer func() {
		for _, c := range idle {
			if c != nil {
				c.close()
			}
		}
	}()
	for i := range idle {
		idle[i] = g.dialH1(t, h1)
		req := request{Target: upH1.path(bOK), Header: withCase(g.origin.newCase())}
		idle[i].write(req.h1Bytes(g.addr(h1)))
		wantOK(t, idle[i].read(guard(t, exchangeGuard), req.method()))
	}
	// An HTTP/2 connection per protocol, each with a held stream.
	type held struct {
		p    proto
		c    *h2Conn
		id   uint32
		kase string
	}
	var streams []held
	defer func() {
		for _, h := range streams {
			h.c.close()
		}
	}()
	for _, p := range h2Protos() {
		h := held{p: p, c: g.dialH2(t, p), kase: g.origin.newCase()}
		h.id = h.c.newStream()
		streams = append(streams, h)
		if err := h.c.writeHeaders(h.id, request{Target: "/deadline/" + bHold, Header: withCase(h.kase)}.fieldList(p, g.addr(p)), true); err != nil {
			t.Fatal(err)
		}
	}
	kases := []string{busyCase}
	for _, h := range streams {
		kases = append(kases, h.kase)
	}
	var overQUIC *drainH3
	if servesHTTP3() {
		overQUIC = newDrainH3(ctx, t, g)
		kases = append(kases, overQUIC.kase)
	}
	for _, id := range kases {
		if err := g.origin.waitHeld(ctx, id, 1); err != nil {
			t.Fatal(err)
		}
	}

	if err := g.node.Signal(ctx, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitDraining(ctx, t, g.node)
	if err := g.top.Advance(ctx, shardsDown); err != nil {
		t.Fatal(err)
	}
	for _, h := range streams {
		ev, ok := h.c.waitEvent(ctx, func(e h2Event) bool { return e.Type == http2.FrameGoAway })
		if !ok {
			t.Errorf("%v: no GOAWAY at Drain: %v", h.p, ev.Err)
		}
		if ev.Code != http2.ErrCodeNo || ev.LastStreamID < h.id {
			t.Errorf("%v: GOAWAY %v last stream %d, want NO_ERROR covering stream %d", h.p, ev.Code, ev.LastStreamID, h.id)
		}
	}
	for i, c := range idle {
		if !c.waitClosed(exchangeGuard) {
			t.Errorf("idle HTTP/1.1 connection %d stayed open through the Drain's jitter window", i)
		}
	}
	if overQUIC != nil {
		overQUIC.check(ctx, t, g)
	}

	// Every shard has shut down: the held requests answer.
	g.origin.releaseCase(busyCase)
	r := busy.read(guard(t, exchangeGuard), busyReq.method())
	wantOK(t, r)
	if !r.Close {
		t.Errorf("busy HTTP/1.1 response %v without Connection: close", r)
	}
	if !busy.waitClosed(exchangeGuard) {
		t.Error("busy HTTP/1.1 connection stayed open after its response")
	}
	for _, h := range streams {
		g.origin.releaseCase(h.kase)
		r := h.c.collect(guard(t, exchangeGuard), h.id)
		wantOK(t, r)
		if r.SawGoAway {
			t.Errorf("%v: a second GOAWAY %v at Drain", h.p, r.GoAway)
		}
		extra := 0
		ev, _ := h.c.waitEvent(guard(t, exchangeGuard), func(e h2Event) bool {
			if e.Type == http2.FrameGoAway {
				extra++
			}
			return false
		})
		if ev.Err == nil || errors.Is(ev.Err, context.DeadlineExceeded) {
			t.Errorf("%v: the connection stayed open after its last stream: %+v", h.p, ev)
		}
		if extra > 0 {
			t.Errorf("%v: %d more GOAWAY frames at Drain, want one in all", h.p, extra)
		}
	}
	code, err := g.node.Stop(guard(t, deadlineWait))
	if err != nil {
		t.Fatal(err)
	}
	if code != 0 {
		t.Errorf("the Node exited %d after the Drain, want 0", code)
	}
}

// drainH3 is the HTTP/3 part of TestDrain: a connection with a held request
// and an idle one. Each gets one GOAWAY, which names the first request it no
// longer covers; a later request is refused with H3_REQUEST_REJECTED, so its
// client sends it again elsewhere, the held one completes, and a connection
// without a request closes with H3_NO_ERROR. A new connection is refused, so
// its client goes to TCP at once.
type drainH3 struct {
	busy, idle *h3Conn
	held       *h3Stream
	kase       string
}

// newDrainH3 opens the connections before the Drain.
func newDrainH3(ctx context.Context, t *testing.T, g *gateway) *drainH3 {
	t.Helper()
	d := &drainH3{busy: g.dialH3(t), idle: g.dialH3(t), kase: g.origin.newCase()} //nolint:contextcheck // the connections are dialed on the test's context.
	wantOK(t, d.idle.roundTrip(ctx, request{Target: upH1.path(bOK), Header: withCase(g.origin.newCase())}))
	d.held = d.busy.mustOpen(ctx)
	d.held.send(request{Target: "/deadline/" + bHold, Header: withCase(d.kase)})
	return d
}

// check checks the connections once every shard has shut down.
func (d *drainH3) check(ctx context.Context, t *testing.T, g *gateway) {
	t.Helper()
	for name, c := range map[string]*h3Conn{"idle": d.idle, "busy": d.busy} {
		if ids, err := c.waitGoAway(ctx); err != nil {
			t.Fatalf("h3: no GOAWAY on the %s connection at Drain: %v", name, err)
		} else if name == "busy" && ids[0] <= d.held.id() {
			t.Errorf("h3: GOAWAY %d does not cover the held request on stream %d", ids[0], d.held.id())
		}
	}
	id := g.origin.newCase()
	r := d.busy.roundTrip(ctx, request{Target: upH1.path(bOK), Header: withCase(id)})
	if !r.WasReset || r.H3Reset != http3.ErrCodeRequestRejected || len(g.origin.requests(id)) > 0 {
		t.Errorf("h3: a request after the GOAWAY got %v, want a reset with H3_REQUEST_REJECTED", r)
	}
	_, err := g.tryH3(ctx, t)
	if te, ok := errors.AsType[*quic.TransportError](err); !ok || te.ErrorCode != quic.ConnectionRefused {
		t.Errorf("h3: a new connection during the Drain got %v, want CONNECTION_REFUSED", err)
	}
	g.origin.releaseCase(d.kase)
	wantOK(t, d.held.collect(ctx))
	for name, c := range map[string]*h3Conn{"idle": d.idle, "busy": d.busy} {
		if code, err := c.waitEnd(ctx); err != nil || code != http3.ErrCodeNoError {
			t.Errorf("h3: the %s connection ended with %v, %v, want H3_NO_ERROR", name, code, err)
		}
		if ids, _ := c.waitGoAway(ctx); len(ids) != 1 {
			t.Errorf("h3: GOAWAY frames %v on the %s connection, want one", ids, name)
		}
	}
}

// waitDraining waits, with the clock still, until the Node's /readyz
// answers 503 with reason draining: the Drain has started then, and its
// timeline counts from the clock's reading.
func waitDraining(ctx context.Context, t testing.TB, n *topology.Node) {
	t.Helper()
	tick := time.NewTicker(topology.PollInterval)
	defer tick.Stop()
	for {
		doc, status, err := n.Readyz(ctx)
		if err == nil && status == http.StatusServiceUnavailable && slices.ContainsFunc(doc.Reasons, func(r adminapi.ReadyReason) bool {
			return r.Reason == adminapi.ReasonDraining
		}) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the Node does not drain after SIGTERM: /readyz %d %+v, %v", status, doc, err)
		case <-tick.C:
		}
	}
}
