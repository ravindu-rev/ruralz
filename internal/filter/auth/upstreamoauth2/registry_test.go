// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstreamoauth2

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamcred"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// result is one Handle outcome observed on another goroutine.
type result struct {
	r    filter.Result
	auth []string
}

// handleAsync runs handle on a new goroutine; the result arrives on the
// returned channel.
func handleAsync(ctx context.Context, f filter.Filter) <-chan result {
	ch := make(chan result, 1)
	go func() {
		r, auth := handle(ctx, f)
		ch <- result{r, auth}
	}()
	return ch
}

// await returns the result of handleAsync, failing the test when it does
// not arrive.
func await(t *testing.T, ch <-chan result, what string) result {
	t.Helper()
	select {
	case res := <-ch:
		return res
	case <-time.After(waitLimit):
		t.Fatalf("%s: Handle did not return", what)
		return result{}
	}
}

// TestSingleFlight checks that requests missing together share one fetch
// per Policy and Node (Security and identity, "Upstream
// authentication"), and all of them send its token.
func TestSingleFlight(t *testing.T) {
	g := newGate(t)
	h := running(t, held(g, issue(300)))
	b := h.build(testPolicy, h.config())
	const n = 32
	var wg sync.WaitGroup
	results := make(chan result, n)
	for range n {
		wg.Go(func() {
			r, auth := handle(t.Context(), b)
			results <- result{r, auth}
		})
	}
	h.ts.waitArrival(t, 1)
	g.open()
	wg.Wait()
	close(results)
	for res := range results {
		wantBearer(t, res.r, res.auth, "tok-1")
	}
	if c := h.ts.count(); c != 1 {
		t.Errorf("token server got %d requests, want 1", c)
	}
}

// TestRefreshAtTwoThirds checks that a token is refreshed in the
// background at two thirds of its expires_in (target), counted from the
// request that obtained it, and that requests then send the new token.
func TestRefreshAtTwoThirds(t *testing.T) {
	h := running(t, issue(300))
	b := h.build(testPolicy, h.config())
	r, auth := handle(t.Context(), b)
	wantBearer(t, r, auth, "tok-1")
	if c := b.credential(t); !c.Expires.Equal(testStart().Add(300 * time.Second)) {
		t.Fatalf("token expires %v after the fetch, want its expires_in of 300 s", c.Expires.Sub(testStart()))
	}
	h.advanceArmed(200 * time.Second)
	h.waitFetches(2)
	r, auth = handle(t.Context(), b)
	wantBearer(t, r, auth, "tok-2")
	if c := h.ts.count(); c != 2 {
		t.Errorf("token server got %d requests, want 2", c)
	}
}

// TestRequestsDoNotWaitForRefresh checks the non-blocking request path:
// while a refresh is in flight, requests send the token still held at
// once.
func TestRequestsDoNotWaitForRefresh(t *testing.T) {
	g := newGate(t)
	h := running(t, func(n int, w http.ResponseWriter, r *http.Request) {
		if n == 1 {
			issue(300)(n, w, r)
			return
		}
		held(g, issue(300))(n, w, r)
	})
	b := h.build(testPolicy, h.config())
	r, auth := handle(t.Context(), b)
	wantBearer(t, r, auth, "tok-1")
	h.advanceArmed(200 * time.Second)
	h.ts.waitArrival(t, 2)
	res := await(t, handleAsync(t.Context(), b), "request during a refresh")
	wantBearer(t, res.r, res.auth, "tok-1")
	g.open()
	h.waitFetches(2)
	r, auth = handle(t.Context(), b)
	wantBearer(t, r, auth, "tok-2")
}

// TestFailedRefreshKeepsToken checks a failed refresh: the held token keeps
// serving until it expires, the failure is counted and logged once, the
// retry comes at two thirds of the remaining lifetime, and a successful
// retry replaces the token.
func TestFailedRefreshKeepsToken(t *testing.T) {
	h := running(t, issue(300))
	b := h.build(testPolicy, h.config())
	r, auth := handle(t.Context(), b)
	wantBearer(t, r, auth, "tok-1")
	h.ts.setResponder(fail(http.StatusInternalServerError, "server_error"))
	h.advanceArmed(200 * time.Second)
	h.waitFetches(2)
	r, auth = handle(t.Context(), b)
	wantBearer(t, r, auth, "tok-1")
	retry := testStart().Add(200*time.Second + 100*time.Second - 100*time.Second/3)
	if n := b.failures.n.Load(); n != 1 {
		t.Errorf("refresh failures = %d, want 1", n)
	}
	if got := b.age.v.Load(); got != 200 {
		t.Errorf("token age after the failed refresh = %d s, want 200", got)
	}
	logs := h.logs.Bytes()
	failure := (&statusError{status: http.StatusInternalServerError, code: "server_error"}).Error()
	if bytes.Count(logs, []byte(upstreamcred.MsgFetchFailed)) != 1 || !bytes.Contains(logs, []byte(testPolicy)) || !bytes.Contains(logs, []byte(failure)) {
		t.Errorf("logs = %s, want one warning naming the Policy and the status 500 with its error code", logs)
	}
	h.ts.setResponder(issue(300))
	h.advanceArmed(retry.Sub(h.clk.Now()))
	h.waitFetches(3)
	r, auth = handle(t.Context(), b)
	wantBearer(t, r, auth, "tok-3")
}

