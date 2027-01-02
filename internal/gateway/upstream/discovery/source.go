// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package discovery

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/bits"
	"math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Refresh timing and bounds (target values unless noted).
const (
	// RefreshInterval is the period between good answers.
	RefreshInterval = 30 * time.Second
	// RefreshJitter is the ±10% spread around RefreshInterval: the next
	// refresh after a good answer is due 27 s to 33 s later.
	RefreshJitter = RefreshInterval / 10
	// BackoffMin and BackoffMax bound the full-jitter backoff after a
	// failed refresh: the n-th consecutive failure waits a uniform delay
	// from BackoffMin to min(BackoffMax, BackoffMin × 2^n).
	BackoffMin = time.Second
	// BackoffMax is the longest delay after a failure.
	BackoffMax = 60 * time.Second
	// NotFoundLimit is the number of consecutive refreshes that must repeat
	// NXDOMAIN or an empty answer before the set empties.
	NotFoundLimit = 3
	// DefaultLookupTimeout bounds one DNS lookup (proposed: the resolver's
	// own retries stay within it).
	DefaultLookupTimeout = 5 * time.Second
	// MaxConcurrentLookups bounds the parallel host lookups of one refresh.
	MaxConcurrentLookups = 8
)

// errLookupTimeout is the cancel cause of a lookup that ran out of time.
var errLookupTimeout = errors.New("discovery: lookup timed out")

// Options configures a Provider.
type Options struct {
	// Upstream is the Upstream's metadata.name. The Provider holds the
	// discovery_stale Node reason under a source of its own that starts
	// with it, so the Providers of one Upstream that coexist across a Hot
	// Reload raise and clear the reason independently.
	Upstream string
	// Clock schedules refreshes and lookup timeouts; nil means clock.Real().
	Clock clock.Clock
	// Resolver performs lookups; nil means NewResolver().
	Resolver Resolver
	// Rand draws jitter; nil means the math/rand/v2 global source. It is
	// only used under the Source's refresh lock.
	Rand rand.Source
	// Status receives the discovery_stale Node degraded reason; nil
	// disables it.
	Status emit.NodeStatus
	// Metrics are Upstream handles the Provider reports discovery_stale to
	// from the start: those of the active snapshot, when the Provider
	// serves it already. A Provider compiled for a Revision that is not
	// active yet leaves it nil and gets its handles from SetMetrics at
	// activation, so the Provider of a refused Revision never writes the
	// active snapshot's gauge. Building one writes no gauge.
	Metrics *emit.UpstreamMetrics
	// LookupTimeout bounds each lookup; 0 means DefaultLookupTimeout.
	LookupTimeout time.Duration
	// Previous is the current Set of the Provider this one replaces after a
	// Hot Reload changed the Upstream's source. Host names both sources
	// resolve start from its last good addresses, and an unchanged DNS name
	// or Service starts from its Endpoints, so a reload during an outage
	// keeps the last good answer. Activating this Provider (SetMetrics)
	// also stops the one that published Previous from writing the Upstream
	// gauge, whose one series this one then owns.
	Previous *Set
	// Services holds the EndpointSlice watches of discovery.type
	// kubernetes, which the Node's Upstreams share; NewProvider needs it
	// for that type alone.
	Services *Services
	// Log has the stack of a lookup that panicked; nil logs nothing.
	Log *slog.Logger
}

// Source owns the Endpoint set of one Upstream with static endpoints or dns
// discovery. It is safe for concurrent use: Current never blocks, Refresh
// calls are serialized, and SetMetrics and Close never wait for a lookup in
// flight.
type Source struct {
	reporter
	upstream      string
	log           *slog.Logger
	spec          Spec
	key           string
	clk           clock.Clock
	base          time.Time // clk reading at New; due is measured from it
	res           Resolver
	rnd           rand.Source
	lookupTimeout time.Duration
	static        []staticEntry
	dynamic       bool

	cur atomic.Pointer[Set]

	// refresh serializes Refresh and guards the refresh state below; it is
	// held across lookups.
	refresh     sync.Mutex
	lastGood    map[string][]netip.Addr
	notFound    int
	failures    int
	version     uint64
	lastRefresh time.Time
	lastErr     error

	// scheduled is set once a refresh completed; due is when the next one
	// is, in nanoseconds of clk.Since(base), so Run follows the delay the
	// last Refresh returned whoever called it. The reporter's mutex guards
	// both.
	scheduled bool
	due       int64
}

