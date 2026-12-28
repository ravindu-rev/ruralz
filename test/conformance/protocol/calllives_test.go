// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"context"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"google.golang.org/grpc/codes"

	"github.com/ravindu-rev/ruralz/internal/gateway/drain"
	"github.com/ravindu-rev/ruralz/internal/gateway/retire"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// Documents of the rules of a call's life.
const (
	callTimeDoc = "docs/architecture/07-multi-protocol.md#metadata-and-status"
	callEndsDoc = "docs/architecture/07-multi-protocol.md#termination-per-protocol"
	healthDoc   = "docs/architecture/09-traffic-management-and-resilience.md#health-checking-and-outlier-detection"
)

// heldCall is a live call beside the call of the Upstream that serves it, which the
// case answers.
type heldCall struct {
	*liveCall
	v *visit
}

// hold opens the call c over p and returns it once the Upstream has its first
// message. A stream got a message back by then, and the client of every method but
// mChat ended its messages.
func (g *callNode) hold(ctx context.Context, t testing.TB, p proto, c rpc) *heldCall {
	t.Helper()
	id := g.shop.newCase()
	h := &heldCall{liveCall: g.openCall(ctx, t, p, c.with(asCase(id, doStep)...))}
	h.say("first")
	if c.method != mChat {
		h.finish()
	}
	h.v = g.shop.visit(ctx, t, id, 1)
	h.v.want(t, "first")
	if !c.unary() {
		h.v.say(t, "back")
		h.hear(ctx, "back")
	}
	return h
}

// holdEach holds, for every client that the Node serves, a unary call of service and
// a stream of it: of both sides over HTTP/2 and HTTP/3, and of the Upstream over
// HTTP/1.1.
func (g *callNode) holdEach(ctx context.Context, t testing.TB, service string) (unary, streams []*heldCall) {
	t.Helper()
	for _, p := range servedProtos() {
		for _, by := range speakers() {
			if !by.over(p) {
				continue
			}
			unary = append(unary, g.hold(ctx, t, p, rpc{by: by, service: service, method: mPut}))
			method := mChat
			if p.isH1() {
				method = mWatch
			}
			streams = append(streams, g.hold(ctx, t, p, rpc{by: by, service: service, method: method}))
		}
	}
	return unary, streams
}

// goesOn fails the test unless the stream still takes m each way where it can, and
// for its client in any case.
func (h *heldCall) goesOn(ctx context.Context, m string) {
	h.t.Helper()
	if h.c.method == mChat {
		h.say(m)
		h.v.want(h.t, m)
	}
	h.v.say(h.t, m)
	h.hear(ctx, m)
}

// cutOff fails the test unless the Node ended the call with code and the RZ code rz,
// behind no further message, on both sides.
func (h *heldCall) cutOff(ctx context.Context, code codes.Code, rz string) {
	h.t.Helper()
	h.c.wantRefused(h.t, h.ended(ctx), code, rz, "")
	h.v.wantGone(ctx, h.t)
	h.v.end()
}

// answers has the Upstream answer the call with m and fails the test unless its
// client gets that and OK.
func (h *heldCall) answers(ctx context.Context, m string) *outcome {
	h.t.Helper()
	h.v.say(h.t, m)
	h.v.end()
	o := h.ended(ctx)
	h.c.wantReplies(h.t, o, []string{m})
	return o
}

// clientTime is what a client gives a call in TestCallTimeout, less than briefCall.
const clientTime = briefCall / 2

// TestCallTimeout checks the time of a call, which its Route sets, or its client when
// that gives it less. The Upstream learns it, and once it is over the call ends with
// DEADLINE_EXCEEDED on both sides: a unary one that waits for its reply, and a stream
// behind the messages that it has, however busy it was. The time runs on the Node
// clock, which the case moves.
func TestCallTimeout(t *testing.T) {
	t.Parallel()
	needsTestClock(t)
	g := startCalls(t, callOptions{})
	t.Logf("rule: %s", callTimeDoc)
	ctx := guard(t, holdWait)
	brief, long := map[*heldCall]time.Duration{}, map[*heldCall]time.Duration{}
	for _, p := range servedProtos() {
		for _, by := range speakers() {
			if !by.over(p) {
				continue
			}
			for _, method := range []string{mPut, mWatch} {
				brief[g.hold(ctx, t, p, rpc{by: by, service: sPlain, method: method}.within(clientTime))] = clientTime
				long[g.hold(ctx, t, p, rpc{by: by, service: sBrief, method: method})] = briefCall
				long[g.hold(ctx, t, p, rpc{by: by, service: sBrief, method: method}.within(callTimeout))] = briefCall
			}
		}
	}
	for _, calls := range []map[*heldCall]time.Duration{brief, long} {
		for h, has := range calls {
			// The Upstream counts its time on the real clock.
			if got := h.v.Timeout; got > has || got < has-exchangeGuard {
				t.Errorf("%v: the Upstream has %v for the call, want %v", h, got, has)
			}
		}
	}
	if err := g.top.Advance(ctx, clientTime); err != nil {
		t.Fatal(err)
	}
	for h := range brief {
		h.cutOff(ctx, codes.DeadlineExceeded, "RZ-UP-003")
	}
	for h := range long {
		if !h.c.unary() {
			h.goesOn(ctx, "more")
		}
	}
	if err := g.top.Advance(ctx, briefCall-clientTime); err != nil {
		t.Fatal(err)
	}
	for h := range long {
		h.cutOff(ctx, codes.DeadlineExceeded, "RZ-UP-003")
	}
	wantNoPins(t, g.gateway)
}

