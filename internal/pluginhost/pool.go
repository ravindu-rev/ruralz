// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// poolKey identifies a pool: Policies with equal digest, configured state
// (the rz_configure input, so a rotated secret configures a new pool) and
// limits share one. A filter of the proxy-wasm ABI also works between
// requests, in the name of its Policy, so its pool is that of one Policy and
// one Plugin; and it takes its root ID at its start, so another one is another
// pool.
type poolKey struct {
	digest  revision.Digest
	config  [32]byte
	pages   uint32
	timeout time.Duration
	// policy, plugin and rootID are "" for Plugin ABI v1.
	policy, plugin, rootID string
}

// pool is one configuration's instances on this Node
// (docs/architecture/05-wasm-plugin-system.md "Runtime" and "Default
// limits"): at most N instances, each reserving its whole memory limit
// from the Node cap; at most min(2 × GOMAXPROCS, N) computing; in a
// state.* pool a parked bound of N − R while guests wait on the State
// Store; idle kept at least max(1, 25% of busy) by the pool manager.
type pool struct {
	e   *Engine
	key poolKey
	d   *digestEntry
	rt  *runtimeEntry

	pages    uint32
	memBytes int64
	timeout  time.Duration
	phases   phase.Set
	// state marks a pool whose Plugin holds state.read or state.write.
	state bool
	n     int

	// config is the rz_configure input and keys the host-held keys its
	// handles name; configBinding is rz_configure's binding.
	config []byte
	keys   []*hostKey
	// secrets are the resolved secret values guest logs redact.
	secrets       [][]byte
	configBinding *binding

	// idle holds the idle instances; compute the free compute slots.
	idle    chan *instance
	compute chan struct{}

	mu sync.Mutex
	// total counts the live instances, busy those serving a call, parked
	// those waiting on the State Store.
	total, busy, parked int
	// computing is busy minus parked.
	computing int
	peaks     peakTracker
	// refs counts the Filters holding the pool; closed is set when the
	// last one released it.
	refs   int
	closed bool
	// capRefused marks a fill the Node cap or the share refused, so a
	// failed acquire is RZ-PLG-004; configFailed a background
	// instantiation or rz_configure failure (RZ-PLG-008).
	capRefused   bool
	configFailed bool
	// refill is the fault refill budget: refillPerSecond per second.
	refill     tokenBucket
	refillWait clock.Timer

	breaker *faultBreaker
	queued  atomic.Bool
	// holds is the pool's hold on its digest, under the Engine's mutex.
	holds bool
	// holders are the bindings of the Filters holding the pool, oldest
	// first, and uses what each of their Policies has of it, by its name.
	holders []*binding
	uses    map[string]*poolUse

	// pw is set for a pool of filters of the proxy-wasm ABI, whose calls take
	// neither idle nor compute.
	pw *pwPool
}

// poolUse is what one Policy has of a pool, which Policies of equal configuration
// share.
type poolUse struct {
	// holds counts the Filters of the Policy that hold the pool, and build is the
	// number of the last Build among them.
	holds int
	build int64
	// busy counts the instances that serve a call of the Policy. Their peaks go with
	// the Policy to the pool that takes the place of this one. A pool of filters, which
	// has one Policy, counts for it.
	busy  int
	peaks peakTracker
}

// tokenBucket is a refill budget on the Node clock.
type tokenBucket struct {
	tokens float64
	last   time.Time
}

// take takes one token at now, refilling refillPerSecond per second up to
// refillPerSecond; false when none is left, with the wait for one.
func (t *tokenBucket) take(now time.Time) (bool, time.Duration) {
	if t.last.IsZero() {
		t.tokens, t.last = refillPerSecond, now
	}
	if d := now.Sub(t.last); d > 0 {
		t.tokens = min(refillPerSecond, t.tokens+d.Seconds()*refillPerSecond)
		t.last = now
	}
	if t.tokens >= 1 {
		t.tokens--
		return true, 0
	}
	return false, time.Duration((1 - t.tokens) / refillPerSecond * float64(time.Second))
}

