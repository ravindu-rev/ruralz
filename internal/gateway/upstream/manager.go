// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamcred"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/balance"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/discovery"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/health"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// ErrRunning is returned by Run while another Run is active.
var ErrRunning = errors.New("upstream: manager is already running")

// Options configures a Manager. Zero values take the defaults.
type Options struct {
	// Clock drives deadlines, backoff, ejection, probes, discovery and
	// rebuilds; nil means clock.Real().
	Clock clock.Clock
	// Rand draws Endpoint picks, backoff, breaker and discovery jitter and
	// round-robin seeds; it must be safe for concurrent use. nil means the
	// math/rand/v2 runtime generator.
	Rand rand.Source
	// Guard refuses denied destination addresses at connect time for every
	// Endpoint connection and probe (docs/architecture/08-security-and-identity.md,
	// Secrets rule 6); nil allows only the default policy.
	Guard *egress.Guard
	// Dial replaces the Guard's dialer; tests only.
	Dial discovery.DialFunc
	// Send replaces the transport every pool sends its attempts on, so a
	// test counts the Upstream layer without net/http (a canned
	// transport); tests only.
	Send http.RoundTripper
	// Resolver performs DNS discovery lookups; nil means
	// discovery.NewResolver().
	Resolver discovery.Resolver
	// EndpointSlices reads the Services of kubernetes discovery through the
	// Kubernetes API. Without it, EndpointSlicesUnavailable is the reason
	// each Upstream with that discovery has no Endpoint, such as a Node
	// outside a Pod.
	EndpointSlices            discovery.SliceReader
	EndpointSlicesUnavailable error
	// Status receives the Node degraded reasons upstream_panic,
	// balancer_budget, discovery_stale and probes_skipped and the upstream
	// cleartext hop count; nil records none.
	Status emit.NodeStatus
	// Tracer starts the ruralz.upstream.<name> span of each attempt and
	// injects trace context; nil starts no span and leaves the trace
	// context fields as the request Phases left them.
	Tracer emit.Tracer
	// BalancerBudget is the Node's balancer memory budget;
	// 0 means balance.DefaultBudget.
	BalancerBudget int64
	// Bodies is the Node's buffer budget, of which the reply of a unary call to a
	// grpc Upstream takes its memory while the transport holds it; nil charges it
	// nowhere.
	Bodies *body.Budget
	// Decoder decodes the value of a message for the expressions of messaging that read
	// request.body; nil treats every value as not JSON.
	Decoder Decoder
	// Brokers opens the client of a message broker, for each broker protocol that
	// the Node has one for. An Upstream of another protocol is not served.
	Brokers map[v1alpha1.UpstreamProtocol]messaging.Open
	// Credentials holds the access tokens and the keyless AWS credentials that the
	// clients of brokers sign in with. CredentialTLS trusts the servers that they
	// come from; nil trusts the system roots.
	Credentials   *upstreamcred.Registry
	CredentialTLS *tls.Config
	// NodeID returns node.id, which a broker sees in the name of a client; nil gives
	// none.
	NodeID func() string
	// Log is the process log, which tells of the connections to brokers and of what
	// they refuse, and has the recovered fault of a hedge whose leg goes on without it;
	// nil logs nothing.
	Log *slog.Logger
	// Grace is how long a retired snapshot may still serve, and so the client of a
	// broker that it leaves; 0 means 30 s.
	Grace time.Duration
}

// Decoder decodes one JSON body for CEL; expr.Compiler implements it. Past limit it
// fails with expr.ErrTooLarge. It reserves from b what it takes before it takes it, held
// is what v keeps of that, and an error of b ends the decode as it is. After any other
// error an expression that reads v fails.
type Decoder interface {
	DecodeJSON(data []byte, limit int64, b expr.Budget) (v expr.Value, held int64, err error)
}

// maxRefreshes bounds the new Endpoint sources a Compile resolves at a
// time.
const maxRefreshes = 8

