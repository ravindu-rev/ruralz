// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstreamcred

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

// ComponentName is the Registry's filter.Component name.
const ComponentName = "upstream credential registry"

// MinFetchInterval is the shortest time between the starts of two fetches
// of one entry: 1 s. It floors the refresh and retry times, and a miss
// within it of a failed fetch fails at once instead of starting another,
// so a failing endpoint gets at most one request per MinFetchInterval per
// Policy, AIProvider or Upstream and Node however many requests arrive.
const MinFetchInterval = time.Second

// ErrRunning reports a Run while another Run of the same Registry is
// active.
var ErrRunning = errors.New("upstreamcred: registry already running")

// Registry states.
const (
	stateIdle int32 = iota
	stateRunning
	stateStopped
)

// Options configure a Registry.
type Options struct {
	// Clock drives credential lifetimes, refreshes and MinFetchInterval;
	// nil uses clock.Real().
	Clock clock.Clock
	// Logger receives fetch failures when a Holder has no logger; nil
	// discards them.
	Logger *slog.Logger
	// AfterFetch, when set, is called after every fetch published its
	// result and scheduled the next one; tests synchronize on it.
	AfterFetch func()
}

// Registry is the upstream credential registry: the Node-wide
// filter.Component holding one entry per Policy, AIProvider or Upstream and
// fetch parameters (package documentation). The upstream-auth Factories build
// their Filters on it, and the credentials of AIProviders and those for
// message brokers are obtained through it.
type Registry struct {
	clock      clock.Clock
	log        *slog.Logger
	afterFetch func()
	// wake asks Run for a scheduling pass (capacity 1, sent without
	// blocking).
	wake chan struct{}
	// state is stateIdle before the first Run, stateRunning during one,
	// stateStopped after.
	state atomic.Int32

	mu      sync.Mutex // guards entries; taken before any entry.mu
	entries map[Key]*entry
}

var _ filter.Component = (*Registry)(nil)

// NewRegistry returns an idle Registry; the supervisor runs it (Run).
func NewRegistry(o Options) *Registry {
	r := &Registry{
		clock:      o.Clock,
		log:        o.Logger,
		afterFetch: o.AfterFetch,
		wake:       make(chan struct{}, 1),
		entries:    map[Key]*entry{},
	}
	if r.clock == nil {
		r.clock = clock.Real()
	}
	if r.log == nil {
		r.log = slog.New(slog.DiscardHandler)
	}
	return r
}

// Name implements filter.Component.
func (*Registry) Name() string { return ComponentName }

// Acquire returns a Lease on the entry of k, creating the entry, with the
// Source newSource returns, when the Registry holds none, and makes h its
// newest holder. It fetches nothing: the first Get does. Close the Lease
// once its snapshot retires, or the entry keeps refreshing.
func (r *Registry) Acquire(k Key, newSource func() Source, h Holder) *Lease {
	hd := &holder{secrets: h.Secrets, log: h.Log, age: h.Age, failures: h.Failures, reasons: h.Reasons}
	if hd.log == nil {
		hd.log = r.log
	}
	if hd.age == nil {
		hd.age = nopGauge{}
	}
	if hd.failures == nil {
		hd.failures = nopCounter{}
	}
	for i := range hd.reasons {
		if hd.reasons[i] == nil {
			hd.reasons[i] = nopCounter{}
		}
	}
	l := &Lease{e: r.hold(k, newSource, hd), h: hd}
	l.lastAge.Store(-1)
	return l
}

// hold returns the entry of k, which it creates when there is none, with hd as
// its newest holder.
func (r *Registry) hold(k Key, newSource func() Source, hd *holder) *entry {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.entries[k]
	if e == nil {
		e = &entry{reg: r, key: k, src: newSource()}
		r.entries[k] = e
	}
	e.hold(hd)
	return e
}

// Run starts the fetches the entries need, a miss's at once and a refresh
// at its time, each on a goroutine it owns, until ctx is done. It then
// fails the misses no fetch serves yet, cancels the running fetches and
// returns nil after they exited; later misses fail at once. A panic where
// the result of a fetch is recorded goes on in Run. A Run while another is
// active returns ErrRunning.
func (r *Registry) Run(ctx context.Context) error {
	if !r.state.CompareAndSwap(stateIdle, stateRunning) && !r.state.CompareAndSwap(stateStopped, stateRunning) {
		return ErrRunning
	}
	fetches, ctx := goroutine.NewGroup(ctx)
	defer fetches.Wait()
	defer r.stop()
	for {
		next := r.dispatch(ctx, fetches)
		var timer clock.Timer
		var fire <-chan time.Time
		if !next.IsZero() {
			timer = r.clock.NewTimerAt(next)
			fire = timer.C()
		}
		select {
		case <-ctx.Done():
		case <-r.wake:
		case <-fire:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return nil
		}
	}
}

// stop has the misses fail from now on, those included that wait for a fetch Run
// has not started.
func (r *Registry) stop() {
	r.state.Store(stateStopped)
	for _, e := range r.list() {
		e.abandon(ErrStopped)
	}
}

// dispatch starts every due fetch and returns the earliest later refresh
// time, zero when none is scheduled.
func (r *Registry) dispatch(ctx context.Context, fetches *goroutine.Group) time.Time {
	now := r.clock.Now()
	var next time.Time
	for _, e := range r.list() {
		if at := e.dispatch(ctx, fetches, now); !at.IsZero() && (next.IsZero() || at.Before(next)) {
			next = at
		}
	}
	return next
}

// Len returns the number of entries the Registry holds: one per Policy,
// AIProvider or Upstream and fetch parameters some live Lease holds.
func (r *Registry) Len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.entries)
}

// list returns the current entries.
func (r *Registry) list() []*entry {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Collect(maps.Values(r.entries))
}

// kick asks Run for a scheduling pass without blocking.
func (r *Registry) kick() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// release unregisters h from e, which the last holder closes, and then the
// idle connections of its Source.
func (r *Registry) release(e *entry, h *holder) {
	if last, running := r.unregister(e, h); last && !running {
		// A running fetch closes them once it returns (finish).
		e.src.CloseIdleConnections()
	}
}

// unregister takes h off e; the last holder closes e (entry.release), which
// then leaves the Registry, so a later Acquire of its key starts afresh.
func (r *Registry) unregister(e *entry, h *holder) (last, running bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	last, running = e.release(h)
	if last && r.entries[e.key] == e {
		delete(r.entries, e.key)
	}
	return last, running
}
