// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"
	"sync"

	"github.com/tetratelabs/wazero"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// goMemLimit reads the Go runtime's memory limit without changing it.
func goMemLimit() int64 { return debug.SetMemoryLimit(-1) }

// setCap records the Node Plugin memory cap of the newest activation and
// re-checks plugin_memlimit.
func (e *Engine) setCap(c int64) {
	if c <= 0 {
		c = DefaultNodeCap
	}
	e.mu.Lock()
	e.nodeCap = c
	e.mu.Unlock()
	e.checkMemLimit()
}

// reserve takes n bytes of the Node Plugin memory cap for one instance;
// warm allows the 10% swap headroom a swap's warming may use. During a
// handover the other process's Plugin memory counts against both, so the
// two processes together stay within them.
func (e *Engine) reserve(n int64, warm bool) bool {
	if warm {
		return e.reserveWithin(n, 100+swapHeadroom)
	}
	return e.reserveWithin(n, 100)
}

// reserveWithin is reserve for an instance that may take the Plugin memory of
// the Node up to share percent of its cap.
func (e *Engine) reserveWithin(n, share int64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.reserved+n > e.nodeCap*share/100-e.external {
		return false
	}
	e.reserved += n
	return true
}

// unreserve returns n bytes and wakes every pool a full cap refused.
func (e *Engine) unreserve(n int64) {
	e.mu.Lock()
	e.reserved -= n
	refused := e.refusedPools()
	e.mu.Unlock()
	for _, p := range refused {
		p.wake()
	}
}

// SetExternal lowers the Node Plugin memory cap by n bytes, the Plugin
// memory the other process reported during a handover; 0 restores the full
// cap when the other process exits. Live instances are kept: the lowered cap
// applies to new ones, and the pools keep the share of the full cap they
// were built with. A usage that falls wakes every pool a full cap refused
// (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md "In-place
// handover").
func (e *Engine) SetExternal(n int64) {
	n = max(0, n)
	e.mu.Lock()
	var refused []*pool
	if n < e.external {
		refused = e.refusedPools()
	}
	e.external = n
	e.mu.Unlock()
	for _, p := range refused {
		p.wake()
	}
}

// refusedPools returns the pools whose last fill a full cap refused.
// Callers hold e.mu.
func (e *Engine) refusedPools() []*pool {
	var refused []*pool
	for _, p := range e.pools {
		p.mu.Lock()
		if p.capRefused {
			refused = append(refused, p)
		}
		p.mu.Unlock()
	}
	return refused
}

// Reserved returns the Plugin memory every live instance reserves, which a
// handover's holder reports to the new process.
func (e *Engine) Reserved() int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.reserved
}

// Trim closes idle instances whose memory the new process of a handover may
// need, for the process it takes over from, which calls Trim right before it
// reports what it reserves. It closes none while that and the memory its
// pools needed within the last minute, which the traffic will need in the new
// process, fit the Node cap together. Past the cap, the pools with the most
// idle memory to spare give back first, and each keeps its recent peak busy
// count plus the idle headroom, so the pool manager never makes a closed
// instance again without new load: the peak of the last minute while the
// process takes every new connection, and once it steered them to the new
// process that of the last steeredPeakSeconds, so that its memory follows
// the connections that leave
// (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md "In-place
// handover").
func (e *Engine) Trim(ctx context.Context, steered bool) {
	type spare struct {
		p     *pool
		keep  int
		bytes int64
	}
	var spares []spare
	e.mu.Lock()
	over := e.reserved - e.nodeCap
	for _, p := range e.pools {
		p.mu.Lock()
		p.note()
		_, busy := p.peaks.peak()
		keep := min(busy+idleTarget(busy), p.n)
		over += int64(keep) * p.memBytes
		if steered {
			busy = p.peaks.lastBusy(steeredPeakSeconds)
			keep = min(busy+idleTarget(busy), p.n)
		}
		if n := p.total - keep; n > 0 {
			spares = append(spares, spare{p: p, keep: keep, bytes: int64(n) * p.memBytes})
		}
		p.mu.Unlock()
	}
	e.mu.Unlock()
	slices.SortFunc(spares, func(a, b spare) int { return cmp.Compare(b.bytes, a.bytes) })
	for _, s := range spares {
		for over > 0 && s.p.shrink(ctx, s.keep) {
			over -= s.p.memBytes
		}
	}
}

