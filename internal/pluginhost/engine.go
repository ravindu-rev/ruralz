// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"runtime"
	"sync"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Source fetches a Plugin artifact's guest binary by its image reference
// and digest: from the Node's artifact cache, or pulled from the registry
// (file mode) or through Ruralz Control's relay (Control mode), its digest
// and signature verified before it returns
// (docs/architecture/05-wasm-plugin-system.md "Hot-swap lifecycle", steps
// 1 and 2). A failure carries its RZ code: RZ-CFG-028 for an unavailable
// artifact or a digest mismatch, RZ-CFG-033 for a signature; a registry
// outage or a timeout is transient (IsTransient).
type Source interface {
	Fetch(ctx context.Context, image string, digest revision.Digest) ([]byte, error)
}

// Truster is implemented by a Source whose Plugin trust policy can change
// while the Node runs, as each anchor set changes a Control-mode Node's:
// Trusted returns nil when the artifact Fetch returned for digest passes
// the policy in force, and otherwise fails as Fetch does. The Engine asks
// at each activation that uses a Plugin it already loaded, so a publisher
// the policy no longer trusts is refused at the next activation
// (docs/architecture/08-security-and-identity.md "Revocation").
type Truster interface {
	Trusted(ctx context.Context, image string, digest revision.Digest) error
}

// Options configure an Engine. Every field may be left zero.
type Options struct {
	// Clock times calls, waits, breakers and limiters; nil uses
	// clock.Real().
	Clock clock.Clock
	// Logger receives guest logs and the host's own; nil discards them.
	Logger *slog.Logger
	// Status receives the degraded reasons plugin_pool_degraded,
	// plugin_parked_bound_low, plugin_memlimit and
	// plugin_compiler_missing; nil reports none.
	Status emit.NodeStatus
	// Rand is the host random source of random_bytes, random_get and key
	// signing; nil uses crypto/rand.
	Rand io.Reader
	// Procs is GOMAXPROCS; 0 reads runtime.GOMAXPROCS.
	Procs int
	// Source fetches artifacts; nil fails every fetch with RZ-CFG-028.
	Source Source
	// MemLimit returns the Go runtime's memory limit; nil reads
	// runtime/debug.SetMemoryLimit. NewEngine asks it once: a handover lowers
	// the limit for a while, which says nothing about the Node's settings
	// (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md "In-place
	// handover").
	MemLimit func() int64
	// Measure returns the native code a compile mapped, for the measured
	// overrun check; nil measures on Linux and nowhere else.
	Measure func() (int64, bool)

	// compiler reports whether wazero's compiler runs here; nil asks
	// compilerSupported.
	compiler func() bool
	// compileIn compiles an artifact in a runtime; nil asks the runtime.
	compileIn compileFunc
}

// compileFunc compiles an artifact in a runtime.
type compileFunc func(ctx context.Context, rt wazero.Runtime, bin []byte) (wazero.CompiledModule, error)

// Engine is the Node's Plugin host: the wazero runtimes and compiled code
// of every Plugin artifact a live snapshot holds, the instance pools, the
// pool manager that fills them off the request path, and the Node's Plugin
// memory accounting (docs/architecture/05-wasm-plugin-system.md
// "Runtime"). One Engine serves every snapshot of the process; ruralzd
// runs it as a filter.Component, and `ruralz plugin test` links the same
// host. It is safe for concurrent use.
type Engine struct {
	clk     clock.Clock
	log     *slog.Logger
	status  emit.NodeStatus
	rand    io.Reader
	procs   int
	source  Source
	measure func() (int64, bool)
	// memLimit is the memory limit that the Go runtime got at start.
	memLimit int64
	// compileIn compiles an artifact in its digest's runtime.
	compileIn compileFunc
	started   time.Time
	// supported is false when wazero's compiler does not run here: no
	// Plugin activates.
	supported bool

	mu      sync.Mutex
	digests map[revision.Digest]*digestEntry
	pools   map[poolKey]*pool
	// nodeCap is the Node Plugin memory cap of the newest activation;
	// reserved the linear memory every live instance reserves; external
	// what the other process of a handover reported, which new instances
	// leave free (SetExternal).
	nodeCap  int64
	reserved int64
	external int64
	// code is the accounted compiled code of every retained digest.
	code int64

	// compile admits one cold compile at a time; abandoned counts the
	// compiles past their deadline still running.
	compile   chan struct{}
	abandoned int

	// shared is what the filters of each Plugin artifact share, held by their
	// pools, and builds counts the Builds of filters. filters are the goroutines
	// that work for them beside the requests, among them those of the instances
	// that start, which starts holds; none begins once ended is set. They hear of a
	// panic in the function of a timer too.
	shared  map[sharedKey]*pwShared
	builds  int64
	filters goroutine.Group
	starts  map[*pwStarting]struct{}
	ended   bool

	// turns, under a mutex of its own, says when an instance of a filter may
	// start.
	turns pwTurns

	// work queues pools for the pool manager.
	work chan *pool
	// checks are the compiled configSchemas by their canonical bytes' hash,
	// checkOrder their insertion order, at most maxConfigChecks.
	checksMu   sync.Mutex
	checks     map[[32]byte]*configCheck
	checkOrder [][32]byte

	// published are the gauges the last PublishMetrics set.
	publishMu sync.Mutex
	published []emit.Gauge
}

