// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests for what an Endpoint sends once the attempt or the request has
// ended (docs/architecture/09-traffic-management-and-resilience.md
// "Deadlines"). A server that sees its client leave may end the exchange as
// if it were complete, and net/http's transport can still read that while
// it closes the connection. These transports always do, so the tests need
// no luck.

// lateAnswer answers r once its context has ended, with the empty 200
// net/http writes for a handler that returned without an answer. waiting
// receives a value as the wait starts.
func lateAnswer(r *http.Request, waiting chan<- struct{}) *http.Response {
	waiting <- struct{}{}
	<-r.Context().Done()
	return okResponse(r, "")
}

// sendFixture is newFixture whose attempts tr sends.
func sendFixture(t *testing.T, tr http.RoundTripper) *fixture {
	t.Helper()
	f := newFixture(t)
	f.m = NewManager(Options{Clock: f.clk, Rand: lowSource{}, Dial: f.dial.dial, Status: f.status, Tracer: f.tracer, Send: tr})
	return f
}

// TestLegLateAnswer checks that an answer which comes once the attempt has
// ended is no response: past an attempt, leg or Route deadline the attempt
// is a timeout, which counts for the breaker and ejects the Endpoint that
// stalled, and one whose client left counts nowhere.
func TestLegLateAnswer(t *testing.T) {
	for _, tc := range []struct {
		name    string
		retries v1alpha1.Retries
		timeout *v1alpha1.Duration
		// end ends the attempt while it waits for its answer.
		end func(f *fixture, leave context.CancelFunc)
		// code is the leg's code; "" for a client that left.
		code     string
		attempts []string
		// failed reports an attempt that counts as a failure.
		failed bool
	}{
		{
			name:    "perTryTimeout",
			retries: v1alpha1.Retries{Attempts: ptr[int32](0), PerTryTimeout: dur(time.Second)},
			end:     func(f *fixture, _ context.CancelFunc) { f.clk.Advance(time.Second) },
			code:    "RZ-UP-003", attempts: []string{"timeout"}, failed: true,
		},
		{
			name:    "the Upstream's timeout",
			retries: v1alpha1.Retries{Attempts: ptr[int32](0)}, timeout: dur(2 * time.Second),
			end:  func(f *fixture, _ context.CancelFunc) { f.clk.Advance(2 * time.Second) },
			code: "RZ-UP-003", attempts: []string{"timeout"}, failed: true,
		},
		{
			name:    "the Route's timeout",
			retries: v1alpha1.Retries{Attempts: ptr[int32](0)},
			end:     func(f *fixture, _ context.CancelFunc) { f.clk.Advance(15 * time.Second) },
			code:    "RZ-UP-003", attempts: []string{"timeout"}, failed: true,
		},
		{
			name:    "the client leaves",
			retries: v1alpha1.Retries{Attempts: ptr[int32](2)},
			end:     func(_ *fixture, leave context.CancelFunc) { leave() },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			waiting := make(chan struct{}, 1)
			f := sendFixture(t, funcTransport(func(r *http.Request) (*http.Response, error) { return lateAnswer(r, waiting), nil }))
			met := newMetrics()
			cfg := newUpstream("orders", "10.0.0.1:8080")
			cfg.Spec.Retries, cfg.Spec.Timeout = &tc.retries, tc.timeout
			up := f.upstream(f.compile(nil, Config{Upstream: cfg, Metrics: met.m}), "orders")
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			h := &hooks{}
			ch := goLeg(ctx, up, outbound(exchange(http.MethodGet, "/"), h))
			signaled(t, "the attempt", waiting)
			tc.end(f, leave)
			res := await(t, ch)
			if res.err == nil {
				t.Fatalf("Leg = status %d, want an error", res.r.Status)
			}
			if tc.code != "" {
				var le *LegError
				if !errors.As(res.err, &le) || codeOf(res.err) != tc.code || le.Kind != resilience.KindTimeout || le.Attempts != 1 {
					t.Errorf("Leg = %v, want %s of kind timeout after 1 attempt", res.err, tc.code)
				}
			}
			if a := met.attempts.list(); !slices.Equal(a, tc.attempts) {
				t.Errorf("attempts = %v, want %v", a, tc.attempts)
			}
			healthy, total := up.rt.tracker.Healthy(f.clk.Now())
			legs := up.rt.res.Breaker().Stats().WindowLegs
			if (total-healthy == 1) != tc.failed || (legs == 1) != tc.failed {
				t.Errorf("ejected Endpoints = %d and breaker legs = %d, want a failure counted: %v", total-healthy, legs, tc.failed)
			}
			if ev := h.list(); slices.Contains(ev, "headers 1 200") {
				t.Errorf("leg Phases = %q, want none with the late answer", ev)
			}
		})
	}
}

