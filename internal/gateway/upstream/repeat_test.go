// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests of what goes out again by default
// (docs/architecture/09-traffic-management-and-resilience.md "Retries"). Their attempts
// wait in the transport of a duel without a hedgeDelay for the test to answer them.

// noConnection fails the round trip of an attempt to which no connection came about.
func noConnection() answerFunc { return breaks(&dialError{err: errors.New("connection refused")}) }

// unhedged changes the retries of an Upstream that hedges nothing.
func unhedged(edit func(*v1alpha1.Retries)) func(*Config) {
	return retries(func(r *v1alpha1.Retries) {
		r.HedgeDelay = nil
		if edit != nil {
			edit(r)
		}
	})
}

// repeated runs the leg of o, whose first attempt ends as how says, and reports whether
// there was a second one, which succeeds.
func (d *duel) repeated(o *snapshot.Outbound, how answerFunc) bool {
	d.t.Helper()
	leg := goLeg(d.t.Context(), d.up, o)
	d.next().reply <- how
	var res legResult
	want := 1
	select {
	case s := <-d.shots:
		s.reply <- says(http.StatusOK, "a")
		want, res = 2, await(d.t, leg)
	case res = <-leg:
	}
	if got := res.attempts(d.t); got != want {
		d.t.Errorf("the leg counts %d attempts, want %d", got, want)
	}
	d.idle()
	return want == 2
}

// attempts reads the answer of the leg, if it got one, and returns how many attempts the
// leg had.
func (res legResult) attempts(t *testing.T) int {
	t.Helper()
	var failed *LegError
	switch {
	case res.err == nil:
		readAll(t, res.r)
		return res.r.Attempts
	case errors.As(res.err, &failed):
		return failed.Attempts
	default:
		t.Fatalf("Leg: %v", res.err)
		return 0
	}
}