// poolHealthChanged recomputes plugin_pool_degraded: raised while a pool's
// fault breaker is open or its last background instantiation failed.
func (e *Engine) poolHealthChanged() {
	if e.status == nil {
		return
	}
	e.mu.Lock()
	pools := make([]*pool, 0, len(e.pools))
	for _, p := range e.pools {
		pools = append(pools, p)
	}
	e.mu.Unlock()
	degraded := false
	for _, p := range pools {
		if p.degraded() {
			degraded = true
			break
		}
	}
	e.status.SetDegraded(catalog.ReasonPluginPoolDegraded, "pluginhost", degraded)
}

// checkMemLimit raises plugin_memlimit while Plugins are active and the Go
// runtime got no memory limit at start, from GOMEMLIMIT or the Node's cgroup,
// or one below the Plugin memory cap plus M_fix
// (docs/operations/03-capacity-planning.md "Formulas"; ADR-0004).
func (e *Engine) checkMemLimit() {
	if e.status == nil {
		return
	}
	e.mu.Lock()
	active := len(e.pools) > 0
	nodeCap := e.nodeCap
	e.mu.Unlock()
	low := e.memLimit <= 0 || e.memLimit == unsetMemLimit || e.memLimit < nodeCap+fixedMemory
	e.status.SetDegraded(catalog.ReasonPluginMemlimit, "pluginhost", active && low)
}

// unsetMemLimit is the Go runtime's limit when nothing set one: math.MaxInt64.
const unsetMemLimit = 1<<63 - 1

// fixedMemory is M_fix, the memory of a Node that depends neither on its Plugins
// nor on its Routes and connections: K-5 of
// docs/operations/03-capacity-planning.md "Coefficients".
const fixedMemory = 1258 << 20

// digest returns the digest entry of a Plugin, fetching, verifying and
// checking its artifact on first use: the Source fetches and verifies by
// digest and signature, the structure check and the Plugin.spec checks
// run before any compile, and the digest's accounted compiled code is
// recorded. An entry already loaded must still pass the trust policy in
// force (Truster). The entry is held from the lookup on, and the caller
// drops it when it is done with it: until its own pool holds the entry
// too, nothing else may, as when an older snapshot's last pool closes.
func (e *Engine) digest(ctx context.Context, name string, spec *v1alpha1.PluginSpec, pages uint32) (*digestEntry, *artifact, error) {
	if !e.supported {
		return nil, nil, failTransient(CodeArtifact, "Plugin %q: wazero's compiler does not run on this platform", name)
	}
	d, err := imageDigest(spec.Image)
	if err != nil {
		return nil, nil, fail(CodeArtifact, "Plugin %q: %v", name, err)
	}
	e.mu.Lock()
	entry, ok := e.digests[d]
	if !ok {
		entry = &digestEntry{digest: d, ready: make(chan struct{})}
		e.digests[d] = entry
	}
	entry.refs++
	e.mu.Unlock()
	held := false
	defer func() {
		if !held {
			e.drop(ctx, entry)
		}
	}()
	a, err := e.loaded(ctx, entry, ok, spec, pages)
	if err != nil {
		return nil, nil, rename(err, name)
	}
	held = true
	return entry, a, nil
}

