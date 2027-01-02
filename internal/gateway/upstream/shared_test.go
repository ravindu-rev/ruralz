// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket/handshake"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests of the legs to a websocket Upstream in multiplex mode
// (docs/architecture/07-multi-protocol.md "Multiplexing"): one of them opens the
// connection to an Endpoint, and the others get their place on it.

// sharedUpstream returns a websocket Upstream named chat whose sessions share
// connections, without retries.
func sharedUpstream(addrs ...string) *v1alpha1.Upstream {
	u := chatUpstream(addrs...)
	u.Spec.WebSocket = &v1alpha1.UpstreamWebSocket{Mode: ptr(v1alpha1.WebSocketModeMultiplex)}
	u.Spec.Retries = &v1alpha1.Retries{Attempts: ptr[int32](0)}
	return u
}

// last has balancing leave the Endpoint addr of up aside while there is another one: it
// has more under way than any test begins.
func last(t *testing.T, up *Upstream, addr string) {
	t.Helper()
	st, ok := up.rt.lookup(addr)
	if !ok {
		t.Fatalf("no Endpoint %s", addr)
	}
	st.sessions.Add(100)
}

// muxing answers the handshake of a shared connection as an Upstream does that
// speaks the subprotocol of the envelopes, and hands the connection to serve.
func muxing(serve func(c io.ReadWriteCloser)) http.HandlerFunc {
	return switching(func(h http.Header) {
		h[handshake.FieldProtocol] = []string{handshake.Multiplexed}
		h["Set-Cookie"] = []string{"about=the connection"}
	}, serve)
}

// commons is a snapshot.Sharer with one connection to each Endpoint, which the
// first leg opens while the others wait.
type commons struct {
	// hooks are those of the Upstream's Policies on the request that a dial sends.
	hooks *hooks
	// apart is what Outbound fails with, and refuse what Open does. closed is why a
	// request gets no place at all.
	apart, refuse, closed error
	// settle runs before a dial is over for those who wait, and joined is closed once
	// both legs of a pair are there.
	settle func()
	joined chan struct{}

	mu    sync.Mutex
	links map[snapshot.SharedEndpoint]*common
	// events are the ends of the dials, with what the hooks last heard of before.
	events  []string
	waiting int
	// asked are the Endpoints that a request asked for a place on.
	asked []string
}

// common is the connection to an Endpoint, or the dial of one.
type common struct {
	over chan struct{}
	conn snapshot.Switched
	err  error
}

func newCommons() *commons {
	return &commons{links: map[snapshot.SharedEndpoint]*common{}, settle: func() {}, joined: make(chan struct{})}
}

func (c *commons) Admit(_ context.Context, upstream string, ep snapshot.SharedEndpoint) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.asked = append(c.asked, upstream+" "+ep.Identity())
	return c.closed
}

func (c *commons) Join(ctx context.Context, _ string, ep snapshot.SharedEndpoint) (io.ReadCloser, snapshot.SharedDial, error) {
	for {
		c.mu.Lock()
		l := c.links[ep]
		if l == nil {
			l = &common{over: make(chan struct{})}
			c.links[ep] = l
			c.mu.Unlock()
			return nil, &commonDial{c: c, l: l, ep: ep}, nil
		}
		if l.conn != nil {
			c.mu.Unlock()
			return sitOn(ep), nil, nil
		}
		c.waiting++
		c.mu.Unlock()
		select {
		case <-l.over:
		case <-ctx.Done():
			return nil, nil, context.Cause(ctx)
		}
		c.mu.Lock()
		c.waiting--
		c.mu.Unlock()
		if l.err != nil {
			return nil, nil, l.err
		}
	}
}

// waiters is how many legs wait for a dial.
func (c *commons) waiters() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.waiting
}

// dials reports whether a leg opens a connection right now.
func (c *commons) dials() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, l := range c.links {
		if l.conn == nil {
			return true
		}
	}
	return false
}

func (c *commons) list() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.events)
}

// conn returns the one connection there is.
func (c *commons) conn(t *testing.T) snapshot.Switched {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.links) != 1 {
		t.Fatalf("%d connections, want one", len(c.links))
	}
	for _, l := range c.links {
		if l.conn != nil {
			return l.conn
		}
	}
	t.Fatal("the connection is still being opened")
	return nil
}

// outbound returns the input of a session's leg from the client of x.
func (c *commons) outbound(x filter.Exchange) *snapshot.Outbound {
	o := outbound(x, &hooks{onRequest: func(*filter.Leg) *filter.Response {
		panic("a Policy of the Upstream runs on the request of a client")
	}})
	o.Shares, o.Reached = c, new(atomic.Bool)
	return o
}

// commonDial is the dial of a commons.
type commonDial struct {
	c     *commons
	l     *common
	ep    snapshot.SharedEndpoint
	ended bool
}

func (d *commonDial) Outbound(context.Context) (*snapshot.Outbound, error) {
	if d.c.apart != nil {
		return nil, d.c.apart
	}
	x := &filtertest.Exchange{MethodV: http.MethodGet, SchemeV: "http", PathV: "/", Hdr: http.Header{}, Msg: &filtertest.Message{}}
	o := &snapshot.Outbound{X: x, Deadline: epoch().Add(15 * time.Second), Replay: true}
	if d.c.hooks != nil {
		o.Hooks = d.c.hooks
	}
	return o, nil
}

func (d *commonDial) Open(_ context.Context, conn snapshot.Switched) (io.ReadCloser, error) {
	if d.c.refuse != nil {
		_ = conn.Close()
		d.over("refused", nil, d.c.refuse)
		return nil, d.c.refuse
	}
	d.over("open", conn, nil)
	return sitOn(d.ep), nil
}