// peakTracker keeps per-second maxima of a count over the last minute.
type peakTracker struct {
	computing, busy [60]int
	second          int64
}

// note records the current counts at now.
func (t *peakTracker) note(now time.Time, computing, busy int) {
	s := now.Unix()
	if s != t.second {
		n := int64(len(t.busy))
		if s-t.second >= n || s < t.second {
			clear(t.computing[:])
			clear(t.busy[:])
		} else {
			for x := t.second + 1; x <= s; x++ {
				t.computing[x%n], t.busy[x%n] = 0, 0
			}
		}
		t.second = s
	}
	i := s % int64(len(t.busy))
	t.computing[i] = max(t.computing[i], computing)
	t.busy[i] = max(t.busy[i], busy)
}

// peak returns the 1-minute peaks.
func (t *peakTracker) peak() (computing, busy int) {
	for i := range t.busy {
		computing = max(computing, t.computing[i])
		busy = max(busy, t.busy[i])
	}
	return computing, busy
}

// lastBusy returns the peak busy count of the last n seconds, of which the
// current one, the last noted, is the first.
func (t *peakTracker) lastBusy(n int64) int {
	busy, size := 0, int64(len(t.busy))
	for i := range n {
		busy = max(busy, t.busy[(t.second+size-i)%size])
	}
	return busy
}

// note records the counts of now for the peaks of the last minute, and returns
// that time. Those of a pool of filters leave out the calls for which no request
// waits, as it never grows for them. Callers hold p.mu.
func (p *pool) note() time.Time {
	computing := p.computing
	if p.pw != nil {
		computing -= p.pw.own
	}
	now := p.e.clk.Now()
	p.peaks.note(now, computing, p.busy)
	return now
}

// bounds returns the pool's current bounds: R follows the 1-minute peak
// computing count.
func (p *pool) bounds() poolBounds {
	peak, _ := p.peaks.peak()
	return boundsOf(p.n, p.e.procs, peak, p.state)
}

// errAcquire are the acquire failures, carrying their codes.
var (
	errNoInstance  = errors.New("no idle instance within the wait")
	errCapRefused  = errors.New("no idle instance within the wait, and the pool manager was refused at the Node cap or the pool share")
	errBreakerOpen = errors.New("the pool's fault breaker is open")
	errPoolClosed  = errors.New("the pool is closed")
)

// acquire takes a compute slot and an idle instance for a call of the Policy of
// u, waiting at most 1 ms in all (RZ-PLG-005, RZ-PLG-004 after a refused fill).
func (p *pool) acquire(ctx context.Context, u *poolUse) (*instance, error) {
	var timer clock.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	expired := func() <-chan time.Time {
		if timer == nil {
			timer = p.e.clk.NewTimer(poolWait)
		}
		return timer.C()
	}
	select {
	case <-p.compute:
	default:
		p.wake()
		select {
		case <-p.compute:
		case <-expired():
			return nil, p.acquireError()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	var inst *instance
	select {
	case inst = <-p.idle:
	default:
		p.wake()
		select {
		case inst = <-p.idle:
		case <-expired():
			p.compute <- struct{}{}
			return nil, p.acquireError()
		case <-ctx.Done():
			p.compute <- struct{}{}
			return nil, ctx.Err()
		}
	}
	p.serves(inst, u)
	p.wake()
	return inst, nil
}

// serves counts a call of the Policy of u, which inst serves.
func (p *pool) serves(inst *instance, u *poolUse) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.busy++
	p.computing++
	inst.use = u
	u.busy++
	u.peaks.note(p.note(), 0, u.busy)
}

// acquireError returns the acquire failure: RZ-PLG-004 when the last fill
// was refused at the Node cap or the share, else RZ-PLG-005.
func (p *pool) acquireError() error {
	p.mu.Lock()
	refused := p.capRefused
	closed := p.closed
	p.mu.Unlock()
	switch {
	case closed:
		return errPoolClosed
	case refused:
		return errCapRefused
	default:
		return errNoInstance
	}
}

// served counts the end of the call that inst served.
func (p *pool) served(inst *instance) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.busy--
	p.computing--
	inst.use.busy--
	inst.use = nil
}

