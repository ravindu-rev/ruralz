// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package manager

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/postcommit"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// DefaultStatusInterval is how often the Manager polls driver Status for
// the breaker, eviction-policy and credentials reasons and the cleartext
// hop count (docs/architecture/11-scalability-and-distributed-state.md
// "State client and RZ-STS error codes": every 1 s).
const DefaultStatusInterval = time.Second

// statusSource holds the State Store degraded reasons the Manager raises.
const statusSource = "statestore"

// Errors of Acquire and of a rotation.
var (
	// ErrClosed reports Acquire after Close.
	ErrClosed = errors.New("manager: closed")
	// ErrNoOpener reports a driver without an opener.
	ErrNoOpener = errors.New("manager: no opener for the State Store driver")
	// ErrEmptyURL reports a rotated State Store url secret whose value is
	// empty once trimmed; the connection keeps its client.
	ErrEmptyURL = errors.New("manager: the rotated State Store url is empty")
)

// OpenError is an opener's refusal of one connection's configuration,
// which Acquire returns: Role tells the main connection (Gateway
// spec.stateStore) from the cache connection (spec.stateStore.cache), and
// Err carries the opener's RZ code (statestore.Opener).
type OpenError struct {
	// Role is the connection whose driver did not open.
	Role statestore.Role
	// Driver is the driver the configuration names.
	Driver statestore.DriverKind
	// Err is the opener's error.
	Err error
}

// Error returns "manager: open the <role> <driver> driver: <cause>".
func (e *OpenError) Error() string {
	return fmt.Sprintf("manager: open the %s %s driver: %v", roleName(e.Role), driverName(e.Driver), e.Err)
}

// Unwrap returns the opener's error.
func (e *OpenError) Unwrap() error { return e.Err }

// Openers construct the drivers. Wiring injects them, so the Manager links
// neither driver.
type Openers struct {
	// Memory opens the memory driver (memory.Open).
	Memory statestore.Opener
	// Redis opens the redis driver.
	Redis statestore.Opener
}

// Config configures a Manager.
type Config struct {
	// Deps go to every driver and give the queue its clock, metrics and
	// logger. A nil Clock is the real clock, a nil Logger discards, zero
	// Limits are statestore.DefaultLimits; a nil Status records nothing.
	// Zone is the Node's RURALZ_ZONE (setting.Settings.Zone), empty
	// without one.
	Deps statestore.Deps
	// Openers open the drivers.
	Openers Openers
	// Queue sizes the post-commit queue; zero fields take the defaults.
	Queue postcommit.Limits
	// StatusInterval is the Status poll period; 0 is
	// DefaultStatusInterval.
	StatusInterval time.Duration
}

// Handles are one snapshot's State Store handles.
type Handles struct {
	// Main serves Rate Limits and Quotas, and the Response Cache and the
	// Semantic Cache without a cache connection.
	Main *Handle
	// Cache serves the Response Cache and the Semantic Cache; it is Main
	// without a cache connection.
	Cache *Handle
}

// Release releases both handles, a shared one once: the compile step's
// undo for a snapshot that is never published.
func (hs Handles) Release() {
	if hs.Main != nil {
		hs.Main.Release()
	}
	if hs.Cache != nil {
		hs.Cache.Release()
	}
}

// Handle is a snapshot's reference to a State Store connection: Store and
// Enqueuer are valid until Release, which the snapshot calls once when
// it is freed. Later Release calls do nothing.
type Handle struct {
	m *Manager
	e *entry
	// view is the snapshot's view of a connection whose driver can change
	// under it (a rotated url secret) or takes the settings of a newer
	// snapshot (settings); nil for any other, such as the memory driver.
	view *view
	// fallback, limits, caches and shared record what this snapshot's
	// Revision uses (degraded reasons and warnings): limits a ratelimit or
	// quota Policy on this connection, caches a cache Policy on it.
	fallback, limits, caches, shared bool
	// semantic is the indexes its Semantic Cache uses on this connection.
	semantic []statestore.SemanticUse
	released atomic.Bool
}

// Store returns the connection's driver, or, for a connection whose
// driver a rotated url secret can replace or which takes the settings of a
// newer snapshot, the snapshot's view of it: each call goes to the driver
// serving the connection then, and the first call hands the driver the
// snapshot's settings (view). One handle always returns the same value.
func (h *Handle) Store() statestore.Store {
	if h.view != nil {
		return h.view
	}
	return h.e.gen.Load().driver
}

// Enqueuer returns the connection's Enqueuer: each write queues for the
// driver serving the connection when it is enqueued.
func (h *Handle) Enqueuer() statestore.Enqueuer { return h.e.enq }

// Release drops the snapshot's reference; the connection retires once no
// snapshot holds it, and its driver closes once no queued write or call
// holds that.
func (h *Handle) Release() {
	if !h.released.CompareAndSwap(false, true) {
		return
	}
	m := h.m
	m.uncount(h)
	h.e.drop()
	m.refresh()
}

// key identifies a shareable connection: memory by role only, redis by
// role, topology, URL and the stateStore.tls references. Rotations of the
// TLS values keep the driver, which follows them itself; a rotation of
// the URL value moves the connection to the new value's key.
type key struct {
	role     statestore.Role
	driver   statestore.DriverKind
	topology statestore.Topology
	url      string
	tls      tlsKey
}

