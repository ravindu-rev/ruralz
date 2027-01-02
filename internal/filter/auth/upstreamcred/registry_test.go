// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstreamcred

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// TestSingleFlight checks that Gets missing together share one fetch per
// Policy and Node, and all of them get its credential.
func TestSingleFlight(t *testing.T) {
	g := newGate(t)
	h := running(t)
	src := newSource(held(g, issue(300*time.Second)))
	l := h.acquire(testPolicy, testParams{}, src, nil)
	const n = 32
	var wg sync.WaitGroup
	results := make(chan result, n)
	for range n {
		wg.Go(func() {
			c, _, err := l.Get(t.Context(), emit.NoopExcluder())
			results <- result{c, err}
		})
	}
	src.waitArrival(t, 1)
	g.open()
	wg.Wait()
	close(results)
	for res := range results {
		wantValue(t, res.c, res.err, "c-1")
	}
	if c := src.count(); c != 1 {
		t.Errorf("source got %d fetches, want 1", c)
	}
}

// TestRefreshAtTwoThirds checks that a credential is refreshed in the
// background at two thirds of its lifetime (target), counted from the
// fetch that obtained it, and that Gets then return the new one.
func TestRefreshAtTwoThirds(t *testing.T) {
	h := running(t)
	src := newSource(issue(300 * time.Second))
	l := h.acquire(testPolicy, testParams{}, src, nil)
	get(t, l.Lease, "c-1")
	if at, _ := l.e.state(); !at.Equal(testStart().Add(200 * time.Second)) {
		t.Fatalf("refresh at %v, want two thirds of 300 s after the fetch", at.Sub(testStart()))
	}
	h.advanceArmed(200 * time.Second)
	h.waitFetches(2)
	get(t, l.Lease, "c-2")
	if at, _ := l.e.state(); !at.Equal(testStart().Add(400 * time.Second)) {
		t.Errorf("next refresh at %v, want 400 s", at.Sub(testStart()))
	}
	if c := src.count(); c != 2 {
		t.Errorf("source got %d fetches, want 2", c)
	}
}

// TestGetsDoNotWaitForRefresh checks the non-blocking request path: while
// a refresh is in flight, Gets return the credential still held at once.
func TestGetsDoNotWaitForRefresh(t *testing.T) {
	g := newGate(t)
	h := running(t)
	src := newSource(func(ctx context.Context, n int, s secret.Store, start time.Time) (Credential, error) {
		if n == 1 {
			return issue(300*time.Second)(ctx, n, s, start)
		}
		return held(g, issue(300*time.Second))(ctx, n, s, start)
	})
	l := h.acquire(testPolicy, testParams{}, src, nil)
	get(t, l.Lease, "c-1")
	h.advanceArmed(200 * time.Second)
	src.waitArrival(t, 2)
	res := await(t, getAsync(t.Context(), l.Lease), "Get during a refresh")
	wantValue(t, res.c, res.err, "c-1")
	g.open()
	h.waitFetches(2)
	get(t, l.Lease, "c-2")
}

// TestFailedRefreshKeepsCredential checks a failed refresh: the held
// credential keeps serving until it expires, the failure is counted and
// logged once with the Policy name, the retry comes at two thirds of the
// remaining lifetime, and a successful retry replaces the credential.
func TestFailedRefreshKeepsCredential(t *testing.T) {
	h := running(t)
	src := newSource(issue(300 * time.Second))
	l := h.acquire(testPolicy, testParams{}, src, nil)
	get(t, l.Lease, "c-1")
	src.setResponder(fail())
	h.advanceArmed(200 * time.Second)
	h.waitFetches(2)
	get(t, l.Lease, "c-1")
	retry := testStart().Add(200*time.Second + 100*time.Second - 100*time.Second/3)
	if at, lastErr := l.e.state(); !at.Equal(retry) || !errors.Is(lastErr, errEndpoint) {
		t.Fatalf("after the failed refresh: retry at %v, failure %v; want %v and the endpoint's", at.Sub(testStart()), lastErr, retry.Sub(testStart()))
	}
	if n := l.failures.n.Load(); n != 1 {
		t.Errorf("failures = %d, want 1", n)
	}
	if got := l.age.v.Load(); got != 200 {
		t.Errorf("credential age after the failed refresh = %d s, want 200", got)
	}
	logs := h.logs.Bytes()
	if bytes.Count(logs, []byte(MsgFetchFailed)) != 1 || !bytes.Contains(logs, []byte(testPolicy)) || !bytes.Contains(logs, []byte(errEndpoint.Error())) {
		t.Errorf("logs = %s, want one warning naming the Policy and the failure", logs)
	}
	src.setResponder(issue(300 * time.Second))
	h.advanceArmed(retry.Sub(h.clk.Now()))
	h.waitFetches(3)
	get(t, l.Lease, "c-3")
}