// TestDefaultRetryOn: by default every request goes out again after an error of kind
// connect, and those that the Upstream may get twice after one of kind reset and a 503 as
// well: by the method of the client's request, for a unary call by the idempotency level
// that its method has at the Upstream, and a GraphQL query whatever its method. The
// expression that stands for the default knows the method alone when an Upstream has it
// as its own.
func TestDefaultRetryOn(t *testing.T) {
	graphql := protocol(v1alpha1.UpstreamProtocolGraphQL)
	const never, twice, always = 0, 1, 2
	ends := []struct {
		name string
		how  answerFunc
		// after says what is repeated after it.
		after int
	}{
		{"no connection", noConnection(), always},
		{"a connection that breaks off", breaks(errBroken), twice},
		{"503", says(http.StatusServiceUnavailable, "a"), twice},
		{"a failed TLS handshake", breaks(&handshakeError{errors.New("bad certificate")}), never},
		{"no answer in time", breaks(context.DeadlineExceeded), never},
		{"200", says(http.StatusOK, "a"), never},
		{"429", says(http.StatusTooManyRequests, "a"), never},
		{"500", says(http.StatusInternalServerError, "a"), never},
		{"502", says(http.StatusBadGateway, "a"), never},
		{"504", says(http.StatusGatewayTimeout, "a"), never},
	}
	for _, tc := range []struct {
		name string
		edit func(*Config)
		out  func(*testing.T) *snapshot.Outbound
		// twice says that the Upstream may get the request twice by default, and method
		// that its method says so.
		twice, method bool
	}{
		{name: "GET", out: requested(http.MethodGet), twice: true, method: true},
		{name: "HEAD", out: requested(http.MethodHead), twice: true, method: true},
		{name: "OPTIONS", out: requested(http.MethodOptions), twice: true, method: true},
		{name: "PUT", out: requested(http.MethodPut), twice: true, method: true},
		{name: "DELETE", out: requested(http.MethodDelete), twice: true, method: true},
		{name: "POST", out: requested(http.MethodPost)},
		{name: "PATCH", out: requested(http.MethodPatch)},
		{name: "a GraphQL query by GET", edit: graphql, out: queried(http.MethodGet, snapshot.Idempotent), twice: true, method: true},
		{name: "a GraphQL query by POST", edit: graphql, out: queried(http.MethodPost, snapshot.Idempotent), twice: true},
		{name: "a GraphQL mutation", edit: graphql, out: queried(http.MethodPost, snapshot.NotIdempotent)},
		{name: "a call whose method has a level", edit: described(procedure), out: called, twice: true},
		{name: "a call whose method has none", edit: described(other), out: called},
		{name: "a call to an Upstream without descriptors", edit: protocol(v1alpha1.UpstreamProtocolGRPC), out: called},
		{name: "a call that a Policy made one with a level", edit: described(other), out: redirected, twice: true},
		{name: "a call that a Policy made one without", edit: described(procedure), out: redirected},
		{name: "a stream whose client has said nothing", edit: described(procedure), out: func(*testing.T) *snapshot.Outbound {
			return streamCall(newClient(), nil)
		}},
		{name: "a GET that became a call with a level", edit: described(procedure), out: remade(http.MethodGet, http.MethodPost, snapshot.IdempotentByMethod), twice: true, method: true},
		{name: "a GET that became a call without one", edit: described(other), out: remade(http.MethodGet, http.MethodPost, snapshot.IdempotentByMethod), twice: true, method: true},
		{name: "a DELETE that became a call without one", edit: described(other), out: remade(http.MethodDelete, http.MethodPost, snapshot.IdempotentByMethod), twice: true, method: true},
		{name: "a POST that became a call with a level", edit: described(procedure), out: remade(http.MethodPost, http.MethodPost, snapshot.IdempotentByMethod), twice: true},
		{name: "a POST that became a call without one", edit: described(other), out: remade(http.MethodPost, http.MethodPost, snapshot.IdempotentByMethod)},
		{name: "a call with a level that became a POST", out: remade(http.MethodPost, http.MethodPost, snapshot.Idempotent), twice: true},
		{name: "a call with a level that became a GET", out: remade(http.MethodPost, http.MethodGet, snapshot.Idempotent), twice: true},
		{name: "a call without a level that became a GET", out: remade(http.MethodPost, http.MethodGet, snapshot.NotIdempotent)},
		{name: "a call without a level that became a DELETE", out: remade(http.MethodPost, http.MethodDelete, snapshot.NotIdempotent)},
		{name: "a call by GET that became a GET", out: remade(http.MethodGet, http.MethodGet, snapshot.Idempotent), twice: true, method: true},
	} {
		for _, own := range []bool{false, true} {
			name, may := tc.name+" by default", tc.twice
			if own {
				name, may = tc.name+" by the expression", tc.method
			}
			t.Run(name, func(t *testing.T) {
				for _, e := range ends {
					d := newDuel(t, func(c *Config) {
						unhedged(nil)(c)
						if tc.edit != nil {
							tc.edit(c)
						}
						if own {
							c.RetryOn = celtest.Program(t, celtest.At(expr.PlaceRetryOn), expr.DefaultRetryOn)
						}
					})
					want := e.after == always || e.after == twice && may
					if got := d.repeated(tc.out(t), e.how); got != want {
						t.Errorf("repeated after %s = %t, want %t", e.name, got, want)
					}
				}
			})
		}
	}
}

