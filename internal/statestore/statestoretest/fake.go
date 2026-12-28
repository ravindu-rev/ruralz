// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package statestoretest is the State Store test kit: Fake, a
// statestore.Driver that answers every call itself, for tests that need a
// driver but no State Store; Model, the reference arithmetic of the GCRA,
// Quota and Token Budget scripts; and RunConformance, the driver
// conformance suite the memory driver runs in its unit tests and the redis
// driver runs against local and CI servers. It is imported by tests only
// (depguard testsupport).
package statestoretest

import (
	"context"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/statestore"
)

// Fake is a statestore.Driver that answers every call it attempts
// itself: every consumptive call is allowed (Remaining 0) and every Token
// Budget reserved whatever its limits, every lookup misses and every write
// applies. It attempts a round trip only within its per-request deadline,
// on its Clock, failing its calls with RZ-STS-004
// (statestore.ErrNotAttempted) otherwise, and with RZ-STS-002
// (statestore.ErrFailed) once closed. Adjacent consumptive calls with an
// equal config.key digest merge into one script_multi round trip. It
// supports scripts, and vector search for the Semantic Cache with Semantic.
// The zero value is ready to use; Fake is safe for concurrent use.
type Fake struct {
	// Semantic, when set, answers the Semantic Cache lookups and stores, for
	// any index; without it they fail with RZ-STS-005.
	Semantic *SemanticModel
	// Clock is the clock of the Node and of the store; nil is the real one.
	Clock clock.Clock

	mu     sync.Mutex
	closed bool
}

// now returns the Fake's time.
func (f *Fake) now() time.Time {
	if f.Clock == nil {
		return clock.Real().Now()
	}
	return f.Clock.Now()
}

var _ statestore.Driver = (*Fake)(nil)

// Status implements statestore.Driver: no degraded reason.
func (f *Fake) Status() statestore.Status { return statestore.Status{} }