// TestExpiredCredentialIsNotServed checks that a credential is never
// returned after it expires: a Get then joins the refresh in flight
// instead of starting another fetch, and returns its credential.
func TestExpiredCredentialIsNotServed(t *testing.T) {
	g := newGate(t)
	h := running(t)
	src := newSource(func(ctx context.Context, n int, s secret.Store, start time.Time) (Credential, error) {
		if n == 1 {
			return issue(3*time.Second)(ctx, n, s, start)
		}
		return held(g, issue(300*time.Second))(ctx, n, s, start)
	})
	l := h.acquire(testPolicy, testParams{}, src, nil)
	get(t, l.Lease, "c-1")
	h.advanceArmed(2 * time.Second)
	src.waitArrival(t, 2)
	h.clk.Advance(time.Second)
	ch := getAsync(t.Context(), l.Lease)
	g.open()
	res := await(t, ch, "Get after expiry")
	wantValue(t, res.c, res.err, "c-2")
	if c := src.count(); c != 2 {
		t.Errorf("source got %d fetches, want 2", c)
	}
}

// TestExpiredOnArrival checks that a credential whose lifetime ended
// before its fetch returned is never served: the fetch fails with
// ErrExpired and stores nothing.
func TestExpiredOnArrival(t *testing.T) {
	g := newGate(t)
	h := running(t)
	src := newSource(held(g, issue(time.Second)))
	l := h.acquire(testPolicy, testParams{}, src, nil)
	ch := getAsync(t.Context(), l.Lease)
	src.waitArrival(t, 1)
	h.clk.Advance(time.Second)
	g.open()
	res := await(t, ch, "Get whose credential expired in flight")
	if !errors.Is(res.err, ErrExpired) {
		t.Fatalf("Get = %v, want ErrExpired", res.err)
	}
	if c := l.e.cred.Load(); c != nil {
		t.Error("an expired credential was stored")
	}
}

// mark is one Enter or Leave, at the time since testStart.
type mark struct {
	enter bool
	at    time.Duration
}

// marks is an Excluder that records what is marked on it.
type marks struct{ got []mark }

func (m *marks) Enter(now time.Time) { m.got = append(m.got, mark{true, now.Sub(testStart())}) }
func (m *marks) Leave(now time.Time) { m.got = append(m.got, mark{false, now.Sub(testStart())}) }

// TestWaitIsMarked checks what a Get marks as the wait for a declared remote
// call: all of the time that it waits for a fetch, however that ends, and
// nothing where it has its answer at once: a credential that is held, a miss
// within MinFetchInterval of a failure, an entry that closed and a Registry
// that stopped.
func TestWaitIsMarked(t *testing.T) {
	const took = 700 * time.Millisecond
	for _, tt := range []struct {
		name   string
		answer responder
		// leaves says that the request ends before the answer comes.
		leaves bool
		// err is what the Get that waits returns, and next what one after the
		// answer does.
		err, next error
	}{
		{name: "a credential comes", answer: issue(300 * time.Second)},
		{name: "the fetch fails", answer: fail(), err: errEndpoint, next: ErrHoldoff},
		{name: "the request ends", answer: issue(300 * time.Second), leaves: true, err: ErrWait},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := newGate(t)
			h := running(t)
			src := newSource(held(g, tt.answer))
			l := h.acquire(testPolicy, testParams{}, src, nil)
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			waited, done := &marks{}, make(chan error, 1)
			go func() {
				_, _, err := l.Get(ctx, waited)
				done <- err
			}()
			src.waitArrival(t, 1)
			h.clk.Advance(took)
			if tt.leaves {
				leave()
			} else {
				g.open()
			}
			if err := <-done; !errors.Is(err, tt.err) {
				t.Errorf("Get = %v, want %v", err, tt.err)
			}
			if want := []mark{{true, 0}, {false, took}}; !slices.Equal(waited.got, want) {
				t.Errorf("marked %v, want %v", waited.got, want)
			}
			g.open()
			h.waitFetches(1)
			after := &marks{}
			if _, _, err := l.Get(t.Context(), after); !errors.Is(err, tt.next) {
				t.Errorf("the next Get = %v, want %v", err, tt.next)
			}
			if len(after.got) != 0 {
				t.Errorf("the next Get marked %v, want nothing: it waits for no fetch", after.got)
			}
		})
	}
	for _, tt := range []struct {
		name string
		end  func(*harness, leased)
		err  error
	}{
		{"the entry closed", func(_ *harness, l leased) { l.Close() }, ErrClosed},
		{"the Registry stopped", func(h *harness, _ leased) { _ = h.stop() }, ErrStopped},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := running(t)
			l := h.acquire(testPolicy, testParams{}, newSource(issue(300*time.Second)), nil)
			tt.end(h, l)
			refused := &marks{}
			if _, _, err := l.Get(t.Context(), refused); !errors.Is(err, tt.err) || len(refused.got) != 0 {
				t.Errorf("Get = %v after marking %v, want %v and no mark", err, refused.got, tt.err)
			}
		})
	}
}