// tlsKey is the comparable form of a statestore.TLS: whether it is set,
// and its references, zero when unset.
type tlsKey struct {
	set                 bool
	ca, cert, clientKey secret.Ref
}

// keyOf returns cfg's key.
func keyOf(cfg statestore.Config) key {
	k := key{role: cfg.Role, driver: cfg.Driver}
	if cfg.Driver != statestore.DriverMemory {
		k.topology, k.url = cfg.Topology, cfg.URL
		if t := cfg.TLS; t != nil {
			k.tls = tlsKey{set: true, ca: refOrZero(t.CACertificate), cert: refOrZero(t.ClientCertificate), clientKey: refOrZero(t.ClientKey)}
		}
	}
	return k
}

// refOrZero returns *r, or the zero Ref for nil; no resolvable reference is
// the zero Ref.
func refOrZero(r *secret.Ref) secret.Ref {
	if r == nil {
		return secret.Ref{}
	}
	return *r
}

// urlSource is the secret a connection's URL was read from: the reference
// and the Revision's secret table holding it; zero without one (memory).
type urlSource struct {
	ref     secret.Ref
	secrets secret.Store
}

// set reports a reference the Manager can watch.
func (s urlSource) set() bool { return s.secrets != nil && s.ref != (secret.Ref{}) }

// settings are what a connection's driver takes from a newer snapshot while
// it serves, since a Hot Reload that changes only them keeps the driver: the
// connection's zone map (statestore.ZoneSetter) and stateStore.nodes
// (statestore.NodeSetter).
type settings struct {
	zones statestore.Zones
	nodes int64
}

// settingsOf returns the settings of cfg.
func settingsOf(cfg statestore.Config) settings {
	return settings{zones: cfg.Zones, nodes: cfg.Nodes}
}

// taken reports whether d takes settings while it serves.
func taken(d statestore.Driver) bool {
	switch d.(type) {
	case statestore.ZoneSetter, statestore.NodeSetter:
		return true
	default:
		return false
	}
}

// hand gives d the settings that it takes.
func (s settings) hand(d statestore.Driver) {
	if zs, ok := d.(statestore.ZoneSetter); ok {
		zs.SetZones(s.zones)
	}
	if ns, ok := d.(statestore.NodeSetter); ok {
		ns.SetNodes(s.nodes)
	}
}

// entry is one connection: the role, driver and, for redis, topology, URL
// and TLS block references that snapshots share, and the driver serving it
// now (gen). refs counts live handles; at zero the entry retires: it leaves
// the Manager, stops watching its URL secret and drops its hold on its
// generation, whose driver then closes once no queued write or call holds
// it. A rotated URL secret value replaces the generation (rotate).
type entry struct {
	m   *Manager
	enq *enqueuer
	url urlSource
	// takes reports a driver that takes settings while it serves.
	takes bool
	gen   atomic.Pointer[generation]
	refs  atomic.Int64
	// key, cfg (the configuration a rotation reopens with, its URL the one
	// in use), limits, caches, semantic, uses, retired and stopWatch are
	// guarded by m.mu. limits counts live handles whose Revision has a
	// ratelimit or quota Policy on this connection, caches those with a
	// cache Policy on it, and semantic holds those whose Semantic Cache is
	// on it; uses is what the driver was last handed of the latter.
	key            key
	cfg            statestore.Config
	limits, caches int
	semantic       map[*Handle]struct{}
	uses           []statestore.SemanticUse
	retired        bool
	stopWatch      func()
	// held is the settings the current driver holds, and heldSeq the
	// Acquire sequence number of the snapshot that handed them: the snapshot
	// that opened the connection, or the newest whose view handed the
	// driver its own since. heldMu orders the handovers and the rotations,
	// which open the new driver with held.
	heldMu  sync.Mutex
	held    settings
	heldSeq atomic.Uint64
}

// Hold takes a handle reference while one is held, so a retired entry is
// never revived.
func (e *entry) Hold() bool { return holdRef(&e.refs) }

// drop releases one handle reference and retires the entry at zero.
func (e *entry) drop() {
	if e.refs.Add(-1) == 0 {
		e.m.retire(e)
	}
}

// hold returns the generation serving the connection, holding it for one
// call or enqueue: the current one, or the next when a rotation retired it
// meanwhile. held is false only when every generation tried is closing,
// as after the entry retired; the caller then uses it unheld, and its
// closing driver answers as a closed driver does.
func (e *entry) hold() (g *generation, held bool) {
	g = e.gen.Load()
	if g.Hold() {
		return g, true
	}
	if next := e.gen.Load(); next != g {
		g = next
		if g.Hold() {
			return g, true
		}
	}
	return g, false
}