// Manager holds the Node's Upstream runtimes, one per Upstream name, for
// the Node's lifetime: Compile builds a snapshot's Set over them, Activate
// switches them to it, and Close releases them. Run drives the background
// work: the active Endpoint sources, the EndpointSlice watches they share,
// the balancer rebuilds (at most 8 at a time), the active health checks and the
// end of the clients of message brokers.
type Manager struct {
	clk  clock.Clock
	rand rand.Source
	// guard dials every Endpoint connection when dial is nil.
	guard *egress.Guard
	// dial is Options.Dial; nil means the guard's dialer.
	dial discovery.DialFunc
	// send is Options.Send; nil sends on each pool's transport.
	send     http.RoundTripper
	resolver discovery.Resolver
	// services holds the EndpointSlice watches the Upstreams share.
	services *discovery.Services
	status   emit.NodeStatus
	tracer   emit.Tracer
	budget   int64
	bodies   *body.Budget
	prober   *health.Prober
	gate     *balance.BuildGate
	wake     chan struct{}
	running  atomic.Bool
	// hedges counts the hedges that run, each on a goroutine of its own, which its leg
	// cancels and Run waits for.
	hedges hedgeCount
	// faults hears of a panic on a goroutine of the others, such as that of a timer
	// or of the client of a broker, which Run ends with.
	faults goroutine.Group
	// legs pools the legs' working state.
	legs sync.Pool
	// outs pools the outgoing request headers (outHeader), each reused
	// once the response of the request that carried it was closed.
	outs sync.Pool
	// traceProbe holds httptrace's client trace key, so an attempt
	// context can answer that key itself (attemptRecord.Value).
	traceProbe context.Context
	// What the clients of message brokers and their messages take from Options, and
	// those clients that end.
	decoder       Decoder
	brokers       map[v1alpha1.UpstreamProtocol]messaging.Open
	credentials   *upstreamcred.Registry
	credentialTLS *tls.Config
	nodeID        func() string
	log           *slog.Logger
	grace         time.Duration
	ends          ends
	// compileMu serializes Compile calls, which resolve new sources
	// without holding mu.
	compileMu sync.Mutex

	// mu serializes Compile's bookkeeping, Activate, Close and replanning;
	// it is taken before any runtime's mutex and never held across a DNS
	// lookup or a Kubernetes API request.
	mu       sync.Mutex
	runtimes map[runtimeKey]*runtime
	// shares holds the gauges of the Upstreams whose runtimes have names of
	// their own (Config.Runtime), by the Upstream's name.
	shares map[string]*shared
	active *Set
	plan   balance.Plan
}

// NewManager returns a Manager with no Upstream.
func NewManager(o Options) *Manager {
	m := &Manager{
		clk:      o.Clock,
		rand:     o.Rand,
		guard:    o.Guard,
		dial:     o.Dial,
		send:     o.Send,
		resolver: o.Resolver,
		status:   o.Status,
		tracer:   o.Tracer,
		budget:   o.BalancerBudget,
		bodies:   o.Bodies,
		gate:     balance.NewBuildGate(balance.MaxConcurrentBuilds),
		wake:     make(chan struct{}, 1),
		runtimes: map[runtimeKey]*runtime{},
		shares:   map[string]*shared{},

		decoder:       o.Decoder,
		brokers:       o.Brokers,
		credentials:   o.Credentials,
		credentialTLS: o.CredentialTLS,
		nodeID:        o.NodeID,
		log:           o.Log,
		grace:         o.Grace,
		ends:          ends{fewer: make(chan struct{})},
	}
	if m.clk == nil {
		m.clk = clock.Real()
	}
	if m.log == nil {
		m.log = slog.New(slog.DiscardHandler)
	}
	if m.grace <= 0 {
		m.grace = defaultGrace
	}
	if m.tracer == nil {
		m.tracer = nopTracer{}
	}
	m.hedges.none.L = &m.hedges.mu
	m.services = discovery.NewServices(discovery.ServicesOptions{
		Slices: o.EndpointSlices, Unavailable: o.EndpointSlicesUnavailable, Clock: m.clk, Rand: m.rand, Log: m.log,
	})
	m.prober = health.NewProber(health.ProberConfig{Clock: m.clk, Rand: m.rand, Status: m.status, Log: m.log})
	m.traceProbe = httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{})
	return m
}