// TestHoldoffAfterFailure checks that a failing endpoint gets at most one
// fetch per MinFetchInterval: a miss within it of a failed fetch fails at
// once with ErrHoldoff, wrapping the failure, and the first miss after it
// fetches again.
func TestHoldoffAfterFailure(t *testing.T) {
	h := running(t)
	src := newSource(fail())
	l := h.acquire(testPolicy, testParams{}, src, nil)
	if _, _, err := l.Get(t.Context(), emit.NoopExcluder()); !errors.Is(err, errEndpoint) || errors.Is(err, ErrHoldoff) {
		t.Fatalf("first miss = %v, want the endpoint's failure", err)
	}
	h.clk.Advance(MinFetchInterval - time.Nanosecond)
	if _, _, err := l.Get(t.Context(), emit.NoopExcluder()); !errors.Is(err, ErrHoldoff) || !errors.Is(err, errEndpoint) || src.count() != 1 {
		t.Fatalf("miss in the hold-off = %v after %d fetches; want ErrHoldoff wrapping the failure, without a fetch", err, src.count())
	}
	h.clk.Advance(time.Nanosecond)
	if _, _, err := l.Get(t.Context(), emit.NoopExcluder()); errors.Is(err, ErrHoldoff) || src.count() != 2 {
		t.Fatalf("miss after the hold-off = %v after %d fetches; want a new fetch", err, src.count())
	}
	// A fetch counts its failure after its waiters are released.
	h.waitFetches(2)
	if n := l.failures.n.Load(); n != 2 {
		t.Errorf("failures = %d, want 2", n)
	}
}

// TestWaiterContextEnds checks that a Get stops waiting when its own
// context ends, with ErrWait wrapping the cause, while the fetch it joined
// goes on and serves later Gets.
func TestWaiterContextEnds(t *testing.T) {
	g := newGate(t)
	h := running(t)
	src := newSource(held(g, issue(300*time.Second)))
	l := h.acquire(testPolicy, testParams{}, src, nil)
	ctx, cancel := context.WithCancel(t.Context())
	ch := getAsync(ctx, l.Lease)
	src.waitArrival(t, 1)
	cancel()
	res := await(t, ch, "canceled waiter")
	if !errors.Is(res.err, ErrWait) || !errors.Is(res.err, context.Canceled) {
		t.Fatalf("Get = %v, want ErrWait with the context's cause", res.err)
	}
	g.open()
	h.waitFetches(1)
	get(t, l.Lease, "c-1")
	if c := src.count(); c != 1 {
		t.Errorf("source got %d fetches, want 1", c)
	}
}