// TestCallShare checks the share of the in-flight units that long-lived operations may
// hold: with every unit of it taken by a stream, the next one ends with UNAVAILABLE
// before the Upstream hears of it, a unary call is served, and the end of one stream
// makes room for another.
func TestCallShare(t *testing.T) {
	t.Parallel()
	g := startCalls(t, callOptions{percent: 1})
	t.Logf("rule: %s", boundedDoc)
	ctx := guard(t, holdWait)
	conn, id := g.dialH2(t, h2c), g.shop.newCase()
	head := rpc{by: inGRPC, service: sPlain, method: mChat, header: asCase(id, doStep)}.head(t).fieldList(h2c, g.addr(h2c))
	open := make([]uint32, longLivedUnits)
	for i := range open {
		open[i] = conn.newStream()
		if err := conn.writeHeaders(open[i], head, false); err != nil {
			t.Fatal(err)
		}
	}
	g.shop.visit(ctx, t, id, longLivedUnits)
	one := []string{item("pen", 2)}
	eachCall(t, protos(), func(t *testing.T, p proto, by speaker) {
		id := g.shop.newCase()
		c := rpc{by: by, service: sPlain, method: mWatch, header: asCase(id), msgs: one}
		c.wantRefused(t, g.invoke(t, p, c), codes.Unavailable, "RZ-RT-005", "")
		if n := len(g.shop.calls(id)); n > 0 {
			t.Errorf("%v: the refused call reached the Upstream", c)
		}
		c.method, c.header = mPut, asCase(g.shop.newCase())
		c.wantReplies(t, g.invoke(t, p, c), replies(mPut, one))
	})
	if err := conn.writeFrames(func(fr *http2.Framer) error { return fr.WriteRSTStream(open[0], http2.ErrCodeCancel) }); err != nil {
		t.Fatal(err)
	}
	// The unit is free once the Node saw the reset.
	for {
		c := rpc{by: inGRPC, service: sPlain, method: mWatch, header: asCase(g.shop.newCase()), msgs: one}
		if o := g.invoke(t, h2c, c); o.code == codes.OK {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("no stream is let in after one ended")
		case <-time.After(topology.PollInterval):
		}
	}
}