// New returns a Source for spec, static endpoints or dns discovery. It
// performs no lookup and writes no gauge: the Upstream layer calls Refresh
// at compile time and then runs Run, which waits for the delay that Refresh
// returned before its own first lookup.
func New(spec Spec, o Options) (*Source, error) {
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	if spec.Kubernetes != nil {
		return nil, fmt.Errorf("%w: a Source has static endpoints or dns discovery", ErrInvalidSpec)
	}
	s := &Source{
		upstream:      o.Upstream,
		log:           logger(o.Log),
		spec:          spec,
		key:           spec.key(),
		clk:           o.Clock,
		res:           o.Resolver,
		rnd:           o.Rand,
		lookupTimeout: o.LookupTimeout,
		lastGood:      map[string][]netip.Addr{},
	}
	if s.clk == nil {
		s.clk = clock.Real()
	}
	s.base = s.clk.Now()
	s.attach(&o)
	if s.res == nil {
		s.res = NewResolver()
	}
	if s.rnd == nil {
		s.rnd = globalSource{}
	}
	if s.lookupTimeout <= 0 {
		s.lookupTimeout = DefaultLookupTimeout
	}
	s.dynamic = spec.DNS != nil
	for _, e := range spec.Static {
		se, err := parseStatic(e)
		if err != nil {
			return nil, err
		}
		s.static = append(s.static, se)
		s.dynamic = s.dynamic || se.host != ""
	}
	first := &Set{Status: Status{Type: spec.Type()}, key: s.key, owner: &s.reporter}
	s.seed(o.Previous)
	switch {
	case spec.DNS != nil && o.Previous != nil && o.Previous.key == s.key:
		first.Endpoints = o.Previous.Endpoints
	case spec.DNS == nil:
		first.Endpoints = normalize(s.staticEndpoints())
	}
	if len(first.Endpoints) > 0 {
		s.version = 1
		first.Version = 1
	}
	s.cur.Store(first)
	return s, nil
}

// seed records the last good addresses of every named Endpoint of prev.
func (s *Source) seed(prev *Set) {
	if prev == nil {
		return
	}
	for i := range prev.Endpoints {
		e := &prev.Endpoints[i]
		if e.Host == "" || len(e.Addrs) == 0 {
			continue
		}
		addrs := s.lastGood[e.Host]
		for _, ap := range e.Addrs {
			if a := ap.Addr(); !slices.Contains(addrs, a) {
				addrs = append(addrs, a)
			}
		}
		s.lastGood[e.Host] = addrs
	}
}

// Current returns the published Set; it never blocks and never returns nil.
func (s *Source) Current() *Set { return s.cur.Load() }

// Spec returns the source's configuration.
func (s *Source) Spec() Spec { return s.spec }

// Dynamic reports whether the source has names to resolve; a source of
// IP literals only never needs a refresh.
func (s *Source) Dynamic() bool { return s.dynamic }

// Close clears the discovery_stale Node reason this Source holds; it never
// waits for a refresh in flight, whose outcome no longer raises the
// reason. The owner stops Run (by canceling its context) before or after;
// later Refresh calls return the current Set without lookups.
func (s *Source) Close() { s.close() }

// Run refreshes until ctx ends, calling onChange (when non-nil) on the
// caller's goroutine after every refresh that changed the Endpoints; it
// returns when ctx ends. Each refresh waits for the delay the previous one
// returned, including a Refresh the caller ran before Run (the compile-time
// refresh), so Run never repeats a lookup early; with no refresh yet, Run
// refreshes at once. A Refresh made while Run sleeps is seen when Run
// wakes: a later due time sends it back to sleep, and an earlier one (such
// as a failure's backoff) takes effect only then. A source without names to
// resolve, or a closed one, just waits for ctx.
func (s *Source) Run(ctx context.Context, onChange func(*Set)) {
	seen := s.Current().Version
	for ctx.Err() == nil {
		wait, ok := s.untilDue()
		if !ok {
			<-ctx.Done()
			return
		}
		if wait > 0 {
			// Sleep fails only when ctx ends, which ends the loop. A Refresh
			// during the sleep may have moved the due time later: check
			// again (an earlier due time waits for this sleep to end).
			if s.clk.Sleep(ctx, wait) != nil {
				return
			}
			continue
		}
		set, _ := s.Refresh(ctx)
		if ctx.Err() != nil {
			return
		}
		if onChange != nil && set.Version != seen {
			seen = set.Version
			onChange(set)
		}
	}
}