func (d *commonDial) Fail(why error) { d.over(fmt.Sprintf("fail %v", why), nil, why) }

func (d *commonDial) over(event string, conn snapshot.Switched, why error) {
	d.c.settle()
	if h := d.c.hooks; h != nil {
		if evs := h.list(); len(evs) > 0 {
			event += " after " + evs[len(evs)-1]
		}
	}
	d.c.mu.Lock()
	defer d.c.mu.Unlock()
	if d.ended {
		panic("a dial ended twice")
	}
	d.ended = true
	d.c.events = append(d.c.events, event)
	if d.l.conn, d.l.err = conn, why; conn == nil {
		delete(d.c.links, d.ep)
	}
	close(d.l.over)
}

// place is a session's on a shared connection.
type place struct {
	io.Reader
	leave func()
}

func sitOn(ep snapshot.SharedEndpoint) *place {
	ep.Enter()
	return &place{Reader: http.NoBody, leave: sync.OnceFunc(ep.Leave)}
}

func (p *place) Close() error {
	p.leave()
	return nil
}

// seatedOn checks that r is the 101 of a session with a place, on the Endpoint addr
// after so many attempts, and returns the place.
func seatedOn(t *testing.T, r *snapshot.UpstreamResponse, err error, addr string, attempts int) *place {
	t.Helper()
	if err != nil {
		t.Fatalf("Leg: %v", err)
	}
	p, ok := r.Body.(*place)
	if !ok || r.Status != http.StatusSwitchingProtocols || r.Generated != nil {
		t.Fatalf("Leg = %d with a %T, want a 101 with a place", r.Status, r.Body)
	}
	if len(r.Header) != 0 || r.Trailer != nil || r.Leg != nil {
		t.Errorf("the 101 of a session has the header %v and the leg %v, want none of the connection's", r.Header, r.Leg)
	}
	if r.Upstream != "chat" || r.Endpoint != addr || r.Attempts != attempts {
		t.Errorf("Leg = %s at %s after %d attempts, want chat at %s after %d", r.Upstream, r.Endpoint, r.Attempts, addr, attempts)
	}
	return p
}

// goPair runs two legs to up at once, the first of which opens the connection that the
// second waits for.
func (c *commons) goPair(t *testing.T, up *Upstream, first, second *snapshot.Outbound) (one, two <-chan legResult) {
	t.Helper()
	c.settle = sync.OnceFunc(func() { <-c.joined })
	defer close(c.joined)
	one = goLeg(t.Context(), up, first)
	waitFor(t, "the dial of the first leg", c.dials)
	two = goLeg(t.Context(), up, second)
	waitFor(t, "the wait of the second leg", func() bool { return c.waiters() == 1 })
	return one, two
}

// pair is goPair with the results of both legs.
func (c *commons) pair(t *testing.T, up *Upstream, first, second *snapshot.Outbound) (a, b legResult) {
	t.Helper()
	one, two := c.goPair(t, up, first, second)
	return await(t, one), await(t, two)
}

// forBoth has h answer once both legs of a pair are there: the second one would avoid an
// Endpoint that failed the first.
func (c *commons) forBoth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		<-c.joined
		h(w, r)
	}
}

// TestSharedHandshake checks what a shared connection is opened with: a request of
// the Node's own for the one subprotocol that has the envelopes, with nothing of the
// client that came first, whose identity goes with its session.
func TestSharedHandshake(t *testing.T) {
	for name, compression := range map[string]bool{"without compression": false, "with compression": true} {
		t.Run(name, func(t *testing.T) {
			srv := newServer(t, muxing(echo))
			f := newFixture(t)
			u := sharedUpstream(srv.addr)
			u.Spec.WebSocket.Compression = &compression
			up := f.upstream(f.compile(nil, Config{Upstream: u}), "chat")
			c := newCommons()
			x, _ := upgrading("/chat/rooms/7").(*filtertest.Exchange)
			x.Hdr["Authorization"], x.Hdr["Cookie"] = []string{"Bearer of the client"}, []string{"session=1"}
			x.VarsV.Request.SetRawQuery("token=1")
			r, err := up.Leg(t.Context(), c.outbound(x), Target{})
			seatedOn(t, r, err, srv.addr, 1)
			want := http.Header{
				handshake.FieldConnection: {"Upgrade"},
				handshake.FieldUpgrade:    {"websocket"},
				handshake.FieldVersion:    {"13"},
				handshake.FieldProtocol:   {"ruralz.mux.v1"},
				"Traceparent":             {injected},
			}
			if compression {
				want[handshake.FieldExtensions] = []string{handshake.Offer}
			}
			got := srv.last()
			key := got.Header.Get(handshake.FieldKey)
			got.Header.Del(handshake.FieldKey)
			if !handshake.ValidKey(key) || key == x.Hdr[handshake.FieldKey][0] {
				t.Errorf("key = %q, want one of the connection's own", key)
			}
			if !equalHeader(got.Header, want) {
				t.Errorf("header = %v, want %v", got.Header, want)
			}
			if got.Method != http.MethodGet || got.RequestURI != "/" || got.Host != srv.addr {
				t.Errorf("%s %s of %s, want GET / of %s", got.Method, got.RequestURI, got.Host, srv.addr)
			}
			roundTrip(t, c.conn(t))
		})
	}
}

