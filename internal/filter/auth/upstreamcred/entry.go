// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstreamcred

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// MsgFetchFailed is the warning each failed fetch logs, with the name of
// the Policy, the AIProvider or the Upstream and the failure, and
// MsgFetchPanicked the error of one that panicked, with the stack as well.
const (
	MsgFetchFailed   = "upstream credential fetch failed"
	MsgFetchPanicked = "upstream credential fetch panic recovered"
)

// Failures of Get and of fetches; their messages carry no secret.
var (
	// ErrHoldoff is a miss within MinFetchInterval of a failed fetch; it
	// wraps that failure.
	ErrHoldoff = errors.New("credential endpoint failed less than the minimum fetch interval ago")
	// ErrWait is a request whose context ended while it waited for a
	// fetch; it wraps the context's cause.
	ErrWait = errors.New("request ended while waiting for the credential endpoint")
	// ErrStopped is a miss after Run returned.
	ErrStopped = errors.New("credential registry stopped")
	// ErrClosed is a miss of an entry whose last Lease closed.
	ErrClosed = errors.New("credential registry entry closed")
	// ErrExpired is a credential that expired before its fetch returned.
	ErrExpired = Failure(emit.RefreshInvalid, errors.New("credential expired before its response arrived"))
	// ErrPanic is a fetch whose Source panicked.
	ErrPanic = Failure(emit.RefreshInvalid, errors.New("credential fetch panicked"))
)

// panicked is the failure of a fetch that panicked: ErrPanic with the type of
// the value, which it holds without showing it, since the value may hold a
// secret.
type panicked struct{ fault goroutine.Fault }

// Error names the type of the value alone.
func (p panicked) Error() string { return ErrPanic.Error() + ": " + p.fault.Type() }

// Unwrap returns ErrPanic and the fault.
func (p panicked) Unwrap() []error { return []error{ErrPanic, p.fault} }

// Key identifies an entry: one per Policy, AIProvider or Upstream and fetch
// parameters, so one single-flight fetch per Policy, AIProvider or Upstream
// and Node. One of the three names is set, so a Policy, an AIProvider and an
// Upstream of one name never share an entry.
type Key struct {
	// Policy is the name of the upstream-auth Policy that sends the
	// credential.
	Policy string
	// Provider is the name of the AIProvider whose credentials obtain it.
	Provider string
	// Upstream is the name of the Upstream whose messaging.credentials
	// obtain it, which the Node signs in to a message broker with.
	Upstream string
	// Params are the fetch parameters of the Policy's type: a comparable
	// value of a type the type's package owns, so the entries of two
	// types never meet.
	Params any
	// Timeout bounds each fetch; it is positive.
	Timeout time.Duration
}

// logAttrs returns the log attributes that name the entry's holder.
func (k Key) logAttrs() []any {
	switch {
	case k.Provider != "":
		return []any{catalog.KeyResourceKind, string(v1alpha1.KindAIProvider), catalog.KeyResourceName, k.Provider}
	case k.Upstream != "":
		return []any{catalog.KeyUpstream, k.Upstream}
	default:
		return []any{catalog.KeyPolicy, k.Policy}
	}
}

// Credential is one obtained credential. It never prints: String,
// GoString and LogValue return secret.Redacted.
type Credential struct {
	// Value is what the Source obtained, which the Filters of its type
	// read.
	Value any
	// Obtained is when the credential's request was sent, the start of
	// its lifetime; Expires is when it stops being valid.
	Obtained, Expires time.Time
}

// String returns secret.Redacted.
func (Credential) String() string { return secret.Redacted }

// GoString returns secret.Redacted.
func (Credential) GoString() string { return secret.Redacted }

// LogValue returns secret.Redacted for log/slog.
func (Credential) LogValue() slog.Value { return slog.StringValue(secret.Redacted) }

// Source obtains the credentials of one entry. The Registry runs at most
// one Fetch of an entry at a time.
type Source interface {
	// Fetch obtains a credential whose lifetime starts at start, the
	// Registry clock's time of sending, reading any secret it needs from
	// secrets, the table of the entry's newest Lease. ctx ends at the
	// Key's timeout, at the end of Run and at the entry's last Close.
	// Errors carry no secret and no credential, and their reason (Failure)
	// where the request got an answer or was never sent.
	Fetch(ctx context.Context, secrets secret.Store, start time.Time) (Credential, error)
	// CloseIdleConnections closes the idle connections of the Source's
	// clients; the Registry calls it once the entry closed.
	CloseIdleConnections()
}

