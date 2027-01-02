// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"container/heap"
	"container/list"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/proxywasm"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// pwPool is what the pool of a filter has beside what every pool has
// (docs/architecture/05-wasm-plugin-system.md "proxy-wasm adapter", Instances and
// requests). A filter keeps what it knows of a request in its own memory, so every
// call of a request goes to the instance that had the first one. The pool gives out
// run tokens instead of instances: one call at a time has that of an instance, and a
// compute slot with it.
type pwPool struct {
	version proxywasm.Version
	// shared is the data that the Plugin shares on the Node, and metrics are those
	// that the instances of this pool define.
	shared  *pwShared
	metrics proxywasm.Metrics

	// The mutex of the pool guards the rest.

	// all are the instances in service, and made counts those that there were. live
	// counts the instances that are not closed yet: as long as there is one, the pool
	// holds its digest, and with that the runtime.
	all        map[*pwInstance]struct{}
	made, live int
	// slots are the free compute slots, below 0 while a pool that closes ends its
	// instances.
	slots int
	// open are the instances that can take a new request at once, that with the
	// fewest requests first.
	open pwOpen
	// turn are the instances without a call for which one waits: what it lacks is a
	// compute slot.
	turn list.List
	// fresh are the first calls of requests that wait for any instance.
	fresh list.List
	// care are the instances that the pool manager has to do something for.
	care map[*pwInstance]struct{}
	// draining is the instance that takes no new request since another is to take
	// its place, one at a time.
	draining *pwInstance
	// own counts the calls for which no request waits, and late is set when a call
	// of a request has waited for its instance for longer than poolWait, for which the
	// pool manager adds one.
	own  int
	late bool
	// starting counts the instances that start beside the requests, still closes once
	// there is none any more, and notBefore is when the next one may after one that
	// failed.
	starting  int
	still     chan struct{}
	notBefore time.Time
	// replaced is set once the Policy has another pool, whose snapshot serves, until a
	// request comes to this one that has no instance yet.
	replaced bool

	// failing is set once a tick failed, until one succeeds: the first failure is
	// logged.
	failing atomic.Bool
}

// pwShared is what the instances of a Plugin's artifact share on the Node, whatever
// pool they are in. The Engine keeps it as long as one of these pools lives.
type pwShared struct {
	data proxywasm.SharedData
	// full is set once a write found no room, which is logged once.
	full atomic.Bool
	// starting counts the instances that start now, under the mutex of the turns.
	starting int
	// refs counts the pools, under the mutex of the Engine.
	refs int
}

// sharedKey names shared data: another Plugin never reaches it, and neither does
// another version of the Plugin, which may keep something else under a key.
type sharedKey struct {
	plugin string
	digest revision.Digest
}

// newPWPool returns what a pool of filters of version v has, with slots compute
// slots.
func newPWPool(v proxywasm.Version, shared *pwShared, slots int) *pwPool {
	return &pwPool{
		version: v, shared: shared, all: map[*pwInstance]struct{}{}, care: map[*pwInstance]struct{}{}, slots: slots,
	}
}

// pwOpen is a heap of instances by the number of their requests, and the oldest
// first among equals.
type pwOpen []*pwInstance

func (h pwOpen) Len() int { return len(h) }

func (h pwOpen) Less(i, j int) bool {
	if h[i].pinned != h[j].pinned {
		return h[i].pinned < h[j].pinned
	}
	return h[i].number < h[j].number
}

func (h pwOpen) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].place, h[j].place = i, j
}

// Push implements heap.Interface.
func (h *pwOpen) Push(x any) {
	pi, _ := x.(*pwInstance)
	pi.place = len(*h)
	*h = append(*h, pi)
}

// Pop implements heap.Interface.
func (h *pwOpen) Pop() any {
	old := *h
	pi := old[len(old)-1]
	old[len(old)-1] = nil
	*h = old[:len(old)-1]
	pi.place = -1
	return pi
}

// pwKind tells the calls into a filter apart by who waits for them.
type pwKind uint8

const (
	// pwFirst is the first call of a request, which takes any instance.
	pwFirst pwKind = iota
	// pwLater is another call of a request.
	pwLater
	// pwOwn is a call for which no request waits: a tick, or the last callbacks of a
	// context.
	pwOwn
)