// TestSharedConnection checks two sessions on one Endpoint: the second sends nothing,
// so it takes no slot, counts no attempt and starts no span; the balancer counts the
// sessions and not their connection; and the connection has its bulkhead slot, one of
// circuitBreaker.maxConnections, until it closes, however long after its sessions.
func TestSharedConnection(t *testing.T) {
	srv := newServer(t, muxing(echo))
	f := newFixture(t)
	met := newMetrics()
	u := sharedUpstream(srv.addr)
	u.Spec.CircuitBreaker = &v1alpha1.CircuitBreaker{MaxConnections: ptr[int32](1), MaxPendingRequests: ptr[int32](0)}
	up := f.upstream(f.compile(nil, Config{Upstream: u, Metrics: met.m}), "chat")
	c := newCommons()
	st, _ := up.rt.lookup(srv.addr)
	load := func() int64 {
		tab, _ := up.bal.bal.Load().Payload().(*table)
		return (&attemptView{tab: tab, hv: up.rt.tracker.View(f.clk.Now()), maxConns: 1}).Load(0)
	}
	var places []*place
	for i := range 3 {
		o := c.outbound(upgrading("/chat"))
		r, err := up.Leg(t.Context(), o, Target{})
		places = append(places, seatedOn(t, r, err, srv.addr, 1))
		if !o.Reached.Load() {
			t.Errorf("session %d is not one that reached its Upstream", i+1)
		}
	}
	if got := met.attempts.list(); !slices.Equal(got, []string{"101"}) || srv.hits.Load() != 1 {
		t.Errorf("attempts %q and %d handshakes for three sessions, want one", got, srv.hits.Load())
	}
	if sp := f.tracer.list(); len(sp) != 1 || sp[0].status != http.StatusSwitchingProtocols || sp[0].errType != "" {
		t.Errorf("ended spans = %+v, want that of the handshake alone, and at its end", sp)
	}
	if ev := c.list(); !slices.Equal(ev, []string{"open"}) {
		t.Errorf("dials = %q, want one", ev)
	}
	held := func() [4]int64 {
		active, _ := met.connections()
		return [4]int64{int64(up.rt.res.Bulkhead().InFlight()), active, met.duration.n.Load(), st.inflight.Load()}
	}
	if got := held(); got != [4]int64{1, 1, 0, 1} || load() != 3 {
		t.Errorf("slots, active connections, durations and in-flight attempts = %v with a load of %d, want 1 1 0 1 with 3", got, load())
	}
	for _, p := range places {
		_ = p.Close()
	}
	if got := held(); got != [4]int64{1, 1, 0, 1} || load() != 0 {
		t.Errorf("without a session: slots, active connections, durations and in-flight attempts = %v with a load of %d, want 1 1 0 1 with 0", got, load())
	}
	conn := c.conn(t)
	roundTrip(t, conn)
	for range 2 {
		_ = conn.Close()
	}
	if got := held(); got != [4]int64{0, 0, 1, 0} || load() != 0 {
		t.Errorf("after the connection: slots, active connections, durations and in-flight attempts = %v with a load of %d, want 0 0 1 0 with 0", got, load())
	}
}

// TestSharedAdmission checks a session that gets no place, whatever the connection: its
// leg asks for the Endpoint that balancing picked, and ends with the reason before
// anything is done for it, although it has retries left. That a connection is there
// already makes no difference.
func TestSharedAdmission(t *testing.T) {
	srv := newServer(t, muxing(echo))
	f := newFixture(t)
	met := newMetrics()
	u := sharedUpstream(srv.addr)
	u.Spec.Retries = nil
	up := f.upstream(f.compile(nil, Config{Upstream: u, Metrics: met.m}), "chat")
	c := newCommons()
	st, _ := up.rt.lookup(srv.addr)
	refused := func(sessions, dials int64) {
		t.Helper()
		c.closed = errcode.Errorf("RZ-RT-008", "no session for this page")
		o := c.outbound(upgrading("/chat"))
		r, err := up.Leg(t.Context(), o, Target{})
		c.closed = nil
		var le *LegError
		if r != nil || !errors.As(err, &le) || codeOf(err) != "RZ-RT-008" {
			t.Fatalf("Leg = %+v, %v; want RZ-RT-008", r, err)
		}
		if le.Upstream != "chat" || le.Endpoint != "" || le.Attempts != 0 || le.Kind != resilience.KindNone || o.Reached.Load() {
			t.Errorf("the leg ended at %q after %d attempts of kind %v, want none", le.Endpoint, le.Attempts, le.Kind)
		}
		if n := srv.hits.Load(); n != dials || int64(len(c.list())) != dials || int64(len(met.attempts.list())) != dials || int64(len(f.tracer.list())) != dials {
			t.Errorf("%d handshakes, dials %q, attempts %q and %d spans, want %d", n, c.list(), met.attempts.list(), len(f.tracer.list()), dials)
		}
		if slots, legs := up.rt.res.Bulkhead().InFlight(), up.rt.res.Breaker().Stats().WindowFailures; int64(slots) != dials || legs != 0 || st.inflight.Load() != dials || st.sessions.Load() != sessions {
			t.Errorf("%d slots, %d failures, %d attempts and %d sessions, want %d, 0, %d and %d", slots, legs, st.inflight.Load(), st.sessions.Load(), dials, dials, sessions)
		}
	}
	refused(0, 0)
	r, err := up.Leg(t.Context(), c.outbound(upgrading("/chat")), Target{})
	p := seatedOn(t, r, err, srv.addr, 1)
	if !r.Live {
		t.Error("the 101 of a place is not the Node's own")
	}
	refused(1, 1)
	_ = p.Close()
	if want := slices.Repeat([]string{"chat " + srv.addr}, 3); !slices.Equal(c.asked, want) {
		t.Errorf("the legs asked for %q, want %q", c.asked, want)
	}
}