// Holder is what a Lease lends its entry: the secret table the entry's
// fetches read while the Lease is its newest, and the telemetry they
// record into. A nil handle records nothing; a nil Log uses the Registry's
// logger.
type Holder struct {
	Secrets secret.Store
	Log     *slog.Logger
	Age     emit.Gauge
	// Failures counts each failed fetch, and Reasons those of each
	// emit.Refresh* reason.
	Failures emit.Counter
	Reasons  [emit.NumRefreshFailureReasons]emit.Counter
}

// holder is a Lease's Holder with every handle set.
type holder struct {
	secrets  secret.Store
	log      *slog.Logger
	age      emit.Gauge
	failures emit.Counter
	reasons  [emit.NumRefreshFailureReasons]emit.Counter
}

// setAge records a credential age in whole seconds.
func (h *holder) setAge(age time.Duration) { h.age.Set(int64(age / time.Second)) }

// nopGauge and nopCounter stand in for handles a Holder leaves unset.
type (
	nopGauge   struct{}
	nopCounter struct{}
)

func (nopGauge) Add(emit.Stripe, int64)    {}
func (nopGauge) Set(int64)                 {}
func (nopCounter) Add(emit.Stripe, uint64) {}

// flight is one fetch: pending until Run starts it, then running. done
// closes once the result is set; cred and err are read only after that.
type flight struct {
	done    chan struct{}
	started bool               // guarded by entry.mu
	cancel  context.CancelFunc // set when started; guarded by entry.mu
	cred    *Credential
	err     error
}

func newFlight() *flight { return &flight{done: make(chan struct{})} }

// settle publishes the result; the caller holds entry.mu, and each flight
// settles once.
func (f *flight) settle(c *Credential, err error) {
	f.cred, f.err = c, err
	close(f.done)
}

// entry is the credential state of one Policy, AIProvider or Upstream on this
// Node.
type entry struct {
	reg *Registry
	key Key
	src Source

	// cred is the latest credential, read lock-free on the request path;
	// only a successful fetch replaces it.
	cred atomic.Pointer[Credential]

	mu sync.Mutex
	// holders are the live Leases' holders, oldest first.
	holders []*holder
	// flight is the pending or running fetch; nil when none.
	flight *flight
	// refreshAt is when Run starts the next background fetch; zero when
	// none is scheduled (no credential, or it expires first).
	refreshAt time.Time
	// lastStart is when the latest fetch started; lastErr its failure,
	// nil after a success.
	lastStart time.Time
	lastErr   error
	// closed is set when the last holder released the entry.
	closed bool
}

// Lease is one Filter's hold on an entry (Registry.Acquire). It is safe
// for concurrent use.
type Lease struct {
	e *entry
	h *holder
	// lastAge is the credential age, in whole seconds, Get last recorded,
	// so concurrent requests set the gauge once per second.
	lastAge atomic.Int64
	closed  atomic.Bool
}

// Get returns a credential valid now and the Registry clock's now: the
// held credential without a lock or a wait, else the result of the fetch
// a miss joins or starts, waited for within ctx (package documentation
// "Single flight and refresh"). That wait, and nothing else, is marked on
// wait: it is a declared remote call, no time that the gateway adds
// (docs/architecture/10-observability.md "Gateway-added time"). It records
// the credential's age when it changed.
func (l *Lease) Get(ctx context.Context, wait emit.Excluder) (Credential, time.Time, error) {
	c, now, err := l.e.get(ctx, wait)
	if err != nil {
		return Credential{}, now, err
	}
	if age := int64(now.Sub(c.Obtained) / time.Second); l.lastAge.Load() != age {
		l.lastAge.Store(age)
		l.h.age.Set(age)
	}
	return *c, now, nil
}

// Close releases the Lease; the last Lease of an entry closes it (package
// documentation "Entries"). It is idempotent.
func (l *Lease) Close() {
	if l.closed.CompareAndSwap(false, true) {
		l.e.reg.release(l.e, l.h)
	}
}

// get returns a credential valid now and the Registry clock's now.
func (e *entry) get(ctx context.Context, wait emit.Excluder) (*Credential, time.Time, error) {
	now := e.reg.clock.Now()
	if c := e.cred.Load(); c != nil && now.Before(c.Expires) {
		return c, now, nil
	}
	return e.miss(ctx, wait)
}