// dialFunc returns the dial function of the pools: dialThrough the egress
// guard of the Node.
func (m *Manager) dialFunc() discovery.DialFunc { return m.dialThrough(m.guard) }

// dialThrough returns Options.Dial when set, else the dialer of guard. That
// dialer has no timeout of its own: discovery.Dial bounds the dial of all an
// Endpoint's addresses by Upstream.spec.connectTimeout on the Manager's
// clock, and a second bound, on the real clock, would cut a dial while a
// commanded clock stands still
// (docs/engineering/03-testing-and-quality-strategy.md "Hermetic rule
// scope").
func (m *Manager) dialThrough(guard *egress.Guard) discovery.DialFunc {
	if m.dial != nil {
		return m.dial
	}
	d := guard.Dialer(0)
	d.Timeout = 0
	return d.DialContext
}

// setDegraded raises or clears a Node degraded reason.
func (m *Manager) setDegraded(r catalog.Reason, source string, on bool) {
	if m.status != nil {
		m.status.SetDegraded(r, source, on)
	}
}

// poke wakes Run to start or stop sources and schedule rebuilds.
func (m *Manager) poke() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// Run serves until ctx ends: the active Endpoint source of every runtime
// (one goroutine each), the EndpointSlice watches (one goroutine for each
// Service), the balancer rebuilds when due (one goroutine per balancer at
// most, 8 building at a time per Node), the end of each client of a message
// broker that another one replaced (one goroutine each) and the Prober. It
// returns after every goroutine it started has stopped.
//
// A panic in any of them ends the others, and goes on in Run
// (docs/architecture/03-data-plane.md "Goroutines"). The requests that are in flight
// still have their hedges and the clients of their messages, so it waits for neither.
func (m *Manager) Run(ctx context.Context) error {
	if !m.running.CompareAndSwap(false, true) {
		return ErrRunning
	}
	defer m.running.Store(false)
	m.ends.run(true)
	defer m.sweep() //nolint:contextcheck // what is left closes at once, under a context that has ended.
	defer m.ends.run(false)
	var ending goroutine.Group
	m.serve(ctx, &ending)
	ending.Wait()
	// Run started no hedge, but nobody else waits for those that outlast their legs.
	m.hedges.wait()
	return nil
}

// serve is Run but for its end. The clients of brokers close on ending.
func (m *Manager) serve(ctx context.Context, ending *goroutine.Group) {
	defer m.endBrokers(ctx, ending)
	work, wctx := goroutine.NewGroup(ctx)
	defer work.Stop()
	work.Go(func() { m.prober.Run(wctx) })
	work.Go(func() { m.services.Run(wctx) })
	work.Go(func() { m.faults.Watch(wctx) })
	runs := map[discovery.Provider]context.CancelFunc{}
	var timer clock.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		m.syncSources(wctx, work, runs)
		m.endBrokers(ctx, ending)
		next, ok := m.rebuild(wctx, work)
		var due <-chan time.Time
		if ok {
			if timer == nil {
				timer = m.clk.NewTimerAt(next)
			} else {
				timer.Stop()
				timer.ResetAt(next)
			}
			due = timer.C()
		}
		select {
		case <-wctx.Done():
			return
		case <-m.wake:
		case <-due:
		}
	}
}

// syncSources runs the active source of every runtime whose Endpoints can
// change and stops the runs of sources no runtime uses any more.
func (m *Manager) syncSources(ctx context.Context, work *goroutine.Group, runs map[discovery.Provider]context.CancelFunc) {
	type want struct {
		rt  *runtime
		src discovery.Provider
	}
	var wanted []want
	m.mu.Lock()
	for _, rt := range m.runtimes {
		rt.mu.Lock()
		if !rt.closed && rt.provider != nil && rt.provider.Dynamic() {
			wanted = append(wanted, want{rt, rt.provider})
		}
		rt.mu.Unlock()
	}
	m.mu.Unlock()
	keep := make(map[discovery.Provider]bool, len(wanted))
	for _, w := range wanted {
		keep[w.src] = true
		if runs[w.src] != nil {
			continue
		}
		sctx, stop := context.WithCancel(ctx)
		runs[w.src] = stop
		rt, src := w.rt, w.src
		work.Go(func() {
			src.Run(sctx, func(ds *discovery.Set) { m.onDiscovery(rt, src, ds) })
		})
	}
	for src, stop := range runs {
		if !keep[src] {
			stop()
			delete(runs, src)
		}
	}
}