// TestOwnRetryOnOfCalls: the retryOn that an Upstream has decides alone about a call too.
// What the level of the method would have repeated is not when retryOn says no or fails,
// and a call without a level is when it says yes.
func TestOwnRetryOnOfCalls(t *testing.T) {
	failing := func(c *Config) {
		c.RetryOn = celtest.Program(t, celtest.At(expr.PlaceRetryOn), `upstream.name == "orders" && attempt / (attempt - attempt) == 1`)
	}
	for _, tc := range []struct {
		name  string
		own   func(*Config)
		level string
		out   func(*testing.T) *snapshot.Outbound
		again bool
		// failed counts the evaluations that failed for the three ends.
		failed uint64
	}{
		{name: "no, for a call with a level", own: retryOn(false), level: procedure, out: called},
		{name: "no, for a POST that became one", own: retryOn(false), level: procedure, out: remade(http.MethodPost, http.MethodPost, snapshot.IdempotentByMethod)},
		{name: "yes, for a call without a level", own: retryOn(true), level: other, out: called, again: true},
		{name: "an error, for a call with a level", own: failing, level: procedure, out: called, failed: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for what, how := range map[string]answerFunc{"no connection": noConnection(), "a break": breaks(errBroken), "503": says(http.StatusServiceUnavailable, "a")} {
				d := newDuel(t, func(c *Config) {
					unhedged(nil)(c)
					described(tc.level)(c)
					tc.own(c)
				})
				if got := d.repeated(tc.out(t), how); got != tc.again {
					t.Errorf("repeated after %s = %t, want %t", what, got, tc.again)
				}
				if got := d.met.cel[emit.CELRetryOn].get(); got != tc.failed {
					t.Errorf("failed evaluations after %s = %d, want %d", what, got, tc.failed)
				}
			}
		})
	}
}

// TestRepeatedCallCounts: a call that is repeated by its level takes of attempts and of
// the retry budget what a GET takes, and so do one that becomes another request and a
// GraphQL query that is a POST.
func TestRepeatedCallCounts(t *testing.T) {
	// made is how the client gets the answer that was made of a transcoded request.
	plain := func(status int, text string) string { return fmt.Sprintf("%d %q", status, text) }
	made := func(_ int, text string) string { return fmt.Sprintf("202 %q", "{"+text+"}") }
	budget := func(r *v1alpha1.Retries) {
		r.Attempts, r.Budget = ptr[int32](2), &v1alpha1.RetryBudget{Percent: ptr[int32](0), Min: ptr[int32](1)}
	}
	for _, req := range []struct {
		name string
		edit func(*Config)
		out  func(*testing.T) *snapshot.Outbound
		show func(status int, text string) string
	}{
		{"GET", nil, requested(http.MethodGet), plain},
		{"a call", described(procedure), called, plain},
		{"a POST that became a call", described(procedure), remade(http.MethodPost, http.MethodPost, snapshot.IdempotentByMethod), made},
		{"a call that became a POST", nil, remade(http.MethodPost, http.MethodPost, snapshot.Idempotent), made},
		{"a GraphQL query by POST", protocol(v1alpha1.UpstreamProtocolGraphQL), queried(http.MethodPost, snapshot.Idempotent), plain},
	} {
		for _, tc := range []struct {
			name    string
			retries func(*v1alpha1.Retries)
			// statuses are those of the answers of the attempts.
			statuses []int
			want     ledger
		}{
			{
				name:     "no attempts",
				retries:  func(r *v1alpha1.Retries) { r.Attempts = ptr[int32](0) },
				statuses: []int{503},
				want:     ledger{attempts: 1, counted: []string{"503"}, legs: 1, failed: 1, errors: []int{1, 0, 0}},
			},
			{
				name:     "an answer before the attempts are used up",
				retries:  func(r *v1alpha1.Retries) { r.Attempts = ptr[int32](2) },
				statuses: []int{503, 200},
				want:     ledger{attempts: 2, counted: []string{"503", "200"}, retries: 1, legs: 1, errors: []int{1, 0, 0}},
			},
			{
				name:     "no answer before the attempts are used up",
				retries:  func(r *v1alpha1.Retries) { r.Attempts = ptr[int32](2) },
				statuses: []int{503, 503, 503},
				want:     ledger{attempts: 3, counted: []string{"503", "503", "503"}, retries: 2, legs: 1, failed: 1, errors: []int{1, 1, 1}},
			},
			{
				name:     "no answer before the budget is used up",
				retries:  budget,
				statuses: []int{503, 503},
				want:     ledger{attempts: 2, counted: []string{"503", "503"}, retries: 1, refused: 1, legs: 1, failed: 1, errors: []int{1, 1, 0}},
			},
		} {
			t.Run(req.name+", "+tc.name, func(t *testing.T) {
				d := newDuel(t, func(c *Config) {
					unhedged(tc.retries)(c)
					c.Upstream.Spec.Endpoints = append(c.Upstream.Spec.Endpoints, v1alpha1.Endpoint{Address: epC})
					if req.edit != nil {
						req.edit(c)
					}
				})
				leg := goLeg(t.Context(), d.up, req.out(t))
				var last string
				for i, status := range tc.statuses {
					s, text := d.next(), fmt.Sprintf("answer %d", i+1)
					s.reply <- says(status, text)
					last = req.show(status, text) + " from " + s.host
				}
				want := tc.want
				want.answer = last
				d.check(await(t, leg), want)
			})
		}
	}
}

