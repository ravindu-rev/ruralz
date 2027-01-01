// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"cmp"
	"context"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/balance"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/discovery"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/health"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Set is the Upstream layer of one snapshot: its compiled Upstreams over
// the Node's runtimes. It implements snapshot.LegRunner and io.Closer (a
// snapshot resource, closed at zero pins). It is immutable after Compile
// and safe for concurrent use.
type Set struct {
	m *Manager
	// ups holds the Upstreams by the name of their runtime.
	ups  map[string]*Upstream
	fwd  forwarding
	plan balance.Plan
	// activated, closed and replaced, when another Set took over from this one, are
	// guarded by Manager.mu.
	activated bool
	closed    bool
	replaced  time.Time
}

var _ snapshot.LegRunner = (*Set)(nil)

// Upstream returns the compiled Upstream of name, or of the Config.Runtime
// name.
func (s *Set) Upstream(name string) (*Upstream, bool) {
	u, ok := s.ups[name]
	return u, ok
}

// RunLeg runs one leg to the named Upstream outside any Route's forwarding
// plan (snapshot.LegRunner, Response Cache revalidation). An Upstream the
// snapshot does not hold is filter.ErrNotAvailable.
func (s *Set) RunLeg(ctx context.Context, upstream string, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
	u, ok := s.ups[upstream]
	if !ok {
		return nil, unknownUpstream(upstream, filter.ErrNotAvailable)
	}
	return u.Leg(ctx, o, Target{})
}

// Warnings returns the configuration warnings of the balancer budget plan
// (OQ-traffic-management-and-resilience-23 (b): a warning, no code).
func (s *Set) Warnings() []balance.Warning { return s.plan.Warnings() }

// Activate switches the Node's runtimes to s at the snapshot swap: changed
// Endpoint sources take over, health thresholds and metric handles switch,
// the balancer budget plan applies, and the upstream cleartext hop count is
// set. Calls after the first, or after Close, do nothing.
func (s *Set) Activate() {
	m := s.m
	m.mu.Lock()
	defer m.mu.Unlock()
	if s.activated || s.closed {
		return
	}
	s.activated = true
	if m.active != nil {
		m.active.replaced = m.clk.Now()
		m.active.yield(s)
	}
	cleartext := 0
	for _, u := range s.sorted() {
		u.rt.activate(u)
		u.rt.live++
		if !u.secured {
			cleartext++
		}
	}
	m.applyPlanLocked(s, m.planLocked(s))
	m.active = s
	if m.status != nil {
		m.status.SetCleartextHops(catalog.HopUpstream, cleartext)
	}
	m.poke()
}

// yield silences the runtimes of s that next, which takes over from s, does
// not have although it has their Upstream: a candidate that left an ai
// Upstream, or an Upstream that changed its protocol from or to ai or that of a
// broker.
func (s *Set) yield(next *Set) {
	names := make(map[string]bool, len(next.ups))
	for _, u := range next.ups {
		names[u.name] = true
	}
	for _, u := range s.sorted() {
		if n := next.ups[u.rt.name]; (n == nil || n.rt != u.rt) && names[u.name] {
			u.rt.silence()
		}
	}
}

// Close releases the snapshot's references; runtimes no live snapshot
// references close, and sources compiled for a Set never activated close
// too. The clients of brokers that it alone had close in the background, once
// their messages are confirmed (leaveBrokers). It is idempotent and returns nil.
func (s *Set) Close() error {
	replaced, open := s.release()
	if !open {
		return nil
	}
	s.m.poke()
	s.leaveBrokers(replaced)
	return nil
}

// release gives back what s holds besides the clients of brokers, and returns when
// another snapshot took its place. open is false for a Set that is closed already.
func (s *Set) release() (replaced time.Time, open bool) {
	m := s.m
	m.mu.Lock()
	defer m.mu.Unlock()
	if s.closed {
		return time.Time{}, false
	}
	s.closed = true
	if s.activated {
		for _, u := range s.ups {
			u.rt.live--
		}
	}
	s.releaseLocked()
	if m.active == s {
		m.active = nil
	}
	return s.replaced, true
}

// releaseLocked drops every reference s holds. Manager.mu is held.
func (s *Set) releaseLocked() {
	for _, u := range s.sorted() {
		u.releaseLocked()
	}
}

// sorted returns the Upstreams by the name of their runtime, so plans and
// activations run in a deterministic order.
func (s *Set) sorted() []*Upstream {
	out := make([]*Upstream, 0, len(s.ups))
	for _, u := range s.ups {
		out = append(out, u)
	}
	slices.SortFunc(out, func(a, b *Upstream) int { return cmp.Compare(a.rt.name, b.rt.name) })
	return out
}

