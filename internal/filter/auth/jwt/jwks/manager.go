// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jwks

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/identity"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
)

// Fetch scheduling (Security and identity, "JWT and OIDC").
const (
	// PrefetchTimeout bounds how long a Revision compile waits for the
	// first fetches of its issuers: "Nodes prefetch issuers, 16 at once,
	// within 5 s (target) ... and activate even if a fetch fails".
	PrefetchTimeout = 5 * time.Second
	// MaxConcurrentFetches is the most fetches in flight at once.
	MaxConcurrentFetches = 16
	// FetchTimeout bounds one fetch, redirects and body read included: the
	// prefetch bound, so no fetch outlasts a compile's wait.
	FetchTimeout = PrefetchTimeout
	// RefreshInterval spaces the fetches an unknown kid triggers: "at most
	// one refresh per issuer per 30 s (target), honoring Retry-After".
	RefreshInterval = 30 * time.Second
)

// RetryInterval is the delay before a failed fetch is retried when the
// response named no later Retry-After: 30 s (target), the unknown-kid
// refresh interval.
const RetryInterval = RefreshInterval

// MaxRedirects bounds the https redirects a fetch follows, each hop
// re-checked by the egress guard: 3 (target).
const MaxRedirects = 3

// componentName names the Manager in logs and shutdown errors.
const componentName = "jwks"

// ErrRunning reports a second concurrent Run.
var ErrRunning = errors.New("jwks: manager already running")

// Source is one issuer's key set: the iss value tokens carry and the https
// jwksUrl its keys come from.
type Source struct {
	Issuer string
	URL    string
}

// Options configures a Manager.
type Options struct {
	// Guard is the egress guard (RURALZ_FETCH_ALLOW); nil applies the
	// default deny table.
	Guard *egress.Guard
	// TLS is the client configuration; nil means
	// tlsconf.IdentityProvider(). It is cloned and verification is never
	// disabled (egress.ClientOptions).
	TLS *tls.Config
	// Clock schedules refreshes; nil means clock.Real().
	Clock clock.Clock
	// Logger receives fetch failures and recoveries; nil discards them.
	Logger *slog.Logger
	// Status receives jwks_stale; nil records nothing.
	Status emit.NodeStatus
	// Revoker is consulted on every key load, and followed when it is an
	// identity.KeyRevoker: its revoked keys leave the sets in use at once.
	// Nil means identity.NopRevoker.
	Revoker identity.Revoker
}

// Manager fetches, caches and refreshes the key sets of every issuer the
// active snapshots name. It is safe for concurrent use.
type Manager struct {
	client  *http.Client
	clock   clock.Clock
	log     *slog.Logger
	status  emit.NodeStatus
	revoker identity.Revoker
	// follow is revoker when its revoked keys change while the Node runs;
	// nil otherwise.
	follow identity.KeyRevoker
	// wake has room for one signal: a new due fetch, a nudge or a
	// completed fetch.
	wake    chan struct{}
	running atomic.Bool

	mu      sync.Mutex
	entries map[Source]*entry
}

var _ filter.Component = (*Manager)(nil)

// entry is the shared state of one Source.
type entry struct {
	src Source
	// where names the Source in logs and errors, with any password in the
	// URL redacted.
	where string
	// holder is the entry's jwks_stale source name.
	holder string

	keys atomic.Pointer[Keys]
	// nudgeAt is the earliest time, in Unix nanoseconds, a Nudge may
	// schedule a fetch: RefreshInterval after the last fetch began.
	nudgeAt atomic.Int64

	// Guarded by Manager.mu.
	refs       int
	next       time.Time // when the next fetch is due
	inflight   bool
	changed    <-chan struct{} // closed once the revoked keys changed since the fetch in flight began
	retryAfter time.Time       // no fetch before
	failing    bool            // the last fetch failed; jwks_stale is raised
	removed    bool
	// kids names the keys of the last document read, and revoked the ones
	// of them that were revoked at the last look.
	kids, revoked []string
	// done is closed when the next fetch completes (or the entry is
	// removed), then replaced.
	done chan struct{}
}

