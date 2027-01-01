// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// poolSpec is what one plugin Policy's Build asks of the Engine.
type poolSpec struct {
	digest   *digestEntry
	art      *artifact
	pages    uint32
	memBytes int64
	timeout  time.Duration
	state    bool
	n        int
	conf     *configured
	binding  *binding
	policy   string
	plugin   string
	// until is when the Build of a filter no longer waits for more than one
	// instance.
	until time.Time
}

// pool returns the pool of s, sharing an existing one of equal digest,
// configured state and limits; a new pool compiles the digest at its page
// limit, within the compiled-code limit, and warms before the snapshot
// publishes (docs/architecture/05-wasm-plugin-system.md "Hot-swap
// lifecycle", step 4): to what the calls of its Policies had busy at once
// within the last minute in the pools it takes the place of, plus the idle
// headroom, and to 1 when there were none, within the share and the swap
// headroom, or to fewer when they do not fit, never a failure for lack of
// memory. A pool that a Policy changes to warms to what it needs with that one
// too. A pool that no Policy has any more trims its idle instances to max(1,
// busy), and a pool left with none gets one from the pool manager once memory
// frees. A pool of filters, whose instances take longer to start, warms by
// rules of its own (pwWarm), and so does one that an older snapshot has left
// behind when its Revision comes back.
func (e *Engine) pool(ctx context.Context, s poolSpec) (*pool, error) {
	key := poolKey{digest: s.digest.digest, config: configHash(s.conf.input), pages: s.pages, timeout: s.timeout}
	filters := s.art.abi == guestFilter
	if filters {
		key.policy, key.plugin, key.rootID = s.policy, s.plugin, s.binding.rootID
	}
	e.mu.Lock()
	last := e.lastPool(s.policy)
	e.builds++
	s.binding.build = e.builds
	if p, ok := e.pools[key]; ok && p.join(s.binding) {
		e.mu.Unlock()
		if p != last {
			if err := p.grow(ctx, last, s); err != nil {
				return nil, err
			}
		}
		return p, nil
	}
	newCode := int64(0)
	if !s.digest.counted {
		newCode = s.digest.accounted
	}
	e.mu.Unlock()
	if err := e.checkCode(s.digest.accounted, newCode); err != nil {
		return nil, err
	}
	rt, err := e.measureCompile(ctx, s.digest)
	if err != nil {
		return nil, err
	}
	b := boundsOf(s.n, e.procs, 0, s.state)
	p := &pool{
		e: e, key: key, d: s.digest, rt: rt,
		pages: s.pages, memBytes: s.memBytes, timeout: s.timeout, phases: s.art.phases, state: s.state, n: s.n,
		config: s.conf.input, keys: s.conf.keys, secrets: s.conf.secrets,
		refs: 1, uses: map[string]*poolUse{},
	}
	e.retain(p)
	p.hold(s.binding)
	if filters {
		p.pw = newPWPool(s.art.version, e.share(s.plugin, s.digest.digest), b.compute)
	} else {
		p.idle, p.compute = make(chan *instance, s.n), make(chan struct{}, b.compute)
		for range b.compute {
			p.compute <- struct{}{}
		}
	}
	p.breaker = newFaultBreaker(e.clk, func(bool) { e.filters.Go(e.poolHealthChanged) })

	warmed := 0
	if filters {
		warmed, err = p.pwWarm(ctx, s, true)
	} else {
		p.inherit(last, s.policy)
		warmed, err = p.warm(ctx, p.needs())
	}
	if err != nil {
		p.closeInstances(ctx)
		e.letGo(ctx, p)
		return nil, p.warmError(s.policy, err)
	}
	e.mu.Lock()
	if made, ok := e.pools[key]; ok && made.join(s.binding) {
		e.mu.Unlock()
		// A Build beside this one made the pool of the same key first.
		p.closeInstances(ctx)
		e.letGo(ctx, p)
		if !filters { // Else it was for the same Policy.
			if err := made.grow(ctx, last, s); err != nil {
				return nil, err
			}
		}
		return made, nil
	}
	e.pools[key] = p
	e.mu.Unlock()
	if p.degraded() { // An instance beside the first one may have failed.
		e.poolHealthChanged()
	}
	e.checkMemLimit()
	if len(s.art.unserved) > 0 {
		// It may never call them: an SDK imports them for every filter.
		e.log.LogAttrs(ctx, slog.LevelWarn, "plugin imports functions that the node does not serve",
			slog.String(catalog.KeyPolicy, s.policy), slog.String(catalog.KeyPlugin, s.plugin),
			slog.String(catalog.KeyFunctions, strings.Join(s.art.unserved, ", ")))
	}
	if s.state {
		if g := guaranteedParked(s.n); g < parkedBoundLow {
			e.parkedLow(ctx, p, s.policy, g)
		}
	}
	if !filters {
		e.trimReplaced(ctx, last)
	}
	if warmed < warmMinimum {
		// A full cap refused it an instance: the pool manager makes one as
		// soon as memory frees, before a request has to wait for it.
		p.wake()
	}
	return p, nil
}