// onDiscovery publishes a source's new Endpoint set and replans the
// balancer budget (Endpoint-set changes lower v at once on overflow and
// raise it only when it can double).
func (m *Manager) onDiscovery(rt *runtime, src discovery.Provider, ds *discovery.Set) {
	if !rt.onDiscovery(src, ds) {
		return
	}
	defer m.poke()
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.active; s != nil {
		m.applyPlanLocked(s, m.planLocked(s))
	}
}

// rebuild starts the due balancer rebuilds and returns when the next one is
// due.
func (m *Manager) rebuild(ctx context.Context, work *goroutine.Group) (time.Time, bool) {
	var entries []*balancerEntry
	m.mu.Lock()
	for _, rt := range m.runtimes {
		rt.mu.Lock()
		entries = append(entries, rt.balancers...)
		rt.mu.Unlock()
	}
	m.mu.Unlock()
	now := m.clk.Now()
	var next time.Time
	for _, b := range entries {
		if b.building.Load() {
			continue
		}
		at, ok := b.bal.NextRebuild()
		if !ok {
			continue
		}
		if at.After(now) {
			if next.IsZero() || at.Before(next) {
				next = at
			}
			continue
		}
		b.building.Store(true)
		work.Go(func() {
			defer m.poke()
			defer b.building.Store(false)
			_, _ = b.bal.Rebuild(ctx, m.gate, m.clk.Now())
		})
	}
	return next, !next.IsZero()
}

// Input is everything one snapshot's Upstreams compile from.
type Input struct {
	// Upstreams are the Revision's Upstreams.
	Upstreams []Config
	// Secrets is the Revision's resolved secret table (tls secretRefs).
	Secrets secret.Store
	// TrustedProxies is Gateway.spec.trustedProxies, which decides whether
	// the forwarding fields of a client request are kept and appended or
	// overwritten (clientaddr.Rewrite).
	TrustedProxies []netip.Prefix
}

// Compile builds the Set of one snapshot, off the request path: each
// Upstream's settings, its runtime (created for a new name, else shared
// with the live snapshots), its TLS entry and pools, a new Endpoint source
// when the Revision changed it (resolved now and switched in at
// activation), and its balancer, planned against the Node's balancer
// budget; for a broker Upstream, the client of its broker, which connects from
// here on. A Set that is never activated must still be closed. The Upstreams
// whose settings no client takes are each a RefusedError.
func (m *Manager) Compile(ctx context.Context, in Input) (*Set, error) {
	sts := make([]settings, len(in.Upstreams))
	seen := make(map[string]bool, len(in.Upstreams))
	for i := range in.Upstreams {
		st, err := m.parse(&in.Upstreams[i])
		if err != nil {
			return nil, err
		}
		if seen[st.runtime] {
			return nil, fmt.Errorf("upstream: Upstream %q appears twice", st.runtime)
		}
		seen[st.runtime] = true
		sts[i] = st
	}
	m.compileMu.Lock()
	defer m.compileMu.Unlock()
	s, built := &Set{m: m, ups: make(map[string]*Upstream, len(sts)), fwd: newForwarding(in.TrustedProxies)}, false
	defer func() { //nolint:contextcheck // as sweep in Run.
		if !built {
			_ = s.Close()
		}
	}()
	if err := m.build(ctx, s, sts, &in); err != nil {
		return nil, err
	}
	built = true
	return s, nil
}