// useSemantic hands the connection's driver the indexes that the Semantic
// Caches of its live snapshots use, each once with the longest TTL, when they
// changed. m.mu is held, so the driver learns the changes in their order.
func (e *entry) useSemantic() {
	ttl := map[statestore.SemanticIndex]time.Duration{}
	for h := range e.semantic {
		for _, u := range h.semantic {
			ttl[u.Index] = max(ttl[u.Index], u.TTL)
		}
	}
	uses := make([]statestore.SemanticUse, 0, len(ttl))
	for x, t := range ttl {
		uses = append(uses, statestore.SemanticUse{Index: x, TTL: t})
	}
	slices.SortFunc(uses, func(a, b statestore.SemanticUse) int {
		return cmp.Or(cmp.Compare(a.Index.AIModel, b.Index.AIModel), cmp.Compare(a.Index.Provider, b.Index.Provider),
			cmp.Compare(a.Index.Model, b.Index.Model), cmp.Compare(a.Index.Dimensions, b.Index.Dimensions))
	})
	if slices.Equal(uses, e.uses) {
		return
	}
	e.uses = uses
	setSemantic(e.gen.Load().driver, uses)
}

// setSemantic hands uses to a driver whose server can offer vector search.
func setSemantic(d statestore.Driver, uses []statestore.SemanticUse) {
	if h, ok := d.(statestore.SemanticHolder); ok {
		h.SetSemantic(uses)
	}
}

// holdRef increments n while it is above zero.
func holdRef(n *atomic.Int64) bool {
	for {
		v := n.Load()
		if v <= 0 {
			return false
		}
		if n.CompareAndSwap(v, v+1) {
			return true
		}
	}
}

// generation is one driver of a connection: the one its first snapshot
// opened, or one a rotation of its URL secret opened. refs counts the
// entry's hold while it is current, queued writes and calls in progress;
// at zero the driver closes on a goroutine the Manager owns.
type generation struct {
	m      *Manager
	id     string // main-1, cache-2: logs never carry the URL
	url    string // the URL the driver opened with, compared at a rotation
	driver statestore.Driver
	bind   *postcommit.Binding
	refs   atomic.Int64
	// closing is set once the close starts; guarded by m.mu.
	closing bool
}

// Write implements postcommit.Target.
func (g *generation) Write(ctx context.Context, batch []*statestore.Write) {
	g.driver.Write(ctx, batch)
}

// Hold implements postcommit.Target: a reference is taken only while one
// is held, so a closing driver is never revived.
func (g *generation) Hold() bool { return holdRef(&g.refs) }

// Release implements postcommit.Target, and ends a call's or the entry's
// hold: at zero the driver closes.
func (g *generation) Release() {
	if g.refs.Add(-1) == 0 {
		g.m.closeGen(g)
	}
}

// enqueuer is a connection's Enqueuer: each write queues for the
// generation serving the connection, held while it enqueues, so a
// rotation in between never drops it.
type enqueuer struct{ e *entry }

// Enqueue implements statestore.Enqueuer.
func (q *enqueuer) Enqueue(class statestore.WriteClass, w *statestore.Write) bool {
	g, held := q.e.hold()
	if held {
		defer g.Release()
	}
	return g.bind.Enqueue(class, w)
}

// viewFor returns the view of e for the snapshot acquired as seq with the
// settings set, or nil when e's driver never changes and takes no settings
// (the memory driver).
func (e *entry) viewFor(seq uint64, set settings) *view {
	if !e.takes && !e.url.set() {
		return nil
	}
	return &view{e: e, seq: seq, set: set}
}

// view is one snapshot's view of a connection. Each call goes to the
// generation serving the connection when it starts, held until it ends, so
// a rotated URL secret moves later calls to the new driver while a call
// in progress finishes on the old one
// (docs/architecture/11-scalability-and-distributed-state.md "State client
// and RZ-STS error codes").
//
// A driver that takes settings while it serves is kept by a Hot Reload that
// changes only those, and uses the changed ones from the swap on. The first
// call through the view hands the driver the snapshot's settings, unless the
// snapshot that opened the connection or a newer one already handed it its
// own: a snapshot's Filters and revalidation workers call the State Store
// only once it serves, so the settings change at the first call after the
// swap, a snapshot that is never published never changes them, and the calls
// of older snapshots still running after the swap keep the newer ones.
type view struct {
	e   *entry
	seq uint64
	set settings
}

var (
	_ statestore.Store            = (*view)(nil)
	_ statestore.SemanticAdmitter = (*view)(nil)
	_ statestore.SemanticChecker  = (*view)(nil)
)

// Consume adopts the snapshot's settings, then runs the serving driver's
// Consume.
func (v *view) Consume(ctx context.Context, rb *statestore.RequestBudget, calls []*statestore.Call) int {
	v.adopt()
	g, held := v.e.hold()
	if held {
		defer g.Release() //nolint:contextcheck // A last reference starts the driver's close on a goroutine the Manager owns, which no call's context bounds.
	}
	return g.driver.Consume(ctx, rb, calls)
}

// Read adopts the snapshot's settings, then runs the serving driver's Read.
func (v *view) Read(ctx context.Context, rb *statestore.RequestBudget, calls []*statestore.Call) {
	v.adopt()
	g, held := v.e.hold()
	if held {
		defer g.Release() //nolint:contextcheck // A last reference starts the driver's close on a goroutine the Manager owns, which no call's context bounds.
	}
	g.driver.Read(ctx, rb, calls)
}

