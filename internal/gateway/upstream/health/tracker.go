// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package health

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// ErrNotNormalized reports an identity list that is not sorted with unique
// entries (the order of discovery.Set and balance.Normalize).
var ErrNotNormalized = errors.New("health: endpoint identities must be sorted and unique")

// endpoint is the Node-lifetime state of one Endpoint. Every instant in it
// is in nanoseconds since its Tracker's base (see Tracker.at).
type endpoint struct {
	identity string

	// Passive ejection. ejectedUntil is 0 when never ejected;
	// ejections and decayFrom are guarded by Tracker.mu.
	consecutive  atomic.Int32
	ejectedUntil atomic.Int64
	ejections    int
	decayFrom    int64

	// Active health; the counters are guarded by Tracker.mu.
	unhealthy atomic.Bool
	probeOK   int
	probeFail int
	probing   atomic.Bool

	// Stall and suspect: attempts to this Endpoint that are stalled
	// now, and the last time any attempt to it got headers (0: none
	// since the base; a stall needs its stall timeout past an attempt's
	// start, so that reads as long enough ago).
	stalled     atomic.Int32
	lastHeaders atomic.Int64

	// failures counts attempts matching failureWhen.
	failures window

	// removed is set when the Endpoint leaves the set.
	removed atomic.Bool
}

// down reports whether e is passively ejected or actively unhealthy at
// now.
func (e *endpoint) down(now int64) bool {
	return e.ejectedUntil.Load() > now || e.unhealthy.Load()
}

// suspect reports whether e is suspect: holding a stalled attempt and no
// response headers for stall, the stall timeout in nanoseconds.
func (e *endpoint) suspect(now, stall int64) bool {
	return e.stalled.Load() > 0 && now-e.lastHeaders.Load() >= stall
}

// table is one immutable Endpoint list, indexed like the Upstream's
// discovery.Set and balancer list.
type table struct {
	eps []*endpoint
}

// Config configures a Tracker.
type Config struct {
	// Upstream is the Upstream's metadata.name.
	Upstream string
	// Clock drives ejection expiry and stall timers; nil means
	// clock.Real(). The Tracker measures time as elapsed since its own
	// creation (Clock.Since), so a wall-clock step moves no deadline.
	Clock clock.Clock
	// Passive is the current snapshot's healthCheck.passive and
	// healthCheck.stallTimeout.
	Passive PassivePolicy
	// Active is the current snapshot's healthCheck.active; nil: off.
	Active *ActivePolicy
	// MaxConnections is circuitBreaker.maxConnections (0: the default).
	MaxConnections int
	// Metrics are the current snapshot's Upstream handles (may be nil
	// until the first activation; see SetMetrics).
	Metrics *emit.UpstreamMetrics
	// OnHealthy, when set, is called with the Endpoints that are neither
	// passively ejected nor actively unhealthy, and the Endpoint count,
	// whenever either changes. healthy == 0 with total > 0 is panic mode.
	// It runs on the goroutine that caused the change (an attempt, a
	// probe, the ejection expiry timer or SetEndpoints), one call at a
	// time, and the last call always carries the current count. It must
	// be quick and must not call the Tracker's mutating methods
	// (SetEndpoints, SetPolicy, RecordProbe, Close, attempt outcomes).
	OnHealthy func(healthy, total int)
	// Fault hears of a panic on the goroutine of the ejection expiry timer;
	// nil lets it go on there.
	Fault func(goroutine.Fault)
}

// Tracker holds the health state of one Upstream's Endpoints. It is safe
// for concurrent use; the request-path methods (View, Attempt) take no
// lock and allocate nothing.
//
// The methods taking a now expect a reading of the Tracker's Clock (on
// clock.Real it carries the monotonic reading, so durations between such
// readings ignore wall-clock steps); the Tracker's own timers read the
// Clock's elapsed time since its creation.
type Tracker struct {
	upstream  string
	clk       clock.Clock
	base      time.Time // clk reading at creation: instant 0
	onHealthy func(healthy, total int)
	fault     func(goroutine.Fault)

	tab      atomic.Pointer[table]
	passive  atomic.Pointer[PassivePolicy]
	active   atomic.Pointer[ActivePolicy]
	maxConns atomic.Int64
	metrics  atomic.Pointer[emit.UpstreamMetrics]
	notify   atomic.Pointer[func()]

	// stalled counts stalled attempts across the Upstream.
	stalled atomic.Int64

	mu       sync.Mutex // ejections, probe verdicts, recounts, the expiry timer
	expiry   clock.Timer
	expiryAt int64
	healthy  int
	total    int
	closed   bool

	// reportMu serializes OnHealthy deliveries and guards the last one;
	// it is taken before t.mu, never while t.mu is held.
	reportMu    sync.Mutex
	reported    bool
	lastHealthy int
	lastTotal   int
}