// New returns a Manager; call Run to start fetching.
func New(o Options) *Manager {
	tlsCfg := o.TLS
	if tlsCfg == nil {
		tlsCfg = tlsconf.IdentityProvider()
	}
	m := &Manager{
		client: o.Guard.Client(egress.ClientOptions{
			TLS:          tlsCfg,
			MaxRedirects: MaxRedirects,
			Timeout:      FetchTimeout,
			MaxBodyBytes: MaxDocumentBytes,
		}),
		clock:   o.Clock,
		log:     o.Logger,
		status:  o.Status,
		revoker: o.Revoker,
		wake:    make(chan struct{}, 1),
		entries: map[Source]*entry{},
	}
	if m.clock == nil {
		m.clock = clock.Real()
	}
	if m.log == nil {
		m.log = slog.New(slog.DiscardHandler)
	}
	if m.revoker == nil {
		m.revoker = identity.NopRevoker{}
	}
	m.follow, _ = m.revoker.(identity.KeyRevoker)
	return m
}

// Name implements filter.Component.
func (m *Manager) Name() string { return componentName }

// Run fetches due key sets until ctx is done, then cancels the fetches in
// flight and returns after their goroutines exited. Only one Run may be
// active at a time (ErrRunning). A panic of a fetch is a fetch that failed;
// one where its outcome is recorded goes on in Run
// (docs/architecture/03-data-plane.md "Goroutines").
func (m *Manager) Run(ctx context.Context) error {
	if !m.running.CompareAndSwap(false, true) {
		return ErrRunning
	}
	defer m.running.Store(false)
	defer m.client.CloseIdleConnections()
	fetches, ctx := goroutine.NewGroup(ctx)
	defer fetches.Wait()
	slots := make(chan struct{}, MaxConcurrentFetches)
	changed := m.applyRevoked(ctx)
	for {
		next := m.dispatch(ctx, fetches, slots)
		var (
			t  clock.Timer
			tc <-chan time.Time
		)
		if !next.IsZero() {
			t = m.clock.NewTimerAt(next)
			tc = t.C()
		}
		select {
		case <-ctx.Done():
		case <-m.wake:
		case <-tc:
		case <-changed:
			changed = m.applyRevoked(ctx)
		}
		if t != nil {
			t.Stop()
		}
		if ctx.Err() != nil {
			return nil
		}
	}
}

// dispatch starts the due fetches that fit in the free slots, in due order,
// and returns when the next entry not yet due is; zero when none. Due
// entries left without a slot wait for a completion's wake.
func (m *Manager) dispatch(ctx context.Context, fetches *goroutine.Group, slots chan struct{}) (earliest time.Time) {
	due, earliest := m.takeDue(slots)
	for _, e := range due {
		fetches.Go(func() {
			defer m.signal()
			defer func() { <-slots }()
			m.complete(ctx, e, m.fetch(ctx, e))
		})
	}
	return earliest
}

// takeDue returns the due entries that fit in the free slots, in due order,
// each with a slot and its fetch counted as in flight, and when the next
// entry not yet due is; zero when none.
func (m *Manager) takeDue(slots chan<- struct{}) (due []*entry, earliest time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.clock.Now()
	for _, e := range m.entries {
		switch {
		case e.inflight:
		case !e.next.After(now):
			due = append(due, e)
		case earliest.IsZero() || e.next.Before(earliest):
			earliest = e.next
		}
	}
	slices.SortFunc(due, func(a, b *entry) int {
		return cmp.Or(a.next.Compare(b.next), cmp.Compare(a.src.Issuer, b.src.Issuer), cmp.Compare(a.src.URL, b.src.URL))
	})
	started := due[:0]
	for _, e := range due {
		if len(slots) == cap(slots) {
			break
		}
		slots <- struct{}{}
		e.inflight = true
		if m.follow != nil {
			e.changed = m.follow.KeysChanged()
		}
		e.nudgeAt.Store(now.Add(RefreshInterval).UnixNano())
		started = append(started, e)
	}
	return started, earliest
}