// Write adopts the snapshot's settings, then runs the serving driver's
// Write.
func (v *view) Write(ctx context.Context, batch []*statestore.Write) {
	v.adopt()
	g, held := v.e.hold()
	if held {
		defer g.Release() //nolint:contextcheck // A last reference starts the driver's close on a goroutine the Manager owns, which no call's context bounds.
	}
	g.driver.Write(ctx, batch)
}

// AdmitStoreBytes runs the serving driver's AdmitStoreBytes.
func (v *view) AdmitStoreBytes(key statestore.CacheKey, n int) bool {
	return v.e.gen.Load().driver.AdmitStoreBytes(key, n)
}

// AdmitSemanticBytes runs the serving driver's AdmitSemanticBytes; a driver
// without memory rules admits everything.
func (v *view) AdmitSemanticBytes(key *statestore.SemanticKey, n int) bool {
	a, ok := v.e.gen.Load().driver.(statestore.SemanticAdmitter)
	return !ok || a.AdmitSemanticBytes(key, n)
}

// CheckSemantic runs the serving driver's CheckSemantic, held as for the
// lookup that it stands for.
func (v *view) CheckSemantic(ctx context.Context, rb *statestore.RequestBudget, c *statestore.Call) *statestore.Error {
	g, held := v.e.hold()
	if held {
		defer g.Release() //nolint:contextcheck // A last reference starts the driver's close on a goroutine the Manager owns, which no call's context bounds.
	}
	return statestore.CheckSemantic(ctx, g.driver, rb, c)
}

// Supports runs the serving driver's Supports.
func (v *view) Supports(c statestore.Capability) bool { return v.e.gen.Load().driver.Supports(c) }

// RoundTrips runs the serving driver's RoundTrips.
func (v *view) RoundTrips() bool { return v.e.gen.Load().driver.RoundTrips() }

// adopt hands the serving driver the snapshot's settings unless the
// connection holds those of this snapshot or of a newer one: one atomic load
// once the handover is done, a lock only for the handover itself.
func (v *view) adopt() {
	e := v.e
	if !e.takes || e.heldSeq.Load() >= v.seq {
		return
	}
	e.heldMu.Lock()
	defer e.heldMu.Unlock()
	if e.heldSeq.Load() >= v.seq {
		return
	}
	v.set.hand(e.gen.Load().driver)
	e.held = v.set
	e.heldSeq.Store(v.seq)
}

// status is the State Store status the Manager last applied: memory is a
// live main connection on the memory driver, fallback one it is on for
// lack of a State Store, noVectors a Semantic Cache whose deployment offers
// no vector search, and nodes the published Node count.
type status struct {
	memory, fallback, breaker, eviction, unauth, shared, noVectors bool
	hops                                                           int
	nodes                                                          int64
}

// multiplied reports the memory driver in a Cluster of several Nodes,
// each of which then admits every Rate Limit and Quota in full
// (docs/_meta/foundation-pack.md section 8.8).
func (s status) multiplied() bool { return s.memory && s.nodes > 1 }

// unknown reports the memory fallback without a Node count, so the limits
// may be multiplied.
func (s status) unknown() bool { return s.fallback && s.nodes == 0 }

// probe is one live driver read by refresh.
type probe struct {
	driver                   statestore.Driver
	limits, caches, semantic bool
}

// Manager owns the Node's State Store drivers and post-commit queue. It is
// safe for concurrent use.
type Manager struct {
	deps    statestore.Deps
	clk     clock.Clock
	log     *slog.Logger
	status  emit.NodeStatus
	openers Openers
	queue   *postcommit.Queue
	every   time.Duration

	mu     sync.Mutex
	closed bool // Acquire refuses, and URL rotations open nothing
	shut   bool // Close is closing every driver
	// entries maps keys to the connections snapshots share; conns holds
	// every connection not retired, mapped or not; gens holds every
	// generation whose driver is open or closing.
	entries map[key]*entry
	conns   map[*entry]struct{}
	gens    map[*generation]struct{}
	seq     uint64
	// acquires numbers the Acquire calls, so the handles of a newer
	// snapshot carry a greater sequence number (view).
	acquires uint64
	// live counts drivers opened and not yet closed; drained closes when
	// it is 0 after shut.
	live          int
	drained       chan struct{}
	drainedClosed bool
	fallback      int // live handles on the memory fallback
	shared        int // live handles whose Response Cache shares the limit store
	cancels       map[uint64]context.CancelFunc
	nextCancel    uint64
	closeErrs     []error

	// statusMu serializes refresh; last and scratch belong to it.
	statusMu sync.Mutex
	last     status
	scratch  []probe

	stopWatch context.CancelFunc
	watchDone chan struct{}
	finished  chan struct{}
	// running takes the faults of the Manager's goroutines, the queue's and the
	// drivers', which go on in Run.
	running goroutine.Group
}