// untilDue returns the time left until the next refresh is due (0 or less:
// now), and false when none ever is: nothing to resolve, or closed.
func (s *Source) untilDue() (time.Duration, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.dynamic || s.closed {
		return 0, false
	}
	if !s.scheduled {
		return 0, true
	}
	return time.Duration(s.due - s.elapsed()), true
}

// elapsed returns the time since New on the Source's clock (monotonic on
// clock.Real), so the schedule ignores wall-clock steps.
func (s *Source) elapsed() int64 { return int64(s.clk.Since(s.base)) }

// answer is the outcome of one refresh's lookups.
type answer struct {
	endpoints []Endpoint
	publish   bool  // endpoints replace the current ones
	err       error // the refresh failed (the set may still be published: partial)
	notFound  bool  // err is NXDOMAIN or an empty answer for the whole source
}

// Refresh resolves the source once, publishes the resulting Set and
// returns it with the delay until the next refresh is due: RefreshInterval
// ±RefreshJitter after a good answer, the backoff after a failure and
// while an accepted NXDOMAIN or empty answer keeps the set empty, 0 when
// the source has nothing to resolve or is closed. A failure keeps the last
// good Endpoints and raises discovery_stale; a good answer clears it. A
// lookup that panics is a failure too (docs/architecture/03-data-plane.md
// "Goroutines"). When ctx ends during the lookups nothing changes and the
// delay is 0. Run waits for the returned delay before its next refresh.
func (s *Source) Refresh(ctx context.Context) (*Set, time.Duration) {
	s.refresh.Lock()
	defer s.refresh.Unlock()
	if !s.dynamic || s.isClosed() {
		return s.cur.Load(), 0
	}
	a := s.resolve(ctx)
	if ctx.Err() != nil {
		return s.cur.Load(), 0
	}
	return s.apply(a)
}

// resolve makes the lookups of one refresh.
func (s *Source) resolve(ctx context.Context) (a answer) {
	err := goroutine.Try(func() error {
		switch {
		case s.spec.DNS != nil && s.spec.DNS.PortName != "":
			a = s.resolveSRV(ctx)
		case s.spec.DNS != nil:
			a = s.resolveIP(ctx)
		default:
			a = s.resolveStatic(ctx)
		}
		return nil
	})
	if err != nil {
		s.log.ErrorContext(ctx, msgPanic, append([]any{catalog.KeyUpstream, s.upstream, catalog.KeyError, err}, faultlog.Of(err)...)...)
		a = answer{err: fmt.Errorf("discovery: %w", err)}
	}
	return a
}

// msgPanic is the log message of a lookup, a list or a watch that panicked.
const msgPanic = "Endpoint discovery panic recovered"

// logger returns l, or a logger that discards for nil.
func logger(l *slog.Logger) *slog.Logger {
	if l == nil {
		return slog.New(slog.DiscardHandler)
	}
	return l
}

// apply publishes the outcome a and returns the next delay (0 once the
// Source is closed); s.refresh is held.
func (s *Source) apply(a answer) (*Set, time.Duration) {
	cur := s.cur.Load()
	now := s.clk.Now()
	accepted := false
	if a.notFound {
		s.notFound++
		if s.notFound >= NotFoundLimit {
			// The repeated answer is accepted: the set empties.
			a = answer{publish: true}
			accepted = true
		}
	} else {
		s.notFound = 0
	}
	eps := cur.Endpoints
	if a.publish {
		eps = normalize(a.endpoints)
		if !sameEndpoints(eps, cur.Endpoints) {
			s.version++
		} else {
			eps = cur.Endpoints
		}
	}
	var next time.Duration
	if a.err != nil {
		s.failures++
		s.lastErr = a.err
		next = s.backoff(s.failures)
	} else {
		s.failures = 0
		s.lastErr = nil
		s.lastRefresh = now
		next = s.interval()
		if accepted {
			// The name may come back any moment: while the accepted answer
			// keeps the set empty, retries stay on the failure backoff, its
			// ceiling still growing with the streak, and the 30 s schedule
			// resumes after the next non-empty answer.
			next = s.backoff(s.notFound)
		}
	}
	set := &Set{
		Endpoints: eps,
		Version:   s.version,
		Status: Status{
			Type:        s.spec.Type(),
			LastRefresh: s.lastRefresh,
			Stale:       a.err != nil,
			Failures:    s.failures,
			Err:         s.lastErr,
		},
		key:   s.key,
		owner: &s.reporter,
	}
	s.cur.Store(set)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return set, 0
	}
	s.setStaleLocked(a.err != nil)
	s.scheduled = true
	s.due = s.elapsed() + int64(next)
	return set, next
}

