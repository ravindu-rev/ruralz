// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"context"
	"errors"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/balance"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/telemetry/logsink"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests for a panic on a goroutine of the Manager: one of the background work goes on in
// Run, one of a request in its leg, and one of a connection ends that alone
// (docs/architecture/03-data-plane.md "Goroutines").

// brokenStatus is the status of a Node that panics, once, when the reason is raised or
// cleared after breaks was set.
type brokenStatus struct {
	emit.NodeStatus
	reason catalog.Reason
	breaks atomic.Bool
}

func (s *brokenStatus) SetDegraded(r catalog.Reason, source string, on bool) {
	if r == s.reason && s.breaks.CompareAndSwap(true, false) {
		goroutinetest.Panic()
	}
	s.NodeStatus.SetDegraded(r, source, on)
}

// brokenRand draws like lowSource, and panics, once, at the draw after breaks was set.
type brokenRand struct {
	lowSource
	breaks atomic.Bool
}

func (s *brokenRand) Uint64() uint64 {
	if s.breaks.CompareAndSwap(true, false) {
		goroutinetest.Panic()
	}
	return s.lowSource.Uint64()
}

// dnsUpstream returns an Upstream whose Endpoints are the addresses of host.
func dnsUpstream(name, host string) *v1alpha1.Upstream {
	u := newUpstream(name)
	u.Spec.Discovery = &v1alpha1.Discovery{Type: v1alpha1.DiscoveryTypeDNS, Service: host, Port: &v1alpha1.IntOrString{Int: 8080}}
	return u
}

// roundRobin returns an Upstream with the algorithm roundRobin, whose rebuilds draw.
func roundRobin(addrs ...string) *v1alpha1.Upstream {
	u := newUpstream("orders", addrs...)
	u.Spec.LoadBalancing = &v1alpha1.LoadBalancing{Algorithm: ptr(v1alpha1.LoadBalancingRoundRobin)}
	return u
}

// runUntil runs m until it returns, and gives the panic that it ends with.
func runUntil(t *testing.T, m *Manager) <-chan *goroutine.Fault {
	t.Helper()
	ended := make(chan *goroutine.Fault, 1)
	go func() { ended <- goroutinetest.Caught(func() { _ = m.Run(t.Context()) }) }()
	waitFor(t, "Run", m.ends.hasRun)
	return ended
}

// drains does with f's Manager what a Drain does after a panic: a request in flight ends
// on the last one of the snapshots, and all of them close. Afterwards the Manager is free,
// and could run again.
func (f *fixture) drains(snapshots []*Set) {
	t, m := f.t, f.m
	t.Helper()
	goroutinetest.Within(t, "the Manager", func() {
		u := f.upstream(snapshots[len(snapshots)-1], "orders")
		o := outbound(exchange(http.MethodGet, "/"), nil)
		o.Deadline = f.clk.Now().Add(15 * time.Second)
		if r, err := u.Leg(t.Context(), o, Target{}); err != nil || r.Status != http.StatusOK {
			t.Errorf("the leg of a request in flight = %v, %v", r, err)
		} else {
			_ = r.Body.Close()
		}
		if n := u.rt.res.Bulkhead().InFlight(); n != 0 {
			t.Errorf("%d bulkhead slots are held", n)
		}
		for _, s := range snapshots {
			_ = s.Close()
		}
		if n := len(m.Status()); n != 0 {
			t.Errorf("%d runtimes are left", n)
		}
		over, cancel := context.WithCancel(t.Context())
		cancel()
		if err := m.Run(over); err != nil {
			t.Errorf("the next Run = %v", err)
		}
	})
}

// answering is a transport that answers each request at once with 200, or as the first
// one that is still there says.
type answering struct{ first atomic.Pointer[answerFunc] }

func (a *answering) RoundTrip(r *http.Request) (*http.Response, error) {
	if f := a.first.Swap(nil); f != nil {
		return (*f)(r)
	}
	return says(http.StatusOK, "ok")(r)
}

