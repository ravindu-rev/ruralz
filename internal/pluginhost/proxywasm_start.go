// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"container/list"
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// An instance of a filter may need as long as startTimeout to start, as a web application
// firewall does that reads its rules. So every instance but the first one of a new pool
// starts on a goroutine of its own (docs/architecture/05-wasm-plugin-system.md "proxy-wasm
// adapter", Start): no worker of the pool manager waits for it, the pool counts it from
// the beginning, and it ends at once when its pool closes or the Node stops. The instances
// take turns (pwTurns).

// pwStarting is the start of an instance beside the requests, as the Engine knows it.
type pwStarting struct {
	pool   *pool
	cancel context.CancelFunc
	// uncounted is set once its pool counts the start no more: it has ended, or the pool
	// has called it off (pwCallOff). pool.mu guards it.
	uncounted bool
}

// goStart runs s, the start of an instance (pwTurn), on a goroutine that Run waits for.
// Its context ends with its pool and at the end of Run. It is false, and the start does
// not run, when Run is at its end already.
func (e *Engine) goStart(ctx context.Context, s *pwStarting) bool {
	p := s.pool
	ctx, cancel := context.WithCancel(withoutRequest(ctx))
	s.cancel = cancel
	e.mu.Lock()
	e.starts[s] = struct{}{}
	e.mu.Unlock()
	p.mu.Lock()
	if p.closed {
		cancel() // It may have closed before e.starts had s.
	}
	p.mu.Unlock()
	over := func() {
		cancel()
		e.mu.Lock()
		delete(e.starts, s)
		e.mu.Unlock()
	}
	if !e.goFilter(func() { defer over(); p.pwTurn(ctx, s) }) {
		over()
		return false
	}
	return true
}

// endStarts ends the starts of p that are under way, and those of every pool for nil.
func (e *Engine) endStarts(p *pool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for s := range e.starts {
		if p == nil || s.pool == p {
			s.cancel()
		}
	}
}

// pwTurns gives the instances of filters their turns to start, so that their starts leave
// processors to the requests: no more run at a time on the Node than the pool manager has
// workers. One of each Plugin runs in any case, so that no Plugin waits for the starts of
// others, which may hang.
type pwTurns struct {
	mu   sync.Mutex
	free int // below 0 while there are more than that
	// waiting are the starts that have no turn yet (pwTurnWait), in the order in which
	// they came.
	waiting list.List
}

// pwTurnWait is a start of an instance of the Plugin of shared that waits for its turn,
// with which come closes.
type pwTurnWait struct {
	shared *pwShared
	come   chan struct{}
}

// begin counts a start of the Plugin of s. Callers hold t.mu.
func (t *pwTurns) begin(s *pwShared) {
	t.free--
	s.starting++
}

// enter begins a start of the Plugin of s that has to wait for no turn: the one that an
// activation waits for.
func (t *pwTurns) enter(s *pwShared) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.begin(s)
}

// wait waits for the turn of a start of the Plugin of s, and is false when ctx ends before.
func (t *pwTurns) wait(ctx context.Context, s *pwShared) bool {
	t.mu.Lock()
	if t.free > 0 || s.starting == 0 {
		t.begin(s)
		t.mu.Unlock()
		return true
	}
	w := pwTurnWait{shared: s, come: make(chan struct{})}
	at := t.waiting.PushBack(w)
	t.mu.Unlock()
	select {
	case <-w.come:
		return true
	case <-ctx.Done():
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	select {
	case <-w.come: // It came while the wait ended.
		return true
	default:
		t.waiting.Remove(at)
		return false
	}
}

// leave ends a start of the Plugin of s, and gives the turns that there are then.
func (t *pwTurns) leave(s *pwShared) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.free++
	s.starting--
	for at := t.waiting.Front(); at != nil; {
		next := at.Next()
		if w, _ := at.Value.(pwTurnWait); t.free > 0 || w.shared.starting == 0 {
			t.waiting.Remove(at)
			t.begin(w.shared)
			close(w.come)
		}
		at = next
	}
}

// pwFill starts the instances that the pool lacks, within N and the Node cap. One that it
// wants and does not need leaves the share of the cap above spreadShare to others. A pool
// that another one has replaced has the instances that its last requests need.
func (p *pool) pwFill(ctx context.Context) {
	for p.pwLacks() {
		if !p.pwStart(ctx) {
			return
		}
	}
}

