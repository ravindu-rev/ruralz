// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// fakeSlices is the Kubernetes API of a Node in namespace shop: List
// answers slices, and each Follow is handed to the test.
type fakeSlices struct {
	mu      sync.Mutex
	slices  []kube.EndpointSlice
	lists   int
	follows chan *fakeFollow
}

// fakeFollow is one Follow in progress: what its observer is told is what
// the watch reports.
type fakeFollow struct {
	ctx context.Context
	o   kube.SliceObserver
}

func (f *fakeSlices) Namespace() string { return "shop" }

func (f *fakeSlices) List(context.Context, string, string) ([]kube.EndpointSlice, string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lists++
	return f.slices, "1", false, nil
}

func (f *fakeSlices) Follow(ctx context.Context, _, _ string, _ kube.Start, _ func(int) time.Duration, o kube.SliceObserver) {
	f.follows <- &fakeFollow{ctx: ctx, o: o}
	<-ctx.Done()
}

// next returns the next Follow.
func (f *fakeSlices) next(t *testing.T) *fakeFollow {
	t.Helper()
	select {
	case fl := <-f.follows:
		return fl
	case <-time.After(10 * time.Second):
		t.Fatal("no Service is followed")
		return nil
	}
}

// pods returns an EndpointSlice of Pods on port 8080, named http.
func pods(serving bool, addrs ...string) kube.EndpointSlice {
	s := kube.EndpointSlice{Name: "orders-a", Ports: []kube.SlicePort{{Name: "http", Port: 8080}}}
	for _, a := range addrs {
		s.Endpoints = append(s.Endpoints, kube.SliceEndpoint{Addr: netip.MustParseAddr(a), Serving: serving})
	}
	return s
}

// serviceUpstream returns an Upstream with kubernetes discovery of Service
// orders on its port http, in the Node's namespace.
func serviceUpstream(name string) *v1alpha1.Upstream {
	u := newUpstream(name)
	u.Spec.Discovery = &v1alpha1.Discovery{Type: v1alpha1.DiscoveryTypeKubernetes, Service: "orders", Port: &v1alpha1.IntOrString{Str: "http", IsString: true}}
	return u
}

// TestKubernetesDiscoveryFollowsChanges checks discovery.type kubernetes
// end to end: the compile-time list serves the first legs, a changed
// EndpointSlice reaches the Endpoint table, one without a serving Endpoint
// answers RZ-UP-008 at once, and an API outage keeps the last Endpoints
// with discovery_stale.
func TestKubernetesDiscoveryFollowsChanges(t *testing.T) {
	one := newServer(t, status(http.StatusOK, "one"))
	two := newServer(t, status(http.StatusOK, "two"))
	api := &fakeSlices{slices: []kube.EndpointSlice{pods(true, "10.0.0.1")}, follows: make(chan *fakeFollow, 4)}
	d := &redirectDial{to: map[string]string{"10.0.0.1:8080": one.addr, "10.0.0.2:8080": two.addr}}
	f := newFixture(t)
	f.m = NewManager(Options{Clock: f.clk, Rand: lowSource{}, Dial: d.dial, EndpointSlices: api, Status: f.status, Tracer: f.tracer})
	s := f.compile(nil, Config{Upstream: serviceUpstream("orders")})
	up := f.upstream(s, "orders")
	leg := func() (string, error) {
		r, err := up.Leg(t.Context(), outbound(exchange(http.MethodGet, "/"), nil), Target{})
		if err != nil {
			return "", err
		}
		return readAll(t, r) + " from " + r.Endpoint, nil
	}
	if got, err := leg(); err != nil || got != "one from 10.0.0.1:8080" {
		t.Fatalf("Leg = %q, %v; want one from 10.0.0.1:8080", got, err)
	}
	if h := one.last().Host; h != "orders.shop.svc:8080" {
		t.Errorf("Host = %q, want orders.shop.svc:8080", h)
	}

	runManager(t, f.m)
	w := api.next(t)
	endpoints := func(want ...string) func() bool {
		return func() bool {
			st := f.m.Status()
			got := make([]string, 0, len(st[0].Endpoints))
			for _, e := range st[0].Endpoints {
				got = append(got, e.Identity)
			}
			return strings.Join(got, " ") == strings.Join(want, " ")
		}
	}
	w.o.Changed(pods(true, "10.0.0.2"))
	waitFor(t, "the new Endpoint", endpoints("10.0.0.2:8080"))
	if got, err := leg(); err != nil || got != "two from 10.0.0.2:8080" {
		t.Errorf("Leg after the change = %q, %v; want two", got, err)
	}
	w.o.Failed(kube.ErrTimeout)
	waitFor(t, "discovery_stale", func() bool { return f.m.Status()[0].Source.Stale })
	if got, err := leg(); err != nil || got != "two from 10.0.0.2:8080" {
		t.Errorf("Leg during the outage = %q, %v; want the last Endpoint", got, err)
	}
	w.o.Changed(pods(false, "10.0.0.2"))
	waitFor(t, "the empty set", endpoints())
	if _, err := leg(); codeOf(err) != "RZ-UP-008" {
		t.Errorf("Leg without a serving Endpoint = %v, want RZ-UP-008", err)
	}
	st := f.m.Status()[0].Source
	if st.Type != "kubernetes" || st.Stale || st.Err == nil {
		t.Errorf("source = %+v, want kubernetes, not stale, with the reason", st)
	}
}