// TestManagerFault checks a panic in each part of the background work: Run ends with it,
// and the Node can drain.
func TestManagerFault(t *testing.T) {
	for _, tc := range []struct {
		name string
		// cause has the Manager run with a Revision in force and then breaks it. It returns
		// how Run ends and the snapshots, the last one of which is active.
		cause func(t *testing.T, f *fixture, o Options) (<-chan *goroutine.Fault, []*Set)
	}{
		{"in an Endpoint source", func(t *testing.T, f *fixture, o Options) (<-chan *goroutine.Fault, []*Set) {
			status := &brokenStatus{NodeStatus: f.status, reason: catalog.ReasonDiscoveryStale}
			res := &fakeResolver{hosts: map[string][]string{"orders.svc": {"10.0.0.1"}}}
			o.Status, o.Resolver = status, res
			f.m = NewManager(o)
			s := f.compile(nil, Config{Upstream: dnsUpstream("orders", "orders.svc")})
			ended := runUntil(t, f.m)
			waitFor(t, "the refresh delay", func() bool { return f.clk.Pending() > 0 })
			res.mu.Lock()
			clear(res.hosts)
			res.mu.Unlock()
			status.breaks.Store(true)
			f.clk.Advance(discovery30s)
			return ended, []*Set{s}
		}},
		{"in a rebuild", func(t *testing.T, f *fixture, o Options) (<-chan *goroutine.Fault, []*Set) {
			src := &brokenRand{}
			o.Rand = src
			f.m = NewManager(o)
			sets := []*Set{f.compile(nil, Config{Upstream: roundRobin(epA)}), f.compile(nil, Config{Upstream: roundRobin(epA, epB)})}
			ended := runUntil(t, f.m)
			waitFor(t, "the rebuild delay", func() bool { return f.clk.Pending() > 0 })
			src.breaks.Store(true)
			f.clk.Advance(balance.RebuildInterval)
			return ended, sets
		}},
		{"in the function of a timer", func(t *testing.T, f *fixture, o Options) (<-chan *goroutine.Fault, []*Set) {
			status, refused := &brokenStatus{NodeStatus: f.status, reason: catalog.ReasonUpstreamPanic}, breaks(&dialError{err: errBroken})
			tr := &answering{}
			tr.first.Store(&refused)
			o.Status, o.Send = status, tr
			f.m = NewManager(o)
			u := newUpstream("orders", epA)
			u.Spec.Retries = &v1alpha1.Retries{Attempts: ptr[int32](0)}
			u.Spec.HealthCheck = &v1alpha1.HealthCheck{Passive: &v1alpha1.PassiveHealthCheck{ConsecutiveErrors: ptr[int32](1)}}
			s := f.compile(nil, Config{Upstream: u})
			if _, err := f.upstream(s, "orders").Leg(t.Context(), outbound(exchange(http.MethodGet, "/"), nil), Target{}); codeOf(err) != "RZ-UP-001" {
				t.Fatalf("Leg = %v, want RZ-UP-001", err)
			}
			ended := runUntil(t, f.m)
			status.breaks.Store(true)
			f.clk.Advance(time.Minute) // past the ejection
			return ended, []*Set{s}
		}},
		{"on the goroutine of Run", func(t *testing.T, f *fixture, o Options) (<-chan *goroutine.Fault, []*Set) {
			clk := goroutinetest.NewClock(f.clk)
			o.Clock = clk
			f.m = NewManager(o)
			old := f.compile(nil, Config{Upstream: roundRobin(epA)})
			ended := runUntil(t, f.m)
			clk.BreakWait()
			// Its rebuild is the first thing that Run waits for.
			return ended, []*Set{old, f.compile(nil, Config{Upstream: roundRobin(epA, epB)})}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			ended, snapshots := tc.cause(t, f, Options{Clock: f.clk, Rand: lowSource{}, Send: &answering{}, Status: f.status, Tracer: f.tracer})
			select {
			case fault := <-ended:
				goroutinetest.Check(t, fault)
			case <-time.After(10 * time.Second):
				t.Fatal("Run did not end")
			}
			f.drains(snapshots)
		})
	}
}

// waitingResolver answers the first lookup, and leaves the next one waiting until its
// context ends.
type waitingResolver struct {
	*fakeResolver
	asked atomic.Int32
	left  atomic.Bool
}