// Close implements statestore.Driver; later calls fail with RZ-STS-002.
func (f *Fake) Close(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

// Supports implements statestore.Store: scripts, and Vector Sets with
// Semantic.
func (f *Fake) Supports(c statestore.Capability) bool {
	has := statestore.CapScripts
	if f.Semantic != nil {
		has |= statestore.CapVectorSets
	}
	return has&c == c
}

// RoundTrips implements statestore.Store.
func (f *Fake) RoundTrips() bool { return true }

// AdmitStoreBytes implements statestore.Store: every store fits.
func (f *Fake) AdmitStoreBytes(statestore.CacheKey, int) bool { return true }

// consumptiveDigest returns the config.key digest of a GCRA, Quota or
// Budget call.
func consumptiveDigest(c *statestore.Call) (statestore.Digest, bool) {
	switch c.Kind {
	case statestore.OpGCRA:
		return c.GCRA.Digest, true
	case statestore.OpQuota:
		return c.Quota.Digest, true
	case statestore.OpBudget:
		return c.Budget.Digest, true
	default:
		return statestore.Digest{}, false
	}
}

// attempt reports the failure of every call of one round trip, nil when
// it is attempted: RZ-STS-004 once the per-request deadline, or the
// context's without a budget, leaves no time, and RZ-STS-002 once closed.
func (f *Fake) attempt(ctx context.Context, rb *statestore.RequestBudget, policy time.Duration) *statestore.Error {
	if !f.budget(ctx, rb, policy) {
		return statestore.ErrNotAttempted
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return statestore.ErrFailed
	}
	if rb != nil {
		// The answer takes no time.
		rb.Begin(f.now())
		rb.Spend(0)
	}
	return nil
}

// budget reports whether the per-request deadline, or the context
// deadline alone without a budget, leaves the round trip time.
func (f *Fake) budget(ctx context.Context, rb *statestore.RequestBudget, policy time.Duration) bool {
	if ctx.Err() != nil {
		return false
	}
	now := f.now()
	if rb != nil {
		_, ok := rb.CallTimeout(ctx, now, policy)
		return ok
	}
	if dl, ok := ctx.Deadline(); ok {
		policy = min(policy, dl.Sub(now))
	}
	return policy > 0
}

// Consume implements statestore.Store.
func (f *Fake) Consume(ctx context.Context, rb *statestore.RequestBudget, calls []*statestore.Call) int {
	if len(calls) == 0 {
		return 0
	}
	n := groupLen(calls)
	group := calls[:n]
	trip, batch := statestore.TripSingle, -1
	if n > 1 {
		trip, batch = statestore.TripScriptMulti, 0
	}
	policy := group[0].Timeout
	for _, c := range group {
		policy = min(policy, c.Timeout)
	}
	err := f.attempt(ctx, rb, policy)
	now := f.now()
	for _, c := range group {
		c.Batch, c.Trip, c.Elapsed = batch, trip, 0
		if c.Kind == statestore.OpBudget {
			c.Budget.Reset()
		}
		if err != nil {
			c.Done, c.Err = false, err
			continue
		}
		c.Done, c.Err = true, nil
		switch c.Kind {
		case statestore.OpGCRA:
			g := &c.GCRA
			g.Allowed, g.Denied, g.RetryAfter, g.ServerNow = true, -1, 0, now
			for i := range min(len(g.Out), len(g.Limits)) {
				g.Out[i] = statestore.GCRAOutcome{}
			}
		case statestore.OpQuota:
			q := &c.Quota
			q.Allowed, q.Used, q.RetryAfter, q.ServerNow = true, 1, 0, now
			q.WindowStart = now
			if wm := q.Window.Milliseconds(); wm > 0 {
				ms := now.UnixMilli()
				q.WindowStart = time.UnixMilli(ms - ms%wm).UTC()
			}
		case statestore.OpBudget:
			if !c.Budget.Valid() {
				c.Done, c.Err = false, statestore.ErrFailed
				continue
			}
			reserveAll(&c.Budget, now)
		default:
			c.Done, c.Err = false, statestore.ErrFailed
		}
	}
	return n
}

// reserveAll answers b as an empty State Store without limits does at now.
func reserveAll(b *statestore.Budget, now time.Time) {
	b.Allowed, b.Reserved, b.ServerNow, b.Offered = true, true, now, now
	for i := range b.Limits {
		l := &b.Limits[i]
		w := statestore.QuotaWindowOf(now.UnixMilli(), l.Window, l.Month)
		l.WindowStart, l.WindowEnd = time.UnixMilli(w.Start).UTC(), time.UnixMilli(w.End).UTC()
		l.Used = l.Amount
	}
}

// groupLen returns the length of the longest prefix of calls (at least
// one) that merges into one round trip: consumptive calls with an equal
// config.key digest.
func groupLen(calls []*statestore.Call) int {
	n := 1
	if d0, ok := consumptiveDigest(calls[0]); ok {
		for n < len(calls) {
			d, ok := consumptiveDigest(calls[n])
			if !ok || d != d0 {
				break
			}
			n++
		}
	}
	return n
}

// Read implements statestore.Store: every Response Cache lookup misses, and
// Semantic answers those of the Semantic Cache.
func (f *Fake) Read(ctx context.Context, rb *statestore.RequestBudget, calls []*statestore.Call) {
	batch, others := -1, 0
	var policy time.Duration
	for i, c := range calls {
		if c.Kind == statestore.OpSemanticGet {
			f.semanticGet(ctx, rb, c)
			continue
		}
		if others++; others == 1 {
			batch, policy = i, c.Timeout
		}
		policy = min(policy, c.Timeout)
	}
	if others == 0 {
		return
	}
	if others == 1 {
		batch = -1
	}
	err := f.attempt(ctx, rb, policy)
	for _, c := range calls {
		if c.Kind == statestore.OpSemanticGet {
			continue
		}
		c.Batch, c.Trip, c.Elapsed = batch, statestore.TripPipeline, 0
		if err != nil {
			c.Done, c.Err = false, err
			continue
		}
		c.Done, c.Err = true, nil
		l := &c.Lookup
		if !l.SkipToken {
			l.Token, l.HasToken = statestore.Token{}, false
		}
		l.Partition, l.Names, l.Found, l.Entry, l.Resident = false, "", false, l.Entry[:0], 0
	}
}

// semanticGet answers one Semantic Cache lookup.
func (f *Fake) semanticGet(ctx context.Context, rb *statestore.RequestBudget, c *statestore.Call) {
	c.Done, c.Err, c.Batch, c.Trip, c.Elapsed = false, nil, -1, statestore.TripSingle, 0
	if c.Semantic != nil {
		c.Semantic.Reset()
	}
	if f.Semantic == nil {
		c.Err = statestore.ErrUnsupported
		return
	}
	if c.Err = f.attempt(ctx, rb, c.Timeout); c.Err != nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.now()
	if c.Done = f.Semantic.Lookup(nil, now, now, c.Semantic); !c.Done {
		c.Err = statestore.ErrFailed
	}
}

var _ statestore.SemanticChecker = (*Fake)(nil)

// CheckSemantic implements statestore.SemanticChecker: the failures of a
// lookup that Read does not attempt.
func (f *Fake) CheckSemantic(ctx context.Context, rb *statestore.RequestBudget, c *statestore.Call) *statestore.Error {
	if f.Semantic == nil {
		return statestore.ErrUnsupported
	}
	return f.attempt(ctx, rb, c.Timeout)
}

// Write implements statestore.Store: every write applies, but one with a
// zero timeout or an ended context, which is not attempted (RZ-STS-004),
// every write once closed (RZ-STS-002), and a Semantic Cache store, which
// Semantic decides or which finds none (RZ-STS-005).
func (f *Fake) Write(ctx context.Context, batch []*statestore.Write) {
	f.mu.Lock()
	closed := f.closed
	f.mu.Unlock()
	for _, w := range batch {
		w.Err, w.Applied = nil, false
		switch {
		case ctx.Err() != nil || w.Timeout <= 0:
			w.Err = statestore.ErrNotAttempted
		case closed:
			w.Err = statestore.ErrFailed
		case w.Kind == statestore.OpSemanticSet && f.Semantic == nil:
			w.Err = statestore.ErrUnsupported
		case w.Kind == statestore.OpSemanticSet:
			f.semanticSet(w)
		default:
			w.Applied = true
		}
	}
}

// semanticSet runs one Semantic Cache store.
func (f *Fake) semanticSet(w *statestore.Write) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.now()
	if !f.Semantic.Store(nil, now, now, w.Semantic) {
		w.Err = statestore.ErrFailed
		return
	}
	w.Applied = w.Semantic.Outcome == statestore.SemanticStored
}