// pwLacks counts one more instance that the pool lacks, for the caller to start. It is
// false when the pool lacks none, none may start, or the Node has no memory for it.
func (p *pool) pwLacks() bool {
	p.e.mu.Lock()
	defer p.e.mu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	needs, wants := p.pwNeeds(), p.wants()
	p.pw.late = false // needs counts the instance that this asks for.
	if p.pw.replaced {
		needs, wants = 1, 1
	}
	share := int64(spreadShare)
	if p.pwHas() < needs {
		share = 100
	}
	counted, _ := p.pwCount(max(needs, wants), share)
	return counted
}

// pwHas returns how many instances the pool has in service or starting: all but those that
// have left it and are not closed yet. Callers hold p.mu.
func (p *pool) pwHas() int { return p.total - (p.pw.live - len(p.pw.all)) }

// pwCount counts one more instance, which the caller then starts, unless the pool has want
// of them (pwHas), or N with those that are not closed yet. After a start that failed one
// instance starts at a time, and none for as long as the failed one took, so that a filter
// that hangs in its start keeps no more than half a processor busy. full says that the
// Plugin memory of the Node would have passed share percent of its cap. Callers hold e.mu
// and p.mu.
func (p *pool) pwCount(want int, share int64) (counted, full bool) {
	if p.closed || p.total >= p.n || p.pwHas() >= want {
		return false, false
	}
	if p.configFailed {
		if p.pw.starting > 0 {
			return false, false // Its end wakes the pool.
		}
		if wait := p.pw.notBefore.Sub(p.e.clk.Now()); wait > 0 {
			p.wakeAfter(wait)
			return false, false
		}
	}
	full = !p.count(share)
	p.capRefused = full && share > spreadShare
	if full {
		return false, true
	}
	if p.pw.starting++; p.pw.starting == 1 {
		p.pw.still = make(chan struct{})
	}
	return true, false
}

// pwStart starts the instance that pwCount has counted. It is false when the Node stops.
// The caller holds the digest.
func (p *pool) pwStart(ctx context.Context) bool {
	p.e.hold(p.d)
	s := &pwStarting{pool: p}
	if p.e.goStart(ctx, s) {
		return true
	}
	p.pwStarted(ctx, s, nil, 0, nil)
	return false
}

// pwOver counts a start less, and tells the Builds that wait for the last one. Callers
// hold p.mu.
func (p *pool) pwOver() {
	if p.pw.starting--; p.pw.starting == 0 {
		close(p.pw.still)
	}
}

// pwComing adds to err, the failure of a new request that got no instance, how many are
// starting for the next ones.
func (p *pool) pwComing(err error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pw.starting == 0 {
		return err
	}
	return fmt.Errorf("%w; the number of instances that are starting is %d", err, p.pw.starting)
}

// pwTurn is the start s of an instance, once it has its turn. There is none any more when
// the pool has closed until then, or has to wait after another start that failed.
func (p *pool) pwTurn(ctx context.Context, s *pwStarting) {
	if !p.e.turns.wait(ctx, p.pw.shared) {
		p.pwStarted(ctx, s, nil, 0, nil)
		return
	}
	began := p.e.clk.Now()
	p.mu.Lock()
	off := p.closed || p.configFailed && began.Before(p.pw.notBefore)
	p.mu.Unlock()
	var inst *instance
	var err error
	if !off {
		inst, err = p.startInstance(ctx)
	}
	p.pwStarted(ctx, s, inst, p.e.clk.Since(began), err)
	// The pool knows by now when a start failed, so that no other one of its own begins
	// with the turn that this one leaves.
	p.e.turns.leave(p.pw.shared)
}

// pwStarted ends the start s of an instance: inst goes into service, or its memory is free
// again. A start that failed by itself with err, after it took that long, marks the pool
// degraded (RZ-PLG-008). The pool wants nothing any more of one that it has called off.
func (p *pool) pwStarted(ctx context.Context, s *pwStarting, inst *instance, took time.Duration, err error) {
	if !p.pwUncount(s) {
		if inst != nil {
			inst.close(ctx)
		}
		p.e.unreserve(p.memBytes)
		p.e.drop(ctx, p.d)
		return
	}
	if inst == nil {
		p.e.unreserve(p.memBytes)
	}
	switch failed, better := p.pwResult(ctx, inst, took, err); {
	case failed:
		p.failed(ctx, err)
	case inst != nil:
		p.rest(ctx, inst)
		if better {
			p.e.poolHealthChanged()
		}
	}
	p.mu.Lock()
	p.pwOver()
	p.mu.Unlock()
	p.wake()
	p.e.drop(ctx, p.d)
}