// build fills s with the Upstreams of in, whose settings are sts.
func (m *Manager) build(ctx context.Context, s *Set, sts []settings, in *Input) error {
	if err := m.prepare(s, sts, in); err != nil {
		return err
	}
	if err := s.openBrokers(); err != nil {
		return err
	}
	refreshPending(ctx, s)
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, u := range s.sorted() {
		if u.fresh {
			// The first source of a new Upstream serves at once: no snapshot
			// uses the runtime yet.
			u.rt.install(u)
		}
	}
	plan := m.planLocked(s)
	for _, u := range s.sorted() {
		if u.broker != nil {
			continue
		}
		v, fallback := plan.VirtualNodes(u.rt.name)
		b, err := u.rt.balancer(u.alg, v, fallback)
		if err != nil {
			return err
		}
		u.bal = b
	}
	s.plan = plan
	return nil
}

// prepare runs prepareLocked for each Upstream.
func (m *Manager) prepare(s *Set, sts []settings, in *Input) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range sts {
		if err := m.prepareLocked(s, &sts[i], &in.Upstreams[i], in.Secrets); err != nil {
			return err
		}
	}
	return nil
}

// refreshPending resolves the new sources of s, at most maxRefreshes at a
// time. It runs without the Manager's lock: an outage of DNS or of the
// Kubernetes API must not stall rebuilds, replans or Status. A panic in one of them
// goes on here once all of them have ended.
func refreshPending(ctx context.Context, s *Set) {
	var refreshes goroutine.Group
	defer refreshes.Wait()
	slots := make(chan struct{}, maxRefreshes)
	for _, u := range s.sorted() {
		src := u.pending
		if src == nil {
			continue
		}
		slots <- struct{}{}
		refreshes.Go(func() {
			defer func() { <-slots }()
			src.Refresh(ctx)
		})
	}
}

// prepareLocked compiles one Upstream into s: its runtime reference, TLS
// entry and, when needed, a new Endpoint source, which Compile resolves
// next, or for a broker Upstream the link of its client, which Compile opens
// next. m.mu is held.
func (m *Manager) prepareLocked(s *Set, st *settings, c *Config, secrets secret.Store) error {
	rt := m.runtimes[st.key()]
	fresh := rt == nil
	if fresh {
		rt = newRuntime(m, st)
		m.runtimes[st.key()] = rt
		if st.runtime != st.name {
			sh := m.shares[st.name]
			if sh == nil {
				sh = newShared()
				m.shares[st.name] = sh
			}
			sh.refs++
			rt.shared, rt.parts = sh, sh.parts()
		}
	}
	handles := withNoops(c.Metrics)
	u := &Upstream{
		set:      s,
		rt:       rt,
		name:     st.name,
		scheme:   st.scheme,
		ws:       st.ws,
		sockets:  st.sockets,
		grpc:     st.protocol == v1alpha1.UpstreamProtocolGRPC,
		alg:      st.alg,
		res:      st.res,
		passive:  st.passive,
		active:   st.active,
		source:   st.source,
		hashKey:  c.HashKey,
		handles:  handles,
		metrics:  handles,
		spanName: catalog.UpstreamSpanName(st.name),
		secured:  st.tls != nil,
		broker:   st.broker,
	}
	u.repeatable = c.Repeatable
	if rt.shared != nil {
		u.metrics = partsOf(handles, rt.parts)
	}
	rt.mu.Lock()
	rt.refs++
	rt.mu.Unlock()
	s.ups[st.runtime] = u
	if st.broker != nil {
		if err := rt.broker.use(u, st, c, secrets); err != nil {
			return fmt.Errorf("upstream %q: %w", st.name, err)
		}
		return nil
	}

	var err error
	if u.tls, err = rt.tlsEntry(st, st.poolKey, secrets); err == nil && st.sockets != nil {
		u.socketTLS, err = rt.tlsEntry(st, st.socketKey, secrets)
	}
	if err != nil {
		return fmt.Errorf("upstream %q: %w", st.name, err)
	}

	rt.mu.Lock()
	cur := rt.provider
	rt.mu.Unlock()
	switch {
	case cur == nil:
		src, err := m.newSource(st, nil)
		if err != nil {
			return err
		}
		u.pending, u.fresh = src, true
	case !cur.Spec().Equal(st.source):
		src, err := m.newSource(st, cur.Current())
		if err != nil {
			return err
		}
		u.pending = src
	}
	return nil
}