// New returns a Manager and starts its post-commit writers and status
// poll, which Close stops; Run watches them. ctx supplies values only.
func New(ctx context.Context, cfg Config) *Manager {
	deps := cfg.Deps
	if deps.Clock == nil {
		deps.Clock = clock.Real()
	}
	if deps.Logger == nil {
		deps.Logger = slog.New(slog.DiscardHandler)
	}
	if deps.Limits == (statestore.Limits{}) {
		deps.Limits = statestore.DefaultLimits()
	}
	if deps.InFlight == nil {
		// One ceiling for the Node: every driver shares it, and its use is
		// the Node's ruralz_state_inflight_calls.
		deps.InFlight = statestore.NewInFlight(deps.Limits.InFlight, deps.Metrics)
	}
	every := cfg.StatusInterval
	if every <= 0 {
		every = DefaultStatusInterval
	}
	m := &Manager{
		deps: deps, clk: deps.Clock, log: deps.Logger, status: deps.Status, openers: cfg.Openers, every: every,
		entries: map[key]*entry{}, conns: map[*entry]struct{}{}, gens: map[*generation]struct{}{},
		drained: make(chan struct{}), cancels: map[uint64]context.CancelFunc{},
		watchDone: make(chan struct{}), finished: make(chan struct{}),
	}
	m.deps.Fault = m.running.Fail
	m.queue = postcommit.New(ctx, m.deps, cfg.Queue)
	wctx, stop := context.WithCancel(context.WithoutCancel(ctx))
	m.stopWatch = stop
	goroutine.Go(func() { m.watch(wctx) }, m.running.Fail)
	return m
}

// Run watches the goroutines of the Manager, of the post-commit queue and of
// the drivers until ctx ends and returns nil. A panic of one that works for no
// single call goes on in Run. They end with Close, not with ctx.
func (m *Manager) Run(ctx context.Context) error {
	m.running.Watch(ctx)
	return nil
}

// Acquire returns new handles for one snapshot of spec: each handle holds
// one reference, released once by the snapshot. A connection whose key is
// open is shared; another is opened through its opener, which never
// dials. On error no reference is left held.
func (m *Manager) Acquire(ctx context.Context, spec Spec) (Handles, error) {
	hs, unused, err := m.acquire(ctx, spec)
	if unused != nil {
		unused.drop() //nolint:contextcheck // A last reference starts the driver's close on a goroutine the Manager owns, which no call's context bounds.
	}
	if err == nil || unused != nil {
		m.refresh()
	}
	return hs, err
}

// acquire is Acquire without the refresh. On an error it also returns the
// connection that it took a reference of, which the caller drops.
func (m *Manager) acquire(ctx context.Context, spec Spec) (Handles, *entry, error) {
	mainCfg := spec.Main
	mainCfg.Role = statestore.RoleMain
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return Handles{}, nil, ErrClosed
	}
	m.acquires++
	seq := m.acquires
	me, err := m.entryLocked(ctx, mainCfg, sourceOf(spec.MainURL, spec.Secrets), seq)
	if err != nil {
		return Handles{}, nil, err
	}
	ce := me
	var cacheSet settings
	if spec.Cache != nil {
		cacheCfg := *spec.Cache
		cacheCfg.Role = statestore.RoleCache
		cacheSet = settingsOf(cacheCfg)
		if ce, err = m.entryLocked(ctx, cacheCfg, sourceOf(spec.CacheURL, spec.Secrets), seq); err != nil {
			return Handles{}, me, err
		}
	}
	main := &Handle{
		m: m, e: me, view: me.viewFor(seq, settingsOf(mainCfg)),
		fallback: mainCfg.Source == statestore.SourceFallback,
		limits:   spec.Limits,
		caches:   spec.Caches && ce == me,
		shared:   spec.Limits && spec.Caches && sameDeployment(me, ce),
	}
	hs := Handles{Main: main, Cache: main}
	if ce != me {
		hs.Cache = &Handle{m: m, e: ce, view: ce.viewFor(seq, cacheSet), caches: spec.Caches}
	}
	hs.Cache.semantic = slices.Clone(spec.Semantic)
	m.countLocked(main, 1)
	if hs.Cache != main {
		m.countLocked(hs.Cache, 1)
	}
	return hs, nil, nil
}

// sourceOf returns the URL source of ref in secrets, zero without ref.
func sourceOf(ref *secret.Ref, secrets secret.Store) urlSource {
	if ref == nil {
		return urlSource{}
	}
	return urlSource{ref: *ref, secrets: secrets}
}

// sameDeployment reports whether the Response Cache's connection writes to
// the deployment holding limit keys: one redis connection, or two to one URL.
// The memory driver keeps room for the counters beside its cache entries, so
// there it does not. m.mu is held.
func sameDeployment(main, cache *entry) bool {
	a, b := main.key, cache.key
	return a.driver == statestore.DriverRedis && b.driver == statestore.DriverRedis && a.topology == b.topology && a.url == b.url
}

// uncount takes the released handle h out of the counters.
func (m *Manager) uncount(h *Handle) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.countLocked(h, -1)
}

// countLocked adds d, 1 for an acquired handle and -1 for a released one, to
// the counters h contributes to, and hands the driver the indexes that the
// Semantic Caches left use. The last handle of a connection leaves the driver
// those it has, for the stores still queued for it.
func (m *Manager) countLocked(h *Handle, d int) {
	if h.fallback {
		m.fallback += d
	}
	if h.shared {
		m.shared += d
	}
	if h.limits {
		h.e.limits += d
	}
	if h.caches {
		h.e.caches += d
	}
	switch {
	case len(h.semantic) == 0:
	case d > 0:
		h.e.semantic[h] = struct{}{}
	default:
		delete(h.e.semantic, h)
	}
	if d > 0 || h.e.refs.Load() > 1 {
		h.e.useSemantic()
	}
}