// TestLegRetriesAfterLateAnswer checks that a retry after a timeout runs
// although the attempt's answer came, late, and that its response is the
// leg's.
func TestLegRetriesAfterLateAnswer(t *testing.T) {
	waiting := make(chan struct{}, 1)
	n := 0
	f := sendFixture(t, funcTransport(func(r *http.Request) (*http.Response, error) {
		if n++; n == 1 {
			return lateAnswer(r, waiting), nil
		}
		return okResponse(r, "second"), nil
	}))
	met := newMetrics()
	cfg := newUpstream("orders", "10.0.0.1:8080", "10.0.0.2:8080")
	cfg.Spec.Retries = &v1alpha1.Retries{Attempts: ptr[int32](1), PerTryTimeout: dur(time.Second)}
	up := f.upstream(f.compile(nil, Config{Upstream: cfg, Metrics: met.m}), "orders")
	h := &hooks{onHeaders: func(leg *filter.Leg) (bool, *filter.Response) { return leg.ErrorKind == "timeout", nil }}
	ch := goLeg(t.Context(), up, outbound(exchange(http.MethodGet, "/"), h))
	signaled(t, "the attempt", waiting)
	f.clk.Advance(time.Second)
	res := await(t, ch)
	if res.err != nil {
		t.Fatalf("Leg: %v", res.err)
	}
	if b := readAll(t, res.r); b != "second" || res.r.Attempts != 2 {
		t.Errorf("Leg = %q after %d attempts, want the second attempt's response", b, res.r.Attempts)
	}
	if a := met.attempts.list(); !slices.Equal(a, []string{"timeout", "200"}) {
		t.Errorf("attempts = %v, want [timeout 200]", a)
	}
}

// TestSetMirrorLateAnswer checks that a mirror leg judges an answer past
// its deadline as a leg does: a timeout, not a response.
func TestSetMirrorLateAnswer(t *testing.T) {
	waiting := make(chan struct{}, 1)
	f := sendFixture(t, funcTransport(func(r *http.Request) (*http.Response, error) { return lateAnswer(r, waiting), nil }))
	met := newMetrics()
	cfg := newUpstream("shadow", "10.0.0.1:8080")
	cfg.Spec.Retries = &v1alpha1.Retries{Attempts: ptr[int32](0), PerTryTimeout: dur(time.Second)}
	s := f.compile(nil, Config{Upstream: cfg, Metrics: met.m})
	done := make(chan error, 1)
	go func() {
		done <- s.Mirror(t.Context(), "shadow", &snapshot.MirrorCopy{Request: mirrorRequest(http.MethodGet, ""), Deadline: epoch().Add(15 * time.Second)})
	}()
	signaled(t, "the attempt", waiting)
	f.clk.Advance(time.Second)
	select {
	case err := <-done:
		if !errors.Is(err, resilience.ErrAttemptTimeout) {
			t.Errorf("Mirror = %v, want %v", err, resilience.ErrAttemptTimeout)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Mirror did not return")
	}
	if a := met.attempts.list(); !slices.Equal(a, []string{"timeout"}) {
		t.Errorf("attempts = %v, want [timeout]", a)
	}
}

// endingBody is a response body that delivers data, then waits for hold
// and ends as if it were whole.
type endingBody struct {
	data io.Reader
	hold <-chan struct{}
}

func (b *endingBody) Read(p []byte) (int, error) {
	if n, _ := b.data.Read(p); n > 0 {
		return n, nil
	}
	<-b.hold
	return 0, io.EOF
}

func (*endingBody) Close() error { return nil }

// TestLegBodyCutOff checks that a body without a declared length which
// ends once the request has ended, past the Route's timeout or with the
// client gone, fails with that reason and never looks whole, while a body
// of a declared length and one that ended in time are whole, however often
// their end is read.
func TestLegBodyCutOff(t *testing.T) {
	ended := make(chan struct{})
	close(ended)
	for _, tc := range []struct {
		name   string
		length int64
		// inTime ends the body before the request's context.
		inTime bool
		// cause ends the request's context; nil leaves it alive.
		cause error
		want  error
	}{
		{"no length, past the Route's timeout", -1, false, context.DeadlineExceeded, context.DeadlineExceeded},
		{"no length, the client left", -1, false, context.Canceled, context.Canceled},
		{"declared length, past the Route's timeout", 4, false, context.DeadlineExceeded, io.EOF},
		{"no length, ended in time", -1, true, nil, io.EOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, _ := sendUpstream(t, funcTransport(func(r *http.Request) (*http.Response, error) {
				b := &endingBody{data: strings.NewReader("part"), hold: r.Context().Done()}
				if tc.inTime {
					b.hold = ended
				}
				resp := okResponse(r, "")
				resp.Body, resp.ContentLength = b, tc.length
				return resp, nil
			}))
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			r, err := u.Leg(ctx, liveOutbound(exchange(http.MethodGet, "/"), nil), Target{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = r.Body.Close() }()
			p := make([]byte, 16)
			if n, err := r.Body.Read(p); string(p[:n]) != "part" || err != nil {
				t.Fatalf("Read = %q, %v, want the part that came", p[:n], err)
			}
			if tc.cause != nil {
				cancel(tc.cause)
			}
			for i := range 2 {
				if n, err := r.Body.Read(p); n != 0 || !errors.Is(err, tc.want) || (tc.want != io.EOF && errors.Is(err, io.EOF)) { //nolint:errorlint // io.EOF is the table's own value.
					t.Errorf("Read %d at the end = %d, %v, want 0, %v", i+1, n, err, tc.want)
				}
			}
		})
	}
}

// TestLegNoBodyAfterTheClientLeft checks that a response without a body
// has none to cut: its end is its end, also once the client left.
func TestLegNoBodyAfterTheClientLeft(t *testing.T) {
	u, _ := sendUpstream(t, funcTransport(func(r *http.Request) (*http.Response, error) {
		resp := okResponse(r, "")
		resp.Body, resp.ContentLength = http.NoBody, -1
		return resp, nil
	}))
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	r, err := u.Leg(ctx, liveOutbound(exchange(http.MethodHead, "/"), nil), Target{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Body.Close() }()
	leave()
	if n, err := r.Body.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
		t.Errorf("Read = %d, %v, want 0, %v", n, err, io.EOF)
	}
}