// pwUncount has the pool count the start s no more, for pwStarted, and reports whether it
// did until now.
func (p *pool) pwUncount(s *pwStarting) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	counted := !s.uncounted
	s.uncounted = true
	return counted
}

// pwCallOff ends the starts of p that are under way, which p then counts no more: a Build
// that gets p afterwards starts as many again as it needs. Callers hold e.mu and p.mu.
func (e *Engine) pwCallOff(p *pool) {
	for s := range e.starts {
		if s.pool == p && !s.uncounted {
			s.uncounted = true
			s.cancel()
			p.total--
			p.pwOver()
		}
	}
}

// pwResult records for pwStarted how the last start ended. It says whether it failed by
// itself, and whether the pool is better with inst, as the start before had failed.
func (p *pool) pwResult(ctx context.Context, inst *instance, took time.Duration, err error) (failed, better bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if inst != nil {
		better, p.configFailed = p.configFailed, false
		return false, better
	}
	p.total--
	if failed = err != nil && !p.closed && ctx.Err() == nil; failed {
		p.configFailed = true
		p.pw.notBefore = p.e.clk.Now().Add(max(took, startPause))
	}
	return failed, false
}

// warmUntilKey keys, in the filter.Shared of a snapshot, until when its Builds wait for
// more than one instance of a pool.
type warmUntilKey struct{}

// warmUntil returns until when the Builds of one Revision wait for more than one instance
// of a pool: for warmTimeout from the first one of them on, whatever that has to fetch and
// to compile. The rest of the compile deadline is for the first instances of the others.
func (e *Engine) warmUntil(shared filter.Shared) time.Time {
	until := e.clk.Now().Add(warmTimeout)
	if shared == nil {
		return until
	}
	v, err := shared.Get(warmUntilKey{}, func() (any, error) { return until, nil })
	if first, ok := v.(time.Time); ok && err == nil {
		return first
	}
	return until
}

// pwBefore returns the other pools of the Policy of b, a binding of p, that no Build of it
// after that of b has used. They are those of older snapshots, and one of Plugin ABI v1 may
// have other Policies too.
func (e *Engine) pwBefore(p *pool, b *binding) []*pool {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []*pool
	for _, o := range e.pools {
		if n := o.builtFor(b.policy); o != p && n > 0 && n < b.build {
			out = append(out, o)
		}
	}
	return out
}