// entryLocked returns cfg's open connection with a new reference, or opens
// one for the snapshot acquired as seq, whose settings the new driver opens
// with (settingsOf). A connection whose URL came from a secret (src)
// watches it: the watch is registered before the URL's latest value is
// read, so a rotation since SpecOf read it opens the connection on the
// rotated value, and none is lost before the watch.
func (m *Manager) entryLocked(ctx context.Context, cfg statestore.Config, src urlSource, seq uint64) (*entry, error) {
	k := keyOf(cfg)
	if e := m.entries[k]; e != nil && e.Hold() {
		return e, nil
	}
	open := m.openerOf(cfg.Driver)
	if open == nil {
		return nil, fmt.Errorf("%w %s", ErrNoOpener, driverName(cfg.Driver))
	}
	e := &entry{m: m, semantic: map[*Handle]struct{}{}}
	if cfg.Driver != statestore.DriverMemory && src.set() {
		e.url = src
		e.stopWatch = src.secrets.Watch(src.ref, func(v secret.Value) error { return m.rotate(e, v) }) //nolint:contextcheck // A rotation runs after Acquire returns, so Acquire's context would be stale.
		if u, ok := urlOf(src.secrets, src.ref); ok && u != cfg.URL {
			cfg.URL = u
			k = keyOf(cfg)
			if x := m.entries[k]; x != nil && x.Hold() {
				e.retired = true
				e.stopWatch()
				return x, nil
			}
		}
	}
	d, err := open(ctx, cfg, m.deps)
	if err == nil && d == nil {
		err = fmt.Errorf("manager: the %s opener returned no driver", driverName(cfg.Driver))
	} else if err != nil {
		err = &OpenError{Role: cfg.Role, Driver: cfg.Driver, Err: err}
	}
	if err != nil {
		e.retired = true
		if e.stopWatch != nil {
			e.stopWatch()
		}
		return nil, err
	}
	e.takes = taken(d)
	e.enq = &enqueuer{e: e}
	e.key, e.cfg, e.held = k, cfg, settingsOf(cfg)
	e.heldSeq.Store(seq)
	e.refs.Store(1)
	e.gen.Store(m.newGenLocked(cfg, d))
	m.entries[k] = e
	m.conns[e] = struct{}{}
	m.log.InfoContext(ctx, "state store driver opened", slog.String("store", e.gen.Load().id), slog.String("driver", driverName(cfg.Driver)),
		slog.String("topology", topologyName(cfg.Topology)), slog.String("config_source", sourceName(cfg.Source)))
	return e, nil
}

// newGenLocked returns the generation of d, opened for cfg, holding the
// entry's reference.
func (m *Manager) newGenLocked(cfg statestore.Config, d statestore.Driver) *generation {
	m.seq++
	g := &generation{m: m, id: roleName(cfg.Role) + "-" + strconv.FormatUint(m.seq, 10), url: cfg.URL, driver: d}
	g.bind = m.queue.Bind(g)
	g.refs.Store(1)
	m.gens[g] = struct{}{}
	m.live++
	return g
}

// rotate is the watch of a connection's URL secret: a rotated value v
// that differs from the URL in use opens a new driver for the connection
// at once, off the request path, as a changed URL does at a Hot Reload
// (docs/architecture/11-scalability-and-distributed-state.md "State client
// and RZ-STS error codes"). Calls move to the new driver, which dials,
// authenticates and loads its scripts under the reconnect pacing, and
// later writes queue for it; the old driver closes once the writes queued
// for it are written or dropped and its calls in progress end. The
// connection moves to the new URL's key, so a later Revision resolving the
// rotated value shares it. A value the opener refuses keeps the old
// driver, and the error, which never carries the URL, is the watcher's
// rotation failure.
func (m *Manager) rotate(e *entry, v secret.Value) error {
	b := v.Reveal()
	u := string(bytes.Trim(b, " \t\r\n"))
	clear(b)
	// The watch has no caller context; the opener reads values only.
	ctx := context.Background()
	g, old, err := m.replace(ctx, e, u)
	if g == nil {
		return err
	}
	m.log.InfoContext(ctx, "state store url rotated: a new driver serves the connection", slog.String("store", g.id),
		slog.String("replaces", old.id), slog.String("driver", driverName(e.cfg.Driver)), slog.String("topology", topologyName(e.cfg.Topology)))
	old.Release()
	m.refresh()
	return nil
}