// TestExpiredTokenIsNotSent checks that a token is never sent after it
// expires: a request then joins the refresh in flight instead of starting
// another fetch, and sends its token.
func TestExpiredTokenIsNotSent(t *testing.T) {
	g := newGate(t)
	h := running(t, func(n int, w http.ResponseWriter, r *http.Request) {
		if n == 1 {
			issue(3)(n, w, r)
			return
		}
		held(g, issue(300))(n, w, r)
	})
	b := h.build(testPolicy, h.config())
	r, auth := handle(t.Context(), b)
	wantBearer(t, r, auth, "tok-1")
	h.advanceArmed(2 * time.Second)
	h.ts.waitArrival(t, 2)
	h.clk.Advance(time.Second)
	ch := handleAsync(t.Context(), b)
	g.open()
	res := await(t, ch, "request after expiry")
	wantBearer(t, res.r, res.auth, "tok-2")
	if c := h.ts.count(); c != 2 {
		t.Errorf("token server got %d requests, want 2", c)
	}
}

// TestTokenExpiredOnArrival checks that a token whose lifetime ended
// before its response arrived is never sent: the fetch fails with
// RZ-AUTH-020 and stores nothing.
func TestTokenExpiredOnArrival(t *testing.T) {
	g := newGate(t)
	h := running(t, held(g, issue(1)))
	b := h.build(testPolicy, h.config())
	ch := handleAsync(t.Context(), b)
	h.ts.waitArrival(t, 1)
	h.clk.Advance(time.Second)
	g.open()
	res := await(t, ch, "request whose token expired in flight")
	wantUndecided(t, res.r, upstreamcred.ErrExpired)
}

// TestHoldoffAfterFailure checks that a failing token endpoint gets at
// most one fetch per upstreamcred.MinFetchInterval: a miss within it of a failed fetch
// fails at once with RZ-AUTH-020, naming the failure, and the first miss
// after it fetches again.
func TestHoldoffAfterFailure(t *testing.T) {
	h := running(t, fail(http.StatusUnauthorized, "invalid_client"))
	b := h.build(testPolicy, h.config())
	var se *statusError
	r, _ := handle(t.Context(), b)
	wantUndecided(t, r, nil)
	if !errors.As(r.Err, &se) || se.status != http.StatusUnauthorized {
		t.Fatalf("first miss = %v, want the 401", r.Err)
	}
	h.clk.Advance(upstreamcred.MinFetchInterval - time.Nanosecond)
	r, _ = handle(t.Context(), b)
	wantUndecided(t, r, upstreamcred.ErrHoldoff)
	if !errors.As(r.Err, &se) || h.ts.count() != 1 {
		t.Fatalf("miss in the hold-off = %v after %d requests; want the 401 again without a request", r.Err, h.ts.count())
	}
	h.clk.Advance(time.Nanosecond)
	r, _ = handle(t.Context(), b)
	wantUndecided(t, r, nil)
	if errors.Is(r.Err, upstreamcred.ErrHoldoff) || h.ts.count() != 2 {
		t.Fatalf("miss after the hold-off = %v after %d requests; want a new fetch", r.Err, h.ts.count())
	}
	// A fetch counts its failure after its waiters are released.
	h.waitFetches(2)
	if n := b.failures.n.Load(); n != 2 {
		t.Errorf("refresh failures = %d, want 2", n)
	}
}

// TestWaiterContextEnds checks that a request stops waiting when its own
// context ends, with RZ-AUTH-020, while the fetch it joined goes on and
// serves later requests.
func TestWaiterContextEnds(t *testing.T) {
	g := newGate(t)
	h := running(t, held(g, issue(300)))
	b := h.build(testPolicy, h.config())
	ctx, cancel := context.WithCancel(t.Context())
	ch := handleAsync(ctx, b)
	h.ts.waitArrival(t, 1)
	cancel()
	res := await(t, ch, "canceled waiter")
	wantUndecided(t, res.r, upstreamcred.ErrWait)
	if !errors.Is(res.r.Err, context.Canceled) {
		t.Errorf("error = %v, want the context's", res.r.Err)
	}
	g.open()
	h.waitFetches(1)
	r, auth := handle(t.Context(), b)
	wantBearer(t, r, auth, "tok-1")
	if c := h.ts.count(); c != 1 {
		t.Errorf("token server got %d requests, want 1", c)
	}
}