// TestSharedDialFails checks every way in which the dial of a shared connection comes
// to nothing: the leg that dialed and the one that waited for it end alike, each with a
// code of its own request, and the Upstream had one attempt at most and counts one
// failure. An Endpoint that refuses the handshake with a response refuses the
// connection, of which no client is told more than 502.
func TestSharedDialFails(t *testing.T) {
	const refused = "127.0.0.1:1"
	noRoom := errcode.Errorf("RZ-RT-004", "no room for a connection")
	broken := errors.New("no hop on the connection")
	for _, tc := range []struct {
		name string
		// serve is the Endpoint; nil refuses the TCP connection.
		serve http.HandlerFunc
		c     *commons
		// before has the Upstream in the state that the dial finds.
		before func(up *Upstream)
		code   string
		kind   resilience.Kind
		// attempts are those counted for the Upstream, and ran those of either leg.
		attempts []string
		ran      int
		// failures is what the breaker has counted then.
		failures int
	}{
		{name: "nobody listens", code: "RZ-UP-001", kind: resilience.KindConnect, attempts: []string{"connect"}, ran: 1},
		{
			name: "the connection is reset", serve: func(w http.ResponseWriter, _ *http.Request) { resetConn(t, w) },
			code: "RZ-UP-004", kind: resilience.KindReset, attempts: []string{"reset"}, ran: 1, failures: 1,
		},
		{
			name: "another subprotocol", serve: switching(nil, nil),
			code: "RZ-UP-004", kind: resilience.KindReset, attempts: []string{"reset"}, ran: 1, failures: 1,
		},
		{
			name: "the Endpoint refuses", serve: status(http.StatusForbidden, "not you"),
			code: "RZ-UP-004", kind: resilience.KindReset, attempts: []string{"403"}, ran: 1,
		},
		{
			name: "the Endpoint is busy", serve: status(http.StatusServiceUnavailable, "later"),
			code: "RZ-UP-004", kind: resilience.KindReset, attempts: []string{"503"}, ran: 1, failures: 1,
		},
		{
			name: "the Endpoint takes it for a request", serve: status(http.StatusOK, "hello"),
			code: "RZ-UP-004", kind: resilience.KindReset, attempts: []string{"200"}, ran: 1,
		},
		{
			name: "an open breaker", serve: muxing(echo), before: func(up *Upstream) { openBreaker(t, up) },
			code: "RZ-UP-005", failures: -1,
		},
		{
			name: "a full bulkhead", serve: muxing(echo), before: func(up *Upstream) { fillBulkhead(t, up) },
			code: "RZ-UP-006",
		},
		{name: "no room for the connection", serve: muxing(echo), c: &commons{apart: noRoom}, code: "RZ-RT-004"},
		{name: "no use for the connection", serve: muxing(echo), c: &commons{refuse: broken}, attempts: []string{"101"}, ran: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr, f := refused, newFixture(t, refused)
			if tc.serve != nil {
				addr = newServer(t, tc.serve).addr
			}
			met := newMetrics()
			u := sharedUpstream(addr)
			u.Spec.CircuitBreaker = &v1alpha1.CircuitBreaker{MaxConnections: ptr[int32](1), MaxPendingRequests: ptr[int32](0), ConsecutiveFailures: ptr[int32](1)}
			up := f.upstream(f.compile(nil, Config{Upstream: u, Metrics: met.m}), "chat")
			if tc.before != nil {
				tc.before(up)
			}
			c := newCommons()
			if tc.c != nil {
				c.apart, c.refuse = tc.c.apart, tc.c.refuse
			}
			a, b := c.pair(t, up, c.outbound(upgrading("/a")), c.outbound(upgrading("/b")))
			for who, res := range map[string]legResult{"the leg that dialed": a, "the leg that waited": b} {
				var le *LegError
				if !errors.As(res.err, &le) || codeOf(res.err) != tc.code || le.Kind != tc.kind || le.Upstream != "chat" {
					t.Errorf("%s = %v, want %s of kind %v", who, res.err, tc.code, tc.kind)
					continue
				}
				ran := tc.ran
				if who == "the leg that waited" && tc.c != nil {
					// The Node had no place for it, and it sent nothing.
					ran = 0
				}
				if le.Attempts != ran || (ran > 0) != (le.Endpoint == addr) {
					t.Errorf("%s ended at %q after %d attempts, want %d", who, le.Endpoint, le.Attempts, ran)
				}
			}
			if got := met.attempts.list(); !slices.Equal(got, tc.attempts) {
				t.Errorf("attempts = %q, want %q", got, tc.attempts)
			}
			if ev := c.list(); len(ev) != 1 || ev[0] == "fail <nil>" {
				t.Errorf("dials = %q, want one, whose end is everybody's", ev)
			}
			if st := up.rt.res.Breaker().Stats(); tc.failures >= 0 && st.WindowFailures != tc.failures {
				t.Errorf("the breaker counts %d failures of %d legs, want %d", st.WindowFailures, st.WindowLegs, tc.failures)
			}
			if tc.before == nil {
				if n := up.rt.res.Bulkhead().InFlight(); n != 0 {
					t.Errorf("%d slots taken, want none", n)
				}
				met.waitUnused(t)
			}
			if st, _ := up.rt.lookup(addr); st.inflight.Load() != 0 || st.shared.Load() != 0 || st.sessions.Load() != 0 {
				t.Errorf("%d attempts, %d connections and %d sessions left", st.inflight.Load(), st.shared.Load(), st.sessions.Load())
			}
		})
	}
}

// waitUnused waits until no attempt has a connection. One whose response was no 101
// may be used again.
func (m *metrics) waitUnused(t *testing.T) {
	t.Helper()
	waitFor(t, "the end of every connection in use", func() bool {
		active, _ := m.connections()
		return active == 0
	})
}