// replace opens a driver for e on the URL u and has it serve the connection in
// place of old. It returns no driver when u is the URL in use or e is gone, and
// with the error of an opener that refuses u.
func (m *Manager) replace(ctx context.Context, e *entry, u string) (g, old *generation, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	old = e.gen.Load()
	if m.closed || e.retired || old == nil || u == old.url {
		return nil, nil, nil
	}
	if u == "" {
		return nil, nil, ErrEmptyURL
	}
	open := m.openerOf(e.cfg.Driver)
	if open == nil {
		return nil, nil, fmt.Errorf("%w %s", ErrNoOpener, driverName(e.cfg.Driver))
	}
	e.heldMu.Lock()
	defer e.heldMu.Unlock()
	cfg := e.cfg
	cfg.URL, cfg.Zones, cfg.Nodes = u, e.held.zones, e.held.nodes
	d, err := open(ctx, cfg, m.deps)
	if err == nil && d == nil {
		err = fmt.Errorf("manager: the %s opener returned no driver", driverName(cfg.Driver))
	} else if err != nil {
		err = &OpenError{Role: cfg.Role, Driver: cfg.Driver, Err: err}
	}
	if err != nil {
		// The resolver logs the refusal, counts it in
		// ruralz_config_secret_rotation_failures_total and raises
		// secret_rotation_failed until a value opens.
		return nil, nil, err
	}
	g = m.newGenLocked(cfg, d)
	if len(e.uses) > 0 {
		setSemantic(d, e.uses) // before a call reaches it
	}
	e.gen.Store(g)
	e.cfg.URL = u
	if m.entries[e.key] == e {
		delete(m.entries, e.key)
	}
	e.key.url = u
	if m.entries[e.key] == nil {
		m.entries[e.key] = e
	}
	return g, old, nil
}

// openerOf returns the opener of driver d, or nil.
func (m *Manager) openerOf(d statestore.DriverKind) statestore.Opener {
	switch d {
	case statestore.DriverMemory:
		return m.openers.Memory
	case statestore.DriverRedis:
		return m.openers.Redis
	default:
		return nil
	}
}

// retire removes e, whose last handle is gone, stops its watch and drops
// its hold on its generation.
func (m *Manager) retire(e *entry) {
	m.mu.Lock()
	if e.retired {
		m.mu.Unlock()
		return
	}
	e.retired = true
	if m.entries[e.key] == e {
		delete(m.entries, e.key)
	}
	delete(m.conns, e)
	stop := e.stopWatch
	e.stopWatch = nil
	g := e.gen.Load()
	m.mu.Unlock()
	if stop != nil {
		stop()
	}
	g.Release()
	m.refresh()
}

// closeGen starts closing g's driver, whose last reference is gone.
func (m *Manager) closeGen(g *generation) {
	m.mu.Lock()
	if g.closing {
		m.mu.Unlock()
		return
	}
	g.closing = true
	m.closeLocked(context.Background(), g)
	m.mu.Unlock()
}

// closeLocked starts closing g's driver on a goroutine the Manager owns;
// Close cuts every close short when its context ends. A panic of the driver is
// a failed close.
func (m *Manager) closeLocked(parent context.Context, g *generation) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	id := m.nextCancel
	m.nextCancel++
	m.cancels[id] = cancel
	goroutine.Go(func() {
		err := goroutine.Try(func() error { return g.driver.Close(ctx) })
		if err != nil {
			m.log.WarnContext(ctx, "state store driver close failed", append([]any{"store", g.id, catalog.KeyError, err.Error()}, faultlog.Of(err)...)...)
		} else {
			m.log.InfoContext(ctx, "state store driver closed", slog.String("store", g.id))
		}
		cancel()
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.cancels, id)
		delete(m.gens, g)
		if err != nil && m.shut {
			m.closeErrs = append(m.closeErrs, fmt.Errorf("manager: close %s: %w", g.id, err))
		}
		m.live--
		if m.shut && m.live == 0 {
			m.drainLocked()
		}
	}, m.running.Fail)
}

// drainLocked closes drained once.
func (m *Manager) drainLocked() {
	if !m.drainedClosed {
		m.drainedClosed = true
		close(m.drained)
	}
}

// cancelCloses cuts every running driver close short.
func (m *Manager) cancelCloses() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, cancel := range m.cancels {
		cancel()
	}
}

// Close flushes the post-commit queue (up to 1.9 s, or until ctx ends),
// stops the status poll and the URL watches, closes every driver, held
// handles' drivers and rotated-out ones included, and clears the State
// Store degraded reasons. When ctx ends first, driver closes are cut
// short and Close returns ctx's error with the close errors. Acquire then
// fails with ErrClosed; Release still works. Later calls wait for the
// first and return nil.
func (m *Manager) Close(ctx context.Context) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		select {
		case <-m.finished:
			return nil
		case <-ctx.Done():
			return fmt.Errorf("manager: close: %w", ctx.Err())
		}
	}
	m.closed = true
	m.mu.Unlock()
	defer close(m.finished)

	var errs []error
	if err := m.queue.Close(ctx); err != nil {
		errs = append(errs, err)
	}
	m.stopWatch()
	<-m.watchDone

	m.mu.Lock()
	m.shut = true
	var stops []func()
	for e := range m.conns {
		e.retired = true
		if e.stopWatch != nil {
			stops = append(stops, e.stopWatch)
			e.stopWatch = nil
		}
	}
	clear(m.conns)
	clear(m.entries)
	for g := range m.gens {
		if !g.closing {
			g.closing = true
			m.closeLocked(ctx, g)
		}
	}
	if m.live == 0 {
		m.drainLocked()
	}
	m.mu.Unlock()
	for _, stop := range stops {
		stop()
	}

	select {
	case <-m.drained:
	case <-ctx.Done():
		m.cancelCloses()
		<-m.drained
		errs = append(errs, fmt.Errorf("manager: close: %w", ctx.Err()))
	}
	m.mu.Lock()
	errs = append(errs, m.closeErrs...)
	m.mu.Unlock()

	m.statusMu.Lock()
	m.apply(status{})
	m.statusMu.Unlock()
	return errors.Join(errs...)
}