// Upstream is one Upstream compiled for one snapshot: the snapshot's
// settings over the Node-lifetime runtime of its name. Its Leg is the
// attempt loop the plain-upstreams forwarder and the composition engine
// call.
type Upstream struct {
	set    *Set
	rt     *runtime
	name   string
	scheme string
	ws     *webSocket
	// sockets is how a leg that opens a subscription begins (Target.Subscription),
	// and socketTLS the entry of its pools; nil where it is a request like any
	// other.
	sockets   *webSocket
	socketTLS *tlsEntry
	// grpc is set for protocol grpc, and repeatable is Config.Repeatable.
	grpc       bool
	repeatable func(path string) bool

	alg     balance.Algorithm
	res     resilience.Config
	passive health.PassivePolicy
	active  *health.ActivePolicy
	source  discovery.Spec
	hashKey expr.Program
	// handles are the snapshot's handles, and metrics what the Upstream
	// records on: the same, but with the runtime's parts as gauges where the
	// Upstream has several runtimes.
	handles *emit.UpstreamMetrics
	metrics *emit.UpstreamMetrics
	// spanName is ruralz.upstream.<name>.
	spanName string
	tls      *tlsEntry
	bal      *balancerEntry
	// pending is a source compiled for this snapshot and switched in at
	// activation; nil when the source is unchanged. fresh marks the first
	// source of a new runtime, which Compile installs once resolved.
	// Guarded by Manager.mu.
	pending discovery.Provider
	fresh   bool
	// secured is set where the Upstream has tls.
	secured bool
	// broker is set for protocols kafka, nats and mqtt, which have none of hashKey,
	// source, tls, bal and pending. link leads to the client that publishes, and lent
	// is what the snapshot lends it; both are nil for an Upstream that nothing publishes
	// to. sources is the way of the event sources that read the Upstream, or nil.
	broker  *brokerSettings
	link    *link
	lent    *access
	sources *sourceWay
}

// Name returns the Upstream's metadata.name.
func (u *Upstream) Name() string { return u.name }

// Open reports whether the circuit breaker would refuse a leg at this moment
// (RZ-UP-005). Whoever has several Upstreams to choose from, as the candidates
// of an AIModel, passes over one that is.
func (u *Upstream) Open() bool { return u.rt.res.Breaker().Refuses() }

// endpointCount returns the size of the Endpoint set the snapshot will
// serve: the compiled source's when it replaces the current one.
func (u *Upstream) endpointCount() int {
	if u.pending != nil {
		return u.pending.Current().Len()
	}
	u.rt.mu.Lock()
	defer u.rt.mu.Unlock()
	return len(u.rt.table.eps)
}

// releaseLocked drops u's references to its runtime, balancer and TLS
// entries; the last reference to the runtime closes it, and that of a broker
// Upstream once its clients are closed (Manager.dropBroker). Manager.mu is held.
func (u *Upstream) releaseLocked() {
	rt := u.rt
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if u.broker != nil {
		rt.refs--
		return
	}
	if u.pending != nil {
		u.pending.Close()
		u.pending = nil
	}
	if u.bal != nil {
		rt.releaseBalancerLocked(u.bal)
		u.bal = nil
	}
	for _, e := range []**tlsEntry{&u.tls, &u.socketTLS} {
		if *e != nil {
			rt.releaseTLSLocked(*e)
			*e = nil
		}
	}
	if rt.refs--; rt.refs > 0 {
		if t := rt.target.Load(); t != nil && t.up == u {
			// The active snapshot let go of the Upstream while a snapshot not
			// yet activated holds it: nothing is active to probe through
			// until that one activates.
			rt.target.Store(nil)
			rt.tracker.SetPolicy(u.passive, nil, u.res.Bulkhead.MaxConnections)
		}
		return
	}
	rt.shutdownLocked()
	if k := rt.key(); rt.m.runtimes[k] == rt {
		delete(rt.m.runtimes, k)
	}
	if sh := rt.shared; sh != nil {
		for _, p := range rt.parts {
			p.leave()
		}
		if sh.refs--; sh.refs == 0 && rt.m.shares[u.name] == sh {
			delete(rt.m.shares, u.name)
		}
	}
}

// nopTracer is the tracer of a Manager without one: no span, no injection.
type nopTracer struct{}

func (nopTracer) Decide(http.Header, float64, *emit.Decision) {}

func (nopTracer) DecideChild(_, _ *emit.Decision) {}

func (nopTracer) StartServer(ctx context.Context, _ *emit.Decision, _ string, _ emit.ServerAttrs) (context.Context, emit.Span) {
	return ctx, nopSpan{}
}

func (nopTracer) StartMessage(ctx context.Context, _ *emit.Decision, _ emit.MessageAttrs) (context.Context, emit.Span) {
	return ctx, nopSpan{}
}

func (nopTracer) StartRouteMatch(ctx context.Context) (context.Context, emit.Span) {
	return ctx, nopSpan{}
}

func (nopTracer) StartFilter(ctx context.Context, _ string, _ emit.FilterAttrs) (context.Context, emit.Span) {
	return ctx, nopSpan{}
}

func (nopTracer) StartUpstream(ctx context.Context, _ string, _ emit.UpstreamAttrs) (context.Context, emit.Span) {
	return ctx, nopSpan{}
}

func (nopTracer) ContextWithSpan(ctx context.Context, _ emit.Span) context.Context { return ctx }

func (nopTracer) Inject(context.Context, *emit.Decision, http.Header) {}

// nopSpan records nothing.
type nopSpan struct{}

func (nopSpan) SetAttr(string, slog.Value) {}
func (nopSpan) Event(string, string)       {}
func (nopSpan) SpanID() [8]byte            { return [8]byte{} }
func (nopSpan) End(int, string, string)    {}