// NewEngine returns an Engine; its pool manager starts with Run. On a
// platform without wazero's compiler it reports plugin_compiler_missing
// and activates no Plugin (docs/adr/0004-wasm-runtime-wazero.md).
func NewEngine(o Options) *Engine {
	e := &Engine{
		clk: o.Clock, log: o.Logger, status: o.Status, rand: o.Rand, procs: o.Procs, source: o.Source,
		measure: o.Measure, compileIn: o.compileIn,
		digests: map[revision.Digest]*digestEntry{},
		pools:   map[poolKey]*pool{},
		shared:  map[sharedKey]*pwShared{},
		starts:  map[*pwStarting]struct{}{},
		checks:  map[[32]byte]*configCheck{},
		compile: make(chan struct{}, 1),
		nodeCap: DefaultNodeCap,
	}
	if e.clk == nil {
		e.clk = clock.Real()
	}
	if e.log == nil {
		e.log = slog.New(slog.DiscardHandler)
	}
	if e.rand == nil {
		e.rand = rand.Reader
	}
	if e.procs <= 0 {
		e.procs = runtime.GOMAXPROCS(0)
	}
	e.turns.free = e.managerWorkers()
	if o.MemLimit == nil {
		o.MemLimit = goMemLimit
	}
	e.memLimit = o.MemLimit()
	if e.measure == nil {
		e.measure = measureCode
	}
	if e.compileIn == nil {
		e.compileIn = func(ctx context.Context, rt wazero.Runtime, bin []byte) (wazero.CompiledModule, error) {
			return rt.CompileModule(ctx, bin)
		}
	}
	e.started = e.clk.Now()
	if o.compiler == nil {
		o.compiler = compilerSupported
	}
	e.supported = o.compiler()
	if e.status != nil && !e.supported {
		e.status.SetDegraded(catalog.ReasonPluginCompilerMissing, "pluginhost", true)
	}
	// The work queue holds every pool at most once (pool.queued), and a
	// Node holds few pools; its capacity only bounds a burst.
	e.work = make(chan *pool, 4096)
	return e
}

// ComponentName is the Engine's filter.Component name.
const ComponentName = "plugin host"

// Name implements filter.Component.
func (*Engine) Name() string { return ComponentName }

// managerWorkers is the pool manager's worker count: max(1, GOMAXPROCS/2).
func (e *Engine) managerWorkers() int { return max(1, e.procs/2) }

// compileWorkers is wazero's compilation workers: at most max(1,
// GOMAXPROCS/4).
func (e *Engine) compileWorkers() int { return max(1, e.procs/4) }

// Run serves the pool manager until ctx is done, and returns once its
// workers exited, every pool closed, and the timers and the starts of their
// filters ended.
//
// A panic of a worker, or of one that works for filters, goes on in Run once the
// workers have ended (docs/architecture/03-data-plane.md "Goroutines"). The pools
// then stay open for the requests in flight, for which a Drain waits.
func (e *Engine) Run(ctx context.Context) error {
	e.serve(ctx)
	e.closeAll(ctx)
	e.mu.Lock()
	e.ended = true
	e.mu.Unlock()
	e.endStarts(nil)
	e.filters.Wait()
	return nil
}

// serve is the pool manager until ctx is done.
func (e *Engine) serve(ctx context.Context) {
	workers, ctx := goroutine.NewGroup(ctx)
	defer workers.Wait()
	for range e.managerWorkers() {
		workers.Go(func() { e.manage(ctx) })
	}
	workers.Go(func() { e.filters.Watch(ctx) })
}

// goFilter runs f, which works for filters beside the requests, on a goroutine
// that Run waits for. It is false, and f does not run, once Run is at its end.
func (e *Engine) goFilter(f func()) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.ended {
		e.filters.Go(f)
	}
	return !e.ended
}