// openBreaker opens the breaker of up.
func openBreaker(t *testing.T, up *Upstream) {
	t.Helper()
	b := up.rt.res.Breaker()
	for range resilience.BreakerMinimumLegs {
		if p, ok := b.Allow(&up.res.Breaker); ok {
			b.Record(&up.res.Breaker, p, resilience.LegFailure)
		}
	}
	if b.State() != resilience.StateOpen {
		t.Fatalf("breaker = %v, want open", b.State())
	}
}

// fillBulkhead takes the one slot of up until the end of the test.
func fillBulkhead(t *testing.T, up *Upstream) {
	t.Helper()
	if err := up.rt.res.Bulkhead().Acquire(t.Context(), &up.res.Bulkhead); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(up.rt.res.Bulkhead().Release)
}

// TestSharedConnectionPassesTheGates checks that neither an open breaker nor a full
// bulkhead keeps a session from a connection that is there: it sends nothing that they
// are about.
func TestSharedConnectionPassesTheGates(t *testing.T) {
	srv := newServer(t, muxing(echo))
	f := newFixture(t)
	u := sharedUpstream(srv.addr)
	u.Spec.CircuitBreaker = &v1alpha1.CircuitBreaker{MaxConnections: ptr[int32](1), MaxPendingRequests: ptr[int32](0), ConsecutiveFailures: ptr[int32](1)}
	up := f.upstream(f.compile(nil, Config{Upstream: u}), "chat")
	c := newCommons()
	r, err := up.Leg(t.Context(), c.outbound(upgrading("/chat")), Target{})
	seatedOn(t, r, err, srv.addr, 1)
	openBreaker(t, up)
	r, err = up.Leg(t.Context(), c.outbound(upgrading("/chat")), Target{})
	seatedOn(t, r, err, srv.addr, 1)
	if st := up.rt.res.Breaker().State(); st != resilience.StateOpen {
		t.Errorf("breaker = %v after a session joined, want it left open", st)
	}
}

// TestSharedDialPoliciesRunOnce checks that the Policies of the Upstream run on the
// handshake of the connection alone, whose leg ends before anybody has a place, and that
// none of them stays for the messages, which are those of others.
func TestSharedDialPoliciesRunOnce(t *testing.T) {
	srv := newServer(t, muxing(echo))
	f := newFixture(t)
	up := f.upstream(f.compile(nil, Config{Upstream: sharedUpstream(srv.addr)}), "chat")
	c := newCommons()
	c.hooks = &hooks{keep: true, onRequest: func(leg *filter.Leg) *filter.Response {
		leg.Request.Header.Set("X-Policy", "yes")
		leg.Request.Header.Set("Sec-WebSocket-Protocol", "chat.v2")
		return nil
	}, onSign: func(*filter.Leg) *filter.Response { return nil }}
	a, b := c.pair(t, up, c.outbound(upgrading("/a")), c.outbound(upgrading("/b")))
	seatedOn(t, a.r, a.err, srv.addr, 1)
	seatedOn(t, b.r, b.err, srv.addr, 1)
	if want := []string{`begin chat ""`, "request 1 " + srv.addr, "sign 1 " + srv.addr, "headers 1 101", "end"}; !slices.Equal(c.hooks.list(), want) {
		t.Errorf("leg Phases = %q, want %q", c.hooks.list(), want)
	}
	if ev := c.list(); !slices.Equal(ev, []string{"open after end"}) {
		t.Errorf("dials = %q, want the end of the leg first", ev)
	}
	if h := srv.last().Header; h.Get("X-Policy") != "yes" || h.Get(handshake.FieldProtocol) != handshake.Multiplexed {
		t.Errorf("the Endpoint got %v, want the Policy's field and the subprotocol of the envelopes", h)
	}
}

// TestSharedDialAnswered checks a Policy of the Upstream that answers in the
// connection's place, before the handshake, to sign it, on its response and on its
// failure: every session that waited gets the answer, with a header of its own.
func TestSharedDialAnswered(t *testing.T) {
	answer := func() *filter.Response {
		return &filter.Response{Status: http.StatusUnauthorized, Code: "RZ-AUTH-001", Header: http.Header{"X-Why": {"policy"}}}
	}
	for name, tc := range map[string]struct {
		h     *hooks
		serve http.HandlerFunc
		last  string
	}{
		"before the handshake": {h: &hooks{onRequest: func(*filter.Leg) *filter.Response { return answer() }}, serve: muxing(echo)},
		"to sign it":           {h: &hooks{onSign: func(*filter.Leg) *filter.Response { return answer() }}, serve: muxing(echo)},
		"on the 101":           {h: &hooks{onHeaders: func(*filter.Leg) (bool, *filter.Response) { return false, answer() }}, serve: muxing(echo)},
		"on a refusal":         {h: &hooks{onHeaders: func(*filter.Leg) (bool, *filter.Response) { return false, answer() }}, serve: status(http.StatusForbidden, "")},
		"on a failure": {h: &hooks{onHeaders: func(*filter.Leg) (bool, *filter.Response) { return false, answer() }}, serve: func(w http.ResponseWriter, _ *http.Request) {
			resetConn(t, w)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			srv := newServer(t, tc.serve)
			f := newFixture(t)
			met := newMetrics()
			up := f.upstream(f.compile(nil, Config{Upstream: sharedUpstream(srv.addr), Metrics: met.m}), "chat")
			c := newCommons()
			c.hooks = tc.h
			a, b := c.pair(t, up, c.outbound(upgrading("/a")), c.outbound(upgrading("/b")))
			for who, res := range map[string]legResult{"the leg that dialed": a, "the leg that waited": b} {
				if res.err != nil || res.r.Generated == nil || res.r.Status != http.StatusUnauthorized || res.r.Generated.Code != "RZ-AUTH-001" {
					t.Fatalf("%s = %+v, %v; want the Policy's answer", who, res.r, res.err)
				}
			}
			a.r.Generated.Header.Set("X-Why", "changed by a response Policy")
			if got := b.r.Generated.Header.Get("X-Why"); got != "policy" {
				t.Errorf("the other session's answer has %q, want a header of its own", got)
			}
			if ev := c.list(); len(ev) != 1 || !strings.HasSuffix(ev[0], " after end") {
				t.Errorf("dials = %q, want one that ends after its leg", ev)
			}
			if n := up.rt.res.Bulkhead().InFlight(); n != 0 {
				t.Errorf("%d slots taken, want none", n)
			}
			met.waitUnused(t)
		})
	}
}