// resolveStatic re-resolves the static host names; a failed name keeps its
// last good addresses. Any failure marks the refresh failed.
func (s *Source) resolveStatic(ctx context.Context) answer {
	var hosts []string
	for _, e := range s.static {
		if e.host != "" && !slices.Contains(hosts, e.host) {
			hosts = append(hosts, e.host)
		}
	}
	results := s.lookupHosts(ctx, hosts)
	var firstErr error
	good := make(map[string][]netip.Addr, len(hosts))
	for i, h := range hosts {
		r := results[i]
		if r.err == nil {
			good[h] = r.addrs
			continue
		}
		if firstErr == nil {
			firstErr = r.err
		}
		if last, ok := s.lastGood[h]; ok {
			good[h] = last
		}
	}
	s.lastGood = good
	return answer{endpoints: s.staticEndpoints(), publish: true, err: firstErr}
}

// staticEndpoints builds the static Endpoints from the last good addresses.
func (s *Source) staticEndpoints() []Endpoint {
	out := make([]Endpoint, 0, len(s.static))
	for _, e := range s.static {
		ep := Endpoint{Identity: e.identity, Host: e.host, Port: e.port, Weight: e.weight}
		if e.host == "" {
			ep.Addrs = []netip.AddrPort{netip.AddrPortFrom(e.addr, e.port)}
		} else {
			ep.Addrs = withPort(s.lastGood[e.host], e.port)
		}
		out = append(out, ep)
	}
	return out
}

// resolveIP looks up A and AAAA records of the service: each IP is one
// Endpoint ip:port of weight 1.
func (s *Source) resolveIP(ctx context.Context) answer {
	d := s.spec.DNS
	r := s.lookupHost(ctx, d.Service)
	if r.err != nil {
		return answer{err: r.err, notFound: notFound(r.err)}
	}
	eps := make([]Endpoint, 0, len(r.addrs))
	for _, a := range r.addrs {
		ap := netip.AddrPortFrom(a, d.Port)
		eps = append(eps, Endpoint{
			Identity: ap.String(),
			Host:     trimDot(d.Service),
			Port:     d.Port,
			Addrs:    []netip.AddrPort{ap},
			Weight:   1,
		})
	}
	return answer{endpoints: eps, publish: true}
}

// resolveSRV looks up _<port>._tcp.<service>, keeps the lowest-priority
// group with the weight rule, and resolves each target like a static host
// name. A target that fails keeps its last good addresses, or is left out
// when it has none; the refresh then counts as failed but still publishes
// the other targets. When no target has an address the whole refresh
// fails and the last set stays.
func (s *Source) resolveSRV(ctx context.Context) answer {
	d := s.spec.DNS
	records, err := s.lookupSRV(ctx)
	if err != nil && malformedOnly(err, records) {
		// The resolver dropped records with invalid target names and
		// returned the others: a good answer, whose dropped records are
		// ignored like every other unusable record (selectSRV).
		err = nil
	}
	if err == nil && len(records) == 0 {
		err = errEmptyAnswer
	}
	if err != nil {
		err = fmt.Errorf("discovery: SRV _%s._tcp.%s: %w", d.PortName, d.Service, err)
		return answer{err: err, notFound: notFound(err)}
	}
	targets := selectSRV(records)
	if len(targets) == 0 {
		err = fmt.Errorf("discovery: SRV _%s._tcp.%s: no usable target: %w", d.PortName, d.Service, errEmptyAnswer)
		return answer{err: err, notFound: true}
	}
	var hosts []string
	for _, t := range targets {
		if !slices.Contains(hosts, t.host) {
			hosts = append(hosts, t.host)
		}
	}
	results := s.lookupHosts(ctx, hosts)
	var firstErr error
	good := make(map[string][]netip.Addr, len(hosts))
	for i, h := range hosts {
		r := results[i]
		if r.err == nil {
			good[h] = r.addrs
			continue
		}
		if firstErr == nil {
			firstErr = r.err
		}
		if last, ok := s.lastGood[h]; ok {
			good[h] = last
		}
	}
	eps := make([]Endpoint, 0, len(targets))
	for _, t := range targets {
		addrs, ok := good[t.host]
		if !ok {
			continue
		}
		eps = append(eps, Endpoint{
			Identity: t.identity,
			Host:     t.host,
			Port:     t.port,
			Addrs:    withPort(addrs, t.port),
			Weight:   t.weight,
		})
	}
	if len(eps) == 0 {
		return answer{err: firstErr}
	}
	s.lastGood = good
	return answer{endpoints: eps, publish: true, err: firstErr}
}