// NewTracker returns a Tracker with no Endpoints.
func NewTracker(cfg Config) *Tracker {
	t := &Tracker{upstream: cfg.Upstream, clk: cfg.Clock, onHealthy: cfg.OnHealthy, fault: cfg.Fault}
	if t.clk == nil {
		t.clk = clock.Real()
	}
	if t.fault == nil {
		t.fault = goroutine.Fault.Raise
	}
	t.base = t.clk.Now()
	t.tab.Store(&table{})
	t.SetPolicy(cfg.Passive, cfg.Active, cfg.MaxConnections)
	if cfg.Metrics != nil {
		t.SetMetrics(cfg.Metrics)
	}
	return t
}

// Upstream returns the Upstream's name.
func (t *Tracker) Upstream() string { return t.upstream }

// at converts a reading of the Tracker's clock to nanoseconds since its
// base. Between two clock.Real readings the difference is monotonic, so
// deadlines kept in this form survive wall-clock steps (an NTP step, a VM
// resume, a manual date change). Readings before the base count as the
// base.
func (t *Tracker) at(now time.Time) int64 { return max(int64(now.Sub(t.base)), 0) }

// elapsed returns the current instant: the clock's elapsed time since the
// base, which is what the Tracker's timers run on.
func (t *Tracker) elapsed() int64 { return max(int64(t.clk.Since(t.base)), 0) }

// SetPolicy installs a newly activated snapshot's thresholds (they
// apply from the new snapshot on). Removing the active check marks
// every Endpoint healthy again.
func (t *Tracker) SetPolicy(p PassivePolicy, a *ActivePolicy, maxConnections int) {
	pp := p.WithDefaults()
	t.passive.Store(&pp)
	if maxConnections <= 0 {
		maxConnections = DefaultMaxConnections
	}
	t.maxConns.Store(int64(maxConnections))
	if a != nil {
		ap := a.WithDefaults()
		t.active.Store(&ap)
		t.poke()
		return
	}
	if t.active.Swap(nil) == nil {
		return
	}
	t.change(func() bool {
		for _, e := range t.tab.Load().eps {
			e.unhealthy.Store(false)
			e.probeOK, e.probeFail = 0, 0
		}
		return t.recountLocked(t.elapsed())
	})
	t.poke()
}

// change makes a change of the health state and reports what came of it. f runs
// under t.mu, which a panic does not leave locked, and returns what
// recountLocked did.
func (t *Tracker) change(f func() (changed bool)) { t.report(t.locked(f)) }

// locked runs f under t.mu.
func (t *Tracker) locked(f func() bool) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return f()
}

// Passive returns the current passive policy.
func (t *Tracker) Passive() PassivePolicy { return *t.passive.Load() }

// Active returns the current active policy, nil when probing is off.
func (t *Tracker) Active() *ActivePolicy { return t.active.Load() }

// SetMetrics switches to a newly activated snapshot's Upstream handles and
// sets their healthy-Endpoint gauge to the current value.
func (t *Tracker) SetMetrics(m *emit.UpstreamMetrics) {
	t.change(func() bool {
		t.metrics.Store(m)
		return t.recountLocked(t.elapsed())
	})
}

// SetEndpoints replaces the Endpoint list with ids, which must be sorted
// with unique entries, like the discovery.Set it comes from. State is kept
// for identities that remain; new Endpoints start healthy and unejected.
// Indexes of Views and Begin follow the new list.
func (t *Tracker) SetEndpoints(ids []string) error {
	for i := 1; i < len(ids); i++ {
		if ids[i-1] >= ids[i] {
			return fmt.Errorf("%w: %q at %d follows %q", ErrNotNormalized, ids[i], i, ids[i-1])
		}
	}
	t.change(func() bool {
		t.replaceLocked(ids)
		return t.recountLocked(t.elapsed())
	})
	t.poke()
	return nil
}

// replaceLocked replaces the Endpoint list with ids; t.mu is held.
func (t *Tracker) replaceLocked(ids []string) {
	old := t.tab.Load().eps
	eps := make([]*endpoint, len(ids))
	j := 0
	for i, id := range ids {
		for j < len(old) && old[j].identity < id {
			old[j].removed.Store(true)
			j++
		}
		if j < len(old) && old[j].identity == id {
			eps[i] = old[j]
			j++
			continue
		}
		eps[i] = &endpoint{identity: id}
	}
	for ; j < len(old); j++ {
		old[j].removed.Store(true)
	}
	t.tab.Store(&table{eps: eps})
}

