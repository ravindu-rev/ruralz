// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"context"
	"errors"
	"fmt"
	"slices"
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
	// previous is the pool the Policy used in the previous snapshot.
	previous *pool
	policy   string
}

// pool returns the pool of s, sharing an existing one of equal digest,
// configured state and limits; a new pool compiles the digest at its page
// limit, within the compiled-code limit, and warms before the snapshot
// publishes (docs/architecture/05-wasm-plugin-system.md "Hot-swap
// lifecycle", step 4): a replacement pool to its predecessor's 1-minute
// peak busy count plus the idle headroom, another to 1, within the share
// and the swap headroom, or to fewer when they do not fit, never a
// failure for lack of memory. Its predecessor then trims its idle
// instances to max(1, busy), and a pool left with none gets one from the
// pool manager once memory frees.
func (e *Engine) pool(ctx context.Context, s poolSpec) (*pool, error) {
	key := poolKey{digest: s.digest.digest, config: configHash(s.conf.input), pages: s.pages, timeout: s.timeout}
	e.mu.Lock()
	if p, ok := e.pools[key]; ok && p.join(s.binding) {
		e.mu.Unlock()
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
		idle: make(chan *instance, s.n), compute: make(chan struct{}, b.compute),
		refs: 1,
	}
	e.retain(p)
	p.hold(s.binding)
	for range b.compute {
		p.compute <- struct{}{}
	}
	p.breaker = newFaultBreaker(e.clk, func(bool) { go e.poolHealthChanged() })

	count := warmMinimum
	if prev := s.previous; prev != nil && prev.key != key {
		_, busy := prev.peakBusy()
		count = max(warmMinimum, busy+idleTarget(busy))
	}
	warmed, err := p.warm(ctx, count)
	if err != nil {
		p.closeInstances(ctx)
		e.letGo(ctx, p)
		return nil, warmError(s.policy, err)
	}
	e.mu.Lock()
	if made, ok := e.pools[key]; ok && made.join(s.binding) {
		e.mu.Unlock()
		// A Build beside this one made the pool of the same key first.
		p.closeInstances(ctx)
		e.letGo(ctx, p)
		return made, nil
	}
	e.pools[key] = p
	e.mu.Unlock()
	e.checkMemLimit()
	if s.state {
		if g := guaranteedParked(s.n); g < parkedBoundLow {
			e.parkedLow(ctx, p, s.policy, g)
		}
	}
	if prev := s.previous; prev != nil && prev != p {
		prev.trim(ctx)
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
	return true
}

// peakBusy returns the pool's 1-minute peaks.
func (p *pool) peakBusy() (computing, busy int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.peaks.note(p.e.clk.Now(), p.computing, p.busy)
	return p.peaks.peak()
}

// warmError maps a warm failure to its activation code: rz_configure
// refusing the config, or the guest trapping while it configures, is
// RZ-CFG-051; an instantiation past its limit is RZ-CFG-051 transient, as
// the online stage decides whether it reproduces; another ABI version is
// RZ-CFG-028.
func warmError(policy string, err error) error {
	switch {
	case errors.Is(err, errABIVersion):
		return fail(CodeArtifact, "Policy %q: the Plugin artifact's rz_abi_version does not return %d", policy, abiVersion)
	case errors.Is(err, errInstantiateDeadline):
		return failTransient(CodeConfigRejected, "Policy %q: %v", policy, err)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	default:
		return fail(CodeConfigRejected, "Policy %q: rz_configure did not accept the Policy config: %s", policy, clip(err.Error()))
	}
}

// hold adds b to the pool's holders and makes it the binding rz_configure
// runs with. Callers hold p.mu, or have not shared p yet.
func (p *pool) hold(b *binding) {
	p.holders = append(p.holders, b)
	p.configBinding = configBindingOf(b)
}

// unhold drops b from the pool's holders; rz_configure then runs with the
// newest left, the last one's binding serving a fill still running. Callers
// hold p.mu.
func (p *pool) unhold(b *binding) {
	p.holders = slices.DeleteFunc(p.holders, func(o *binding) bool { return o == b })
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