// TestKubernetesDiscoveryAcrossHotReloads checks that the Upstreams and
// snapshots of a Service share one list and one watch, which outlives a Hot
// Reload that keeps the Service and ends with the last snapshot of it.
func TestKubernetesDiscoveryAcrossHotReloads(t *testing.T) {
	api := &fakeSlices{slices: []kube.EndpointSlice{pods(true, "10.0.0.1")}, follows: make(chan *fakeFollow, 4)}
	f := newFixture(t)
	f.m = NewManager(Options{Clock: f.clk, Rand: lowSource{}, EndpointSlices: api, Status: f.status, Tracer: f.tracer})
	runManager(t, f.m)
	a := f.compile(nil, Config{Upstream: serviceUpstream("orders")}, Config{Upstream: serviceUpstream("orders-canary")})
	w := api.next(t)
	numbered := serviceUpstream("orders")
	numbered.Spec.Discovery.Namespace = "shop"
	numbered.Spec.Discovery.Port = &v1alpha1.IntOrString{Int: 8080}
	b := f.compile(nil, Config{Upstream: numbered})
	_ = a.Close()
	w.o.Changed(pods(true, "10.0.0.1", "10.0.0.2"))
	waitFor(t, "the change after the reload", func() bool { st := f.m.Status(); return len(st) == 1 && len(st[0].Endpoints) == 2 })
	api.mu.Lock()
	lists := api.lists
	api.mu.Unlock()
	if w.ctx.Err() != nil || len(api.follows) != 0 || lists != 1 {
		t.Errorf("after the reload: watch ended %v, %d others started, %d lists; want the one watch to go on", w.ctx.Err(), len(api.follows), lists)
	}
	c := f.compile(nil, Config{Upstream: newUpstream("other", "10.0.0.9:80")})
	if w.ctx.Err() != nil {
		t.Error("the watch ended while a snapshot of the Service lives")
	}
	_ = b.Close()
	select {
	case <-w.ctx.Done():
	case <-time.After(10 * time.Second):
		t.Error("the watch goes on after the last snapshot of the Service closed")
	}
	_ = c
}

// TestKubernetesDiscoveryOutsideAPod checks a Node without a Kubernetes
// API: the Revision serves, the Upstream has no Endpoint and is stale with
// the reason.
func TestKubernetesDiscoveryOutsideAPod(t *testing.T) {
	f := newFixture(t)
	f.m = NewManager(Options{Clock: f.clk, Rand: lowSource{}, EndpointSlicesUnavailable: kube.ErrNotInCluster, Status: f.status, Tracer: f.tracer})
	runManager(t, f.m)
	s := f.compile(nil, Config{Upstream: serviceUpstream("orders")})
	if _, err := f.upstream(s, "orders").Leg(t.Context(), outbound(exchange(http.MethodGet, "/"), nil), Target{}); codeOf(err) != "RZ-UP-008" {
		t.Errorf("Leg = %v, want RZ-UP-008", err)
	}
	st := f.m.Status()[0].Source
	if !st.Stale || st.Err == nil || !strings.Contains(st.Err.Error(), "not running in a Kubernetes Pod") {
		t.Errorf("source = %+v, want stale with the reason", st)
	}
	if !f.status.any(catalog.ReasonDiscoveryStale) {
		t.Error("discovery_stale is not raised")
	}
}

// any reports whether any source holds r.
func (s *fakeStatus) any(r catalog.Reason) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for source, on := range s.on {
		if on && strings.HasPrefix(source, r.String()+"/") {
			return true
		}
	}
	return false
}

// gateResolver answers no lookup until want of them wait at once.
type gateResolver struct {
	mu   sync.Mutex
	want int
	in   int
	peak int
	open chan struct{}
}

func (g *gateResolver) LookupIPAddr(ctx context.Context, _ string) ([]net.IPAddr, error) {
	g.mu.Lock()
	g.in++
	g.peak = max(g.peak, g.in)
	if g.in == g.want {
		close(g.open)
		g.want = 0
	}
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		g.in--
		g.mu.Unlock()
	}()
	select {
	case <-g.open:
		return []net.IPAddr{{IP: net.IPv4(10, 0, 0, 1)}}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (g *gateResolver) LookupSRV(context.Context, string, string, string) (string, []*net.SRV, error) {
	return "", nil, nil
}

// TestCompileResolvesSourcesTogether checks that a Compile resolves its new
// sources several at a time, at most maxRefreshes, so a Node with many of
// them does not wait for each in turn while DNS or the Kubernetes API does
// not answer.
func TestCompileResolvesSourcesTogether(t *testing.T) {
	res := &gateResolver{want: maxRefreshes, open: make(chan struct{})}
	f := newFixture(t)
	f.m = NewManager(Options{Clock: f.clk, Rand: lowSource{}, Resolver: res, Status: f.status, Tracer: f.tracer})
	var cfgs []Config
	for i := range 3 * maxRefreshes {
		cfgs = append(cfgs, Config{Upstream: newUpstream(fmt.Sprintf("u-%02d", i), fmt.Sprintf("host-%02d.internal:80", i))})
	}
	s := f.compile(nil, cfgs...)
	for i := range cfgs {
		if n := f.upstream(s, fmt.Sprintf("u-%02d", i)).endpointCount(); n != 1 {
			t.Errorf("Upstream %d has %d Endpoints, want its source resolved", i, n)
		}
	}
	res.mu.Lock()
	defer res.mu.Unlock()
	if res.peak != maxRefreshes {
		t.Errorf("%d lookups at once, want %d", res.peak, maxRefreshes)
	}
}