// applyRevoked takes the keys revoked since they were fetched out of the
// sets in use, and schedules a fetch of every Source that held one, whose
// issuer has replaced it or still serves it, and of every Source that left
// a key out whose entry is gone; complete does so for a fetch in flight. It
// returns the channel closed at the next change of the revoked keys; nil,
// which never fires, when there is none to follow.
func (m *Manager) applyRevoked(ctx context.Context) <-chan struct{} {
	if m.follow == nil {
		return nil
	}
	// The channel comes first: a change behind it is seen by the next call.
	changed := m.follow.KeysChanged()
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.clock.Now()
	for _, e := range m.entries {
		evicted := false
		if held := e.keys.Load(); held != nil {
			ks := held.without(m.revokedOf(e))
			evicted = ks != held
			if ks.Len() == 0 {
				ks = nil
			}
			e.keys.Store(ks)
		}
		if differs := m.lookAt(ctx, e); !e.inflight && (evicted || differs) {
			e.fetchAt(now)
		}
	}
	return changed
}

// revokedOf reports the revoked kids of e's issuer.
func (m *Manager) revokedOf(e *entry) func(kid string) bool {
	return func(kid string) bool { return m.revoker.RevokedKey(e.src.Issuer, kid) }
}

// lookAt notes which keys of e's last document are revoked, reports them,
// since the issuer serves them still, and returns whether they are others
// than before. Callers hold m.mu.
func (m *Manager) lookAt(ctx context.Context, e *entry) (differs bool) {
	revoked := m.revokedOf(e)
	before := e.revoked
	e.revoked = nil
	for _, kid := range e.kids {
		if revoked(kid) {
			e.revoked = append(e.revoked, kid)
		}
	}
	if m.follow != nil {
		m.follow.ObserveKeys(e.src.Issuer, e.src.URL, e.revoked)
	}
	if slices.Equal(before, e.revoked) {
		return false
	}
	if n := len(e.revoked); n > 0 {
		m.log.WarnContext(ctx, "an issuer serves revoked keys, which are not loaded", slog.String(catalog.KeyComponent, componentName),
			slog.String(catalog.KeyReference, e.where), slog.Int(catalog.KeyCount, n))
	} else {
		m.log.InfoContext(ctx, "an issuer serves no revoked key any more", slog.String(catalog.KeyComponent, componentName),
			slog.String(catalog.KeyReference, e.where))
	}
	return true
}

// fetchAt makes e due at now, or as soon as its Retry-After allows, unless
// it is due earlier. Callers hold m.mu.
func (e *entry) fetchAt(now time.Time) {
	if now.Before(e.retryAfter) {
		now = e.retryAfter
	}
	if now.Before(e.next) {
		e.next = now
	}
}

// raced reports whether the revoked keys changed since e's fetch in flight
// began. Callers hold m.mu and ask it after they looked at the revoked keys:
// a change they saw has closed the channel by then, and Run applies one that
// they did not see.
func (e *entry) raced() bool {
	select {
	case <-e.changed:
		return true
	default:
		return false
	}
}

// signal wakes Run without blocking.
func (m *Manager) signal() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// result is one fetch's outcome: err, or the keys of the document, which
// may hold none that is usable.
type result struct {
	keys       *Keys
	err        error
	retryAfter time.Time
}

// fetch gets and parses e's document. A panic on the way is the failure of
// this fetch.
func (m *Manager) fetch(ctx context.Context, e *entry) (r result) {
	err := goroutine.Try(func() error {
		r = m.get(ctx, e)
		return nil
	})
	if err != nil {
		return result{err: e.fetchError(err)}
	}
	return r
}