func (r *waitingResolver) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	if r.asked.Add(1) == 1 {
		return r.fakeResolver.LookupIPAddr(ctx, host)
	}
	<-ctx.Done()
	r.left.Store(true)
	return nil, context.Cause(ctx)
}

// timerPanics has the function of a timer of m panic.
func timerPanics(m *Manager) { m.faults.Fail(*goroutinetest.Caught(goroutinetest.Panic)) }

// TestManagerFaultEndsTheRest checks that Run ends with a panic once its other goroutines
// have ended, and that it waits for no hedge: the leg of one may wait for it.
func TestManagerFaultEndsTheRest(t *testing.T) {
	res := &waitingResolver{fakeResolver: &fakeResolver{hosts: map[string][]string{"stock.svc": {"10.0.0.9"}}}}
	d := newDuelWith(t, func(o *Options) { o.Resolver = res }, nil)
	d.deaf[epB] = true
	other, err := d.m.Compile(t.Context(), Input{Upstreams: []Config{{Upstream: newUpstream("orders", epA, epB)}, {Upstream: dnsUpstream("stock", "stock.svc")}}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	ended := runUntil(t, d.m)
	waitFor(t, "the refresh delay", func() bool { return d.clk.Pending() > 0 })
	d.clk.Advance(discovery30s)
	waitFor(t, "the lookup", func() bool { return res.asked.Load() == 2 })

	leg, first, hedge := d.both(t.Context(), d.now(get(nil)))
	timerPanics(d.m)
	goroutinetest.Check(t, <-ended)
	if !res.left.Load() {
		t.Error("Run ended before the lookup of another Upstream")
	}
	first.reply <- says(http.StatusServiceUnavailable, "a")
	hedge.reply <- says(http.StatusOK, "b")
	if r := await(t, leg); r.err != nil || readAll(t, r.r) != "b" {
		t.Errorf("the leg ended with %v, want the answer of its hedge", r.err)
	}
}

// now gives o the time of a request that begins now.
func (d *duel) now(o *snapshot.Outbound) *snapshot.Outbound {
	o.Deadline = d.clk.Now().Add(15 * time.Second)
	return o
}

// TestManagerFaultKeepsMessages checks that the client of a broker which closes when Run
// ends with a panic still gets the confirmation of its message, for which a Drain waits.
func TestManagerFaultKeepsMessages(t *testing.T) {
	f := newBrokers(t)
	ended := runUntil(t, f.m)
	s := f.compile(nil, Config{Upstream: brokerUpstream(kafka)})
	f.kept(f.upstream(s, events))
	_ = s.Close()
	waitFor(t, "the client to be closed", func() bool {
		f.m.ends.mu.Lock()
		defer f.m.ends.mu.Unlock()
		return len(f.m.ends.queue) == 0
	})
	timerPanics(f.m)
	goroutinetest.Check(t, <-ended)
	if n := f.left(); n != 1 {
		t.Errorf("%d clients are left after Run, want the one with a message", n)
	}
	f.b.Mute(false)
	goroutinetest.Within(t, "the Drain", func() {
		if err := f.m.AwaitBrokers(t.Context()); err != nil {
			t.Errorf("AwaitBrokers = %v", err)
		}
	})
	if n := len(f.m.Status()); n != 0 {
		t.Errorf("%d runtimes are left", n)
	}
}

// TestRefusalsFault checks a panic where the refusals of a broker that were only counted
// are logged: it is one of the background work, and the broker goes on.
func TestRefusalsFault(t *testing.T) {
	var clk *goroutinetest.Clock
	f := newBrokers(t, func(o *Options) {
		clk = goroutinetest.NewClock(o.Clock)
		o.Clock = clk
	})
	ended := runUntil(t, f.m)
	s := f.compile(nil, Config{Upstream: brokerUpstream(nats, attemptsOf(0))})
	u := f.upstream(s, events)
	f.b.Answer(func(*messaging.Message) error { return messaging.Refused(messaging.ReasonNotAllowed, errors.New("no")) })
	for range 2 {
		o, _ := f.order("m", nil)
		<-f.start(t.Context(), u, o)
	}
	clk.Break()
	f.clk.Advance(logsink.RepeatsEvery)
	select {
	case fault := <-ended:
		goroutinetest.Check(t, fault)
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not end")
	}
	goroutinetest.Within(t, "the broker", func() {
		o, _ := f.order("m", nil)
		o.Deadline = f.clk.Now().Add(time.Second)
		<-f.start(t.Context(), u, o)
		_ = s.Close()
	})
}

// TestBrokerFaults checks a panic where a client of a broker opens, and where it tells its
// state: each goes on where the client was opened or told it, and the Upstream's lock is
// free. One on the goroutine that holds the connections of the client goes on in Run.
func TestBrokerFaults(t *testing.T) {
	t.Run("as it opens", func(t *testing.T) {
		f := newBrokers(t, func(o *Options) {
			o.Brokers[kafka] = func(messaging.Producer) (messaging.Publisher, error) {
				goroutinetest.Panic()
				return nil, nil
			}
		})
		in := Input{Upstreams: []Config{{Upstream: brokerUpstream(kafka)}}}
		goroutinetest.Check(t, goroutinetest.Caught(func() { _, _ = f.m.Compile(t.Context(), in) }))
		if n, left := len(f.m.Status()), f.left(); n != 0 || left != 0 {
			t.Errorf("%d runtimes and %d clients are left", n, left)
		}
	})
	t.Run("as it tells its state", func(t *testing.T) {
		var status *brokenStatus
		f := newBrokers(t, func(o *Options) {
			status = &brokenStatus{NodeStatus: o.Status, reason: catalog.ReasonBrokerUnreachable}
			o.Status = status
		})
		s := f.compile(nil, Config{Upstream: brokerUpstream(kafka)})
		c := f.client()
		status.breaks.Store(true)
		goroutinetest.Check(t, goroutinetest.Caught(func() { say(c, resilience.KindReset) }))
		goroutinetest.Within(t, "the broker", func() {
			say(c, resilience.KindNone)
			if !f.brokerStatus().Connected {
				t.Error("the client has no connection")
			}
			_ = s.Close()
		})
		if n := f.left(); n != 0 {
			t.Errorf("%d clients are left", n)
		}
	})
	t.Run("as it holds its connections", func(t *testing.T) {
		var status *brokenStatus
		f := newBrokers(t, func(o *Options) {
			status = &brokenStatus{NodeStatus: o.Status, reason: catalog.ReasonBrokerUnreachable}
			o.Status = status
		})
		ended := runUntil(t, f.m)
		s := f.compile(nil, Config{Upstream: brokerUpstream(kafka, attemptsOf(0))})
		status.breaks.Store(true)
		f.b.Stop(nil)
		goroutinetest.Check(t, <-ended)
		f.b.Start()
		goroutinetest.Within(t, "the broker", func() {
			o, _ := f.order("m", nil)
			if got := <-f.start(t.Context(), f.upstream(s, events), o); codeOf(got.err) != "RZ-UP-001" {
				t.Errorf("a message of the Drain ended with %v, want RZ-UP-001 though the broker is back: the client connects no more", got.err)
			}
			_ = s.Close()
			if err := f.m.AwaitBrokers(t.Context()); err != nil {
				t.Errorf("AwaitBrokers = %v", err)
			}
		})
	})
}

// usedClock tells a test each time that it is read, and usedRand of each draw.
type usedClock struct {
	clock.Clock
	use func()
}

func (c usedClock) Now() time.Time {
	c.use()
	return c.Clock.Now()
}

type usedRand struct {
	rand.Source
	use func()
}

func (s usedRand) Uint64() uint64 {
	s.use()
	return s.Source.Uint64()
}

// TestCompileFault checks a panic at each place where Compile asks for the time or for a
// random number, on its own goroutine or on that of a source: it goes on in Compile,
// nothing of the Revision is left, and the next one compiles.
func TestCompileFault(t *testing.T) {
	for name, with := range map[string]func(o *Options, use func()){
		"the clock":      func(o *Options, use func()) { o.Clock = usedClock{o.Clock, use} },
		"random numbers": func(o *Options, use func()) { o.Rand = usedRand{o.Rand, use} },
	} {
		t.Run(name, func(t *testing.T) {
			goroutinetest.EachUse(t, func(use func()) {
				f, over := newFixture(t), atomic.Bool{}
				o := Options{
					Clock: f.clk, Rand: lowSource{}, Status: f.status,
					Resolver: &fakeResolver{hosts: map[string][]string{"stock.svc": {"10.0.0.1"}}},
				}
				with(&o, func() {
					if !over.Load() {
						use()
					}
				})
				f.m = NewManager(o)
				in := Input{Upstreams: []Config{{Upstream: roundRobin(epA, epB)}, {Upstream: dnsUpstream("stock", "stock.svc")}}}
				defer goroutinetest.Within(t, "the next Compile", func() {
					over.Store(true)
					if n := len(f.m.Status()); n != 0 {
						t.Errorf("%d runtimes are left", n)
					}
					s, err := f.m.Compile(t.Context(), in)
					if err != nil {
						t.Errorf("the next Compile = %v", err)
						return
					}
					_ = s.Close()
				})
				s, err := f.m.Compile(t.Context(), in)
				if err != nil {
					t.Errorf("Compile = %v", err)
					return
				}
				_ = s.Close()
			})
		})
	}
}

// TestActivationFault checks a panic while a snapshot takes over, and while one closes: the
// Manager is free for the rest of the Drain.
func TestActivationFault(t *testing.T) {
	goroutinetest.EachUse(t, func(use func()) {
		f, over := newFixture(t), atomic.Bool{}
		f.m = NewManager(Options{
			Clock: f.clk, Rand: lowSource{}, Resolver: &fakeResolver{hosts: map[string][]string{"orders.svc": {"10.0.0.1"}}},
			Status: usedStatus{f.status, func() {
				if !over.Load() {
					use()
				}
			}},
		})
		sets := make([]*Set, 2)
		for i, u := range []*v1alpha1.Upstream{dnsUpstream("orders", "orders.svc"), newUpstream("orders", epA)} {
			s, err := f.m.Compile(t.Context(), Input{Upstreams: []Config{{Upstream: u}}})
			if err != nil {
				t.Fatal(err)
			}
			sets[i] = s
		}
		defer goroutinetest.Within(t, "the Manager", func() {
			over.Store(true)
			_ = f.m.Status()
			for _, s := range sets {
				_ = s.Close()
			}
		})
		for _, s := range sets {
			s.Activate()
		}
		for _, s := range sets {
			_ = s.Close()
		}
	})
}

// usedStatus tells a test of each use.
type usedStatus struct {
	emit.NodeStatus
	use func()
}

func (s usedStatus) SetDegraded(r catalog.Reason, source string, on bool) {
	s.use()
	s.NodeStatus.SetDegraded(r, source, on)
}

func (s usedStatus) SetCleartextHops(h catalog.Hop, n int) {
	s.use()
	s.NodeStatus.SetCleartextHops(h, n)
}

// brokenConn is a connection that panics when somebody reads from it.
type brokenConn struct {
	net.Conn
	closed *atomic.Bool
}

func (brokenConn) Read([]byte) (int, error) {
	goroutinetest.Panic()
	return 0, nil
}

func (c brokenConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

// dialFault sends two requests of leg to an Upstream whose first dial panics, or whose
// TLS handshake does when secured: the first one fails as when nobody takes its
// connection, the log has the panic once, and the second one is served.
func dialFault(t *testing.T, f *fixture, c Config, secrets secretStore, secured bool, leg func(u *Upstream) error) {
	t.Helper()
	logger, log := goroutinetest.NewLog()
	met := newMetrics()
	c.Metrics = met.m
	var dials atomic.Int64
	var closed atomic.Bool
	f.m = NewManager(Options{
		Clock: f.clk, Rand: lowSource{}, Status: f.status, Tracer: f.tracer, Log: logger,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			if dials.Add(1) > 1 {
				return f.dial.dial(ctx, network, address)
			}
			if !secured {
				goroutinetest.Panic()
			}
			conn, err := f.dial.dial(ctx, network, address)
			return brokenConn{conn, &closed}, err
		},
	})
	u := f.upstream(f.compile(secrets, c), "orders")
	wantLegError(t, leg(u), "RZ-UP-001", resilience.KindConnect)
	log.Fault(t, "Upstream connection panic recovered", "upstream=orders")
	if active, idle := met.connections(); active != 0 || idle != 0 {
		t.Errorf("%d connections active and %d idle, want none", active, idle)
	}
	if secured && !closed.Load() {
		t.Error("the connection stays open")
	}
	if err := leg(u); err != nil {
		t.Errorf("the next leg = %v", err)
	}
	log.Fault(t, "Upstream connection panic recovered")
	if n := u.rt.res.Bulkhead().InFlight(); n != 0 {
		t.Errorf("%d bulkhead slots are held", n)
	}
}

// TestDialFault checks a panic while a connection to an Endpoint opens, in every version
// that an Upstream speaks.
func TestDialFault(t *testing.T) {
	get := func(u *Upstream) error {
		r, err := u.Leg(t.Context(), outbound(exchange(http.MethodGet, "/"), nil), Target{})
		if err == nil {
			_ = r.Body.Close()
		}
		return err
	}
	eachVersion(t, nil, func(t *testing.T, v version) {
		e := newEndpoint(t, v, status(http.StatusOK, "ok"), endpointOptions{})
		dialFault(t, newFixture(t), Config{Upstream: e.upstream()}, e.secrets(), false, get)
	})
	t.Run("in the handshake", func(t *testing.T) {
		e := newEndpoint(t, versions()[1], status(http.StatusOK, "ok"), endpointOptions{})
		dialFault(t, newFixture(t), Config{Upstream: e.upstream()}, e.secrets(), true, get)
	})
	t.Run("grpc", func(t *testing.T) {
		srv := grpcServer(t, mockgrpc.Config{}, answer("ok"))
		u := grpcUpstream(srv.Addr())
		u.Spec.Retries = &v1alpha1.Retries{Attempts: ptr[int32](0)}
		dialFault(t, newFixture(t), Config{Upstream: u}, nil, false, func(u *Upstream) error {
			r, err := u.Leg(t.Context(), unaryCall(t, "m", nil), Target{})
			if err == nil {
				_ = r.Body.Close()
			}
			return err
		})
	})
}

// faultyTransport is the transport of an Upstream whose round trips panic once they have
// a connection.
type faultyTransport struct{ conn net.Conn }

func (s *faultyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	httptrace.ContextClientTrace(r.Context()).GotConn(httptrace.GotConnInfo{Conn: s.conn})
	goroutinetest.Panic()
	return nil, nil
}

// TestRoundTripFault checks a panic in the round trip of an attempt, which goes on in the
// leg: what the attempt had of the Upstream comes back, its connection included, and the
// Endpoint's health counts nothing.
func TestRoundTripFault(t *testing.T) {
	for name, send := range map[string]func(d *duel) error{
		"of a leg": func(d *duel) error {
			_, err := d.up.Leg(t.Context(), get(nil), Target{})
			return err
		},
		"of a mirror": func(d *duel) error {
			return d.set.Mirror(t.Context(), "orders", &snapshot.MirrorCopy{Request: mirrorRequest(http.MethodGet, ""), Deadline: epoch().Add(15 * time.Second)})
		},
	} {
		t.Run(name, func(t *testing.T) {
			tr := &faultyTransport{}
			d := newDuelWith(t, func(o *Options) { o.Send = tr }, nil)
			st, _ := d.up.rt.lookup(epA)
			pl := d.up.rt.poolFor(st, d.up.tls)
			near, far := net.Pipe()
			defer func() { _, _ = near.Close(), far.Close() }()
			tr.conn = pl.track(near)
			pl.done()
			goroutinetest.Check(t, goroutinetest.Caught(func() { t.Errorf("the round trip ended with %v", send(d)) }))
			d.idle()
			if active, idle := d.met.connections(); active != 0 || idle != 1 {
				t.Errorf("%d connections active and %d idle, want the one idle", active, idle)
			}
			for _, e := range d.up.rt.tracker.Status(d.clk.Now()) {
				if e.ConsecutiveErrors != 0 {
					t.Errorf("%s has %d errors", e.Identity, e.ConsecutiveErrors)
				}
			}
		})
	}
}