// TestScheduleTimes checks the schedule rules: a refresh at two thirds of
// the lifetime and a retry at two thirds of what is left, both at least
// MinFetchInterval after the fetch started, and no retry once the held
// credential expires first.
func TestScheduleTimes(t *testing.T) {
	t0 := testStart()
	cred := func(expires time.Duration) *Credential { return &Credential{Obtained: t0, Expires: t0.Add(expires)} }
	for _, tc := range []struct {
		name          string
		start, expire time.Duration
		want          time.Duration
	}{
		{"two thirds", 0, 300 * time.Second, 200 * time.Second},
		{"floor", 0, time.Second, MinFetchInterval},
		{"no lifetime", 0, 0, MinFetchInterval},
		{"later start", 10 * time.Second, 40 * time.Second, 30 * time.Second},
	} {
		if got := refreshTime(t0.Add(tc.start), t0.Add(tc.expire)); !got.Equal(t0.Add(tc.want)) {
			t.Errorf("refreshTime %s = %v, want %v", tc.name, got.Sub(t0), tc.want)
		}
	}
	for _, tc := range []struct {
		name       string
		now, start time.Duration
		cur        *Credential
		want       time.Duration
		none       bool
	}{
		{"no credential", 200 * time.Second, 200 * time.Second, nil, 0, true},
		{"expired", 300 * time.Second, 299 * time.Second, cred(300 * time.Second), 0, true},
		{"two thirds left", 200 * time.Second, 200 * time.Second, cred(300 * time.Second), 200*time.Second + 100*time.Second - 100*time.Second/3, false},
		{"floor", 290 * time.Second, 290 * time.Second, cred(291200 * time.Millisecond), 291 * time.Second, false},
		{"floor past expiry", 299500 * time.Millisecond, 299500 * time.Millisecond, cred(300 * time.Second), 0, true},
		{"slow fetch", 250 * time.Second, 248 * time.Second, cred(300 * time.Second), 250*time.Second + 50*time.Second - 50*time.Second/3, false},
	} {
		got := retryTime(t0.Add(tc.now), t0.Add(tc.start), tc.cur)
		switch {
		case tc.none && !got.IsZero():
			t.Errorf("retryTime %s = %v, want none", tc.name, got.Sub(t0))
		case !tc.none && !got.Equal(t0.Add(tc.want)):
			t.Errorf("retryTime %s = %v, want %v", tc.name, got.Sub(t0), tc.want)
		}
	}
}

// TestRunLifecycle checks the component contract: one Run at a time; on
// cancel Run cancels its running fetch and returns only after the fetch
// goroutine exited, the waiting Get fails with the cancellation, which
// counts no failure, a later miss fails at once with ErrStopped without a
// fetch, and a new Run serves again.
func TestRunLifecycle(t *testing.T) {
	g := newGate(t)
	h := running(t)
	src := newSource(held(g, issue(300*time.Second)))
	l := h.acquire(testPolicy, testParams{}, src, nil)
	ch := getAsync(t.Context(), l.Lease)
	// The fetch proves the first Run active. The second gets an ended
	// context, so a Run that wrongly started returns.
	src.waitArrival(t, 1)
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if err := h.reg.Run(ended); !errors.Is(err, ErrRunning) {
		t.Fatalf("second Run = %v, want ErrRunning", err)
	}
	if err := h.stop(); err != nil {
		t.Fatalf("Run = %v, want nil", err)
	}
	if n := h.fetched.Load(); n != 1 {
		t.Fatalf("Run returned with %d finished fetches, want 1", n)
	}
	res := await(t, ch, "waiter at shutdown")
	if !errors.Is(res.err, context.Canceled) || errors.Is(res.err, errLate) {
		t.Fatalf("waiter at shutdown = %v, want the cancellation and never the late answer", res.err)
	}
	if n := l.failures.n.Load(); n != 0 {
		t.Errorf("the fetch canceled by shutdown counted %d failures, want 0", n)
	}
	if _, _, err := l.Get(t.Context(), emit.NoopExcluder()); !errors.Is(err, ErrStopped) {
		t.Fatalf("miss after Run returned = %v, want ErrStopped", err)
	}
	if c := src.count(); c != 1 {
		t.Errorf("source got %d fetches after Run returned, want 1", c)
	}
	src.setResponder(issue(300 * time.Second))
	h.start()
	get(t, l.Lease, "c-2")
	var c filter.Component = h.reg
	if c.Name() != ComponentName {
		t.Errorf("Name = %q", c.Name())
	}
}