// newSource builds an Endpoint source at compile time; prev is the set of
// the source it will replace (nil for a new Upstream). Compile resolves it
// once; its Run starts once it serves and waits for the delay that first
// refresh set.
func (m *Manager) newSource(st *settings, prev *discovery.Set) (discovery.Provider, error) {
	src, err := discovery.NewProvider(st.source, discovery.Options{
		Upstream: st.runtime,
		Clock:    m.clk,
		Resolver: m.resolver,
		Rand:     m.rand,
		Status:   m.status,
		Previous: prev,
		Services: m.services,
		Log:      m.log,
	})
	if err != nil {
		return nil, fmt.Errorf("upstream %q: %w", st.name, err)
	}
	return src, nil
}

// tlsEntry returns the runtime's TLS entry for key, the poolKey or the
// socketKey of st, building the client configuration when the key is new: an
// unchanged TLS setting with unchanged connection bounds keeps its entry,
// configuration and pools across a Hot Reload, and a changed bound gets an
// entry and pools of its own while in-flight attempts finish on the old ones.
func (rt *runtime) tlsEntry(st *settings, key string, secrets secret.Store) (*tlsEntry, error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if e := rt.tls[key]; e != nil {
		e.refs++
		return e, nil
	}
	e := &tlsEntry{key: key, protocol: st.protocol, version: st.version, http1: st.ws != nil, shared: st.ws.shares(), maxConns: st.res.Bulkhead.MaxConnections, conn: st.conn}
	if key != st.poolKey {
		e.protocol, e.version, e.http1 = v1alpha1.UpstreamProtocolWebSocket, v1alpha1.UpstreamHTTPVersionAuto, true
	}
	if st.tls != nil {
		cfg, err := tlsconf.Upstream(*st.tls, secrets)
		if err != nil {
			return nil, err
		}
		e.cfg = cfg
	}
	e.refs = 1
	rt.tls[key] = e
	return e, nil
}

// planLocked plans the balancer budget over the Upstreams of s, keeping the
// previous plan's virtual nodes unless they no longer fit or can double
// (balance.Replan). m.mu is held.
func (m *Manager) planLocked(s *Set) balance.Plan {
	rings := map[string]int{}
	var schedules int64
	for name, u := range s.ups {
		n := u.endpointCount()
		switch u.alg {
		case balance.RingHash:
			rings[name] = n
		case balance.RoundRobin:
			schedules += balance.ScheduleBytes(n)
		case balance.LeastRequest, balance.Random:
		}
	}
	return balance.Replan(m.plan, m.budget, schedules, rings)
}

// applyPlanLocked makes plan the Node's plan and applies it to the
// balancers of s, raising balancer_budget for the rings that fall back to
// weighted random. m.mu is held.
func (m *Manager) applyPlanLocked(s *Set, plan balance.Plan) {
	m.plan = plan
	for _, u := range s.sorted() {
		if u.alg != balance.RingHash || u.bal == nil {
			u.rt.setBudget(false)
			continue
		}
		v, fallback := plan.VirtualNodes(u.rt.name)
		u.bal.bal.SetPlan(v, fallback)
		u.rt.setBudget(fallback)
	}
}

// Status returns the state of every Upstream runtime, by name, for
// /debug/upstreams; Status.Live marks the runtimes a live snapshot holds.
func (m *Manager) Status() []Status {
	type entry struct {
		rt   *runtime
		live bool
	}
	m.mu.Lock()
	rts := make([]entry, 0, len(m.runtimes))
	for _, rt := range m.runtimes {
		rts = append(rts, entry{rt: rt, live: rt.live > 0})
	}
	m.mu.Unlock()
	slices.SortFunc(rts, func(a, b entry) int { return a.rt.key().compare(b.rt.key()) })
	out := make([]Status, 0, len(rts))
	for _, e := range rts {
		st := e.rt.status()
		st.Live = e.live
		out = append(out, st)
	}
	return out
}