// miss joins the entry's fetch or creates one for Run to start, then
// waits, marked on wait, for its result or the end of ctx. Within
// MinFetchInterval of a failed fetch, once the entry closed and once Run
// returned, it fails at once.
func (e *entry) miss(ctx context.Context, wait emit.Excluder) (*Credential, time.Time, error) {
	c, f, now, err := e.join()
	if c != nil || err != nil {
		return c, now, err
	}
	wait.Enter(now)
	defer func() { wait.Leave(e.reg.clock.Now()) }()
	select {
	case <-f.done:
		if f.err != nil {
			return nil, now, f.err
		}
		return f.cred, e.reg.clock.Now(), nil
	case <-ctx.Done():
		return nil, now, fmt.Errorf("%w: %w", ErrWait, context.Cause(ctx))
	}
}

// join returns what a miss goes on with: a credential that another fetch
// brought meanwhile, the fetch to wait for, which it creates and asks Run to
// start when there is none, or why there will be none.
func (e *entry) join() (c *Credential, f *flight, now time.Time, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	now = e.reg.clock.Now()
	if c := e.cred.Load(); c != nil && now.Before(c.Expires) {
		return c, nil, now, nil
	}
	switch {
	case e.flight != nil:
		return nil, e.flight, now, nil
	case e.closed:
		return nil, nil, now, ErrClosed
	case e.reg.state.Load() == stateStopped:
		return nil, nil, now, ErrStopped
	case e.lastErr != nil && now.Before(e.lastStart.Add(MinFetchInterval)):
		return nil, nil, now, fmt.Errorf("%w: %w", ErrHoldoff, e.lastErr)
	}
	e.flight = newFlight()
	e.reg.kick()
	return nil, e.flight, now, nil
}

// hold makes h the newest holder.
func (e *entry) hold(h *holder) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.holders = append(e.holders, h)
}

// release unregisters h. The last holder closes the entry: its refresh is
// unscheduled, a pending miss fails and a running fetch is canceled. running
// reports that there is one.
func (e *entry) release(h *holder) (last, running bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if i := slices.Index(e.holders, h); i >= 0 {
		e.holders = slices.Delete(e.holders, i, i+1)
	}
	if len(e.holders) > 0 || e.closed {
		return false, false
	}
	e.closed = true
	e.refreshAt = time.Time{}
	switch f := e.flight; {
	case f == nil:
	case f.started:
		f.cancel()
		return true, true
	default:
		e.flight = nil
		f.settle(nil, ErrClosed)
	}
	return true, false
}

// dispatch starts the entry's pending fetch, or its refresh when due at
// now; it returns the refresh time when it is later, else zero.
func (e *entry) dispatch(ctx context.Context, fetches *goroutine.Group, now time.Time) time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch {
	case e.closed:
	case e.flight != nil:
		if !e.flight.started {
			e.startLocked(ctx, fetches, e.flight, now)
		}
	case e.refreshAt.IsZero():
	case now.Before(e.refreshAt):
		return e.refreshAt
	default:
		e.flight = newFlight()
		e.startLocked(ctx, fetches, e.flight, now)
	}
	return time.Time{}
}

// startLocked runs f on a goroutine owned by Run (fetches), bounded by the
// Key's timeout, with the newest holder's secret table; the caller holds
// e.mu and e is not closed, so it has a holder. A panic where the result of
// f is recorded ends Run, so the misses that wait for f fail as those after
// Run do.
func (e *entry) startLocked(ctx context.Context, fetches *goroutine.Group, f *flight, now time.Time) {
	h := e.holders[len(e.holders)-1]
	fctx, cancel := context.WithTimeout(ctx, e.key.Timeout)
	f.started, f.cancel = true, cancel
	e.lastStart, e.refreshAt = now, time.Time{}
	fetches.Go(func() {
		defer cancel()
		defer e.drop(f, ErrStopped)
		c, err := e.fetch(fctx, h, now)
		e.finish(ctx, f, c, err, now)
	})
}