// TestSharedDialRetried checks the retry of a shared dial: the leg that waited for the
// failed one retries as if the attempt had been its own, after the Retry-After of the
// Endpoint and on another one, where again one of the two opens the connection.
func TestSharedDialRetried(t *testing.T) {
	c := newCommons()
	busy, srv := inOrder(t, c.forBoth(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(http.StatusServiceUnavailable)
	}), muxing(echo))
	f := newFixture(t)
	met := newMetrics()
	u := sharedUpstream(busy.addr, srv.addr)
	u.Spec.Retries = nil
	up := f.upstream(f.compile(nil, Config{Upstream: u, Metrics: met.m}), "chat")
	last(t, up, srv.addr)
	one, two := c.goPair(t, up, c.outbound(upgrading("/a")), c.outbound(upgrading("/b")))
	waitFor(t, "the retry delay of both", func() bool { return f.clk.sleepers.Load() == 2 })
	notReturned(t, one, "its retry delay")
	f.clk.Advance(2 * time.Second)
	for _, ch := range []<-chan legResult{one, two} {
		res := await(t, ch)
		seatedOn(t, res.r, res.err, srv.addr, 2)
	}
	if got := met.attempts.list(); !slices.Equal(got, []string{"503", "101"}) || met.retries.get() != 1 {
		t.Errorf("attempts = %q with %d retries, want one attempt on each Endpoint for both legs", got, met.retries.get())
	}
	if busy.hits.Load() != 1 || srv.hits.Load() != 1 {
		t.Errorf("%d and %d handshakes, want one on each Endpoint", busy.hits.Load(), srv.hits.Load())
	}
}

// TestSharedDialRetryOnIsOfEachRequest checks that retryOn has the request of the
// session, not that of the handshake: the leg whose request says so goes on, whoever
// dialed, and the other one ends.
func TestSharedDialRetryOnIsOfEachRequest(t *testing.T) {
	again := celtest.Program(t, celtest.At(expr.PlaceRetryOn), `request.path == "/again" && response != null && response.status == 503`)
	for _, dials := range []bool{true, false} {
		t.Run(map[bool]string{true: "the leg that dialed", false: "the leg that waited"}[dials], func(t *testing.T) {
			c := newCommons()
			busy, srv := inOrder(t, c.forBoth(status(http.StatusServiceUnavailable, "")), muxing(echo))
			f := newFixture(t)
			u := sharedUpstream(busy.addr, srv.addr)
			u.Spec.Retries = nil
			up := f.upstream(f.compile(nil, Config{Upstream: u, RetryOn: again}), "chat")
			last(t, up, srv.addr)
			first, second := c.outbound(upgrading("/once")), c.outbound(upgrading("/again"))
			if dials {
				first, second = second, first
			}
			a, b := c.pair(t, up, first, second)
			if dials {
				a, b = b, a
			}
			if codeOf(a.err) != "RZ-UP-004" {
				t.Errorf("the leg without a retry = %+v, %v; want RZ-UP-004", a.r, a.err)
			}
			seatedOn(t, b.r, b.err, srv.addr, 2)
		})
	}
}

// TestSharedDialRefusedByAPolicy checks an onUpstreamResponseHeaders Policy that asks
// for another attempt on the 101 of a shared connection: every session goes on to
// another Endpoint, and with no attempt left the connection is what there is.
func TestSharedDialRefusedByAPolicy(t *testing.T) {
	for _, attempts := range []int32{0, 1} {
		t.Run(fmt.Sprintf("%d retries", attempts), func(t *testing.T) {
			closed := make(chan struct{})
			first, second := inOrder(t, muxing(func(c io.ReadWriteCloser) {
				defer close(closed)
				echo(c)
			}), muxing(echo))
			f := newFixture(t)
			met := newMetrics()
			u := sharedUpstream(first.addr, second.addr)
			u.Spec.Retries = &v1alpha1.Retries{Attempts: &attempts}
			up := f.upstream(f.compile(nil, Config{Upstream: u, Metrics: met.m}), "chat")
			last(t, up, second.addr)
			c := newCommons()
			c.hooks = &hooks{onHeaders: func(leg *filter.Leg) (bool, *filter.Response) { return leg.Endpoint == first.addr, nil }}
			a, b := c.pair(t, up, c.outbound(upgrading("/a")), c.outbound(upgrading("/b")))
			if attempts == 0 {
				seatedOn(t, a.r, a.err, first.addr, 1)
				seatedOn(t, b.r, b.err, first.addr, 1)
				roundTrip(t, c.conn(t))
				return
			}
			signaled(t, "the end of the first connection", closed)
			seatedOn(t, a.r, a.err, second.addr, 2)
			seatedOn(t, b.r, b.err, second.addr, 2)
			met.waitConnections(t, 1, 0)
		})
	}
}