// manage is one pool manager worker: it fills queued pools.
func (e *Engine) manage(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case p := <-e.work:
			p.fill(ctx)
		}
	}
}

// compilerSupported reports whether wazero's compiler runs on this
// platform: amd64 and arm64, the production platforms. Without it no
// Plugin activates.
func compilerSupported() (ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	switch runtime.GOARCH {
	case "amd64", "arm64":
	default:
		return false
	}
	cache := wazero.NewCompilationCache()
	defer func() { _ = cache.Close(context.Background()) }()
	rt := wazero.NewRuntimeWithConfig(context.Background(), wazero.NewRuntimeConfigCompiler().WithCompilationCache(cache))
	_ = rt.Close(context.Background())
	return true
}

// digestEntry is one Plugin artifact's compiled code: its binary, its
// structure, and its one runtime with a compilation cache of its own,
// whatever the limits.memoryBytes of its pools, which each instance's
// linearMemory holds. The wazero study fixed one cache per digest: closing
// the digest's runtime and cache at retire frees its code at the next
// garbage collection, which CompiledModule.Close on a cache shared by every
// digest does not guarantee.
type digestEntry struct {
	digest revision.Digest
	bin    []byte
	cache  wazero.CompilationCache
	// rt is the digest's runtime once a compile succeeded.
	rt *runtimeEntry
	// refs counts what keeps the digest's runtime and cache open, because it
	// works in them: the Builds and checks that looked the digest up, its
	// pools, their fills and the compiles that were abandoned. The last to
	// let go closes both, and nothing else does: wazero panics on a compile
	// that ends in a closed cache.
	refs int
	// accounted is the digest's accounted compiled code, and counted reports
	// that the Node's compiled code holds it, from its first pool on.
	accounted int64
	counted   bool
	// ready closes once the first compile ended, with err its failure.
	ready chan struct{}
	err   error
}

// runtimeEntry is a digest's wazero runtime and its compiled code.
type runtimeEntry struct {
	rt       wazero.Runtime
	compiled wazero.CompiledModule
}

// runtimeConfig is the configuration ADR-0004 fixes: compiler mode, the
// digest's in-memory cache, the wasm32 page maximum, so each instance's
// linearMemory sees every grow its guest makes, interruption on context
// done, the WebAssembly 2.0 features and no DWARF.
func runtimeConfig(cache wazero.CompilationCache) wazero.RuntimeConfig {
	return wazero.NewRuntimeConfigCompiler().
		WithCompilationCache(cache).
		WithMemoryLimitPages(wasmMaxPages).
		WithCloseOnContextDone(true).
		WithCoreFeatures(api.CoreFeaturesV2).
		WithDebugInfoEnabled(false)
}

// compiled returns the runtime of d, compiling d once in the compile
// queue under the cold compilation limit.
func (e *Engine) compiled(ctx context.Context, d *digestEntry) (*runtimeEntry, error) {
	e.mu.Lock()
	if r := d.rt; r != nil {
		e.mu.Unlock()
		return r, nil
	}
	e.mu.Unlock()
	r, err := e.compileRuntime(ctx, d)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if have := d.rt; have != nil {
		_ = r.rt.Close(context.WithoutCancel(ctx))
		return have, nil
	}
	d.rt = r
	return r, nil
}

// errCompileDeadline is a cold compile past its 30 s limit.
var errCompileDeadline = errors.New("the compile did not finish within the cold compilation limit")

// compileRuntime makes the runtime of d and compiles d in it: one
// compile at a time, abandoned after the cold compilation limit when no
// other abandoned compile still runs, and retried twice before the
// transient failure is returned.
func (e *Engine) compileRuntime(ctx context.Context, d *digestEntry) (*runtimeEntry, error) {
	var last error
	for range 1 + compileRetries {
		r, err := e.compileOnce(ctx, d)
		if err == nil || !errors.Is(err, errCompileDeadline) {
			return r, err
		}
		last = err
	}
	return nil, failTransient(CodeCompile, "Plugin artifact %s: %w", d.digest, last)
}