// TestCallDrain checks live calls across a Drain
// (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md "Drain timeline
// defaults"): within the jitter window the client learns from one GOAWAY over HTTP/2
// and HTTP/3 to take its new calls elsewhere, while the open ones go on. A unary one
// still gets its reply, and those that are open at the Drain deadline end with
// UNAVAILABLE, a stream in its trailers. The Node exits 0. The Drain runs on the Node
// clock, which the case moves.
func TestCallDrain(t *testing.T) {
	t.Parallel()
	needsTestClock(t)
	g := startCalls(t, callOptions{})
	t.Logf("rule: %s, %s", callEndsDoc, drainDoc)
	ctx := guard(t, deadlineWait)
	unary, streams := g.holdEach(ctx, t, sPlain)
	late, _ := g.holdEach(ctx, t, sSecure)
	if err := g.node.Signal(ctx, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitDraining(ctx, t, g.node)
	for _, h := range streams {
		h.goesOn(ctx, "draining")
	}
	if err := g.top.Advance(ctx, shardsDown); err != nil {
		t.Fatal(err)
	}
	for _, h := range slices.Concat(unary, streams) {
		h.toldToGo(ctx)
	}
	for _, h := range streams {
		h.goesOn(ctx, "told to go")
	}
	for _, h := range unary {
		h.answers(ctx, "reply")
	}
	if err := g.top.Advance(ctx, drain.AcceptWindow+drain.Deadline-shardsDown); err != nil {
		t.Fatal(err)
	}
	for _, h := range slices.Concat(late, streams) {
		h.cutOff(ctx, codes.Unavailable, "RZ-RT-016")
	}
	for _, h := range streams {
		if len(h.goAways) > 1 {
			t.Errorf("%v: GOAWAY %v, want one", h, h.goAways)
		}
	}
	var code int
	if err := advancing(ctx, g.top, func() (err error) {
		code, err = g.node.Stop(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if code != 0 {
		t.Errorf("the Node exited %d after the Drain, want 0", code)
	}
}

// toldToGo fails the test unless the connection of the call gets a GOAWAY that covers
// the call, which over HTTP/1.1 no connection has.
func (h *heldCall) toldToGo(ctx context.Context) {
	h.t.Helper()
	switch {
	case h.h2 != nil:
		for len(h.goAways) == 0 && !h.over {
			h.read(ctx)
		}
		if !slices.Equal(h.goAways, []http2.ErrCode{http2.ErrCodeNo}) || h.over {
			h.t.Fatalf("%v: GOAWAY %v (%v), want NO_ERROR beside the open call", h, h.goAways, &h.r)
		}
	case h.h3 != nil:
		if ids, err := h.h3.waitGoAway(ctx); err != nil || ids[0] <= h.str.id() {
			h.t.Fatalf("%v: GOAWAY %v, %v, want one that covers stream %d", h, ids, err, h.str.id())
		}
	}
}

// TestCallReload checks live calls across Hot Reloads
// (docs/architecture/03-data-plane.md "Why no in-flight request is dropped"): a stream
// goes on with the configuration it began with, and the calls after each Hot Reload
// have the new one. Once calls hold more than two retired configurations, those of the
// oldest are over: a stream ends at once with UNAVAILABLE, in its trailers, while a
// unary call has the grace period to get its reply. The period runs on the Node clock.
func TestCallReload(t *testing.T) {
	t.Parallel()
	needsTestClock(t)
	g := startCalls(t, callOptions{mark: "0"})
	t.Logf("rule: %s", callEndsDoc)
	ctx := guard(t, deadlineWait)
	answered, streams := g.holdEach(ctx, t, sPlain)
	late, _ := g.holdEach(ctx, t, sPlain)
	var kept []*heldCall
	for n := 1; n <= retire.DefaultK+1; n++ {
		mark := strconv.Itoa(n)
		g.reload(t, g.bundle(callOptions{mark: mark}))
		h := g.hold(ctx, t, h2c, rpc{by: inGRPC, service: sPlain, method: mChat})
		if got := h.r.Header.Get(generationName); got != mark {
			t.Errorf("the call after Hot Reload %d has the configuration %q", n, got)
		}
		if n > retire.DefaultK {
			// It holds the configuration that is in force.
			h.v.end()
			break
		}
		kept = append(kept, h)
		for _, h := range streams {
			h.goesOn(ctx, "reload "+mark)
		}
	}
	for _, h := range streams {
		if got := h.r.Header.Get(generationName); got != "0" {
			t.Errorf("%v: the stream has the configuration %q, want the one that it began with", h, got)
		}
		h.cutOff(ctx, codes.Unavailable, "RZ-RT-014")
	}
	for _, h := range answered {
		if o := h.answers(ctx, "reply"); o.header.Get(generationName) != "0" {
			t.Errorf("%v: the call has the configuration %q, want the one that it began with", h, o.header.Get(generationName))
		}
	}
	if err := g.top.Advance(ctx, retire.DefaultGrace); err != nil {
		t.Fatal(err)
	}
	for _, h := range late {
		h.cutOff(ctx, codes.Unavailable, "RZ-RT-014")
	}
	for _, h := range kept {
		h.goesOn(ctx, "kept")
		h.answers(ctx, "last")
	}
	wantNoPins(t, g.gateway)
}

// TestCallHealth checks the active health checks of a grpc Upstream, which ask the
// health service of each Endpoint for the service that healthCheck.active.service
// names: one that is not SERVING gets no calls while another is, whatever it says of
// the server as a whole, and gets them again once it is.
func TestCallHealth(t *testing.T) {
	t.Parallel()
	g := startCalls(t, callOptions{health: "  healthCheck: {active: {service: " + shopPackage + ", interval: 1s, timeout: 1s, healthyThreshold: 1, unhealthyThreshold: 1}}\n"})
	t.Logf("rule: %s", healthDoc)
	ctx := guard(t, holdWait)
	// settled waits until calls go to the servers given and to no other: as many in a
	// row as round robin takes to reach each Endpoint twice.
	settled := func(servers ...string) {
		t.Helper()
		if err := advancing(ctx, g.top, func() error {
			for {
				got := map[string]bool{}
				for range 4 {
					id := g.shop.newCase()
					c := rpc{by: inGRPC, service: sTwins, method: mPut, header: asCase(id), msgs: []string{item("pen", 2)}}
					c.wantReplies(t, g.invoke(t, h2c, c), replies(mPut, c.msgs)) //nolint:contextcheck // the connection is the test's.
					got[g.shop.only(t, id).server] = true
				}
				if len(got) == len(servers) && !slices.ContainsFunc(servers, func(s string) bool { return !got[s] }) {
					return nil
				}
				select {
				case <-ctx.Done():
					t.Fatalf("the calls go to %v, want %v", got, servers)
				case <-time.After(topology.PollInterval):
				}
			}
		}); err != nil {
			t.Fatal(err)
		}
	}
	plain, twin := g.shop.servers[shopPlain], g.shop.servers[shopTwin]
	settled(shopPlain, shopTwin)
	twin.SetHealth(shopPackage, mockgrpc.HealthNotServing)
	settled(shopPlain)
	twin.SetHealth(shopPackage, mockgrpc.HealthServing)
	settled(shopPlain, shopTwin)
	plain.SetHealth(shopPackage, mockgrpc.HealthNotServing)
	settled(shopTwin)
}
