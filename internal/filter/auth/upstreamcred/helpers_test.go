// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstreamcred

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// waitLimit bounds every wait for an event a test caused; reaching it
// fails the test instead of hanging it. No assertion depends on timing.
const waitLimit = 10 * time.Second

// testPolicy is the Policy name of most tests.
const testPolicy = "orders-credential"

// testStart is the fake clock's start time.
func testStart() time.Time { return time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC) }

// testParams are fetch parameters of a test type.
type testParams struct{ scope string }

// errEndpoint is the failure the test endpoint answers.
var errEndpoint = errors.New("endpoint refused the request")

// errLate is an answer that arrives after the fetch context ended.
var errLate = errors.New("answer to the connection teardown")

// responder answers the n-th fetch (from 1) of a fakeSource.
type responder func(ctx context.Context, n int, secrets secret.Store, start time.Time) (Credential, error)

// fakeSource is a Source whose answers a test scripts; it records every
// fetch.
type fakeSource struct {
	respond atomic.Pointer[responder]
	arrived chan int
	idle    atomic.Int32
	mu      sync.Mutex
	starts  []time.Time
	tables  []secret.Store
	ends    []bool // whether the fetch context had a deadline
}

var _ Source = (*fakeSource)(nil)

func newSource(r responder) *fakeSource {
	s := &fakeSource{arrived: make(chan int, 1024)}
	s.setResponder(r)
	return s
}

func (s *fakeSource) setResponder(r responder) { s.respond.Store(&r) }

// Fetch implements Source.
func (s *fakeSource) Fetch(ctx context.Context, secrets secret.Store, start time.Time) (Credential, error) {
	_, deadline := ctx.Deadline()
	s.mu.Lock()
	s.starts = append(s.starts, start)
	s.tables = append(s.tables, secrets)
	s.ends = append(s.ends, deadline)
	n := len(s.starts)
	s.mu.Unlock()
	s.arrived <- n
	return (*s.respond.Load())(ctx, n, secrets, start)
}

// CloseIdleConnections implements Source.
func (s *fakeSource) CloseIdleConnections() { s.idle.Add(1) }

// count returns the number of fetches started.
func (s *fakeSource) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.starts)
}

// table returns the secret table fetch n (from 1) read.
func (s *fakeSource) table(t *testing.T, n int) secret.Store {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if n < 1 || n > len(s.tables) {
		t.Fatalf("source got %d fetches, want fetch %d", len(s.tables), n)
	}
	return s.tables[n-1]
}

// waitArrival waits until fetch n started.
func (s *fakeSource) waitArrival(t *testing.T, n int) {
	t.Helper()
	deadline := time.NewTimer(waitLimit)
	defer deadline.Stop()
	for s.count() < n {
		select {
		case <-s.arrived:
		case <-deadline.C:
			t.Fatalf("fetch %d never started", n)
		}
	}
}

// issue answers every fetch n with credential "c-<n>" living life from
// the fetch's start.
func issue(life time.Duration) responder {
	return func(_ context.Context, n int, _ secret.Store, start time.Time) (Credential, error) {
		return Credential{Value: "c-" + strconv.Itoa(n), Obtained: start, Expires: start.Add(life)}, nil
	}
}

// fail answers every fetch with errEndpoint.
func fail() responder {
	return func(context.Context, int, secret.Store, time.Time) (Credential, error) {
		return Credential{}, errEndpoint
	}
}

// gate is a release signal that test cleanup also releases, so a fetch
// waiting on it never outlives the test.
type gate struct {
	ch   chan struct{}
	once sync.Once
}

func newGate(t *testing.T) *gate {
	g := &gate{ch: make(chan struct{})}
	t.Cleanup(g.open)
	return g
}

func (g *gate) open() { g.once.Do(func() { close(g.ch) }) }

// held answers with next once g opens. A fetch whose context ended first
// gets errLate, the answer an endpoint writes to a torn-down connection.
func held(g *gate, next responder) responder {
	return func(ctx context.Context, n int, secrets secret.Store, start time.Time) (Credential, error) {
		select {
		case <-g.ch:
			return next(ctx, n, secrets, start)
		case <-ctx.Done():
			return Credential{}, errLate
		}
	}
}

// recGauge records the last value set and how often it was set.
type recGauge struct{ v, sets atomic.Int64 }

func (g *recGauge) Add(_ emit.Stripe, d int64) { g.v.Add(d) }
func (g *recGauge) Set(v int64)                { g.v.Store(v); g.sets.Add(1) }

// recCounter records its total.
type recCounter struct{ n atomic.Uint64 }

func (c *recCounter) Add(_ emit.Stripe, n uint64) { c.n.Add(n) }

// syncBuffer is a log destination safe for concurrent writes.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return bytes.Clone(b.b.Bytes())
}

// fakeSecrets is a secret.Store naming itself, so a test can tell tables
// apart.
type fakeSecrets struct{ name string }

func (*fakeSecrets) Get(secret.Ref) (secret.Value, bool)               { return secret.Value{}, false }
func (*fakeSecrets) Watch(secret.Ref, func(secret.Value) error) func() { return func() {} }