// TestMissBeforeRun checks that a miss before Run starts leaves its fetch
// pending, Run starts it, and its credential then serves without another
// fetch.
func TestMissBeforeRun(t *testing.T) {
	h := newHarness(t)
	src := newSource(issue(300 * time.Second))
	l := h.acquire(testPolicy, testParams{}, src, nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := l.Get(ctx, emit.NoopExcluder()); !errors.Is(err, ErrWait) {
		t.Fatalf("miss before Run = %v, want ErrWait", err)
	}
	if c := src.count(); c != 0 {
		t.Fatalf("source got %d fetches before Run", c)
	}
	h.start()
	h.waitFetches(1)
	get(t, l.Lease, "c-1")
	if c := src.count(); c != 1 {
		t.Errorf("source got %d fetches, want 1", c)
	}
}

// TestEntrySharing checks the entry key: Leases of the same Policy and
// fetch parameters, such as those of consecutive snapshots, share one
// entry and credential; changed parameters or a changed timeout get
// another; the entry lives until its last Lease closes, which leaves the
// Registry and closes the Source's idle connections, and a Policy leased
// again afterwards fetches anew. Close is idempotent.
func TestEntrySharing(t *testing.T) {
	h := running(t)
	src := newSource(issue(300 * time.Second))
	other := newSource(issue(300 * time.Second))
	a := h.acquire(testPolicy, testParams{scope: "read"}, src, nil)
	get(t, a.Lease, "c-1")
	b := h.acquire(testPolicy, testParams{scope: "read"}, other, nil)
	if b.e != a.e {
		t.Fatal("equal Policy and parameters got a second entry")
	}
	get(t, b.Lease, "c-1")
	c := h.acquire(testPolicy, testParams{scope: "write"}, other, nil)
	if c.e == a.e {
		t.Fatal("changed parameters share the entry")
	}
	timeout := h.reg.Acquire(Key{Policy: testPolicy, Params: testParams{scope: "read"}, Timeout: time.Minute}, func() Source { return other }, Holder{})
	t.Cleanup(timeout.Close)
	if timeout.e == a.e {
		t.Fatal("a changed timeout shares the entry")
	}
	if n := h.reg.Len(); n != 3 {
		t.Fatalf("Len = %d, want 3 entries", n)
	}
	a.Close()
	a.Close()
	get(t, b.Lease, "c-1")
	b.Close()
	a.e.mu.Lock()
	closed := a.e.closed
	a.e.mu.Unlock()
	if !closed || h.reg.Len() != 2 {
		t.Fatalf("after the last Close: closed %v, %d entries; want the entry closed and gone", closed, h.reg.Len())
	}
	if n := src.idle.Load(); n != 1 {
		t.Errorf("the closed entry's Source closed its idle connections %d times, want once", n)
	}
	d := h.acquire(testPolicy, testParams{scope: "read"}, src, nil)
	get(t, d.Lease, "c-2")
	if n := src.count(); n != 2 {
		t.Errorf("source got %d fetches, want 2", n)
	}
}

// TestEntryPerPolicy checks that two Policies with equal parameters hold a
// credential each: single flight is per Policy.
func TestEntryPerPolicy(t *testing.T) {
	h := running(t)
	src := newSource(issue(300 * time.Second))
	a := h.acquire("orders-credential", testParams{}, src, nil)
	b := h.acquire("billing-credential", testParams{}, src, nil)
	get(t, a.Lease, "c-1")
	get(t, b.Lease, "c-2")
}

// TestCloseCancelsFetch checks that the last Close cancels a fetch in
// flight and unschedules the entry, so a removed Policy stops contacting
// its endpoint: the canceled fetch stores nothing, counts no failure and
// closes the Source's idle connections once it returned.
func TestCloseCancelsFetch(t *testing.T) {
	g := newGate(t)
	canceled := make(chan struct{})
	h := running(t)
	src := newSource(func(ctx context.Context, n int, s secret.Store, start time.Time) (Credential, error) {
		select {
		case <-g.ch:
			return issue(300*time.Second)(ctx, n, s, start)
		case <-ctx.Done():
			close(canceled)
			return Credential{}, errLate
		}
	})
	l := h.acquire(testPolicy, testParams{}, src, nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := l.Get(ctx, emit.NoopExcluder()); !errors.Is(err, ErrWait) {
		t.Fatalf("Get = %v, want ErrWait", err)
	}
	src.waitArrival(t, 1)
	l.Close()
	select {
	case <-canceled:
	case <-time.After(waitLimit):
		t.Fatal("Close did not cancel the fetch")
	}
	h.waitFetches(1)
	if c := l.e.cred.Load(); c != nil {
		t.Error("a closed entry stored a credential")
	}
	if n := h.reg.Len(); n != 0 {
		t.Errorf("registry holds %d entries after the last Close", n)
	}
	if n := l.failures.n.Load(); n != 0 {
		t.Errorf("a canceled fetch of a closed entry counted %d failures", n)
	}
	if n := src.idle.Load(); n != 1 {
		t.Errorf("idle connections closed %d times, want once after the fetch returned", n)
	}
	if _, _, err := l.Get(t.Context(), emit.NoopExcluder()); !errors.Is(err, ErrClosed) {
		t.Errorf("Get after the last Close = %v, want ErrClosed", err)
	}
}

// TestNewestHolderSecrets checks that each fetch reads the secret table of
// the entry's newest Lease, so the secrets of a newer snapshot serve from
// the next fetch on, and those of the older again once the newer closes.
func TestNewestHolderSecrets(t *testing.T) {
	h := running(t)
	src := newSource(issue(300 * time.Second))
	older, newer := &fakeSecrets{name: "older"}, &fakeSecrets{name: "newer"}
	a := h.acquire(testPolicy, testParams{}, src, older)
	get(t, a.Lease, "c-1")
	b := h.acquire(testPolicy, testParams{}, src, newer)
	h.advanceArmed(200 * time.Second)
	h.waitFetches(2)
	b.Close()
	h.advanceArmed(200 * time.Second)
	h.waitFetches(3)
	for i, want := range []*fakeSecrets{older, newer, older} {
		if got := src.table(t, i+1); got != want {
			t.Errorf("fetch %d read table %v, want %q", i+1, got, want.name)
		}
	}
}

// TestFetchPanicRecovered checks that a panicking Source fails that fetch
// with ErrPanic instead of ending the process, and the Registry keeps
// serving. The log has the stack; neither it nor the error shows the value
// of the panic, which may hold a secret.
func TestFetchPanicRecovered(t *testing.T) {
	h := newHarness(t)
	log, logged := goroutinetest.NewLog()
	h.reg.log = log
	h.start()
	var once atomic.Bool
	src := newSource(func(ctx context.Context, n int, s secret.Store, start time.Time) (Credential, error) {
		if once.CompareAndSwap(false, true) {
			goroutinetest.Panic()
		}
		return issue(300*time.Second)(ctx, n, s, start)
	})
	l := h.acquire(testPolicy, testParams{}, src, nil)
	_, _, err := l.Get(t.Context(), emit.NoopExcluder())
	if !errors.Is(err, ErrPanic) || reasonOf(err) != emit.RefreshInvalid || strings.Contains(err.Error(), goroutinetest.Value) {
		t.Fatalf("Get = %v for reason %d, want ErrPanic for %d without the value of the panic", err, reasonOf(err), emit.RefreshInvalid)
	}
	h.waitFetches(1)
	logged.Fault(t, MsgFetchPanicked, "policy="+testPolicy)
	if n := l.failures.n.Load(); n != 1 || strings.Contains(logged.String(), goroutinetest.Value) || len(logged.Records(MsgFetchFailed)) != 0 {
		t.Errorf("%d failures counted, want 1; the log is\n%s\nand must hold neither the value of the panic nor a second record", n, logged)
	}
	h.clk.Advance(MinFetchInterval)
	get(t, l.Lease, "c-2")
}

// TestEndedFetchFailsWithCause checks that a fetch that fails once its
// context ended, canceled by the end of Run or the last Close or past the
// Key's timeout, fails with that cause, never with what the Source
// returned after it; each fetch context carries the timeout as its
// deadline. A canceled fetch counts and logs no failure; a timed-out one
// counts one and logs the deadline.
func TestEndedFetchFailsWithCause(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		// end ends the fetch while it waits for its answer; nil leaves
		// that to the timeout.
		end    func(t *testing.T, h *harness, l *Lease)
		want   error
		failed bool
	}{
		{"end of Run", time.Hour, func(t *testing.T, h *harness, _ *Lease) {
			if err := h.stop(); err != nil {
				t.Fatalf("Run = %v, want nil", err)
			}
		}, context.Canceled, false},
		{"last Close", time.Hour, func(_ *testing.T, _ *harness, l *Lease) { l.Close() }, context.Canceled, false},
		{"timeout", time.Millisecond, nil, context.DeadlineExceeded, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := running(t)
			src := newSource(func(ctx context.Context, _ int, _ secret.Store, _ time.Time) (Credential, error) {
				<-ctx.Done()
				return Credential{}, errLate
			})
			failures, reasons := &recCounter{}, &recReasons{}
			l := h.reg.Acquire(Key{Policy: testPolicy, Params: testParams{}, Timeout: tc.timeout}, func() Source { return src }, Holder{Failures: failures, Reasons: reasons.handles()})
			t.Cleanup(l.Close)
			ch := getAsync(t.Context(), l)
			src.waitArrival(t, 1)
			if tc.end != nil {
				tc.end(t, h, l)
			}
			res := await(t, ch, "Get waiting for the ended fetch")
			if !errors.Is(res.err, tc.want) || errors.Is(res.err, errLate) {
				t.Fatalf("Get = %v, want %v and never the late answer", res.err, tc.want)
			}
			h.waitFetches(1)
			src.mu.Lock()
			deadline := src.ends[0]
			src.mu.Unlock()
			if !deadline {
				t.Error("the fetch context had no deadline")
			}
			wantN, wantW, wantR := uint64(0), 0, (&recReasons{}).values()
			if tc.failed {
				wantN, wantW, wantR = 1, 1, only(emit.RefreshTimeout)
			}
			logs := string(h.logs.Bytes())
			if n, w := failures.n.Load(), strings.Count(logs, MsgFetchFailed); n != wantN || w != wantW {
				t.Errorf("failures = %d with %d warnings, want %d", n, w, wantW)
			}
			if got := reasons.values(); got != wantR {
				t.Errorf("failures by reason = %v, want %v", got, wantR)
			}
			if strings.Contains(logs, errLate.Error()) || (tc.failed && !strings.Contains(logs, tc.want.Error())) {
				t.Errorf("logs = %s, want the cause and never the late answer", logs)
			}
		})
	}
}