// pwWait is a call that waits for the run token of an instance.
type pwWait struct {
	got  chan *pwInstance
	kind pwKind
	// at is its place in queue, nil once it has left that.
	at    *list.Element
	queue *list.List
}

// The failures of a request that has a context in an instance.
var (
	errInstanceBusy     = errors.New("the instance that has the request's context did not get to the call within limits.timeout")
	errInstanceReplaced = errors.New("the instance that had the request's context was replaced: the request took longer than an instance waits for its last ones")
	errInstanceLate     = errors.New("the call ended at its deadline, which closes the instance")
	errInstanceFault    = errors.New("a fault of the Node in another call ended the instance that had the request's context")
	errPauseEndless     = errors.New("the filter paused the request, and nothing can end that: it has no timer, and no callback for a body follows in this Plugin's spec.phases")
	errPauseAbandoned   = errors.New("the filter paused the request and then stopped the timer by which it could go on with it")
	errPauseOver        = errors.New("the filter paused the request for longer than it lasts")
)

// The functions below whose comment says so are called with the mutex of the pool.

// pwPlace puts pi where its state belongs, among the instances that can take a new
// request or those whose calls wait for a slot, and out of both otherwise. Callers hold
// p.mu.
func (p *pool) pwPlace(pi *pwInstance) {
	w := p.pw
	free, waits := !pi.gone && !pi.running, pi.waits.Len() > 0
	switch turn := free && waits; {
	case turn && pi.turn == nil:
		pi.turn = w.turn.PushBack(pi)
	case !turn && pi.turn != nil:
		w.turn.Remove(pi.turn)
		pi.turn = nil
	}
	switch open := free && !waits && !pi.draining && !p.closed && pi.pinned < contextsPerInstance; {
	case open && pi.place < 0:
		heap.Push(&w.open, pi)
	case open:
		heap.Fix(&w.open, pi.place)
	case pi.place >= 0:
		heap.Remove(&w.open, pi.place)
	}
}

// pwTake gives the run token of pi and a compute slot to a call. A request belongs to
// pi from its first call on, and only such a call wants more instances. Callers hold
// p.mu, and pi has no call.
func (p *pool) pwTake(pi *pwInstance, kind pwKind) {
	pi.running, pi.own = true, kind == pwOwn
	p.pw.slots--
	p.computing++
	switch kind {
	case pwFirst:
		if pi.pinned++; pi.pinned == 1 {
			p.busy++
		}
		if p.total < p.wants() {
			p.wake()
		}
	case pwOwn:
		p.pw.own++
	default:
	}
	p.note()
	p.pwPlace(pi)
}

// pwGiveBack takes back what pwTake gave the call on pi. Callers hold p.mu.
func (p *pool) pwGiveBack(pi *pwInstance) {
	p.pw.slots++
	p.computing--
	if pi.own {
		p.pw.own--
	}
	pi.running, pi.own = false, false
}

// pwNeeds returns how many instances the calls of requests need: as many as served one
// at a time within the last minute, or as can take no more requests when those are
// more, and some idle ones. When such a call came too late for its instance it is one
// more than there are, unless one starts already. Callers hold p.mu.
func (p *pool) pwNeeds() int {
	p.note()
	n, _ := p.peaks.peak()
	full := 0
	for pi := range p.pw.all {
		if pi.pinned >= contextsPerInstance {
			full++
		}
	}
	n = max(n, full)
	n += idleTarget(n)
	if p.pw.late && p.pw.starting == 0 {
		n = max(n, p.total+1)
	}
	return min(n, p.n)
}

// pwGrant gives the free compute slots to the calls that wait: first to those whose
// request has its instance already, and then to new requests. Callers hold p.mu.
func (p *pool) pwGrant() {
	w := p.pw
	for w.slots > 0 {
		var pi *pwInstance
		queue := &w.fresh
		switch {
		case w.turn.Len() > 0:
			pi, _ = w.turn.Front().Value.(*pwInstance)
			queue = &pi.waits
		case w.fresh.Len() > 0 && len(w.open) > 0:
			pi = w.open[0]
		default:
			return
		}
		next, _ := queue.Remove(queue.Front()).(*pwWait)
		next.at = nil
		p.pwTake(pi, next.kind)
		next.got <- pi
	}
}

// pwUnpin takes n requests from pi, whose contexts the filter has forgotten. Callers
// hold p.mu.
func (p *pool) pwUnpin(pi *pwInstance, n int) {
	if n == 0 || pi.pinned == 0 {
		return
	}
	if pi.pinned -= n; pi.pinned == 0 {
		p.busy--
	}
}

