// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// cannedTransport answers every attempt with one reused response and
// allocates nothing, so a leg's own allocations can be counted.
type cannedTransport struct {
	resp http.Response
	body cannedBody
	hdr  http.Header
}

// cannedBody is an empty response body.
type cannedBody struct{}

func (cannedBody) Read([]byte) (int, error) { return 0, io.EOF }
func (cannedBody) Close() error             { return nil }

func (c *cannedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		_ = r.Body.Close()
	}
	c.resp = http.Response{StatusCode: http.StatusOK, Header: c.hdr, Body: c.body, Request: r}
	return &c.resp, nil
}

// legAllocs returns the allocations of one pass-through GET leg with the retries r
// on a pooled Endpoint, net/http excluded (the canned transport stands in for
// it), on the real clock as in production.
func legAllocs(t *testing.T, r *v1alpha1.Retries) float64 {
	t.Helper()
	return testing.AllocsPerRun(200, cannedLeg(t, r))
}

// cannedLeg returns one pass-through GET leg with the retries r on a pooled
// Endpoint whose transport is canned.
func cannedLeg(t testing.TB, r *v1alpha1.Retries) func() {
	t.Helper()
	srv := newServer(t, status(http.StatusOK, "ok"))
	m := NewManager(Options{Clock: clock.Real(), Rand: lowSource{}, Dial: newDial().dial})
	up := newUpstream("orders", srv.addr)
	up.Spec.Retries = r
	s, err := m.Compile(t.Context(), Input{Upstreams: []Config{{Upstream: up}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.Activate()
	u, _ := s.Upstream("orders")
	o := outbound(exchange(http.MethodGet, "/v1/orders/42"), nil)
	o.Deadline = time.Now().Add(time.Hour)
	resp, err := u.Leg(t.Context(), o, Target{})
	if err != nil {
		t.Fatalf("Leg: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	st, ok := u.rt.lookup(srv.addr)
	if !ok {
		t.Fatal("no Endpoint state")
	}
	pools := st.pools.Load().list()
	if len(pools) != 1 {
		t.Fatalf("pools = %d, want 1", len(pools))
	}
	pools[0].send = &cannedTransport{hdr: http.Header{"Content-Type": {"text/plain"}}}
	return func() {
		r, err := u.Leg(t.Context(), o, Target{})
		if err != nil {
			t.Fatalf("Leg: %v", err)
		}
		_ = r.Body.Close()
	}
}

// TestLegAllocations checks that a pass-through leg allocates no more
// than maxLegAllocs, the count this implementation reaches, net/http
// excluded, and that one whose hedge never comes due allocates as much.
func TestLegAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("allocation counts are meaningless under -race")
	}
	for _, tc := range []struct {
		name    string
		retries *v1alpha1.Retries
	}{
		{"no hedge", nil},
		{"a hedge that never comes due", &v1alpha1.Retries{HedgeDelay: dur(time.Hour)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := legAllocs(t, tc.retries)
			t.Logf("allocations per leg: %.0f", got)
			if got > maxLegAllocs {
				t.Errorf("allocations per leg = %.0f, want at most %d", got, maxLegAllocs)
			}
		})
	}
}

// maxLegAllocs is the allocation count of one pass-through leg: the
// attempt record 1, which is the attempt context and holds its Deadline,
// the request and its URL, and the cancellation of
// context.WithCancelCause 2 (its context and its cancel function); the
// deadline timer and the trace hooks are the pooled leg state's, and the
// copy-free forwarding writer builds the header into a pooled one. A
// relayed Early Hints hook adds 1 and the tracer's injection 2 more. See
// TestLegAllocations.
const maxLegAllocs = 3