// TestRepeatBehindResponseHeaders: how a unary call ended says whether it goes out again.
// What its server sent before that says nothing, response headers or a whole message, since
// the client has nothing of the call until the end. That holds for the level of the method,
// for the HTTP method of a request that became a call, and for the Upstream's own retryOn.
func TestRepeatBehindResponseHeaders(t *testing.T) {
	begin := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Trailer", "Grpc-Status")
		w.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(w).Flush()
	}
	for _, end := range []struct {
		name string
		h    func(w http.ResponseWriter)
	}{
		{"a status alone", func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "14")
		}},
		{"a break alone", func(http.ResponseWriter) { panic(http.ErrAbortHandler) }},
		{"a status behind the headers", func(w http.ResponseWriter) {
			begin(w)
			w.Header().Set("Grpc-Status", "14")
		}},
		{"a status behind a message", func(w http.ResponseWriter) {
			begin(w)
			_, _ = w.Write(mockgrpc.Frame([]byte("order")))
			w.Header().Set("Grpc-Status", "14")
		}},
		{"a break behind the headers", func(w http.ResponseWriter) {
			begin(w)
			panic(http.ErrAbortHandler)
		}},
		{"a break behind a message", func(w http.ResponseWriter) {
			begin(w)
			_, _ = w.Write(mockgrpc.Frame([]byte("order")))
			_ = http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		}},
	} {
		var tries atomic.Int64
		srv, err := mockgrpc.StartRaw(context.WithoutCancel(t.Context()), nil, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if tries.Add(1) == 1 {
				end.h(w)
				return
			}
			begin(w)
			_, _ = w.Write(mockgrpc.Frame([]byte("order 42")))
			w.Header().Set("Grpc-Status", "0")
		}))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(srv.Close)
		for _, tc := range []struct {
			name string
			edit func(*Config)
			out  func(*testing.T) *snapshot.Outbound
			// again says that the call goes out one more time.
			again bool
		}{
			{"a call with a level", described(procedure), called, true},
			{"a call without one", described(other), called, false},
			{"a POST that became a call with a level", described(procedure), remade(http.MethodPost, http.MethodPost, snapshot.IdempotentByMethod), true},
			{"a POST that became a call without one", described(other), remade(http.MethodPost, http.MethodPost, snapshot.IdempotentByMethod), false},
			{"a GET that became a call without one", described(other), remade(http.MethodGet, http.MethodPost, snapshot.IdempotentByMethod), true},
			{"a call without a level, by an own retryOn", func(c *Config) { described(other)(c); retryOn(true)(c) }, called, true},
			{"a call with a level, by an own retryOn", func(c *Config) { described(procedure)(c); retryOn(false)(c) }, called, false},
		} {
			t.Run(tc.name+", "+end.name, func(t *testing.T) {
				tries.Store(0)
				u := grpcUpstream(srv.Addr())
				u.Spec.Retries = &v1alpha1.Retries{Attempts: ptr[int32](1)}
				f, c := newFixture(t), Config{Upstream: u}
				tc.edit(&c)
				r, err := f.upstream(f.compile(nil, c), "orders").Leg(t.Context(), tc.out(t), Target{})
				want := 1
				if tc.again {
					want = 2
				}
				if got, n := (legResult{r, err}).attempts(t), tries.Load(); got != want || n != int64(want) {
					t.Errorf("the leg had %d attempts, of which the server got %d, want %d", got, n, want)
				}
			})
		}
	}
}
