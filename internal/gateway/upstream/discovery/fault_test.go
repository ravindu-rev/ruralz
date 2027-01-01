// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package discovery

import (
	"context"
	"errors"
	"math/rand/v2"
	"net"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/kube"
)

// Tests for a panic on a goroutine of discovery: a lookup, a list and a watch that
// panic have failed, as one without an answer has, and any other panic goes on in
// Run (docs/architecture/03-data-plane.md "Goroutines").

// faultyResolver is a Resolver whose lookups of one name panic while it is set.
type faultyResolver struct {
	*fakeResolver
	name atomic.Pointer[string]
}

func (r *faultyResolver) breaks(name string) { r.name.Store(&name) }

func (r *faultyResolver) use(name string) {
	if n := r.name.Load(); n != nil && *n == name {
		goroutinetest.Panic()
	}
}

func (r *faultyResolver) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	r.use(host)
	return r.fakeResolver.LookupIPAddr(ctx, host)
}

func (r *faultyResolver) LookupSRV(ctx context.Context, service, proto, name string) (string, []*net.SRV, error) {
	r.use(name)
	return r.fakeResolver.LookupSRV(ctx, service, proto, name)
}

// checkFault checks that err is the error of a panic in Panic.
func checkFault(t *testing.T, err error) {
	t.Helper()
	if f, ok := errors.AsType[goroutine.Fault](err); ok {
		goroutinetest.Check(t, &f)
		return
	}
	t.Errorf("the error is %v, want the panic", err)
}

// TestRefreshFault: a lookup that panics, on the goroutine of the refresh or on one of
// its own, fails the refresh. The Endpoints stay, the refresh is repeated after the
// backoff, no timer of a lookup is left, and the log has the panic.
func TestRefreshFault(t *testing.T) {
	for _, tc := range []struct {
		name   string
		spec   Spec
		breaks string
	}{
		{name: "addresses", spec: Spec{DNS: &DNSSpec{Service: "a.internal", Port: 80}}, breaks: "a.internal"},
		{name: "SRV records", spec: Spec{DNS: &DNSSpec{Service: "srv.internal", PortName: "http"}}, breaks: "srv.internal"},
		{name: "the target of an SRV record", spec: Spec{DNS: &DNSSpec{Service: "srv.internal", PortName: "http"}}, breaks: "a.internal"},
		{name: "a static host", spec: Spec{Static: []StaticEndpoint{{Address: "a.internal:80", Weight: 1}, {Address: "b.internal:80", Weight: 1}}}, breaks: "b.internal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log, out := goroutinetest.NewLog()
			res := &faultyResolver{fakeResolver: newFakeResolver()}
			h := newHarness(t, tc.spec, func(o *Options) { o.Resolver, o.Log = res, log })
			res.setHost("a.internal", "10.0.0.1")
			res.setHost("b.internal", "10.0.0.2")
			res.setSRV("_http._tcp.srv.internal", &net.SRV{Target: "a.internal.", Port: 80, Weight: 1})
			good, _ := h.src.Refresh(t.Context())
			if good.Status.Stale || good.Len() == 0 {
				t.Fatalf("the first refresh gave %q, %+v", describe(good), good.Status)
			}
			res.breaks(tc.breaks)
			set, next := h.src.Refresh(t.Context())
			if !slices.Equal(set.Identities(), good.Identities()) || set.Version != good.Version || !set.Status.Stale || set.Status.Failures != 1 || !h.stale(t) {
				t.Errorf("after the panic the Set is %q at version %d, %+v; want that of the first refresh, stale", describe(set), set.Version, set.Status)
			}
			if next < BackoffMin || next > 2*BackoffMin {
				t.Errorf("the next refresh is due after %v, want the backoff of one failure", next)
			}
			checkFault(t, set.Status.Err)
			out.Fault(t, "Endpoint discovery panic recovered", "upstream=orders")
			if n := h.clk.Pending(); n != 0 {
				t.Errorf("%d timers of the lookups are left", n)
			}
			res.breaks("")
			if set, _ := h.src.Refresh(t.Context()); set.Status.Stale || set.Status.Err != nil {
				t.Errorf("the next refresh gave %+v, want a good answer", set.Status)
			}
		})
	}
}

// TestSourceRunFault: a panic beside the lookups goes on in Run, and leaves the Source
// usable for whoever closes it.
func TestSourceRunFault(t *testing.T) {
	clk := goroutinetest.NewClock(nil)
	h := newHarness(t, Spec{DNS: &DNSSpec{Service: "a.internal", Port: 80}}, func(o *Options) {
		clk.Clock = o.Clock
		o.Clock = clk
	})
	h.res.setHost("a.internal", "10.0.0.1")
	goroutinetest.Check(t, goroutinetest.Caught(func() {
		h.src.Run(t.Context(), func(*Set) { goroutinetest.Panic() })
	}))
	clk.Break()
	goroutinetest.Check(t, goroutinetest.Caught(func() { h.src.Run(t.Context(), nil) }))
	if set, _ := h.src.Refresh(t.Context()); set.Len() != 1 {
		t.Errorf("the Source has %q after the panics", describe(set))
	}
	h.src.Close()
}

// faultySlices is a fakeSlices whose next list or next Follow panics.
type faultySlices struct {
	*fakeSlices
	list, follow atomic.Bool
}