// spent reports that pi, which makes room for a new instance, has no request any more
// that needs it, or has waited too long for that. Callers hold the mutex of the pool.
func (pi *pwInstance) spent() bool {
	return pi.draining && (pi.overdue || pi.pinned == len(pi.ended))
}

// pwAge looks at pi after a call: an instance that has served recycleAfter calls makes
// room for a new one. It takes no new request from then on and goes as soon as no request
// has a context there, after drainTimeout at the latest. Since a new one may take long to
// start, this is for one instance at a time, and for none that is the only one in service.
// Callers hold p.mu.
func (p *pool) pwAge(pi *pwInstance) {
	w := p.pw
	if pi.inst.calls >= recycleAfter && w.draining == nil && len(w.all) > 1 {
		pi.draining, w.draining = true, pi
		var drain clock.Timer
		drain = p.e.clk.AfterFunc(drainTimeout, func() {
			defer goroutine.Catch(p.e.filters.Fail)
			p.mu.Lock()
			if pi.drain == drain {
				pi.overdue = true
				w.care[pi] = struct{}{}
			}
			p.mu.Unlock()
			p.wake()
		})
		pi.drain = drain
	}
	if pi.spent() {
		w.care[pi] = struct{}{}
	}
}

// pwStay ends that pi makes room for a new instance. Callers hold p.mu.
func (p *pool) pwStay(pi *pwInstance) {
	pi.drain.Stop()
	pi.draining, pi.overdue, pi.drain, p.pw.draining = false, false, nil, nil
}

// pwLeave takes pi out of service: its requests get code and err from then on, and so
// do the calls that wait for it. An instance that made room for a new one takes requests
// again when it is now the only one. Callers hold p.mu.
func (p *pool) pwLeave(pi *pwInstance, code string, err error) {
	if pi.gone {
		return
	}
	w := p.pw
	pi.gone, pi.lostCode, pi.lostErr = true, code, err
	close(pi.lost)
	delete(w.all, pi)
	delete(w.care, pi)
	if o := w.draining; o != nil && (o == pi || len(w.all) == 1) {
		p.pwStay(o)
		p.pwPlace(o)
	}
	for pi.waits.Len() > 0 {
		if wait, ok := pi.waits.Remove(pi.waits.Front()).(*pwWait); ok {
			wait.at = nil
		}
	}
	p.pwUnpin(pi, pi.pinned)
	pi.ended = nil
	p.pwPlace(pi)
}

// pwEnter puts a new instance into service, or closes it in a pool that closed
// meanwhile.
func (p *pool) pwEnter(ctx context.Context, pi *pwInstance) {
	if !p.pwAdd(pi) {
		p.destroy(ctx, pi.inst)
		return
	}
	p.pwStartTicks(ctx, pi)
}

// pwAdd counts pi among the instances in service; false in a pool that closed.
func (p *pool) pwAdd(pi *pwInstance) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	w := p.pw
	w.live++
	w.made++
	pi.number = w.made
	w.all[pi] = struct{}{}
	p.pwPlace(pi)
	p.pwGrant()
	return true
}

// pwAcquire gives a call the run token of an instance and a compute slot: of pi, or,
// for the first call of a request, with pi nil, of the instance that the request then
// belongs to. Until then the call is parked: it has no slot, and its own deadline has
// not begun. code is that of the failure.
func (p *pool) pwAcquire(ctx context.Context, pi *pwInstance, kind pwKind) (got *pwInstance, code string, err error) {
	got, w, gone := p.pwAsk(pi, kind)
	switch {
	case got != nil:
		return got, "", nil
	case gone:
		return nil, pi.lostCode, pi.lostErr
	}
	first, lost := kind == pwFirst, (<-chan struct{})(nil)
	if first {
		p.wake()
	} else {
		lost = pi.lost
	}
	if got, err = p.pwAwait(ctx, w, lost); got != nil {
		return got, "", nil
	}
	gone, granted := p.pwGiveUp(pi, w)
	switch {
	case gone:
		return nil, pi.lostCode, pi.lostErr
	case granted:
		return <-w.got, "", nil // It came while the wait ended: the call runs.
	case err != nil:
		return nil, CodeNoInstance, err
	case !first:
		return nil, CodeNoInstance, errInstanceBusy
	}
	if err = p.acquireError(); errors.Is(err, errCapRefused) {
		return nil, CodeCapRefused, err
	}
	return nil, CodeNoInstance, p.pwComing(err)
}