// loaded returns the checked artifact of an entry the caller holds: it
// loads a new one, and waits for the caller that loads one it found.
func (e *Engine) loaded(ctx context.Context, d *digestEntry, found bool, spec *v1alpha1.PluginSpec, pages uint32) (*artifact, error) {
	if !found {
		e.loadFirst(ctx, d, spec.Image)
	} else {
		select {
		case <-d.ready:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if d.err != nil {
		return nil, d.err
	}
	if found {
		if err := e.trusted(ctx, d.digest, spec.Image); err != nil {
			return nil, err
		}
	}
	return checkArtifact(d.bin, spec, pages)
}

// errLoadFault is the failure of the callers that wait for an artifact whose load
// panicked. The panic itself is that of the caller that loads it.
var errLoadFault = errors.New("the load of the artifact ended in a fault of the Node")

// loadFirst loads a new entry for the caller and for those that wait for it. The next
// Build loads one anew that failed.
func (e *Engine) loadFirst(ctx context.Context, d *digestEntry, image string) {
	d.err = failTransient(CodeArtifact, "%w", errLoadFault) // For a panic.
	defer func() {
		close(d.ready)
		if d.err != nil {
			e.mu.Lock()
			defer e.mu.Unlock()
			if e.digests[d.digest] == d {
				delete(e.digests, d.digest)
			}
		}
	}()
	d.err = e.load(ctx, d, image)
}

// rename prefixes an activation failure with the Plugin's name, keeping
// its code and class.
func rename(err error, name string) error {
	code, _ := errcode.CodeOf(err)
	var f *failure
	if errors.As(err, &f) {
		return errcode.Wrap(code, &failure{code: code, transient: f.transient, err: fmt.Errorf("plugin %q: %w", name, f.err)})
	}
	if code != "" {
		return errcode.Wrap(code, fmt.Errorf("plugin %q: %w", name, err))
	}
	return err
}

// load fetches the artifact of d and records its accounting.
func (e *Engine) load(ctx context.Context, d *digestEntry, image string) error {
	if e.source == nil {
		return failTransient(CodeArtifact, "no Plugin artifact source is configured on this Node")
	}
	bin, err := e.source.Fetch(ctx, image, d.digest)
	if err != nil {
		return unavailable(err)
	}
	d.bin = bin
	d.accounted = accountedCode(len(bin))
	d.cache = wazero.NewCompilationCache()
	return nil
}

// trusted asks a Source whose trust policy can change whether it still
// trusts the loaded artifact of digest d.
func (e *Engine) trusted(ctx context.Context, d revision.Digest, image string) error {
	t, ok := e.source.(Truster)
	if !ok {
		return nil
	}
	if err := t.Trusted(ctx, image, d); err != nil {
		return unavailable(err)
	}
	return nil
}

// unavailable classes a Source's failure: one with an RZ code is what it
// says, and any other is a registry that did not answer, transient.
func unavailable(err error) error {
	if _, ok := errcode.CodeOf(err); ok {
		return err
	}
	return failTransient(CodeArtifact, "the artifact is unavailable: %v", err)
}

// imageDigest returns the @sha256 digest of a Plugin image reference.
func imageDigest(image string) (revision.Digest, error) {
	for i := len(image) - 1; i >= 0; i-- {
		if image[i] == '@' {
			return revision.Parse(image[i+1:])
		}
	}
	return revision.Digest{}, errors.New("the image has no @sha256 digest")
}

// retain counts the hold of the new pool p on its digest. The first one adds
// the accounted code to the Node's, where it stays until the runtime closes.
func (e *Engine) retain(p *pool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	d := p.d
	if !d.counted {
		d.counted = true
		e.code += d.accounted
	}
	d.refs++
	p.holds = true
}

// share returns what the filters of a Plugin's artifact share on the Node, for a
// new pool of them, which gives it back when it lets go of the digest.
func (e *Engine) share(plugin string, d revision.Digest) *pwShared {
	e.mu.Lock()
	defer e.mu.Unlock()
	k := sharedKey{plugin: plugin, digest: d}
	s := e.shared[k]
	if s == nil {
		s = &pwShared{}
		e.shared[k] = s
	}
	s.refs++
	return s
}

// letGo ends the hold of p on its digest, once: when its last Filter closes,
// or before that at shutdown. A pool of filters keeps it until its last
// instance is closed, which may still have a call then, such as that of a
// timer. What the filters of a Plugin share goes with the last pool of them.
func (e *Engine) letGo(ctx context.Context, p *pool) {
	e.mu.Lock()
	if p.pw != nil && p.pwLive() {
		e.mu.Unlock()
		return // The instance does it when it closes.
	}
	held := p.holds
	p.holds = false
	if held && p.pw != nil {
		if p.pw.shared.refs--; p.pw.shared.refs == 0 {
			delete(e.shared, sharedKey{plugin: p.key.plugin, digest: p.key.digest})
		}
	}
	e.mu.Unlock()
	if held {
		e.drop(ctx, p.d)
	}
}

// hold counts the hold of a fill, or of an abandoned compile, on d. It is
// false once nothing else holds d, whose runtime then closes.
func (e *Engine) hold(d *digestEntry) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if d.refs == 0 {
		return false
	}
	d.refs++
	return true
}

// drop releases one hold on d: at the last one the digest's runtime and
// cache close, which frees its code at the next garbage collection.
func (e *Engine) drop(ctx context.Context, d *digestEntry) {
	e.mu.Lock()
	d.refs--
	last := d.refs == 0
	if last {
		if d.counted {
			d.counted = false
			e.code -= d.accounted
		}
		if e.digests[d.digest] == d {
			delete(e.digests, d.digest)
		}
	}
	e.mu.Unlock()
	if last {
		d.close(ctx)
	}
}

// revisionCodeKey keys a snapshot's accounted compiled code in its
// filter.Shared.
type revisionCodeKey struct{}

// revisionCode is the accounted compiled code of the distinct digests the
// plugin Policies of one snapshot build.
type revisionCode struct {
	mu    sync.Mutex
	seen  map[revision.Digest]bool
	total int64
}

// addRevisionCode counts d's accounted code once per snapshot and fails
// once the snapshot's Plugins pass the compiled-code limit per Node
// (RZ-CFG-049, deterministic): the Revision's accounted code alone, over
// the distinct digests of the Plugins its chains run, computed alike by
// the online stage (Checker). Builds run in parallel, so the Build that
// passes the limit fails the activation, whichever it is. Without shared
// state, as in a test, d counts alone.
func addRevisionCode(shared filter.Shared, d *digestEntry) error {
	total := d.accounted
	if shared != nil {
		v, err := shared.Get(revisionCodeKey{}, func() (any, error) {
			return &revisionCode{seen: map[revision.Digest]bool{}}, nil
		})
		if err != nil {
			return err
		}
		rc, _ := v.(*revisionCode)
		if rc != nil {
			rc.mu.Lock()
			if !rc.seen[d.digest] {
				rc.seen[d.digest] = true
				rc.total += d.accounted
			}
			total = rc.total
			rc.mu.Unlock()
		}
	}
	if total > compiledCodeLimit {
		return fail(CodeCompiledLimit, "the Revision's Plugins account for %d bytes of compiled code, above the %d-byte limit per Node", total, compiledCodeLimit)
	}
	return nil
}

// checkCode checks the compiled-code limit for a Revision whose Plugins'
// distinct digests account for revisionCode (docs/architecture/05-wasm-
// plugin-system.md "Default limits", Compiled code per Node): beyond the
// limit alone it is deterministic, computed alike on every Node; beyond it
// with the retained code of older snapshots it is transient.
func (e *Engine) checkCode(revisionCode, newCode int64) error {
	if revisionCode > compiledCodeLimit {
		return fail(CodeCompiledLimit, "the Revision's Plugins account for %d bytes of compiled code, above the %d-byte limit per Node", revisionCode, compiledCodeLimit)
	}
	e.mu.Lock()
	retained := e.code
	e.mu.Unlock()
	if retained+newCode > compiledCodeLimit {
		return failTransient(CodeCompiledLimit, "retained compiled code of older snapshots (%d bytes) and this Revision's new Plugins (%d bytes) pass the %d-byte limit per Node", retained, newCode, compiledCodeLimit)
	}
	return nil
}

// measureCompile compiles d, checking the measured native code a cold
// compile maps against the limit: an overrun is transient
// (plugin_compiled_code_over_estimate).
func (e *Engine) measureCompile(ctx context.Context, d *digestEntry) (*runtimeEntry, error) {
	before, ok := e.measure()
	r, err := e.compiled(ctx, d)
	if err != nil || !ok {
		return r, err
	}
	after, ok := e.measure()
	if ok && after > compiledCodeLimit && after > before {
		e.log.LogAttrs(ctx, slog.LevelWarn, "plugin compiled code over its estimate",
			slog.String(catalog.KeyReason, "plugin_compiled_code_over_estimate"), slog.Int64("mapped_bytes", after))
		return nil, failTransient(CodeCompiledLimit, "the Node maps %d bytes of compiled Plugin code, above the %d-byte limit", after, compiledCodeLimit)
	}
	return r, nil
}

// configHash returns the pool key digest of an rz_configure input.
func configHash(config []byte) [32]byte { return sha256.Sum256(config) }