// TestSharedDialGivenUp checks a leg that leaves its dial for a reason of its own: its
// client went away, its attempt ran out of time, its retry has no budget, or a fault. The
// reason is nobody else's, so one of those who waited dials in its place.
func TestSharedDialGivenUp(t *testing.T) {
	t.Run("client", func(t *testing.T) {
		testGivenUp(t, func(cancel context.CancelFunc, _ *fixture) { cancel() }, "RZ-UP-003")
	})
	t.Run("deadline", func(t *testing.T) {
		testGivenUp(t, func(_ context.CancelFunc, f *fixture) { f.clk.Advance(time.Second) }, "RZ-UP-003")
	})
	t.Run("fault", func(t *testing.T) {
		srv := newServer(t, muxing(echo))
		f := newFixture(t)
		up := f.upstream(f.compile(nil, Config{Upstream: sharedUpstream(srv.addr)}), "chat")
		c := newCommons()
		c.hooks = &hooks{onRequest: func(*filter.Leg) *filter.Response { panic("a fault") }}
		func() {
			defer func() {
				if v := recover(); v != "a fault" {
					t.Errorf("recovered %v, want the fault", v)
				}
			}()
			_, _ = up.Leg(t.Context(), c.outbound(upgrading("/a")), Target{})
		}()
		c.hooks.onRequest = nil
		r, err := up.Leg(t.Context(), c.outbound(upgrading("/b")), Target{})
		seatedOn(t, r, err, srv.addr, 1)
	})
	t.Run("retry budget", func(t *testing.T) {
		bad, srv := inOrder(t, status(http.StatusServiceUnavailable, ""), muxing(echo))
		f := newFixture(t)
		met := newMetrics()
		u := sharedUpstream(bad.addr, srv.addr)
		u.Spec.Retries = nil
		up := f.upstream(f.compile(nil, Config{Upstream: u, Metrics: met.m}), "chat")
		for up.rt.res.Budget().TryRetry(&up.res.Retry.Budget) {
			// Until there is no retry left.
		}
		c := newCommons()
		_, err := up.Leg(t.Context(), c.outbound(upgrading("/a")), Target{})
		var le *LegError
		if !errors.As(err, &le) || codeOf(err) != "RZ-UP-004" || le.Attempts != 1 || le.Endpoint != bad.addr {
			t.Errorf("Leg = %v, want RZ-UP-004 of the first attempt", err)
		}
		if ev := c.list(); len(ev) != 2 || ev[1] != "fail <nil>" || met.budget.get() != 1 || srv.hits.Load() != 0 {
			t.Errorf("dials = %q with %d refused retries, want the second one left to others", ev, met.budget.get())
		}
		// Somebody without an attempt behind it needs no budget.
		r, err := up.Leg(t.Context(), c.outbound(upgrading("/b")), Target{})
		seatedOn(t, r, err, srv.addr, 1)
	})
}

// testGivenUp has a leg give up its dial once leave ran, while another one waits, which
// then opens the connection.
func testGivenUp(t *testing.T, leave func(cancel context.CancelFunc, f *fixture), code string) {
	t.Helper()
	asked, release := make(chan struct{}, 2), make(chan struct{})
	first := true
	var mu sync.Mutex
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hold := first
		first = false
		mu.Unlock()
		asked <- struct{}{}
		if hold {
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return
		}
		muxing(echo)(w, r)
	})
	defer close(release)
	f := newFixture(t)
	met := newMetrics()
	up := f.upstream(f.compile(nil, Config{Upstream: sharedUpstream(srv.addr), Metrics: met.m}), "chat")
	c := newCommons()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	o := c.outbound(upgrading("/a"))
	o.Deadline = epoch().Add(time.Second)
	one := goLeg(ctx, up, o)
	signaled(t, "the handshake of the first leg", asked)
	two := goLeg(t.Context(), up, c.outbound(upgrading("/b")))
	waitFor(t, "the wait of the second leg", func() bool { return c.waiters() == 1 })
	leave(cancel, f)
	if res := await(t, one); codeOf(res.err) != code {
		t.Errorf("the leg that left = %+v, %v; want %s", res.r, res.err, code)
	}
	res := await(t, two)
	seatedOn(t, res.r, res.err, srv.addr, 1)
	if ev := c.list(); !slices.Equal(ev, []string{"fail <nil>", "open"}) {
		t.Errorf("dials = %q, want one given up and one in its place", ev)
	}
	roundTrip(t, c.conn(t))
}

// TestSharedDialWaitedTooLong checks a leg that waits for the dial of another one past
// its own deadline, or whose client leaves: it ends by itself, and the dial goes on.
func TestSharedDialWaitedTooLong(t *testing.T) {
	for name, leaves := range map[string]bool{"deadline": false, "client": true} {
		t.Run(name, func(t *testing.T) {
			asked, release := make(chan struct{}, 1), make(chan struct{})
			srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
				asked <- struct{}{}
				<-release
				muxing(echo)(w, r)
			})
			f := newFixture(t)
			met := newMetrics()
			up := f.upstream(f.compile(nil, Config{Upstream: sharedUpstream(srv.addr), Metrics: met.m}), "chat")
			c := newCommons()
			one := goLeg(t.Context(), up, c.outbound(upgrading("/a")))
			signaled(t, "the handshake of the first leg", asked)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			o, ex := c.outbound(upgrading("/b")), &excluder{}
			o.Deadline, o.Excluder = epoch().Add(time.Second), ex
			two := goLeg(ctx, up, o)
			waitFor(t, "the wait of the second leg", func() bool { return c.waiters() == 1 })
			if depth, _, _, _ := ex.state(); depth != 1 {
				t.Errorf("the wait for the dial counts as time of the gateway's own")
			}
			if leaves {
				cancel()
			} else {
				f.clk.Advance(time.Second)
			}
			res := await(t, two)
			var le *LegError
			if !errors.As(res.err, &le) || codeOf(res.err) != "RZ-UP-003" || le.Kind != resilience.KindTimeout {
				t.Errorf("the leg that waited = %+v, %v; want RZ-UP-003", res.r, res.err)
			}
			if depth, _, _, unbalanced := ex.state(); depth != 0 || unbalanced {
				t.Errorf("the excluded time of the wait is not over")
			}
			close(release)
			res = await(t, one)
			seatedOn(t, res.r, res.err, srv.addr, 1)
		})
	}
}