// watch polls driver Status every interval until ctx ends.
func (m *Manager) watch(ctx context.Context) {
	defer close(m.watchDone)
	t := m.clk.NewTimer(m.every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C():
			m.refresh()
			t.Reset(m.every)
		}
	}
}

// refresh recomputes the State Store status from the live handles, the
// drivers serving the live connections and the published Node count and
// applies the changes; it does nothing once Close began closing drivers.
func (m *Manager) refresh() {
	m.statusMu.Lock()
	defer m.statusMu.Unlock()
	nodes := m.deps.Nodes()
	m.mu.Lock()
	if m.shut {
		m.mu.Unlock()
		return
	}
	v := status{fallback: m.fallback > 0, shared: m.shared > 0, nodes: nodes}
	list := m.scratch[:0]
	for e := range m.conns {
		v.memory = v.memory || (e.key.driver == statestore.DriverMemory && e.key.role == statestore.RoleMain)
		list = append(list, probe{driver: e.gen.Load().driver, limits: e.limits > 0, caches: e.caches > 0, semantic: len(e.semantic) > 0})
	}
	m.mu.Unlock()
	for _, p := range list {
		st := p.driver.Status()
		v.breaker = v.breaker || st.BreakerNotClosed
		// Limit keys need noeviction, and so does the Semantic Cache, whose
		// caps an evicted key would falsify; a connection a cache Policy
		// uses takes noeviction or volatile-ttl ("Response caching").
		v.eviction = v.eviction || ((p.limits || p.semantic) && st.EvictionPolicy == statestore.No) ||
			(p.caches && st.CacheEvictionPolicy == statestore.No)
		v.noVectors = v.noVectors || (p.semantic && st.SemanticSearch == statestore.No)
		v.unauth = v.unauth || st.Unauthenticated
		if st.Cleartext {
			v.hops++
		}
	}
	clear(list)
	m.scratch = list[:0]
	m.apply(v)
}

// apply sets every reason and the hop count that changed since the last
// status, and logs the startup warnings when their condition begins.
func (m *Manager) apply(v status) {
	last := m.last
	m.last = v
	if v.fallback && !last.fallback {
		m.log.Warn("no State Store is configured: the memory driver multiplies every Rate Limit and Quota by the Node count")
	}
	if v.multiplied() && !last.multiplied() {
		m.log.Warn("the memory driver serves a Cluster of several Nodes: every Rate Limit and Quota is multiplied by the Node count", "nodes", v.nodes)
	}
	if v.shared && !last.shared {
		m.log.Warn("the Response Cache shares the State Store that holds Rate Limit and Quota keys")
	}
	if m.status == nil {
		return
	}
	reasons := [...]struct {
		r        catalog.Reason
		was, now bool
	}{
		{catalog.ReasonStateStoreMemoryFallback, last.unknown(), v.unknown()},
		{catalog.ReasonStateStoreMemoryMultiNode, last.multiplied(), v.multiplied()},
		{catalog.ReasonStateStoreBreakerOpen, last.breaker, v.breaker},
		{catalog.ReasonStateStoreEvictionPolicy, last.eviction, v.eviction},
		{catalog.ReasonStateStoreUnauthenticated, last.unauth, v.unauth},
		{catalog.ReasonSemanticCacheUnsupported, last.noVectors, v.noVectors},
	}
	for _, r := range reasons {
		if r.was != r.now {
			m.status.SetDegraded(r.r, statusSource, r.now)
		}
	}
	if v.hops != last.hops {
		m.status.SetCleartextHops(catalog.HopStateStore, v.hops)
	}
}

// driverName returns the configuration name of d.
func driverName(d statestore.DriverKind) string {
	switch d {
	case statestore.DriverMemory:
		return "memory"
	case statestore.DriverRedis:
		return "redis"
	default:
		return "unknown"
	}
}

// topologyName returns the configuration name of t, "" for none.
func topologyName(t statestore.Topology) string {
	switch t {
	case statestore.TopologyStandalone:
		return "standalone"
	case statestore.TopologyCluster:
		return "cluster"
	case statestore.TopologySentinel:
		return "sentinel"
	default:
		return ""
	}
}

// roleName names a role in logs and generation ids.
func roleName(r statestore.Role) string {
	switch r {
	case statestore.RoleMain:
		return "main"
	case statestore.RoleCache:
		return "cache"
	default:
		return "unknown"
	}
}

// sourceName names where a configuration came from.
func sourceName(s statestore.Source) string {
	switch s {
	case statestore.SourceGateway:
		return "gateway"
	case statestore.SourceEnv:
		return "env"
	case statestore.SourceFallback:
		return "fallback"
	default:
		return "unknown"
	}
}