// pwAsk gives a call at once what pwAcquire is to get it, when that is free. Otherwise it
// is gone with the instance that it is for, or w waits in the queue.
func (p *pool) pwAsk(pi *pwInstance, kind pwKind) (got *pwInstance, w *pwWait, gone bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	queue := &p.pw.fresh
	if kind == pwFirst {
		p.pw.replaced = false
		if p.pw.slots > 0 && len(p.pw.open) > 0 {
			pi = p.pw.open[0]
			p.pwTake(pi, kind)
			return pi, nil, false
		}
	} else {
		if pi.gone {
			return nil, nil, true
		}
		if p.pw.slots > 0 && !pi.running && pi.waits.Len() == 0 {
			p.pwTake(pi, kind)
			return pi, nil, false
		}
		queue = &pi.waits
	}
	w = &pwWait{got: make(chan *pwInstance, 1), kind: kind, queue: queue}
	w.at = queue.PushBack(w)
	if kind != pwFirst {
		p.pwPlace(pi)
	}
	return nil, w, false
}

// pwGiveUp ends the wait of w, which got nothing until now. It says whether the instance
// that the call is for, pi, is gone, and whether the call was granted one meanwhile.
func (p *pool) pwGiveUp(pi *pwInstance, w *pwWait) (gone, granted bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	first := w.kind == pwFirst
	gone, granted = !first && pi.gone, w.at == nil
	if !granted {
		w.queue.Remove(w.at)
		w.at = nil
		if !first {
			p.pwPlace(pi)
		}
	}
	return gone, granted
}