// release returns a healthy instance after its call: it is recycled after
// recycleAfter calls.
func (p *pool) release(ctx context.Context, inst *instance) {
	inst.calls++
	p.served(inst)
	p.compute <- struct{}{}
	if inst.calls >= recycleAfter {
		p.destroy(ctx, inst)
		p.wake()
		return
	}
	p.rest(ctx, inst)
}

// rest makes inst idle, or destroys it in a pool that closed: closing takes
// the mutex first, so it finds every instance that came to rest before.
func (p *pool) rest(ctx context.Context, inst *instance) {
	if p.pw != nil {
		p.pwEnter(ctx, inst.pw)
		return
	}
	p.mu.Lock()
	closed := p.closed
	if !closed {
		p.idle <- inst // never blocks: it takes the pool's N instances
	}
	p.mu.Unlock()
	if closed {
		p.destroy(ctx, inst)
	}
}

// discard destroys an instance after a fault or a call the request
// ended, and schedules its refill, rate-limited after a fault.
func (p *pool) discard(ctx context.Context, inst *instance, fault bool) {
	p.served(inst)
	p.compute <- struct{}{}
	p.destroy(ctx, inst)
	if fault {
		p.replaceFaulted()
		return
	}
	p.wake()
}

// replaceFaulted has the pool manager replace an instance that a fault cost,
// at once within the refill budget and else as soon as that allows it.
func (p *pool) replaceFaulted() {
	if p.mayRefill() {
		p.wake()
	}
}

// mayRefill takes the refill of one instance from the budget. When that has none, it is
// false, and the pool wakes as soon as it has one.
func (p *pool) mayRefill() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	ok, wait := p.refill.take(p.e.clk.Now())
	if !ok {
		p.wakeAfter(wait)
	}
	return ok
}

// wakeAfter wakes the pool once d has passed. One that waits for its wake
// already learns then from the pool manager what is left of d. Callers hold
// p.mu.
func (p *pool) wakeAfter(d time.Duration) {
	if p.refillWait != nil || p.closed {
		return
	}
	p.refillWait = p.e.clk.AfterFunc(d, func() {
		p.mu.Lock()
		p.refillWait = nil
		p.mu.Unlock()
		p.wake()
	})
}

// destroy closes an instance and returns its reservation.
func (p *pool) destroy(ctx context.Context, inst *instance) {
	inst.close(ctx)
	p.mu.Lock()
	p.total--
	p.mu.Unlock()
	p.e.unreserve(p.memBytes)
}

// park moves a computing call to the parked set within the parked bound
// N − R, freeing its compute slot; false when the bound is reached.
func (p *pool) park() bool {
	p.mu.Lock()
	b := p.bounds()
	if p.parked >= b.parked {
		p.mu.Unlock()
		return false
	}
	p.parked++
	p.computing--
	p.mu.Unlock()
	p.compute <- struct{}{}
	return true
}

// unpark returns a parked call to computing, waiting for a compute slot.
func (p *pool) unpark() {
	<-p.compute
	p.mu.Lock()
	defer p.mu.Unlock()
	p.parked--
	p.computing++
	p.note()
}

// wake queues the pool for the pool manager, once.
func (p *pool) wake() {
	if p.queued.CompareAndSwap(false, true) {
		select {
		case p.e.work <- p:
		default:
			p.queued.Store(false)
		}
	}
}

// idleTarget returns the instances the pool keeps idle: max(1, 25% of
// busy).
func idleTarget(busy int) int { return max(1, ceilDiv(busy*idlePercent, 100)) }

// wants returns how many instances the pool is to hold for what it serves.
// Callers hold p.mu.
func (p *pool) wants() int { return min(p.busy+idleTarget(p.busy), p.n) }