// harness is a Registry on a fake clock with Run on a goroutine the test
// owns.
type harness struct {
	t        *testing.T
	clk      *clocktest.Fake
	reg      *Registry
	logs     *syncBuffer
	fetched  atomic.Int64
	fetchSig chan struct{}

	runMu     sync.Mutex
	runCancel context.CancelFunc
	runDone   chan error
}

// newHarness returns a harness whose Registry is not running yet.
func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{t: t, clk: clocktest.New(testStart()), logs: &syncBuffer{}, fetchSig: make(chan struct{}, 1)}
	h.reg = NewRegistry(Options{
		Clock:  h.clk,
		Logger: slog.New(slog.NewJSONHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		AfterFetch: func() {
			h.fetched.Add(1)
			select {
			case h.fetchSig <- struct{}{}:
			default:
			}
		},
	})
	t.Cleanup(func() { _ = h.stop() })
	return h
}

// running returns a harness whose Registry runs.
func running(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t)
	h.start()
	return h
}

// start runs the Registry on a goroutine that stop cancels and waits for,
// and returns once Run is active, so a miss right after it never meets a
// Registry that is not running yet.
func (h *harness) start() {
	h.t.Helper()
	h.runMu.Lock()
	defer h.runMu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.reg.Run(ctx) }()
	h.runCancel, h.runDone = cancel, done
	waitFor(h.t, "Run to start", func() bool { return h.reg.state.Load() == stateRunning })
}

// waitFor polls cond until it holds, failing the test at waitLimit.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(waitLimit)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("waited %v for %s", waitLimit, what)
		}
		time.Sleep(time.Millisecond)
	}
}

// advanceArmed advances the fake clock by d once Run armed its timer for
// the scheduled fetch. Run computes the timer's duration from the clock
// before arming it, so an advance between the two would arm it late by the
// advance; a real clock moves too little between them to matter.
func (h *harness) advanceArmed(d time.Duration) {
	h.t.Helper()
	waitFor(h.t, "Run to arm its timer", func() bool { return h.clk.Pending() > 0 })
	h.clk.Advance(d)
}

// stop cancels Run and returns its result once it returned; nil when Run
// is not running.
func (h *harness) stop() error {
	h.runMu.Lock()
	defer h.runMu.Unlock()
	if h.runCancel == nil {
		return nil
	}
	h.runCancel()
	err := <-h.runDone
	h.runCancel, h.runDone = nil, nil
	return err
}

// waitFetches waits until n fetches finished.
func (h *harness) waitFetches(n int64) {
	h.t.Helper()
	deadline := time.NewTimer(waitLimit)
	defer deadline.Stop()
	for h.fetched.Load() < n {
		select {
		case <-h.fetchSig:
		case <-deadline.C:
			h.t.Fatalf("%d fetches finished, want %d", h.fetched.Load(), n)
		}
	}
}

// leased is a Lease with the handles it records into.
type leased struct {
	*Lease
	age      *recGauge
	failures *recCounter
}

// acquire leases the entry of the Policy name with params on src; the
// test's cleanup closes the Lease.
func (h *harness) acquire(name string, params testParams, src *fakeSource, secrets secret.Store) leased {
	h.t.Helper()
	l := leased{age: &recGauge{}, failures: &recCounter{}}
	l.Lease = h.reg.Acquire(Key{Policy: name, Params: params, Timeout: time.Hour}, func() Source { return src }, Holder{
		Secrets: secrets, Age: l.age, Failures: l.failures,
	})
	h.t.Cleanup(l.Close)
	return l
}

// state returns the entry's refresh time and latest failure.
func (e *entry) state() (refreshAt time.Time, lastErr error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.refreshAt, e.lastErr
}

// result is one Get outcome observed on another goroutine.
type result struct {
	c   Credential
	err error
}

// getAsync runs Get on a new goroutine; the result arrives on the returned
// channel.
func getAsync(ctx context.Context, l *Lease) <-chan result {
	ch := make(chan result, 1)
	go func() {
		c, _, err := l.Get(ctx, emit.NoopExcluder())
		ch <- result{c, err}
	}()
	return ch
}

// await returns the result of getAsync, failing the test when it does not
// arrive.
func await(t *testing.T, ch <-chan result, what string) result {
	t.Helper()
	select {
	case res := <-ch:
		return res
	case <-time.After(waitLimit):
		t.Fatalf("%s: Get did not return", what)
		return result{}
	}
}

// wantValue fails unless Get returned the credential value want.
func wantValue(t *testing.T, c Credential, err error, want string) {
	t.Helper()
	if err != nil {
		t.Fatalf("Get = %v, want credential %q", err, want)
	}
	if c.Value != want {
		t.Fatalf("Get = credential %v, want %q", c.Value, want)
	}
}

// get runs Get and fails unless it returned want.
func get(t *testing.T, l *Lease, want string) {
	t.Helper()
	c, _, err := l.Get(t.Context(), emit.NoopExcluder())
	wantValue(t, c, err, want)
}