// TestAgeGauge checks the age handle: each fetch sets the age of the
// credential it stored, and Gets set it, in whole seconds, only when it
// changed, so concurrent Gets of one second write it once.
func TestAgeGauge(t *testing.T) {
	h := running(t)
	src := newSource(issue(300 * time.Second))
	l := h.acquire(testPolicy, testParams{}, src, nil)
	get(t, l.Lease, "c-1")
	h.waitFetches(1)
	base := l.age.sets.Load()
	for range 5 {
		get(t, l.Lease, "c-1")
	}
	if n := l.age.sets.Load(); n != base {
		t.Errorf("Gets within one second set the age %d more times, want none", n-base)
	}
	h.clk.Advance(1500 * time.Millisecond)
	get(t, l.Lease, "c-1")
	if got, n := l.age.v.Load(), l.age.sets.Load(); got != 1 || n != base+1 {
		t.Errorf("age = %d after %d sets, want 1 set once more", got, n-base)
	}
	// A Lease without handles records nothing and still serves.
	bare := h.reg.Acquire(Key{Policy: testPolicy, Params: testParams{}, Timeout: time.Hour}, func() Source { return src }, Holder{})
	t.Cleanup(bare.Close)
	get(t, bare, "c-1")
}

// TestCredentialNeverPrinted checks that a credential's value never
// reaches output through formatting or log/slog.
func TestCredentialNeverPrinted(t *testing.T) {
	const value = "credential-value-123"
	c := Credential{Value: value, Obtained: testStart(), Expires: testStart().Add(time.Minute)}
	var logs syncBuffer
	slog.New(slog.NewTextHandler(&logs, nil)).Info("credential", "credential", c, "pointer", &c)
	out := fmt.Sprintf("%v %+v %#v %s", c, c, c, c) + string(logs.Bytes())
	if strings.Contains(out, value) {
		t.Fatalf("output %q holds the credential", out)
	}
	if !strings.Contains(out, secret.Redacted) {
		t.Errorf("output %q, want %s", out, secret.Redacted)
	}
}