func (f *faultySlices) List(ctx context.Context, namespace, service string) ([]kube.EndpointSlice, string, bool, error) {
	if f.list.CompareAndSwap(true, false) {
		goroutinetest.Panic()
	}
	return f.fakeSlices.List(ctx, namespace, service)
}

func (f *faultySlices) Follow(ctx context.Context, namespace, service string, from kube.Start, backoff func(int) time.Duration, o kube.SliceObserver) {
	if f.follow.CompareAndSwap(true, false) {
		goroutinetest.Panic()
	}
	f.fakeSlices.Follow(ctx, namespace, service, from, backoff, o)
}

// faultyNode is a serviceNode on api whose Services, which do not run yet, have rnd and
// a log.
func faultyNode(t *testing.T, api *faultySlices, rnd rand.Source) (*serviceNode, *goroutinetest.Log) {
	t.Helper()
	log, out := goroutinetest.NewLog()
	return newServiceNodeOn(t, api.fakeSlices, func(o *ServicesOptions) { o.Slices, o.Log, o.Rand = api, log, rnd }), out
}

// TestServiceListFault: a first list that panics has failed: the source is stale, and the
// watch lists the Service again after the backoff.
func TestServiceListFault(t *testing.T) {
	api := &faultySlices{fakeSlices: newFakeSlices(slice("a", ep("10.0.0.1", "ready", "")))}
	api.list.Store(true)
	n, out := faultyNode(t, api, newRand(1))
	n.background(n.hub.Run)
	s := n.source(orders(), nil)
	set, _ := s.Refresh(t.Context())
	if set.Len() != 0 || !set.Status.Stale || set.Status.Failures != 1 {
		t.Errorf("after the panic the Set is %q, %+v; want none, stale", describe(set), set.Status)
	}
	checkFault(t, set.Status.Err)
	out.Fault(t, "Endpoint discovery panic recovered", "the EndpointSlices of Service shop/orders")
	s.start()
	f := api.next(t)
	if f.start != (kube.Start{Failures: 1}) {
		t.Errorf("the watch starts from %+v, want a list after the backoff of one failure", f.start)
	}
	f.o.Listed([]kube.EndpointSlice{slice("a", ep("10.0.0.1", "ready", ""))}, false)
	if got := s.change(); got.Len() != 1 || got.Status.Stale {
		t.Errorf("the next list gave %q, %+v", describe(got), got.Status)
	}
}

// TestServiceWatchFault: a watch that panics has failed: the Endpoints stay, stale, and
// after the backoff another watch lists the Service.
func TestServiceWatchFault(t *testing.T) {
	api := &faultySlices{fakeSlices: newFakeSlices(slice("a", ep("10.0.0.1", "ready", "")))}
	api.follow.Store(true)
	n, out := faultyNode(t, api, newRand(1))
	s := n.source(orders(), nil)
	s.Refresh(t.Context())
	s.start()
	n.background(n.hub.Run)
	st := s.waitStatus("the failure", func(st Status) bool { return st.Stale })
	if st.Failures != 1 || s.Current().Len() != 1 || !s.stale() {
		t.Errorf("after the panic the source has %q, %+v; want the Endpoint, stale after one failure", describe(s.Current()), st)
	}
	checkFault(t, st.Err)
	out.Fault(t, "Endpoint discovery panic recovered", "the EndpointSlices of Service shop/orders")
	waitFor(t, "the backoff", func() bool { return n.clk.Pending() == 1 })
	if len(api.follows) != 0 {
		t.Fatal("the next watch did not wait for the backoff")
	}
	n.clk.Advance(2 * BackoffMin)
	f := api.next(t)
	if !f.start.Latest || f.start.State != "" {
		t.Errorf("the next watch starts from %+v, want a list of the latest state", f.start)
	}
	f.o.Listed([]kube.EndpointSlice{slice("a", ep("10.0.0.2", "ready", ""))}, false)
	if got := s.change(); !slices.Equal(got.Identities(), []string{"10.0.0.2:8080"}) || got.Status.Stale {
		t.Errorf("the next watch gave %q, %+v", describe(got), got.Status)
	}
}

// panicking is a rand.Source that panics at its first draw.
type panicking struct{ drawn atomic.Bool }

func (p *panicking) Uint64() uint64 {
	if p.drawn.CompareAndSwap(false, true) {
		goroutinetest.Panic()
	}
	return 0
}

// TestServicesRunFault: a panic beside the watches ends Run with it, once the watch of
// every other Service has ended, and leaves no lock held that a source needs.
func TestServicesRunFault(t *testing.T) {
	api := &faultySlices{fakeSlices: newFakeSlices(slice("a", ep("10.0.0.1", "ready", "")))}
	// The Service that has no EndpointSlice is listed again after a delay, whose
	// draw panics with the lock of its watch held.
	n, _ := faultyNode(t, api, &panicking{})
	s := n.source(orders(), nil)
	s.Refresh(t.Context())
	fault := make(chan *goroutine.Fault, 1)
	go func() { fault <- goroutinetest.Caught(func() { n.hub.Run(t.Context()) }) }()
	f := api.next(t)
	api.slices = nil
	missing := n.source(KubernetesSpec{Service: "billing", PortName: "http"}, nil)
	missing.Refresh(t.Context())
	select {
	case got := <-fault:
		goroutinetest.Check(t, got)
	case <-time.After(waitLimit):
		t.Fatal("Run goes on")
	}
	f.ended(t)
	for _, s := range []*service{s, missing} {
		s.Refresh(t.Context())
		s.Close()
	}
}