// get is fetch without its guard.
func (m *Manager) get(ctx context.Context, e *entry) result {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.src.URL, http.NoBody)
	if err != nil {
		return result{err: e.fetchError(err)}
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return result{err: e.fetchError(err)}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return result{
			err:        e.fetchError(fmt.Errorf("status %d", resp.StatusCode)),
			retryAfter: retryAfter(resp.Header, m.clock.Now()),
		}
	}
	doc, err := io.ReadAll(resp.Body)
	if err != nil {
		return result{err: e.fetchError(err)}
	}
	ks, err := readKeys(doc, e.src.Issuer, m.revoker, m.clock.Now(), Lifetime(resp.Header))
	if err != nil {
		return result{err: e.fetchError(err)}
	}
	return result{keys: ks}
}

// fetchError names the Source in a fetch failure.
func (e *entry) fetchError(err error) error {
	return fmt.Errorf("jwks: %s: %w", e.where, err)
}

// newEntry returns the entry of s, due for a fetch at now.
func newEntry(s Source, now time.Time) *entry {
	u := s.URL
	if p, err := url.Parse(s.URL); err == nil {
		u = p.Redacted()
	}
	return &entry{
		src:    s,
		where:  fmt.Sprintf("issuer %q from %s", s.Issuer, u),
		holder: "jwks " + s.Issuer + " " + u,
		next:   now,
		done:   make(chan struct{}),
	}
}

// complete records a fetch's outcome: a new key set refreshes at half its
// lifetime; a failure, a document without a usable key included, keeps the
// last set, raises jwks_stale and retries after RetryInterval or
// Retry-After, whichever is later. A fetch ended by Run's shutdown records
// nothing.
func (m *Manager) complete(ctx context.Context, e *entry, r result) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e.inflight = false
	if e.removed {
		return
	}
	if r.keys != nil {
		// A key may have been revoked while its document was on its way.
		r.keys = r.keys.without(m.revokedOf(e))
		e.kids = r.keys.kids
		m.lookAt(ctx, e)
		if err := r.keys.usable(); err != nil {
			r.err = e.fetchError(err)
		}
	}
	switch {
	case ctx.Err() != nil:
		e.next = m.clock.Now()
	case r.err == nil:
		e.keys.Store(r.keys)
		e.next = r.keys.Fetched().Add(r.keys.Expires().Sub(r.keys.Fetched()) / 2)
		e.retryAfter = time.Time{}
		if e.failing {
			e.failing = false
			m.setStale(e, false)
		}
	default:
		now := m.clock.Now()
		e.retryAfter = r.retryAfter
		e.next = now.Add(RetryInterval)
		if r.retryAfter.After(e.next) {
			e.next = r.retryAfter
		}
		m.logFailure(ctx, r.err, e.failing)
		if !e.failing {
			e.failing = true
			m.setStale(e, true)
		}
	}
	if e.raced() && r.keys != nil && (r.keys.revoked > 0 || len(e.revoked) > 0) {
		// The document may be older than the change: ask once more.
		e.fetchAt(m.clock.Now())
	}
	e.changed = nil
	close(e.done)
	e.done = make(chan struct{})
}

// logFailure reports a fetch that failed with err, after another one that
// failed when again is set: a panic with its stack, each time.
func (m *Manager) logFailure(ctx context.Context, err error, again bool) {
	attrs := []any{catalog.KeyComponent, componentName, catalog.KeyError, err.Error()}
	stack := faultlog.Of(err)
	switch {
	case stack != nil:
		m.log.ErrorContext(ctx, "jwks fetch panic recovered", append(attrs, stack...)...)
	case again:
		m.log.DebugContext(ctx, "jwks fetch failed again", attrs...)
	default:
		m.log.WarnContext(ctx, "jwks fetch failed", attrs...)
	}
}

// setStale raises or clears jwks_stale for e. Callers hold m.mu.
func (m *Manager) setStale(e *entry, on bool) {
	if m.status != nil {
		m.status.SetDegraded(catalog.ReasonJWKSStale, e.holder, on)
	}
}

// Handle is one reference to a Source's key set, held by a Filter from
// Build to Close.
type Handle struct {
	m *Manager
	e *entry
	// wait is the fetch Acquire scheduled for a Source without usable
	// keys; nil when there is nothing to wait for.
	wait     <-chan struct{}
	released atomic.Bool
}