// TestMissBeforeRun checks that a miss before Run starts leaves its fetch
// pending, Run starts it, and its token then serves without another fetch.
func TestMissBeforeRun(t *testing.T) {
	h := newHarness(t, issue(300))
	b := h.build(testPolicy, h.config())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r, _ := handle(ctx, b)
	wantUndecided(t, r, upstreamcred.ErrWait)
	if c := h.ts.count(); c != 0 {
		t.Fatalf("token server got %d requests before Run", c)
	}
	h.start()
	h.waitFetches(1)
	r, auth := handle(t.Context(), b)
	wantBearer(t, r, auth, "tok-1")
	if c := h.ts.count(); c != 1 {
		t.Errorf("token server got %d requests, want 1", c)
	}
}

// TestEntrySharing checks the entry key of a token: Filters of the same
// Policy and fetch parameters, such as those of consecutive snapshots,
// share one token, changed scopes get another, the token lives until the
// Policy's last Filter closes, and a Policy built again afterwards fetches
// anew. Close is idempotent.
func TestEntrySharing(t *testing.T) {
	h := running(t, issue(300))
	b1 := h.build(testPolicy, h.config())
	r, auth := handle(t.Context(), b1)
	wantBearer(t, r, auth, "tok-1")
	b2 := h.build(testPolicy, h.config())
	r, auth = handle(t.Context(), b2)
	wantBearer(t, r, auth, "tok-1")
	b3 := h.build(testPolicy, h.config(func(c *v1alpha1.AuthUpstreamOAuth2Config) { c.Scopes = []string{"orders.read"} }))
	r, auth = handle(t.Context(), b3)
	wantBearer(t, r, auth, "tok-2")
	if err := b1.Close(); err != nil {
		t.Fatal(err)
	}
	if err := b1.Close(); err != nil {
		t.Fatal(err)
	}
	r, auth = handle(t.Context(), b2)
	wantBearer(t, r, auth, "tok-1")
	_ = b2.Close()
	b4 := h.build(testPolicy, h.config())
	r, auth = handle(t.Context(), b4)
	wantBearer(t, r, auth, "tok-3")
	if c := h.ts.count(); c != 3 {
		t.Errorf("token server got %d requests, want 3", c)
	}
}

// TestEntryPerPolicy checks that two Policies with equal configs hold a
// token each: single flight is per Policy.
func TestEntryPerPolicy(t *testing.T) {
	h := running(t, issue(300))
	a := h.build("orders-token", h.config())
	b := h.build("billing-token", h.config())
	r, auth := handle(t.Context(), a)
	wantBearer(t, r, auth, "tok-1")
	r, auth = handle(t.Context(), b)
	wantBearer(t, r, auth, "tok-2")
}

// TestCloseCancelsFetch checks that the last Close cancels a fetch in
// flight and unschedules the entry, so a removed Policy stops contacting
// its token endpoint.
func TestCloseCancelsFetch(t *testing.T) {
	g := newGate(t)
	canceled := make(chan struct{})
	h := running(t, func(n int, w http.ResponseWriter, r *http.Request) {
		select {
		case <-g.ch:
			issue(300)(n, w, r)
		case <-r.Context().Done():
			close(canceled)
		}
	})
	b := h.build(testPolicy, h.config())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r, _ := handle(ctx, b)
	wantUndecided(t, r, upstreamcred.ErrWait)
	h.ts.waitArrival(t, 1)
	_ = b.Close()
	select {
	case <-canceled:
	case <-time.After(waitLimit):
		t.Fatal("Close did not cancel the fetch")
	}
	h.waitFetches(1)
	if n := b.failures.n.Load(); n != 0 {
		t.Errorf("a canceled fetch of a closed entry counted %d failures", n)
	}
}

// TestSecretRotation checks that each fetch reads the clientSecret from the
// secret table, so a rotated value is sent from the next fetch on.
func TestSecretRotation(t *testing.T) {
	h := running(t, issue(300))
	b := h.build(testPolicy, h.config())
	r, auth := handle(t.Context(), b)
	wantBearer(t, r, auth, "tok-1")
	h.secrets.set(secret.RefOf(testRef()), "rotated secret")
	h.advanceArmed(200 * time.Second)
	h.waitFetches(2)
	if got := h.ts.request(t, 1).pass; got != testSecret {
		t.Errorf("first fetch sent another secret")
	}
	if got := h.ts.request(t, 2).pass; got != "rotated secret" {
		t.Errorf("fetch after the rotation did not send the rotated secret")
	}
}