// pwAwait waits until w gets its instance, and returns none when the wait ends before
// that: with the instance that it is for (lost), with the request (err), or by its time.
// The first call of a request waits for poolWait, as every Phase call of Plugin ABI v1
// does. Another one waits for limits.timeout, in which the call that it finds on its
// instance has to end, and one that no request waits for as long as ctx lasts. A request
// that waits for longer than poolWait asks for one more instance, which takes the next
// requests in the place of this one.
func (p *pool) pwAwait(ctx context.Context, w *pwWait, lost <-chan struct{}) (*pwInstance, error) {
	began, limit := p.e.clk.Now(), poolWait
	if w.kind == pwLater {
		limit = p.timeout
	}
	var timer clock.Timer
	var due <-chan time.Time
	if w.kind != pwOwn {
		timer = p.e.clk.NewTimer(min(limit, poolWait))
		defer timer.Stop()
		due = timer.C()
	}
	for asked := false; ; asked = true {
		select {
		case got := <-w.got:
			return got, nil
		case <-due:
			if !asked {
				p.mu.Lock()
				p.pw.late = true
				p.mu.Unlock()
				p.wake()
			}
			if asked || limit <= poolWait {
				return nil, nil
			}
			timer.ResetAt(began.Add(limit))
		case <-lost:
			return nil, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// pwGuard is deferred by whoever has the run token of pi, for the time until over is set.
// A panic of the host in that time ends the instance, and nobody waits for the token.
func (p *pool) pwGuard(ctx context.Context, pi *pwInstance, over *bool) {
	if !*over {
		p.pwLose(ctx, pi, CodeTrap, errInstanceFault)
	}
}

// pwRun calls the filter by f, for c and on pi, whose run token the caller has. The
// call has the time of limits.timeout and goes to its end whatever becomes of its
// request, since other requests have contexts in the same instance. The fault breaker
// counts it, as a probe or not. took is the time in the filter.
func (p *pool) pwRun(ctx context.Context, pi *pwInstance, c *call, probe bool, f func(ctx context.Context) (int32, error)) (o outcome, took time.Duration) {
	cctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	pi.inst.mem.takeRefused()
	c.timer = startTimer(p.e.clk, p.timeout, cancel)
	start := p.e.clk.Now()
	action, err := f(context.WithValue(cctx, callKey{}, c))
	took = p.e.clk.Now().Sub(start)
	c.timer.stop()
	c.endLines(ctx)
	c.act(ctx, c.pw.own) // gives back the request of another context
	if err == nil {
		pi.abandon()
	}
	o = c.filterOutcome(action, err, pi.inst.mem.takeRefused())
	p.breaker.record(o.fault, probe)
	return o, took
}

// filterOutcome classifies a call into a filter that returned err or an action, as
// classify does a call of Plugin ABI v1. A trap behind a sticky error is what an SDK
// makes of an answer that it does not know, so it keeps the code of that error, and is
// a fault all the same.
func (c *call) filterOutcome(action int32, err error, refused bool) outcome {
	misuse := outcome{code: CodeMisuse, err: errors.New(c.stickyWhy)}
	if err == nil {
		if c.sticky != 0 {
			return misuse
		}
		return outcome{result: action}
	}
	o := c.trapped(err, refused)
	if o.code == CodeTrap && c.sticky != 0 {
		misuse.fault = true
		return misuse
	}
	return o
}

// pwSettle ends a call with the outcome o: it takes back the run token, and the
// instance out of service when that did not survive the call. forgotten are the
// requests that the filter has forgotten in it. It reports whether the instance goes
// on.
func (p *pool) pwSettle(ctx context.Context, pi *pwInstance, o outcome, forgotten int) bool {
	switch {
	case o.fault:
		code := o.code
		if code == CodeMisuse {
			code = CodeTrap
		}
		p.pwLose(ctx, pi, code, fmt.Errorf("another call ended the instance that had the request's context: %w", o.err))
		return false
	case pi.inst.mod.IsClosed():
		p.pwLose(ctx, pi, CodeDeadline, errInstanceLate)
		return false
	default:
		p.pwRelease(ctx, pi, forgotten)
		return true
	}
}

// pwRelease takes back the run token of a healthy instance and gives it on. In a pool
// that closed meanwhile the instance ends.
func (p *pool) pwRelease(ctx context.Context, pi *pwInstance, forgotten int) {
	closed, ended, care := p.pwGiveOn(pi, forgotten)
	if closed {
		p.pwFarewell(ctx, pi, ended)
		return
	}
	if care {
		p.wake()
	}
	p.pwStartTicks(ctx, pi)
}

// pwGiveOn gives the run token of pi on after a call in which the filter has forgotten
// that many requests. In a pool that is closed it retires pi, whose requests that are over
// are ended. care says that the pool manager has something to do.
func (p *pool) pwGiveOn(pi *pwInstance, forgotten int) (closed bool, ended []*pwContext, care bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pi.inst.calls++
	p.pwUnpin(pi, forgotten)
	if p.closed {
		return true, p.pwRetire(pi, errPoolClosed), false
	}
	p.pwGiveBack(pi)
	p.pwAge(pi)
	p.pwPlace(pi)
	p.pwGrant()
	return false, nil, len(p.pw.care) > 0
}

// pwLose closes an instance that did not survive a call, whose run token the caller
// has. Every request with a context there gets code and err.
func (p *pool) pwLose(ctx context.Context, pi *pwInstance, code string, err error) {
	func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.pwLeave(pi, code, err)
	}()
	p.pwClosed(ctx, pi)
	p.replaceFaulted()
}

// pwRetire takes an instance in good health out of service, whose run token the caller
// has. A request that still has a context there loses it with err (RZ-PLG-005). ended are
// those of the requests that are over, for the pwFarewell that has to follow. Callers
// hold p.mu.
func (p *pool) pwRetire(pi *pwInstance, err error) (ended []*pwContext) {
	ended = pi.ended
	p.pwLeave(pi, CodeNoInstance, err)
	return ended
}

// pwFarewell closes an instance that pwRetire took out of service: the filter gets its
// last callbacks before, for the requests that are over and for its root context.
func (p *pool) pwFarewell(ctx context.Context, pi *pwInstance, ended []*pwContext) {
	ctx = withoutRequest(ctx)
	defer p.pwClosed(ctx, pi)
	b := p.configurer()
	c := p.newFilterCall(ctx, pi, b, nil, nil, 0)
	o, _ := p.pwRun(ctx, pi, c, false, func(ctx context.Context) (int32, error) { return 0, pi.end(ctx, c, ended) })
	if o.code != "" {
		b.tel.failure(0, o.code)
	}
}

// pwClosed closes an instance that has left the pool and takes back its run token. The
// last one of a pool that is closed ends the hold of the pool on its digest.
func (p *pool) pwClosed(ctx context.Context, pi *pwInstance) {
	pi.inst.close(ctx)
	last := p.pwGone(pi)
	p.e.unreserve(p.memBytes)
	if last {
		p.e.letGo(ctx, p)
	}
}

// pwGone takes back the run token of an instance that is closed, and reports whether it
// was the last one of a pool that is closed.
func (p *pool) pwGone(pi *pwInstance) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pwGiveBack(pi)
	p.total--
	p.pw.live--
	p.pwGrant()
	return p.closed && p.pw.live == 0
}

// pwLive reports whether an instance of the pool is not closed yet.
func (p *pool) pwLive() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pw.live > 0
}

