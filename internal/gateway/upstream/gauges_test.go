// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// candidate returns the Config of the Upstream llm with the runtime llm/<name>.
func candidate(name, addr string, x *metrics) Config {
	u := newUpstream("llm", addr)
	u.Spec.CircuitBreaker = &v1alpha1.CircuitBreaker{ConsecutiveFailures: ptr(int32(1))}
	return Config{Upstream: u, Runtime: "llm/" + name, Metrics: x.m}
}

// get sends one request through the runtime name of s, and returns the
// response with its body open.
func (f *fixture) get(t *testing.T, s *Set, name string) *snapshot.UpstreamResponse {
	t.Helper()
	r, err := f.upstream(s, name).Leg(t.Context(), outbound(exchange(http.MethodPost, "/"), nil), Target{})
	if err != nil {
		t.Fatalf("a request through %s: %v", name, err)
	}
	return r
}

// TestSharedRuntimes: the runtimes of one Upstream name keep connections and
// a breaker each, and its gauges hold the sums, through Hot Reloads that take
// one away and that make the Upstream one with a runtime of its name.
func TestSharedRuntimes(t *testing.T) {
	failing := newServer(t, status(http.StatusServiceUnavailable, ""))
	working := newServer(t, status(http.StatusOK, "ok"))
	f := newFixture(t)
	x := newMetrics()
	gauges := func(where string, healthy, closed, open, idle, active int64) {
		t.Helper()
		got := []int64{
			x.healthy.get(), x.breaker[resilience.StateClosed].get(), x.breaker[resilience.StateOpen].get(),
			x.pool[emit.PoolIdle].get(), x.pool[emit.PoolActive].get(),
		}
		if want := []int64{healthy, closed, open, idle, active}; !slices.Equal(got, want) {
			t.Errorf("%s: healthy, breakers closed and open, connections idle and active = %v, want %v", where, got, want)
		}
	}

	first, err := f.m.Compile(t.Context(), Input{Upstreams: []Config{candidate("a", failing.addr, x), candidate("b", working.addr, x)}})
	if err != nil {
		t.Fatal(err)
	}
	first.Activate()
	gauges("activated", 2, 2, 0, 0, 0)
	if _, ok := first.Upstream("llm"); ok {
		t.Error("the Set has an Upstream of the shared name")
	}

	open := f.get(t, first, "llm/b")
	gauges("a request in flight", 2, 2, 0, 0, 1)
	for range resilience.BreakerMinimumLegs {
		readAll(t, f.get(t, first, "llm/a"))
	}
	if _, err := f.upstream(first, "llm/a").Leg(t.Context(), outbound(exchange(http.MethodPost, "/"), nil), Target{}); codeOf(err) != resilience.CodeBreakerOpen {
		t.Errorf("another request to the failing candidate = %v, want its breaker open", err)
	}
	gauges("one breaker open", 2, 1, 1, 1, 1)
	var names []string
	for _, st := range f.m.Status() {
		names = append(names, st.Name+" "+st.Breaker.State.String())
	}
	if want := []string{"llm/a open", "llm/b closed"}; !slices.Equal(names, want) {
		t.Errorf("Status = %q, want %q", names, want)
	}
	if got, want := x.attempts.list(), append([]string{"200"}, slices.Repeat([]string{"503"}, resilience.BreakerMinimumLegs)...); !slices.Equal(got, want) {
		t.Errorf("attempts = %q, want %q", got, want)
	}

	// The failing candidate leaves: its part goes at once, though requests of
	// the older snapshot may still run on it.
	second, err := f.m.Compile(t.Context(), Input{Upstreams: []Config{candidate("b", working.addr, x)}})
	if err != nil {
		t.Fatal(err)
	}
	second.Activate()
	gauges("one candidate", 1, 1, 0, 0, 1)
	readAll(t, open)
	gauges("the request ended", 1, 1, 0, 1, 0)

	// It returns with the breaker it had.
	third, err := f.m.Compile(t.Context(), Input{Upstreams: []Config{candidate("a", failing.addr, x), candidate("b", working.addr, x)}})
	if err != nil {
		t.Fatal(err)
	}
	third.Activate()
	gauges("two candidates again", 2, 1, 1, 2, 0)

	// The Upstream becomes one that no candidate serves.
	plain, err := f.m.Compile(t.Context(), Input{Upstreams: []Config{{Upstream: newUpstream("llm", working.addr), Metrics: x.m}}})
	if err != nil {
		t.Fatal(err)
	}
	plain.Activate()
	gauges("a plain Upstream", 1, 1, 0, 0, 0)
	readAll(t, f.get(t, third, "llm/b"))
	gauges("a request of an older snapshot", 1, 1, 0, 0, 0)
	for _, s := range []*Set{first, second, third} {
		_ = s.Close()
	}
	gauges("the older snapshots ended", 1, 1, 0, 0, 0)
	if len(f.m.shares) != 0 || len(f.m.runtimes) != 1 {
		t.Errorf("%d shared Upstreams and %d runtimes are left", len(f.m.shares), len(f.m.runtimes))
	}

	// And back.
	last := f.compile(nil, candidate("b", working.addr, x))
	gauges("a candidate after a plain Upstream", 1, 1, 0, 0, 0)
	readAll(t, f.get(t, plain, "llm"))
	gauges("a request of the plain Upstream", 1, 1, 0, 0, 0)
	_ = plain.Close()
	readAll(t, f.get(t, last, "llm/b"))
	gauges("a request of the candidate", 1, 1, 0, 1, 0)
}

// TestSharedRuntimeTwice: a runtime has one Upstream.
func TestSharedRuntimeTwice(t *testing.T) {
	f := newFixture(t)
	x := newMetrics()
	_, err := f.m.Compile(t.Context(), Input{Upstreams: []Config{candidate("a", "127.0.0.1:1", x), candidate("a", "127.0.0.1:2", x)}})
	if err == nil || !strings.Contains(err.Error(), `"llm/a" appears twice`) {
		t.Errorf("Compile = %v", err)
	}
}