// count counts one more instance and reserves its memory, up to share percent of
// the Node cap, or does neither. Callers hold e.mu and p.mu since they looked at
// what the pool lacks: so no worker of the pool manager ever finds an instance
// counted that then gets no memory, and memory that comes free finds the pool
// refused (refusedPools).
func (p *pool) count(share int64) bool {
	if !p.e.reserve(p.memBytes, share) {
		return false
	}
	p.total++
	return true
}

// lacks counts one more instance, for the caller to start, when the pool holds
// fewer than it wants and the Node cap has room for one.
func (p *pool) lacks() bool {
	p.e.mu.Lock()
	defer p.e.mu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.total >= p.wants() {
		return false
	}
	p.capRefused = !p.count(100)
	return !p.capRefused
}

// fill creates instances until idle reaches its target, within N and the
// Node cap; a fault refill takes the refill budget, and a failure marks
// the pool degraded (RZ-PLG-008). It holds the digest, so a pool that
// closes meanwhile leaves the runtime open until the fill ended.
func (p *pool) fill(ctx context.Context) {
	p.queued.Store(false)
	if !p.e.hold(p.d) {
		return
	}
	defer p.e.drop(ctx, p.d)
	if p.pw != nil {
		p.pwTend(ctx)
		p.pwFill(ctx)
		return
	}
	for p.lacks() {
		inst, err := p.startInstance(ctx)
		if err != nil {
			p.e.unreserve(p.memBytes)
			p.mu.Lock()
			p.total--
			p.configFailed = true
			closed := p.closed
			p.mu.Unlock()
			if !closed && ctx.Err() == nil { // Else nobody waits for the instance any more.
				p.failed(ctx, err)
			}
			return
		}
		p.mu.Lock()
		wasFailed := p.configFailed
		p.configFailed = false
		p.mu.Unlock()
		if wasFailed {
			p.e.poolHealthChanged()
		}
		p.rest(ctx, inst)
	}
}

// failed records a background instantiation or rz_configure failure:
// RZ-PLG-008 counted on every Policy of the pool, logged, and the pool
// degraded until an instance succeeds.
func (p *pool) failed(ctx context.Context, err error) {
	p.mu.Lock()
	holders := slices.Clone(p.holders)
	p.mu.Unlock()
	counted := map[string]bool{}
	for _, b := range slices.Backward(holders) {
		if !counted[b.policy] {
			counted[b.policy] = true
			b.tel.failure(0, CodeBackground)
		}
	}
	level, attrs := slog.LevelWarn, []any{catalog.KeyPolicy, p.configurer().policy, catalog.KeyCode, CodeBackground}
	if fault := faultlog.Of(err); fault != nil {
		// Its value could hold a part of the config, such as a secret.
		level, attrs = slog.LevelError, append(attrs, fault...)
	} else {
		attrs = append(attrs, catalog.KeyError, err.Error())
	}
	p.e.log.Log(ctx, level, "plugin instantiation failed", attrs...)
	p.e.poolHealthChanged()
}

// degraded reports a pool whose fault breaker is open or whose last
// background instantiation failed (plugin_pool_degraded).
func (p *pool) degraded() bool {
	p.mu.Lock()
	failed := p.configFailed
	p.mu.Unlock()
	return failed || p.breaker.open()
}

// warm creates instances now, before the snapshot publishes, until the pool
// holds want of them, reserving within the swap headroom; it stops at the
// first instance the cap refuses, and returns how many it made. A failure is
// returned as is: a config rejection deterministic, a timeout transient.
func (p *pool) warm(ctx context.Context, want int) (int, error) {
	more := func() bool {
		p.e.mu.Lock()
		defer p.e.mu.Unlock()
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.total < min(want, p.n) && p.count(100+swapHeadroom)
	}
	made := 0
	for more() {
		inst, err := p.newInstance(ctx)
		if err != nil {
			p.e.unreserve(p.memBytes)
			p.mu.Lock()
			p.total--
			p.mu.Unlock()
			return made, err
		}
		p.rest(ctx, inst)
		made++
	}
	return made, nil
}