// lookupSRV asks for the SRV records of the service.
func (s *Source) lookupSRV(ctx context.Context) ([]*net.SRV, error) {
	ctx, cancel := s.lookupContext(ctx)
	defer cancel()
	_, records, err := s.res.LookupSRV(ctx, s.spec.DNS.PortName, "tcp", s.spec.DNS.Service)
	return records, err
}

// hostResult is the answer for one host name.
type hostResult struct {
	addrs []netip.Addr
	err   error
}

// lookupHosts resolves hosts with at most MaxConcurrentLookups lookups in
// flight, joining them before it returns; results follow hosts' order. The
// panic of one ends the others and goes on here.
func (s *Source) lookupHosts(ctx context.Context, hosts []string) []hostResult {
	results := make([]hostResult, len(hosts))
	sem := make(chan struct{}, MaxConcurrentLookups)
	lookups, ctx := goroutine.NewGroup(ctx)
	defer lookups.Wait()
	for i, h := range hosts {
		if a, err := netip.ParseAddr(h); err == nil {
			results[i] = hostResult{addrs: []netip.Addr{a.Unmap()}}
			continue
		}
		sem <- struct{}{}
		lookups.Go(func() {
			defer func() { <-sem }()
			results[i] = s.lookupHost(ctx, h)
		})
	}
	return results
}

// lookupHost resolves one name; an empty answer is errEmptyAnswer.
func (s *Source) lookupHost(ctx context.Context, host string) hostResult {
	ctx, cancel := s.lookupContext(ctx)
	defer cancel()
	answer, err := s.res.LookupIPAddr(ctx, host)
	if err == nil {
		if addrs := ipsOf(answer); len(addrs) > 0 {
			return hostResult{addrs: addrs}
		}
		err = errEmptyAnswer
	}
	return hostResult{err: fmt.Errorf("discovery: resolve %s: %w", host, err)}
}

// lookupContext bounds one lookup by the lookup timeout on the Source's
// clock.
func (s *Source) lookupContext(ctx context.Context) (context.Context, func()) {
	lctx, cancel := context.WithCancelCause(ctx)
	t := s.clk.AfterFunc(s.lookupTimeout, func() { cancel(errLookupTimeout) })
	return lctx, func() {
		t.Stop()
		cancel(nil)
	}
}

// interval returns RefreshInterval ± RefreshJitter, uniformly.
func (s *Source) interval() time.Duration {
	return RefreshInterval - RefreshJitter + uniform(s.rnd, 2*RefreshJitter)
}

// backoff returns the delay after the n-th consecutive failure: uniform
// from BackoffMin to min(BackoffMax, BackoffMin × 2^n).
func (s *Source) backoff(n int) time.Duration {
	return Backoff(s.rnd, n)
}

// Backoff returns the full-jitter delay after the n-th (n ≥ 1) consecutive
// failed refresh: uniform from BackoffMin to min(BackoffMax, BackoffMin ×
// 2^n), so every delay lies in [1 s, 60 s].
func Backoff(src rand.Source, n int) time.Duration {
	ceiling := BackoffMax
	if n < 6 {
		ceiling = min(BackoffMax, BackoffMin<<max(n, 1))
	}
	return BackoffMin + uniform(src, ceiling-BackoffMin)
}

// uniform returns a duration uniformly drawn from [0, d].
func uniform(src rand.Source, d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	hi, _ := bits.Mul64(src.Uint64(), uint64(d)+1)
	return time.Duration(hi) //nolint:gosec // G115: hi ≤ d, a positive Duration.
}

func trimDot(n string) string {
	if len(n) > 1 && n[len(n)-1] == '.' {
		return n[:len(n)-1]
	}
	return n
}

// globalSource draws from the math/rand/v2 global generator, which is safe
// for concurrent use.
type globalSource struct{}

// Uint64 implements rand.Source.
func (globalSource) Uint64() uint64 {
	return rand.Uint64() //nolint:gosec // G404: refresh jitter needs a uniform draw, not an unpredictable one.
}