// compileOnce is one compile attempt.
func (e *Engine) compileOnce(ctx context.Context, d *digestEntry) (*runtimeEntry, error) {
	select {
	case e.compile <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	held := true
	release := func() {
		if held {
			held = false
			<-e.compile
		}
	}
	defer release()
	// The runtime outlives the activation that compiles it, and an
	// abandoned compile outlives the attempt: neither ends with ctx.
	bg := context.WithoutCancel(ctx)
	info, err := readModule(d.bin)
	if err != nil {
		return nil, fail(CodeCompile, "Plugin artifact %s does not compile: %w", d.digest, err)
	}
	rt := wazero.NewRuntimeWithConfig(bg, runtimeConfig(d.cache))
	if err := instantiateHost(bg, rt, info); err != nil {
		_ = rt.Close(bg)
		return nil, fmt.Errorf("pluginhost: host modules: %w", err)
	}
	cctx, cancel := context.WithCancel(experimental.WithCompilationWorkers(bg, e.compileWorkers()))
	done := make(chan compileResult, 1)
	go e.compileArtifact(cctx, rt, d, done)
	timer := e.clk.NewTimer(coldCompileTimeout)
	defer timer.Stop()
	var stopped error
	select {
	case r := <-done:
		cancel()
		if r.err != nil {
			_ = rt.Close(bg)
			return nil, fail(CodeCompile, "Plugin artifact %s does not compile: %s", d.digest, clip(r.err.Error()))
		}
		return &runtimeEntry{rt: rt, compiled: r.cm}, nil
	case <-timer.C():
		stopped = errCompileDeadline
	case <-ctx.Done():
		stopped = ctx.Err()
	}
	// The cancel stops a compile between functions when it runs on two or
	// more workers; a function in progress runs to its end. The compile
	// becomes the one abandoned compile a Node allows beside the next, or,
	// when one already runs, keeps the compile slot until it ends, so no
	// more than two compiles ever run.
	cancel()
	e.mu.Lock()
	abandon := e.abandoned < maxAbandoned
	if abandon {
		e.abandoned++
	}
	e.mu.Unlock()
	keepSlot := !abandon
	held = !keepSlot
	e.hold(d) // the caller lets go of the digest before the compile ends
	go e.endAbandoned(bg, rt, d, done, keepSlot)
	return nil, stopped
}

// compileResult is what a compile on a goroutine of its own came to.
type compileResult struct {
	cm  wazero.CompiledModule
	err error
}

// compileArtifact compiles d in rt and gives the result to done, which has room for it.
// An artifact on which the compiler panics does not compile, and the log has the panic.
func (e *Engine) compileArtifact(ctx context.Context, rt wazero.Runtime, d *digestEntry, done chan<- compileResult) {
	var r compileResult
	defer func() { done <- r }()
	defer goroutine.Catch(func(f goroutine.Fault) {
		r.err = f.Err()
		e.compileBroke(ctx, d, f)
	})
	r.cm, r.err = e.compileIn(ctx, rt, d.bin)
}

// endAbandoned closes what an abandoned compile of d in rt made, once that has ended, and
// gives back its place among those that run: the compile slot when it kept that. Nobody
// waits for it, so a panic in there is for the log.
func (e *Engine) endAbandoned(ctx context.Context, rt wazero.Runtime, d *digestEntry, done <-chan compileResult, keepSlot bool) {
	defer goroutine.Catch(func(f goroutine.Fault) { e.compileBroke(ctx, d, f) })
	defer func() {
		if keepSlot {
			<-e.compile
			return
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		e.abandoned--
	}()
	defer e.drop(ctx, d)
	defer func() { _ = rt.Close(ctx) }()
	if r := <-done; r.cm != nil {
		_ = r.cm.Close(ctx)
	}
}

// compileBroke logs a panic in a compile of d, or at the end of an abandoned one.
func (e *Engine) compileBroke(ctx context.Context, d *digestEntry, f goroutine.Fault) {
	e.log.ErrorContext(ctx, "plugin compile panic recovered", append([]any{catalog.KeyDigest, d.digest.String()}, faultlog.Attrs(f)...)...)
}

// clip shortens another component's error text for a diagnostic (512
// bytes, docs/architecture/02-configuration-model.md "Semantic
// validation").
func clip(s string) string {
	const limit = 512
	if len(s) <= limit {
		return s
	}
	return s[:limit] + "…"
}

// closeAll closes every pool at shutdown, whether or not its Filters did,
// and with the pools the runtimes nothing works in any more.
func (e *Engine) closeAll(ctx context.Context) {
	e.mu.Lock()
	pools := e.pools
	e.pools = map[poolKey]*pool{}
	e.mu.Unlock()
	for _, p := range pools {
		p.closeInstances(ctx)
		e.letGo(ctx, p)
	}
}

// close closes the digest's runtime and cache, whether or not ctx is
// done.
func (d *digestEntry) close(ctx context.Context) {
	bg := context.WithoutCancel(ctx)
	if r := d.rt; r != nil {
		if r.compiled != nil {
			_ = r.compiled.Close(bg)
		}
		_ = r.rt.Close(bg)
	}
	d.rt = nil
	if d.cache != nil {
		_ = d.cache.Close(bg)
	}
}