// Len returns the current Endpoint count.
func (t *Tracker) Len() int { return len(t.tab.Load().eps) }

// Index returns the position of identity in the current list.
func (t *Tracker) Index(identity string) (int, bool) {
	eps := t.tab.Load().eps
	lo, hi := 0, len(eps)
	for lo < hi {
		m := int(uint(lo+hi) >> 1)
		if eps[m].identity < identity {
			lo = m + 1
		} else {
			hi = m
		}
	}
	return lo, lo < len(eps) && eps[lo].identity == identity
}

// Healthy returns the Endpoints neither passively ejected nor actively
// unhealthy at now, and the Endpoint count.
func (t *Tracker) Healthy(now time.Time) (healthy, total int) {
	n := t.at(now)
	eps := t.tab.Load().eps
	for _, e := range eps {
		if !e.down(n) {
			healthy++
		}
	}
	return healthy, len(eps)
}

// Close stops the ejection expiry timer and detaches the Tracker from its
// Prober; a closed Tracker ejects nothing more. The Upstream layer closes
// it when no snapshot references the Upstream any more.
func (t *Tracker) Close() {
	defer t.poke()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
	if t.expiry != nil {
		t.expiry.Stop()
	}
}

func (t *Tracker) isClosed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.closed
}

// poke tells the attached Prober that Endpoints or the active policy
// changed.
func (t *Tracker) poke() {
	if f := t.notify.Load(); f != nil {
		(*f)()
	}
}

// recountLocked recomputes the healthy count, sets the healthy-Endpoint
// gauge and arms the expiry timer for the earliest ejection end; t.mu
// is held. It reports whether the count or total changed.
func (t *Tracker) recountLocked(now int64) (changed bool) {
	eps := t.tab.Load().eps
	var next int64
	healthy := 0
	for _, e := range eps {
		if u := e.ejectedUntil.Load(); u > now {
			if next == 0 || u < next {
				next = u
			}
			continue
		}
		if !e.unhealthy.Load() {
			healthy++
		}
	}
	total := len(eps)
	// The gauge counts the Endpoints eligible once Down ones are dropped:
	// with none healthy, panic mode makes every Endpoint eligible.
	eligible := healthy
	if eligible == 0 {
		eligible = total
	}
	if m := t.metrics.Load(); m != nil && m.HealthyEndpoints != nil {
		m.HealthyEndpoints.Set(int64(eligible))
	}
	t.armLocked(next)
	changed = healthy != t.healthy || total != t.total
	t.healthy, t.total = healthy, total
	return changed
}

// armLocked arms the expiry timer for at (0: none); t.mu is held.
func (t *Tracker) armLocked(at int64) {
	if t.closed || at == t.expiryAt {
		return
	}
	t.expiryAt = at
	if at == 0 {
		if t.expiry != nil {
			t.expiry.Stop()
		}
		return
	}
	due := t.base.Add(time.Duration(at))
	if t.expiry == nil {
		t.expiry = t.clk.AfterFuncAt(due, t.onExpiry)
		return
	}
	t.expiry.ResetAt(due)
}

// onExpiry runs when the earliest ejection ends, on the timer's goroutine.
func (t *Tracker) onExpiry() {
	defer goroutine.Catch(t.fault)
	t.change(func() bool {
		if t.closed {
			return false
		}
		t.expiryAt = -1 // force re-arming for the next ejection end
		return t.recountLocked(t.elapsed())
	})
}

// report calls OnHealthy after a change; the caller holds no Tracker
// lock. Deliveries are serialized by reportMu and read the count under
// t.mu, so when changes on different goroutines report out of order the
// last delivery still carries the latest state (the Upstream layer's
// upstream_panic reason never sticks); a repeated value is not delivered
// again.
func (t *Tracker) report(changed bool) {
	if !changed || t.onHealthy == nil {
		return
	}
	t.reportMu.Lock()
	defer t.reportMu.Unlock()
	t.mu.Lock()
	h, n := t.healthy, t.total
	t.mu.Unlock()
	if t.reported && h == t.lastHealthy && n == t.lastTotal {
		return
	}
	t.reported, t.lastHealthy, t.lastTotal = true, h, n
	t.onHealthy(h, n)
}