// fetch runs the Source with the secret table of h, start being the
// credential's lifetime start. A panic of the Source is a failed fetch
// (docs/architecture/03-data-plane.md "Goroutines"). A fetch that fails once ctx ended
// (the end of Run, the last Close, the timeout) fails with ctx's cause,
// whatever the Source returned: the transport hands back an answer that
// races the end of ctx, and the endpoint may have written it in reply to
// the connection teardown instead of to the request, such as the empty
// 200 of a server whose handler returns when its client goes away. An
// error that carries the cause already is kept.
func (e *entry) fetch(ctx context.Context, h *holder, start time.Time) (c *Credential, err error) {
	defer goroutine.Catch(func(f goroutine.Fault) { c, err = nil, panicked{f} })
	got, err := e.src.Fetch(ctx, h.secrets, start)
	if err != nil {
		if ctx.Err() != nil && !errors.Is(err, context.Cause(ctx)) {
			return nil, fmt.Errorf("credential request: %w", context.Cause(ctx))
		}
		return nil, err
	}
	return &got, nil
}

// finish publishes the result of f, started at start, schedules the next
// fetch and records it: a success replaces the credential and schedules
// the refresh at two thirds of its lifetime; a failure keeps the
// credential and schedules the retry (retryTime). A credential already
// expired counts as a failure. A closed entry keeps nothing, and a failure
// after ctx, Run's context, ended is the shutdown's, not the endpoint's:
// it is neither recorded nor scheduled.
func (e *entry) finish(ctx context.Context, f *flight, c *Credential, err error, start time.Time) {
	now := e.reg.clock.Now()
	if err == nil && !now.Before(c.Expires) {
		c, err = nil, ErrExpired
	}
	stopping := ctx.Err() != nil
	h, held := e.record(f, c, err, start, now, stopping)
	e.reg.kick()
	switch {
	case h == nil:
		e.src.CloseIdleConnections()
	case err == nil:
		h.setAge(now.Sub(c.Obtained))
	case !stopping:
		h.failures.Add(0, 1)
		h.reasons[reasonOf(err)].Add(0, 1)
		attrs := append(e.key.logAttrs(), catalog.KeyError, err.Error())
		if stack := faultlog.Of(err); stack != nil {
			h.log.ErrorContext(ctx, MsgFetchPanicked, append(attrs, stack...)...)
		} else {
			h.log.WarnContext(ctx, MsgFetchFailed, attrs...)
		}
		if held != nil && now.Before(held.Expires) {
			h.setAge(now.Sub(held.Obtained))
		}
	}
	if e.reg.afterFetch != nil {
		e.reg.afterFetch()
	}
}

// record publishes the result of f, started at start and ended at now, and
// schedules the next fetch. It returns the newest holder, nil when the entry has
// closed, and the credential the entry holds.
func (e *entry) record(f *flight, c *Credential, err error, start, now time.Time, stopping bool) (*holder, *Credential) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.flight == f {
		e.flight = nil
	}
	var h *holder
	if !e.closed {
		h = e.holders[len(e.holders)-1]
		switch {
		case err == nil:
			e.cred.Store(c)
			e.lastErr = nil
			e.refreshAt = refreshTime(start, c.Expires)
		case !stopping:
			e.lastErr = err
			e.refreshAt = retryTime(now, start, e.cred.Load())
		}
	}
	f.settle(c, err)
	return h, e.cred.Load()
}

// drop fails f with err unless it has a result.
func (e *entry) drop(f *flight, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	select {
	case <-f.done:
		return
	default:
	}
	if e.flight == f {
		e.flight = nil
	}
	f.settle(nil, err)
}

// abandon fails a fetch Run has not started (Run is returning).
func (e *entry) abandon(err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if f := e.flight; f != nil && !f.started {
		e.flight = nil
		f.settle(nil, err)
	}
}

// refreshTime returns when a credential obtained at start and expiring at
// expires is refreshed: at two thirds of its lifetime (target), at least
// MinFetchInterval after start.
func refreshTime(start, expires time.Time) time.Time {
	life := expires.Sub(start)
	return start.Add(max(life-life/3, MinFetchInterval))
}

// retryTime returns when a failed fetch started at start and ended at now
// is retried while the held credential cur is still valid: at two thirds
// of its remaining lifetime, at least MinFetchInterval after start. It is
// zero when cur is nil or expires first, since the next miss then
// fetches.
func retryTime(now, start time.Time, cur *Credential) time.Time {
	if cur == nil || !now.Before(cur.Expires) {
		return time.Time{}
	}
	left := cur.Expires.Sub(now)
	at := now.Add(left - left/3)
	if floor := start.Add(MinFetchInterval); at.Before(floor) {
		at = floor
	}
	if !at.Before(cur.Expires) {
		return time.Time{}
	}
	return at
}