// pwRequest is what a pwFilter knows of a request between its Phases, and of one
// attempt at Upstream scope.
type pwRequest struct {
	// pc is its context, nil before the first call and after the last one.
	pc *pwContext
	// out is set once the request has no context and gets none any more: it got no
	// instance for its first call, or lost it later. That failed one Phase, and the
	// filter has no part in the others.
	out bool
	// over is set when the headers callback of an Upstream's response said that no body
	// follows.
	over bool
}

// pwInvoke runs cb, the callback of Phase ph, for the request of x. A filter whose
// pause holds the request has to go on with it from its timer, for which the request
// waits without an instance and for as long as it lasts itself; without a timer nothing
// could end the pause, and the filter could not decide (RZ-PLG-011). Every failure
// counts by its code, but for a wait that the request ended.
func (p *pool) pwInvoke(ctx context.Context, b *binding, x filter.Exchange, ph phase.Phase, req *pwRequest, cb pwCallback) callResult {
	s, t0, pc := x.Stripe(), p.e.clk.Now(), req.pc
	if pc == nil {
		p.pwServes(ctx, b)
		ok, probe := p.breaker.allow()
		if !ok {
			req.out = true
			b.tel.failure(s, CodeBreakerOpen)
			return callResult{code: CodeBreakerOpen, err: errBreakerOpen}
		}
		pc = &pwContext{b: b, probe: probe, wake: make(chan struct{}, 1)}
	}
	kind := pwLater
	if pc.pi == nil {
		kind = pwFirst
	}
	pi, code, err := p.pwAcquire(ctx, pc.pi, kind)
	over := err != nil
	defer p.pwGuard(ctx, pi, &over)
	b.tel.wait(s, p.e.clk.Since(t0))
	if err != nil {
		if pc.pi == nil || pc.pi.isLost() {
			req.pc, req.out = nil, true
		}
		if ctx.Err() == nil {
			b.tel.failure(s, code)
		}
		return callResult{code: code, err: err}
	}
	pc.pi, req.pc = pi, pc
	pc.resumed = false
	c := p.newFilterCall(ctx, pi, b, pc, x, ph)
	o, took := p.pwRun(ctx, pi, c, pc.probe, func(ctx context.Context) (int32, error) {
		if err := pi.adopt(ctx, c, pc); err != nil {
			return 0, err
		}
		return pi.callback(ctx, c, pc, ph, cb.size, cb.last)
	})
	paused := cb.holds && o.code == "" && o.result != proxywasm.ActionContinue && !pc.resumed && pc.sent == nil
	switch {
	case !paused:
	case pi.period.Load() > 0:
		pc.lend(x, ph)
	default:
		paused, o.code, o.err = false, CodeUndecided, errPauseEndless
	}
	forgotten := 0
	if ph == phase.OnLog {
		forgotten = 1
	}
	over = true
	if !p.pwSettle(ctx, pi, o, forgotten) {
		req.pc, req.out = nil, true
	} else if forgotten > 0 {
		req.pc = nil
	}
	total := p.e.clk.Since(t0)
	b.tel.call(s, ph, total, total-took)
	counts := true
	if paused {
		if o.code, o.err = pc.await(ctx); o.code != "" {
			counts = !errors.Is(context.Cause(ctx), context.Canceled)
			if pi.isLost() {
				req.pc, req.out = nil, true
			}
		}
	}
	resp, held := pc.answer()
	if o.code == "" {
		return callResult{resp: resp}
	}
	if resp != nil {
		x.Release(held)
	}
	if counts {
		b.tel.failure(s, o.code)
	}
	return callResult{code: o.code, err: o.err}
}

// isLost reports whether the instance has left its pool.
func (pi *pwInstance) isLost() bool {
	select {
	case <-pi.lost:
		return true
	default:
		return false
	}
}