// View is the health state one attempt consults, indexed like the Endpoint
// list of the last SetEndpoints before it was taken, under the stall
// timeout of the policy current then. It is a small value; taking and
// reading it allocates nothing.
type View struct {
	t         *Tracker
	tab       *table
	now       int64
	stall     int64
	stallSkip bool
}

// View returns the state at now for one attempt's Endpoint selection.
func (t *Tracker) View(now time.Time) View {
	return View{
		t:         t,
		tab:       t.tab.Load(),
		now:       t.at(now),
		stall:     int64(t.passive.Load().StallTimeout),
		stallSkip: t.stalled.Load()*100 >= t.maxConns.Load()*StalledSharePercent,
	}
}

// Len returns the Endpoint count of the View.
func (v View) Len() int { return len(v.tab.eps) }

func (v View) ep(i int) *endpoint {
	if i < 0 || i >= len(v.tab.eps) {
		return nil
	}
	return v.tab.eps[i]
}

// Identity returns Endpoint i's identity ("" out of range).
func (v View) Identity(i int) string {
	if e := v.ep(i); e != nil {
		return e.identity
	}
	return ""
}

// Down reports whether Endpoint i is down: passively ejected or actively
// unhealthy.
func (v View) Down(i int) bool {
	e := v.ep(i)
	return e != nil && e.down(v.now)
}

// Suspect reports whether Endpoint i is suspect.
func (v View) Suspect(i int) bool {
	e := v.ep(i)
	return e != nil && e.suspect(v.now, v.stall)
}

// Avoid reports the health part of avoidance for Endpoint i: suspect, or
// holding a stalled attempt while stalled attempts hold
// StalledSharePercent of maxConnections. Selection skips such an Endpoint
// while another remains.
func (v View) Avoid(i int) bool {
	e := v.ep(i)
	if e == nil {
		return false
	}
	return e.suspect(v.now, v.stall) || v.stallSkip && e.stalled.Load() > 0
}

// Failures returns Endpoint i's attempts matching failureWhen in the last
// FailureWindow, the second term of its least-request load.
func (v View) Failures(i int) int64 {
	e := v.ep(i)
	if e == nil {
		return 0
	}
	return e.failures.sum(v.now)
}

// Begin starts tracking an attempt to Endpoint i of this View at now under
// the View's stall timeout (see Attempt). It reports false, and tracks
// nothing, when i is out of range.
func (v View) Begin(a *Attempt, i int, now time.Time) bool {
	e := v.ep(i)
	if e == nil {
		return false
	}
	a.begin(v.t, e, now, time.Duration(v.stall))
	return true
}

// EndpointStatus is one Endpoint's health for /debug/upstreams.
type EndpointStatus struct {
	Identity string
	// Healthy is the active-check verdict (true without active checks).
	Healthy bool
	// Ejected reports a passive ejection in force.
	Ejected bool
	// EjectedUntil is when the ejection ends: the reading passed to Status
	// plus the remaining ejection time, so a wall-clock step since the
	// Tracker started does not shift it (zero when not ejected).
	EjectedUntil time.Time
	// Ejections is the current (decayed) ejection count.
	Ejections int
	// ConsecutiveErrors is the current run of failures.
	ConsecutiveErrors int
	// Suspect reports whether the Endpoint is suspect: holding a stalled
	// attempt and no response headers for the current stall timeout.
	Suspect bool
	// Stalled counts the Endpoint's stalled attempts.
	Stalled int
	// Failures1s counts attempts matching failureWhen in the last second.
	Failures1s int64
}

// Status returns every Endpoint's health at now, in list order.
func (t *Tracker) Status(now time.Time) []EndpointStatus {
	n := t.at(now)
	pol := t.Passive()
	t.mu.Lock()
	defer t.mu.Unlock()
	eps := t.tab.Load().eps
	out := make([]EndpointStatus, len(eps))
	for i, e := range eps {
		s := EndpointStatus{
			Identity:          e.identity,
			Healthy:           !e.unhealthy.Load(),
			Ejections:         decayed(e, n, pol.EjectionTime),
			ConsecutiveErrors: int(e.consecutive.Load()),
			Suspect:           e.suspect(n, int64(pol.StallTimeout)),
			Stalled:           int(e.stalled.Load()),
			Failures1s:        e.failures.sum(n),
		}
		if u := e.ejectedUntil.Load(); u > n {
			s.Ejected = true
			s.EjectedUntil = now.Add(time.Duration(u - n)).UTC()
		}
		out[i] = s
	}
	return out
}