// shrink closes one idle instance of a pool that holds more than keep; false
// when it holds no more, or none is idle.
func (p *pool) shrink(ctx context.Context, keep int) bool {
	if p.pw != nil {
		return p.pwShrink(ctx, keep)
	}
	p.mu.Lock()
	more := p.total > keep
	p.mu.Unlock()
	if !more {
		return false
	}
	select {
	case inst := <-p.idle:
		p.destroy(ctx, inst)
		return true
	default:
		return false
	}
}

// closeInstances closes the pool: its idle instances now, a busy one when
// its call returns, and one of a filter that starts at once.
func (p *pool) closeInstances(ctx context.Context) {
	p.mu.Lock()
	p.closed = true
	if p.refillWait != nil {
		p.refillWait.Stop()
		p.refillWait = nil
	}
	p.mu.Unlock()
	if p.pw != nil {
		p.e.endStarts(p)
		p.pwClose(ctx)
		return
	}
	for {
		select {
		case inst := <-p.idle:
			p.destroy(ctx, inst)
		default:
			return
		}
	}
}

// callResult is the outcome of one Phase call as the Filter applies it.
type callResult struct {
	result int32
	code   string
	err    error
	// resp is the generated response of RESPOND, and of a filter that answers
	// the request.
	resp *filter.Response
}

// invoke runs one Phase call: the fault breaker, an instance within the
// wait, the call under its timer, the result's classification and the
// instance's release. Every failure counts by its code, a call that never
// reached the guest included; only a call its request ended does not.
func (p *pool) invoke(ctx context.Context, b *binding, x filter.Exchange, ph phase.Phase, req *perRequest) callResult {
	s := x.Stripe()
	t0 := p.e.clk.Now()
	ok, probe := p.breaker.allow()
	if !ok {
		b.tel.failure(s, CodeBreakerOpen)
		return callResult{code: CodeBreakerOpen, err: errBreakerOpen}
	}
	inst, err := p.acquire(ctx, b.use)
	over := err != nil
	defer func() {
		if !over { // A fault of the Node: the next call gets another instance.
			p.discard(ctx, inst, false)
		}
	}()
	b.tel.wait(s, p.e.clk.Since(t0))
	if err != nil {
		code := CodeNoInstance
		if errors.Is(err, errCapRefused) {
			code = CodeCapRefused
		}
		if ctx.Err() == nil {
			b.tel.failure(s, code)
		}
		return callResult{code: code, err: err}
	}
	fn := inst.phases[ph]
	if fn == nil {
		over = true
		p.release(ctx, inst)
		b.tel.failure(s, CodeInvalidResult)
		return callResult{code: CodeInvalidResult, err: fmt.Errorf("the guest exports no %s", phaseExport(ph))}
	}
	cctx, cancel := context.WithCancel(ctx)
	c := &call{e: p.e, b: b, x: x, ph: ph, req: req, reqCtx: ctx, inst: inst}
	inst.mem.takeRefused()
	c.timer = startTimer(p.e.clk, p.timeout, cancel)
	g0 := p.e.clk.Now()
	res, callErr := fn.Call(context.WithValue(cctx, callKey{}, c))
	g1 := p.e.clk.Now()
	c.timer.stop()
	cancel()
	var r int32
	if callErr == nil && len(res) > 0 {
		r = int32(uint32(res[0])) //nolint:gosec // G115: an i32 result is its low 32 bits.
	}
	o := c.classify(r, callErr, inst.mem.takeRefused())
	if !o.discard {
		p.breaker.record(o.fault, probe)
	}
	over = true
	switch {
	case o.fault || o.discard || inst.mod.IsClosed():
		p.discard(ctx, inst, o.fault)
	default:
		p.release(ctx, inst)
	}
	t1 := p.e.clk.Now()
	b.tel.call(s, ph, t1.Sub(t0), t1.Sub(t0)-g1.Sub(g0))
	if o.code != "" && !o.discard {
		b.tel.failure(s, o.code)
	}
	cr := callResult{result: o.result, code: o.code, err: o.err}
	if o.code == "" && o.result == resultRespond {
		cr.resp = c.response()
	} else {
		c.unsend()
	}
	return cr
}