// TestSharedDialAfterAnAttempt checks a leg whose retry the Node itself cannot serve:
// it ends as its attempt did.
func TestSharedDialAfterAnAttempt(t *testing.T) {
	bad, srv := inOrder(t, status(http.StatusServiceUnavailable, ""), muxing(echo))
	f := newFixture(t)
	u := sharedUpstream(bad.addr, srv.addr)
	u.Spec.Retries = nil
	up := f.upstream(f.compile(nil, Config{Upstream: u}), "chat")
	c := newCommons()
	c.settle = func() { c.apart = errcode.Errorf("RZ-RT-004", "no room for a connection") }
	_, err := up.Leg(t.Context(), c.outbound(upgrading("/a")), Target{})
	var le *LegError
	if !errors.As(err, &le) || codeOf(err) != "RZ-UP-004" || le.Attempts != 1 || le.Endpoint != bad.addr {
		t.Errorf("Leg = %v, want RZ-UP-004 of the first attempt", err)
	}
	if n := up.rt.res.Bulkhead().InFlight(); n != 0 || srv.hits.Load() != 0 {
		t.Errorf("%d slots taken and %d handshakes, want none", n, srv.hits.Load())
	}
}

// TestSharedConnectionOutlivesItsRequest checks that the connection stays when the
// request that opened it is over, client and deadline and all, and that nothing of the
// request stays with it.
func TestSharedConnectionOutlivesItsRequest(t *testing.T) {
	srv := newServer(t, muxing(echo))
	f := newFixture(t)
	up := f.upstream(f.compile(nil, Config{Upstream: sharedUpstream(srv.addr)}), "chat")
	c := newCommons()
	open := func() (own, trace any) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		o := c.outbound(upgrading("/chat"))
		o.Trace = &emit.Decision{Sampled: true}
		r, err := up.Leg(ctx, o, Target{})
		_ = seatedOn(t, r, err, srv.addr, 1).Close()
		return weak.Make(o), weak.Make(o.Trace)
	}
	own, trace := open()
	f.clk.Advance(time.Hour)
	if n := f.clk.Pending(); n != 0 {
		t.Errorf("%d timers armed after the request, want none", n)
	}
	roundTrip(t, c.conn(t))
	waitFor(t, "the end of the request's memory", func() bool {
		goruntime.GC()
		o, _ := own.(weak.Pointer[snapshot.Outbound])
		d, _ := trace.(weak.Pointer[emit.Decision])
		return o.Value() == nil && d.Value() == nil
	})
	roundTrip(t, c.conn(t))
}

// TestLegWithoutShares checks a leg to an Upstream in multiplex mode for a caller that
// has no connections to share: it is a fault of the Node, never a connection of the
// session's own.
func TestLegWithoutShares(t *testing.T) {
	srv := newServer(t, muxing(echo))
	f := newFixture(t)
	up := f.upstream(f.compile(nil, Config{Upstream: sharedUpstream(srv.addr)}), "chat")
	_, err := up.Leg(t.Context(), outbound(upgrading("/chat"), nil), Target{})
	if codeOf(err) != "RZ-RT-025" || srv.hits.Load() != 0 {
		t.Errorf("Leg = %v with %d handshakes, want RZ-RT-025 without one", err, srv.hits.Load())
	}
}

// TestSharedLegOfAnEmptyUpstream checks that an Upstream without an Endpoint refuses the
// leg as in direct mode.
func TestSharedLegOfAnEmptyUpstream(t *testing.T) {
	f := newFixture(t)
	up := f.upstream(f.compile(nil, Config{Upstream: sharedUpstream()}), "chat")
	_, err := up.Leg(t.Context(), newCommons().outbound(upgrading("/chat")), Target{})
	if codeOf(err) != "RZ-UP-008" {
		t.Errorf("Leg = %v, want RZ-UP-008", err)
	}
}

// TestSharedEndpointIsOne checks what tells the connections of a Route apart: an
// Endpoint is the same one for every leg and across Hot Reloads, as long as it stays in
// its Upstream's set, and another one once it came back.
func TestSharedEndpointIsOne(t *testing.T) {
	srv := newServer(t, muxing(echo))
	f := newFixture(t)
	endpoint := func(u *v1alpha1.Upstream) snapshot.SharedEndpoint {
		t.Helper()
		c := newCommons()
		up := f.upstream(f.compile(nil, Config{Upstream: u}), "chat")
		if u.Spec.Endpoints[0].Address != srv.addr {
			return nil
		}
		for range 2 {
			r, err := up.Leg(t.Context(), c.outbound(upgrading("/chat")), Target{})
			seatedOn(t, r, err, srv.addr, 1)
		}
		_ = c.conn(t).Close()
		for ep := range maps.Keys(c.links) {
			return ep
		}
		return nil
	}
	first := endpoint(sharedUpstream(srv.addr))
	if again := endpoint(sharedUpstream(srv.addr)); again != first {
		t.Error("the Endpoint is another one after a Hot Reload that keeps it")
	}
	endpoint(sharedUpstream("127.0.0.1:1"))
	if back := endpoint(sharedUpstream(srv.addr)); back == first {
		t.Error("an Endpoint that left and came back is the one it was")
	}
}