// join adds a Filter with binding b to the pool; false when it closed.
// Callers hold e.mu.
func (p *pool) join(b *binding) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	p.refs++
	p.hold(b)
	if p.pw != nil {
		p.pw.replaced = false
	}
	return true
}

// peakBusy returns the pool's 1-minute peaks.
func (p *pool) peakBusy() (computing, busy int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.note()
	return p.peaks.peak()
}

// needs returns how many instances p is to hold for what was busy at once within
// the last minute, the idle headroom included.
func (p *pool) needs() int {
	_, busy := p.peakBusy()
	return busy + idleTarget(busy)
}

// lastPool returns the pool that the last Build of the Policy got, of those that
// the Node still holds, and nil when there is none. Callers hold e.mu.
func (e *Engine) lastPool(policy string) *pool {
	var last *pool
	newest := int64(0)
	for _, p := range e.pools {
		if n := p.builtFor(policy); n > newest {
			last, newest = p, n
		}
	}
	return last
}

// builtFor returns the number of the last Build of the Policy that got p, and 0
// when the Policy does not have it.
func (p *pool) builtFor(policy string) int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if u := p.uses[policy]; u != nil {
		return u.build
	}
	return 0
}

// inherit has p, which the Policy gets in the place of last, know what the calls
// of the Policy had busy there in each second of the last minute, as if it had
// served them. What both know, since p or another Build of the Policy had it from
// there before, counts once. last is nil for a Policy without an older pool.
func (p *pool) inherit(last *pool, policy string) {
	if last == nil || last == p {
		return
	}
	p.e.mu.Lock() // Only under this one are the mutexes of two pools held at once.
	defer p.e.mu.Unlock()
	last.mu.Lock()
	defer last.mu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	from, to := last.uses[policy], p.uses[policy]
	if from == nil || to == nil {
		return
	}
	now := p.note()
	to.peaks.note(now, 0, to.busy)
	busy := &from.peaks.busy
	if last.pw == nil {
		from.peaks.note(now, 0, from.busy)
	} else {
		// A call of a filter needs an instance of its own here.
		last.note()
		busy = &last.peaks.computing
	}
	for i, n := range busy {
		if more := n - to.peaks.busy[i]; more > 0 {
			to.peaks.busy[i] += more
			p.peaks.busy[i] += more
		}
	}
}

// grow has p, which serves already, warm to what it needs with the calls that the
// Policy of s brings from last, and trims that. When it cannot, it releases the hold
// of s on p.
func (p *pool) grow(ctx context.Context, last *pool, s poolSpec) error {
	var err error
	if p.pw != nil {
		_, err = p.pwWarm(ctx, s, false)
	} else {
		p.inherit(last, s.policy)
		if _, err = p.warm(ctx, p.needs()); err != nil {
			err = p.warmError(s.policy, err)
		}
	}
	if err != nil {
		p.e.releasePool(ctx, p, s.binding)
		return err
	}
	if p.pw == nil {
		p.e.trimReplaced(ctx, last)
	}
	return nil
}

// trimReplaced has o, which a Policy had before, give its idle instances back down to
// max(1, busy), for as long as each Policy that has it got another pool in a later
// Build. So it gives memory to its successor while it serves pinned requests. An
// older pool of filters goes by rules of its own (pwReplaced).
func (e *Engine) trimReplaced(ctx context.Context, o *pool) {
	if o == nil || o.pw != nil {
		return
	}
	for inst := e.takeIdle(o); inst != nil; inst = e.takeIdle(o) {
		inst.close(ctx)
		e.unreserve(o.memBytes)
	}
}