// Acquire returns one Handle per source, in order, each holding a
// reference until Release. A Source not yet known gets an entry; one
// without usable keys at the Manager's current time is fetched at once,
// or as soon as its Retry-After allows, and its Handle waits for that
// fetch (Wait).
func (m *Manager) Acquire(srcs []Source) []*Handle {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.clock.Now()
	hs := make([]*Handle, len(srcs))
	wake := false
	for i, s := range srcs {
		e := m.entries[s]
		if e == nil {
			e = newEntry(s, now)
			m.entries[s] = e
		}
		e.refs++
		h := &Handle{m: m, e: e}
		if ks := e.keys.Load(); ks == nil || ks.Expired(now) {
			if !e.inflight && now.Before(e.next) && !now.Before(e.retryAfter) {
				e.next = now
			}
			if e.inflight || !now.Before(e.next) {
				h.wait = e.done
				wake = true
			}
		}
		hs[i] = h
	}
	if wake {
		m.signal()
	}
	return hs
}

// Round bounds the waits of one Revision compile: every Wait of the round
// ends by the same deadline.
type Round struct{ deadline time.Time }

// NewRound starts a round ending PrefetchTimeout from now.
func (m *Manager) NewRound() *Round { return &Round{deadline: m.clock.Now().Add(PrefetchTimeout)} }

// Wait blocks until the fetch each Handle waits for has completed, the
// round has ended or ctx is done; Handles with nothing to wait for return
// at once. The outcome of the fetches does not matter: the compile goes on
// either way.
func (m *Manager) Wait(ctx context.Context, r *Round, hs []*Handle) {
	var t clock.Timer
	defer func() {
		if t != nil {
			t.Stop()
		}
	}()
	for _, h := range hs {
		if h.wait == nil {
			continue
		}
		select {
		case <-h.wait:
			continue
		default:
		}
		if t == nil {
			if !m.clock.Now().Before(r.deadline) {
				return
			}
			t = m.clock.NewTimerAt(r.deadline)
		}
		tc := t.C()
		select {
		case <-h.wait:
		case <-tc:
			return
		case <-ctx.Done():
			return
		}
	}
}

// Source returns the handle's Source.
func (h *Handle) Source() Source { return h.e.src }

// Keys returns the Source's current key set; nil before the first
// successful fetch. The set may have expired (Keys.Expired).
func (h *Handle) Keys() *Keys { return h.e.keys.Load() }

// Nudge asks for a fetch because a token named an unknown kid, or the
// issuer had no usable keys, at now: it schedules one at once unless a
// fetch began less than RefreshInterval ago, one is in flight, or the last
// response's Retry-After has not passed. It never blocks.
func (h *Handle) Nudge(now time.Time) {
	e := h.e
	if now.UnixNano() < e.nudgeAt.Load() {
		return
	}
	m := h.m
	m.mu.Lock()
	if e.removed || e.inflight || now.UnixNano() < e.nudgeAt.Load() || now.Before(e.retryAfter) {
		m.mu.Unlock()
		return
	}
	e.nudgeAt.Store(now.Add(RefreshInterval).UnixNano())
	if now.Before(e.next) {
		e.next = now
	}
	m.mu.Unlock()
	m.signal()
}

// Release drops the handle's reference; the last one removes the Source's
// keys, stops its refreshes and clears its jwks_stale. It is idempotent.
func (h *Handle) Release() {
	if !h.released.CompareAndSwap(false, true) {
		return
	}
	m, e := h.m, h.e
	m.mu.Lock()
	defer m.mu.Unlock()
	e.refs--
	if e.refs > 0 {
		return
	}
	if m.entries[e.src] == e {
		delete(m.entries, e.src)
	}
	e.removed = true
	close(e.done)
	e.done = make(chan struct{})
	if e.failing {
		e.failing = false
		m.setStale(e, false)
	}
	if m.follow != nil {
		m.follow.ObserveKeys(e.src.Issuer, e.src.URL, nil)
	}
}