// pwPeaks returns how many instances the calls of the Policy had busy at once within the
// last minute, and how many its requests, which are the calls in a pool of Plugin ABI v1.
func (p *pool) pwPeaks(policy string) (computing, busy int) {
	if p.pw != nil {
		return p.peakBusy()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if u := p.uses[policy]; u != nil {
		u.peaks.note(p.note(), 0, u.busy)
		_, busy = u.peaks.peak()
	}
	return busy, busy
}

// pwWarm has the pool hold what the Policy needs before the snapshot of s publishes: one
// instance, and after other pools as many as those had busy within the last minute, with
// some idle ones. made is 0 when the Node has no memory for the first one.
//
// A fresh pool starts its first instance here. When that fails the filter does not take
// the configuration, and the Revision is refused. The rest starts beside each other, those
// that the calls of the Policy need before those that only keep its requests apart. After
// s.until the pool goes into service with what it has, and the rest follows.
func (p *pool) pwWarm(ctx context.Context, s poolSpec, fresh bool) (made int, err error) {
	before := p.e.pwBefore(p, s.binding)
	if !fresh && len(before) == 0 {
		return warmMinimum, nil
	}
	waits := p.e.clk.AfterFunc(waitLogged, func() {
		defer goroutine.Catch(p.e.filters.Fail)
		p.e.log.LogAttrs(ctx, slog.LevelInfo, "activation waits for the instances of a plugin to start",
			slog.String(catalog.KeyPolicy, s.policy), slog.String(catalog.KeyPlugin, s.plugin))
	})
	defer waits.Stop()
	need, all := warmMinimum, warmMinimum
	for _, o := range before {
		computing, busy := o.pwPeaks(s.policy)
		need, all = max(need, computing+idleTarget(computing)), max(all, busy+idleTarget(busy))
	}
	// The older pools keep their instances, as the Node may still refuse the Revision and
	// go on with them, unless this one finds no memory.
	room := func() bool {
		had := len(before) > 0
		for _, o := range before {
			if o.pw == nil {
				p.e.trimReplaced(ctx, o)
			} else {
				o.pwTrim(ctx, s.binding)
			}
		}
		before = nil
		return had
	}
	first := func() (int, error) {
		p.e.turns.enter(p.pw.shared)
		defer p.e.turns.leave(p.pw.shared)
		return p.warm(ctx, warmMinimum)
	}
	if fresh {
		if made, err = first(); err == nil && made == 0 && room() {
			made, err = first()
		}
		if err != nil || made == 0 {
			return made, err
		}
	}
	more := func(want int, share int64) (counted, full bool) {
		p.e.mu.Lock()
		defer p.e.mu.Unlock()
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.pwCount(want, share)
	}
	add := func(want int, share int64) bool {
		for {
			if counted, full := more(want, share); !counted || !p.pwStart(ctx) {
				return full
			}
		}
	}
	if add(need, 100+swapHeadroom) && room() {
		add(need, 100+swapHeadroom)
	}
	add(all, spreadShare)
	return warmMinimum, p.pwAwaitStarts(ctx, s)
}

// pwAwaitStarts waits until no instance of the pool is starting, and not beyond s.until.
func (p *pool) pwAwaitStarts(ctx context.Context, s poolSpec) error {
	timer := p.e.clk.NewTimerAt(s.until)
	defer timer.Stop()
	for {
		p.mu.Lock()
		starting, still, instances := p.pw.starting, p.pw.still, len(p.pw.all)
		p.mu.Unlock()
		if starting == 0 {
			return nil
		}
		select {
		case <-still:
		case <-timer.C():
			p.e.log.LogAttrs(ctx, slog.LevelWarn, "plugin pool serves before all its instances have started",
				slog.String(catalog.KeyPolicy, s.policy), slog.String(catalog.KeyPlugin, s.plugin),
				slog.Int("instances", instances), slog.Int("starting", starting))
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// pwServes tells that a request came to the Filter of b. The first one shows that the
// snapshot of b serves, in the place of the older ones, whose pools are then replaced.
func (p *pool) pwServes(ctx context.Context, b *binding) {
	if b.serves.Load() || !b.serves.CompareAndSwap(false, true) {
		return
	}
	before := p.e.pwBefore(p, b)
	if len(before) == 0 {
		return
	}
	ctx = withoutRequest(ctx)
	p.e.goFilter(func() {
		for _, o := range before {
			if o.pw == nil {
				p.e.trimReplaced(ctx, o)
			} else {
				o.pwReplaced(ctx, b)
			}
		}
	})
}

// pwReplaced has a pool of older snapshots give back the instances without a request, as
// the snapshot of b serves with another pool, and start no more until a request comes that
// has none yet. What ran within the last minute says nothing about what it will need. This
// may come late: a pool that a Build after that of b has got again keeps what it has.
func (p *pool) pwReplaced(ctx context.Context, b *binding) {
	p.pwLeaveService(b)
	p.pwTrim(ctx, b)
}

// pwLeaveService marks for pwReplaced that another pool serves the Policy.
func (p *pool) pwLeaveService(b *binding) {
	p.e.mu.Lock() // No Build gets the pool meanwhile.
	defer p.e.mu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.pwOlder(b) {
		return
	}
	p.pw.replaced, p.peaks = true, peakTracker{}
	if len(p.pw.all) > 0 {
		p.e.pwCallOff(p)
	}
}

// pwOlder reports whether no Build of the Policy of b after that of b has p. Callers hold
// p.mu.
func (p *pool) pwOlder(b *binding) bool {
	u := p.uses[b.policy]
	return u == nil || u.build < b.build
}

// pwTrim has the pool give back the instances without a request down to max(1, busy), for
// as long as no Build of the Policy of b after that of b has the pool.
func (p *pool) pwTrim(ctx context.Context, b *binding) {
	keep := func() int {
		if !p.pwOlder(b) {
			return p.n // All that it has.
		}
		return max(1, p.busy)
	}
	for {
		pi, ended := p.pwSpare(keep)
		if pi == nil {
			return
		}
		p.pwFarewell(ctx, pi, ended)
	}
}