// takeIdle takes an idle instance out of o for trimReplaced, and returns nil when o
// is to keep them. A Build that gets o again comes before, and keeps them all, or
// after, and finds one less, which it starts again when it needs it.
func (e *Engine) takeIdle(o *pool) *instance {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.replaced(o) {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.total <= max(1, o.busy) {
		return nil
	}
	select {
	case inst := <-o.idle:
		o.total--
		return inst
	default:
		return nil
	}
}

// replaced reports whether each Policy that has o got another pool in a later
// Build. Callers hold e.mu.
func (e *Engine) replaced(o *pool) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	for policy, u := range o.uses {
		later := false
		for _, p := range e.pools {
			if later = p != o && p.builtFor(policy) > u.build; later {
				break
			}
		}
		if !later {
			return false
		}
	}
	return true
}

// warmError maps a warm failure to its activation code: a guest that refuses
// the config, or traps while it starts with it, is RZ-CFG-051; an
// instantiation past its limit is RZ-CFG-051 transient, as the online stage
// decides whether it reproduces; another ABI version is RZ-CFG-028.
func (p *pool) warmError(policy string, err error) error {
	switch {
	case errors.Is(err, errABIVersion):
		return fail(CodeArtifact, "Policy %q: the Plugin artifact's rz_abi_version does not return %d", policy, abiVersion)
	case errors.Is(err, errInstantiateDeadline):
		return failTransient(CodeConfigRejected, "Policy %q: %v", policy, err)
	case errors.Is(err, errStartDeadline):
		return failTransient(CodeConfigRejected, "Policy %q, Plugin %q: %w", policy, p.configurer().plugin, err)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case p.pw != nil:
		return fail(CodeConfigRejected, "Policy %q: the filter did not start with the Policy config: %s", policy, clip(err.Error()))
	default:
		return fail(CodeConfigRejected, "Policy %q: rz_configure did not accept the Policy config: %s", policy, clip(err.Error()))
	}
}

// hold adds b to the pool's holders and makes it the binding rz_configure
// runs with. Callers hold p.mu, or have not shared p yet.
func (p *pool) hold(b *binding) {
	p.holders = append(p.holders, b)
	p.configBinding = configBindingOf(b)
	u := p.uses[b.policy]
	if u == nil {
		u = &poolUse{}
		p.uses[b.policy] = u
	}
	u.holds++
	u.build = max(u.build, b.build)
	b.use = u
}

// unhold drops b from the pool's holders; rz_configure then runs with the
// newest left, the last one's binding serving a fill still running. Callers
// hold p.mu.
func (p *pool) unhold(b *binding) {
	p.holders = slices.DeleteFunc(p.holders, func(o *binding) bool { return o == b })
	if u := p.uses[b.policy]; u != nil {
		if u.holds--; u.holds == 0 {
			delete(p.uses, b.policy)
		}
	}
	if n := len(p.holders); n > 0 {
		p.configBinding = configBindingOf(p.holders[n-1])
	}
}

// configBindingOf returns the binding rz_configure runs with for b's
// Policy: b without its State Store access.
func configBindingOf(b *binding) *binding {
	cb := *b
	cb.state = nil
	return &cb
}

// configurer returns the binding rz_configure runs with.
func (p *pool) configurer() *binding {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.configBinding
}

// releasePool releases one Filter's hold on p: at the last hold the pool
// closes, its instances return their memory, and the digest's code goes
// with its last pool.
func (e *Engine) releasePool(ctx context.Context, p *pool, b *binding) {
	e.mu.Lock()
	p.mu.Lock()
	p.refs--
	p.unhold(b)
	last := p.refs == 0
	p.mu.Unlock()
	if last && e.pools[p.key] == p {
		delete(e.pools, p.key)
	}
	e.mu.Unlock()
	if !last {
		return
	}
	p.closeInstances(ctx)
	e.letGo(ctx, p)
	e.poolHealthChanged()
	e.checkMemLimit()
	if e.status != nil {
		e.status.SetDegraded(catalog.ReasonPluginParkedBoundLow, p.parkedSource(), false)
	}
}

// parkedSource names the pool's plugin_parked_bound_low source.
func (p *pool) parkedSource() string { return fmt.Sprintf("pluginhost:%p", p) }