// await waits until the filter goes on with the request of pc, which the caller lent,
// or answers it. Any other end of the wait has a code: the request is over, the
// instance is lost, or the timer stopped.
func (pc *pwContext) await(ctx context.Context) (code string, err error) {
	select {
	case <-pc.wake:
	case <-pc.pi.lost:
	case <-ctx.Done():
	}
	pc.mu.Lock()
	defer pc.mu.Unlock()
	pc.waiting, pc.x = false, nil
	switch {
	case pc.resumed || pc.sent != nil:
		return "", nil
	case pc.abandoned:
		return CodeUndecided, errPauseAbandoned
	case pc.pi.isLost():
		return pc.pi.lostCode, pc.pi.lostErr
	default:
		return CodeUndecided, fmt.Errorf("%w: %w", errPauseOver, context.Cause(ctx))
	}
}

// pwEnd has the filter forget the context of a request that is over: at once when its
// instance is free, and else from the pool manager, so that nothing waits for it.
func (p *pool) pwEnd(ctx context.Context, pc *pwContext) {
	switch now, later := p.pwEnds(pc); {
	case now:
		p.pwForget(ctx, pc.pi, pc)
	case later:
		p.wake()
	}
}

// pwEnds gives the caller the run token that it needs to end pc now, or leaves that to the
// pool manager for later. It does neither for an instance that is gone.
func (p *pool) pwEnds(pc *pwContext) (now, later bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pi := pc.pi
	if pi.gone {
		return false, false
	}
	if pi.running || pi.waits.Len() > 0 || p.pw.slots <= 0 {
		pi.ended = append(pi.ended, pc)
		p.pw.care[pi] = struct{}{}
		return false, true
	}
	p.pwTake(pi, pwOwn)
	return true, false
}

// pwForget runs the last callbacks for pc on its instance, whose run token the caller
// has.
func (p *pool) pwForget(ctx context.Context, pi *pwInstance, pc *pwContext) {
	over := false
	defer p.pwGuard(ctx, pi, &over)
	c := p.newFilterCall(ctx, pi, pc.b, pc, nil, 0)
	o, _ := p.pwRun(ctx, pi, c, pc.probe, func(ctx context.Context) (int32, error) { return 0, pi.forget(ctx, c, pc) })
	if o.code != "" {
		pc.b.tel.failure(0, o.code)
	}
	over = true
	p.pwSettle(ctx, pi, o, 1)
}

// pwTend does for the instances what no request waits for: contexts of requests that
// are over are forgotten, and an instance that is spent is replaced. Calls of requests
// go first, so an instance with one has its turn when that has ended. One round does
// tendTurns things, and the pool manager comes back for the rest.
func (p *pool) pwTend(ctx context.Context) {
	for range tendTurns {
		pi, pc, ended := p.pwNext()
		switch {
		case pi == nil:
			return
		case pc != nil:
			p.pwForget(ctx, pi, pc)
		default:
			p.pwFarewell(ctx, pi, ended)
		}
	}
	p.wake()
}

// pwNext gives the caller the run token of the next instance that it has something to do
// for: to end pc there, or, without one, to say farewell to an instance that it takes out
// of service, whose requests that are over are ended. There is nothing to do without pi.
func (p *pool) pwNext() (pi *pwInstance, pc *pwContext, ended []*pwContext) {
	p.mu.Lock()
	defer p.mu.Unlock()
	w := p.pw
	if w.slots <= 0 {
		return nil, nil, nil
	}
	for o := range w.care {
		if o.running || o.waits.Len() > 0 {
			continue
		}
		if o.spent() {
			p.pwTake(o, pwOwn)
			return o, nil, p.pwRetire(o, errInstanceReplaced)
		}
		if len(o.ended) == 0 {
			delete(w.care, o)
			continue
		}
		pc = o.ended[0]
		o.ended[0] = nil
		if o.ended = o.ended[1:]; len(o.ended) == 0 {
			o.ended = nil
			delete(w.care, o)
		}
		p.pwTake(o, pwOwn)
		return o, pc, nil
	}
	return nil, nil, nil
}

// pwShrink retires an instance without a request, for a pool that has more than keep in
// service; false when it has no more, or each has a request.
func (p *pool) pwShrink(ctx context.Context, keep int) bool {
	pi, ended := p.pwSpare(func() int { return keep })
	if pi == nil {
		return false
	}
	p.pwFarewell(ctx, pi, ended)
	return true
}

// pwSpare takes an instance without a request out of service, and returns it with its
// requests that are over, and nil when there is none or the pool has no more than keep
// says, which runs with p.mu held.
func (p *pool) pwSpare(keep func() int) (pi *pwInstance, ended []*pwContext) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.pw.all) <= keep() || len(p.pw.open) == 0 || p.pw.open[0].pinned > 0 {
		return nil, nil
	}
	pi = p.pw.open[0]
	p.pwTake(pi, pwOwn)
	return pi, p.pwRetire(pi, errPoolClosed)
}

// pwClose retires the instances of a pool that is closed, but for those with a call,
// which retire when that has ended.
func (p *pool) pwClose(ctx context.Context) {
	for {
		pi, ended := p.pwIdle()
		if pi == nil {
			return
		}
		p.pwFarewell(ctx, pi, ended)
	}
}

// pwIdle takes an instance without a call out of service for pwClose, and returns it with
// its requests that are over.
func (p *pool) pwIdle() (pi *pwInstance, ended []*pwContext) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for o := range p.pw.all {
		if !o.running {
			p.pwTake(o, pwOwn)
			return o, p.pwRetire(o, errPoolClosed)
		}
	}
	return nil, nil
}

// pwStartTicks starts the goroutine that runs proxy_on_tick on pi once the filter has
// set a period, unless it runs already or the Engine has stopped.
func (p *pool) pwStartTicks(ctx context.Context, pi *pwInstance) {
	if pi.period.Load() > 0 && pi.ticking.CompareAndSwap(false, true) {
		bg := withoutRequest(ctx)
		p.e.goFilter(func() { p.pwTicks(bg, pi) })
	}
}

// withoutRequest returns the context of calls that are for no request, in the place of
// ctx, which may be that of the request whose call has led to them: what they log is not
// of its trace, and they do not keep what it holds.
func withoutRequest(context.Context) context.Context { return context.Background() }

// pwTicks runs proxy_on_tick on pi until the instance leaves the pool: a period after
// the instance started the timer, and a period after the end of each tick, so that a
// slow filter never has two in a row. Another period starts anew.
func (p *pool) pwTicks(ctx context.Context, pi *pwInstance) {
	for !pi.isLost() {
		select {
		case <-pi.retimed: // The period below is the one that this tells of.
		default:
		}
		var timer clock.Timer
		var due <-chan time.Time
		if period := time.Duration(pi.period.Load()); period > 0 {
			timer = p.e.clk.NewTimer(period)
			due = timer.C()
		}
		select {
		case <-pi.lost:
			if timer != nil {
				timer.Stop()
			}
			return
		case <-pi.retimed:
			if timer != nil {
				timer.Stop()
			}
			continue
		case <-due:
		}
		p.pwTick(ctx, pi)
	}
}

// pwTick runs proxy_on_tick once, when no call of a request is before it. The open
// fault breaker lets none through, and none is made up for. A failure counts for the
// Policy, and the first one in a row, whatever instance it is of, is logged.
func (p *pool) pwTick(ctx context.Context, pi *pwInstance) {
	ok, probe := p.breaker.allow()
	if !ok {
		return
	}
	if _, _, err := p.pwAcquire(ctx, pi, pwOwn); err != nil {
		return // The instance has left the pool, which ends its timer.
	}
	over := false
	defer p.pwGuard(ctx, pi, &over)
	b := p.configurer()
	c := p.newFilterCall(ctx, pi, b, nil, nil, 0)
	o, _ := p.pwRun(ctx, pi, c, probe, func(ctx context.Context) (int32, error) {
		_, _, err := pi.run(ctx, c, exportTick, rootContext)
		return 0, err
	})
	if o.code == "" {
		p.pw.failing.Store(false)
	} else {
		b.tel.failure(0, o.code)
		if p.pw.failing.CompareAndSwap(false, true) {
			p.e.log.LogAttrs(ctx, slog.LevelWarn, "plugin timer failed",
				slog.String(catalog.KeyPolicy, b.policy), slog.String(catalog.KeyCode, o.code),
				slog.String(catalog.KeyError, o.err.Error()))
		}
	}
	over = true
	p.pwSettle(ctx, pi, o, 0)
}
