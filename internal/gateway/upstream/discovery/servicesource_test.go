// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package discovery

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// waitLimit bounds every wait for something a test caused.
const waitLimit = 10 * time.Second

// fakeSlices is a SliceReader for a Node in namespace shop: List answers
// what a test set, and every Follow is handed to the test, which tells its
// observer what the API server would.
type fakeSlices struct {
	mu      sync.Mutex
	slices  []kube.EndpointSlice
	more    bool
	err     error
	block   chan struct{} // List waits for it, or for its context
	calls   []string
	follows chan *fakeFollow
}

// fakeFollow is one Follow in progress.
type fakeFollow struct {
	ctx     context.Context
	service string
	start   kube.Start
	backoff func(int) time.Duration
	o       kube.SliceObserver
}

func newFakeSlices(s ...kube.EndpointSlice) *fakeSlices {
	return &fakeSlices{slices: s, follows: make(chan *fakeFollow, 16)}
}

func (f *fakeSlices) Namespace() string { return "shop" }

func (f *fakeSlices) List(ctx context.Context, namespace, service string) ([]kube.EndpointSlice, string, bool, error) {
	f.mu.Lock()
	f.calls = append(f.calls, namespace+"/"+service)
	s, more, err, block := f.slices, f.more, f.err, f.block
	f.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return nil, "", false, ctx.Err()
		}
	}
	return s, "state-1", more, err
}

func (f *fakeSlices) Follow(ctx context.Context, namespace, service string, from kube.Start, backoff func(int) time.Duration, o kube.SliceObserver) {
	f.follows <- &fakeFollow{ctx: ctx, service: namespace + "/" + service, start: from, backoff: backoff, o: o}
	<-ctx.Done()
}

func (f *fakeSlices) lists() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// next returns the next Follow.
func (f *fakeSlices) next(t *testing.T) *fakeFollow {
	t.Helper()
	select {
	case fl := <-f.follows:
		return fl
	case <-time.After(waitLimit):
		t.Fatal("no Service is followed")
		return nil
	}
}

// ended waits until the Follow ended.
func (fl *fakeFollow) ended(t *testing.T) {
	t.Helper()
	select {
	case <-fl.ctx.Done():
	case <-time.After(waitLimit):
		t.Fatalf("the Follow of %s goes on", fl.service)
	}
}

// serviceNode is a Node with the Services of one API server, on a fake
// clock, with Services.Run running.
type serviceNode struct {
	t      *testing.T
	clk    *clocktest.Held
	api    *fakeSlices
	hub    *Services
	status *fakeStatus
}

func newServiceNode(t *testing.T, api *fakeSlices) *serviceNode {
	t.Helper()
	n := newServiceNodeOn(t, api, nil)
	n.background(n.hub.Run)
	return n
}

// newServiceNodeOn returns a serviceNode whose Services have the options that mod
// makes, and do not run yet.
func newServiceNodeOn(t *testing.T, api *fakeSlices, mod func(*ServicesOptions)) *serviceNode {
	t.Helper()
	n := &serviceNode{t: t, clk: &clocktest.Held{Fake: clocktest.New(epoch())}, api: api, status: &fakeStatus{}}
	o := ServicesOptions{Slices: api, Clock: n.clk, Rand: newRand(1)}
	if mod != nil {
		mod(&o)
	}
	n.hub = NewServices(o)
	return n
}

// background runs f until the test ends, and waits for it then.
func (n *serviceNode) background(f func(context.Context)) (stop func()) {
	ctx, cancel := context.WithCancel(n.t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		f(ctx)
	}()
	stop = func() {
		cancel()
		<-done
	}
	n.t.Cleanup(stop)
	return stop
}

// service is a ServiceSource under test with its metrics and the Sets its
// Run reported.
type service struct {
	*ServiceSource
	n       *serviceNode
	degrade *[emit.NumUpDegraded]*gauge
	changes chan *Set
}

// source returns the active ServiceSource of an Upstream for k.
func (n *serviceNode) source(k KubernetesSpec, mod func(*Options)) *service {
	n.t.Helper()
	m, gs := newMetrics()
	o := Options{Upstream: "orders", Clock: n.clk, Rand: newRand(2), Status: n.status, Metrics: m, Services: n.hub}
	if mod != nil {
		mod(&o)
	}
	p, err := NewProvider(Spec{Kubernetes: &k}, o)
	if err != nil {
		n.t.Fatal(err)
	}
	src, ok := p.(*ServiceSource)
	if !ok || !p.Dynamic() || !p.Spec().Equal(Spec{Kubernetes: &k}) {
		n.t.Fatalf("NewProvider = %T of %+v, want a ServiceSource of %+v", p, p.Spec(), k)
	}
	n.t.Cleanup(p.Close)
	return &service{ServiceSource: src, n: n, degrade: gs, changes: make(chan *Set, 16)}
}

// start runs the source, as the Upstream layer does once it is active.
func (s *service) start() (stop func()) {
	return s.n.background(func(ctx context.Context) { s.Run(ctx, func(set *Set) { s.changes <- set }) })
}

// change waits for the next changed Set.
func (s *service) change() *Set {
	s.n.t.Helper()
	select {
	case set := <-s.changes:
		return set
	case <-time.After(waitLimit):
		s.n.t.Fatal("no change was reported")
		return nil
	}
}

// stale reports discovery_stale on the Upstream gauge.
func (s *service) stale() bool { return s.degrade[emit.UpDegradedDiscoveryStale].v.Load() == 1 }

// waitStatus waits until the published Status passes check. A source
// publishes a Status and then sets its gauges, both under mu, so the
// Status is read under mu too: the gauges show it when the wait ends.
func (s *service) waitStatus(what string, check func(Status) bool) Status {
	s.n.t.Helper()
	var st Status
	waitFor(s.n.t, what, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		st = s.Current().Status
		return check(st)
	})
	return st
}

// orders is the Service shop/orders on its port http.
func orders() KubernetesSpec { return KubernetesSpec{Service: "orders", PortName: "http"} }

func TestServiceSourcePublishesEveryChange(t *testing.T) {
	// The compile-time Refresh lists the Service; the watch goes on from
	// that list, and each change of the Endpoints is a new Set. A change
	// that leaves them alone, or a bookmark, moves lastRefresh only.
	api := newFakeSlices(slice("a", ep("10.0.0.1", "ready", "")))
	n := newServiceNode(t, api)
	s := n.source(orders(), nil)
	set, _ := s.Refresh(t.Context())
	if !slices.Equal(set.Identities(), []string{"10.0.0.1:8080"}) || set.Version != 1 || set.Endpoints[0].Host != "orders.shop.svc" {
		t.Fatalf("first Set = %+v, want 10.0.0.1:8080 named orders.shop.svc", set)
	}
	if st := set.Status; st.Type != "kubernetes" || st.Stale || st.Err != nil || !st.LastRefresh.Equal(epoch()) {
		t.Errorf("status = %+v", st)
	}
	s.start()
	f := api.next(t)
	if f.service != "shop/orders" || f.start != (kube.Start{State: "state-1"}) {
		t.Errorf("Follow of %s from %+v, want shop/orders from the list's state", f.service, f.start)
	}
	if d := f.backoff(1); d < BackoffMin || d > 2*BackoffMin {
		t.Errorf("the first retry waits %v, want 1 s to 2 s", d)
	}
	f.o.Changed(slice("b", ep("10.0.0.2", "ready", "")))
	if got := s.change(); !slices.Equal(got.Identities(), []string{"10.0.0.1:8080", "10.0.0.2:8080"}) || got.Version != 2 {
		t.Errorf("after a new EndpointSlice: %v at version %d", got.Identities(), got.Version)
	}
	n.clk.Advance(time.Minute)
	f.o.Changed(slice("b", ep("10.0.0.2", "ready", ""), ep("10.0.0.3", "unready", "")))
	s.waitStatus("the change without an effect", func(st Status) bool { return st.LastRefresh.Equal(epoch().Add(time.Minute)) })
	n.clk.Advance(time.Minute)
	f.o.Current()
	s.waitStatus("the bookmark", func(st Status) bool { return st.LastRefresh.Equal(epoch().Add(2 * time.Minute)) })
	f.o.Deleted("a")
	if got := s.change(); !slices.Equal(got.Identities(), []string{"10.0.0.2:8080"}) || got.Version != 3 {
		t.Errorf("after a deleted EndpointSlice: %v at version %d, want no report of what changed nothing", got.Identities(), got.Version)
	}
	if got := api.lists(); len(got) != 1 {
		t.Errorf("lists = %v, want one", got)
	}
}

func TestServicesShareOneWatch(t *testing.T) {
	// Upstreams of one Service, whatever port they ask for and whether they
	// name its namespace or leave it to the Node's, share one list and one
	// watch, which ends with the last of them.
	api := newFakeSlices(withPorts(slice("a", ep("10.0.0.1", "ready", "")), kube.SlicePort{Name: "http", Port: 8080}, kube.SlicePort{Name: "admin", Port: 9090}))
	n := newServiceNode(t, api)
	byName := n.source(KubernetesSpec{Service: "orders", Namespace: "shop", PortName: "http"}, nil)
	byNumber := n.source(KubernetesSpec{Service: "orders", Port: 9090}, func(o *Options) { o.Upstream = "orders-admin" })
	other := n.source(KubernetesSpec{Service: "orders", Namespace: "billing", PortName: "http"}, func(o *Options) { o.Upstream = "billing" })
	for _, s := range []*service{byName, byNumber, other} {
		s.Refresh(t.Context())
		s.start()
	}
	if got := api.lists(); !slices.Equal(got, []string{"shop/orders", "billing/orders"}) {
		t.Errorf("lists = %v, want one for each Service", got)
	}
	follows := map[string]*fakeFollow{}
	for range 2 {
		f := api.next(t)
		follows[f.service] = f
	}
	f := follows["shop/orders"]
	if f == nil || follows["billing/orders"] == nil {
		t.Fatalf("followed %v, want both Services once", follows)
	}
	f.o.Listed([]kube.EndpointSlice{withPorts(slice("a", ep("10.0.0.9", "ready", "")), kube.SlicePort{Name: "http", Port: 8080}, kube.SlicePort{Name: "admin", Port: 9090})}, false)
	if got := byName.change().Identities(); !slices.Equal(got, []string{"10.0.0.9:8080"}) {
		t.Errorf("port http: %v", got)
	}
	if got := byNumber.change().Identities(); !slices.Equal(got, []string{"10.0.0.9:9090"}) {
		t.Errorf("port 9090: %v", got)
	}
	byName.Close()
	f.o.Changed(slice("b", ep("10.0.0.8", "ready", "")))
	if f.ctx.Err() != nil {
		t.Error("the watch ended while an Upstream uses it")
	}
	byNumber.Close()
	byNumber.Close()
	f.ended(t)
	if follows["billing/orders"].ctx.Err() != nil {
		t.Error("closing the Upstreams of one Service ended the watch of another")
	}
}

func TestServicesKeepTheWatchAcrossAReload(t *testing.T) {
	// A Hot Reload compiles the new source before the old one closes: the
	// watch goes on, the new source knows the Service at once, and neither
	// lists it again.
	api := newFakeSlices(withPorts(slice("a", ep("10.0.0.1", "ready", "")), kube.SlicePort{Name: "http", Port: 8080}, kube.SlicePort{Name: "admin", Port: 9090}))
	n := newServiceNode(t, api)
	old := n.source(orders(), nil)
	old.Refresh(t.Context())
	old.start()
	f := api.next(t)
	f.o.Changed(withPorts(slice("b", ep("10.0.0.2", "ready", "")), kube.SlicePort{Name: "admin", Port: 9090}))
	nw := n.source(KubernetesSpec{Service: "orders", PortName: "admin"}, func(o *Options) { o.Previous = old.Current() })
	set, _ := nw.Refresh(t.Context())
	if got := set.Identities(); !slices.Equal(got, []string{"10.0.0.1:9090", "10.0.0.2:9090"}) {
		t.Errorf("the new source starts with %v, want what the watch knows", got)
	}
	old.Close()
	nw.start()
	f.o.Deleted("a")
	if got := nw.change().Identities(); !slices.Equal(got, []string{"10.0.0.2:9090"}) {
		t.Errorf("after the reload: %v", got)
	}
	if f.ctx.Err() != nil || len(api.lists()) != 1 || len(api.follows) != 0 {
		t.Errorf("the reload ended the watch (%v), or listed (%v) or followed the Service again", f.ctx.Err(), api.lists())
	}
}

func TestServicesDropAnUnusedWatch(t *testing.T) {
	// A source of a Revision that is never activated leaves nothing behind.
	api := newFakeSlices()
	n := newServiceNode(t, api)
	s := n.source(orders(), nil)
	s.Close()
	s.Refresh(t.Context())
	n.hub.mu.Lock()
	kept := len(n.hub.watches)
	n.hub.mu.Unlock()
	if kept != 0 || len(api.lists()) != 0 {
		t.Errorf("%d watches kept, lists %v; want none", kept, api.lists())
	}
}

func TestServicesListOnceForEveryRefresh(t *testing.T) {
	// The sources compiled together make one first list of a Service,
	// which each of them waits for.
	api := newFakeSlices(slice("a", ep("10.0.0.1", "ready", "")))
	api.block = make(chan struct{})
	n := newServiceNode(t, api)
	var wg sync.WaitGroup
	sets := make([]*Set, 8)
	for i := range sets {
		s := n.source(orders(), func(o *Options) { o.Upstream = fmt.Sprintf("orders-%d", i) })
		wg.Go(func() { sets[i], _ = s.Refresh(t.Context()) })
	}
	waitFor(t, "the first list", func() bool { return len(api.lists()) > 0 })
	close(api.block)
	wg.Wait()
	for i, set := range sets {
		if set.Len() != 1 {
			t.Errorf("source %d has %d Endpoints after its Refresh", i, set.Len())
		}
	}
	if got := api.lists(); len(got) != 1 {
		t.Errorf("lists = %v, want one", got)
	}
}

func TestServiceSourceEmptiesAtOnce(t *testing.T) {
	// EndpointSlices without a serving Endpoint empty the set at once: a
	// good answer, not stale, with the reason.
	api := newFakeSlices(slice("a", ep("10.0.0.1", "ready", "")))
	n := newServiceNode(t, api)
	s := n.source(orders(), nil)
	s.Refresh(t.Context())
	s.start()
	f := api.next(t)
	f.o.Changed(slice("a", ep("10.0.0.1", "unready", "")))
	set := s.change()
	if set.Len() != 0 || set.Status.Stale || set.Status.Failures != 0 || set.Status.Err == nil || !strings.Contains(set.Status.Err.Error(), "is serving") {
		t.Errorf("Set = %v, %+v; want empty, not stale, and why", set.Identities(), set.Status)
	}
	if s.stale() || n.status.stale() {
		t.Error("discovery_stale is raised for an answer")
	}
	f.o.Changed(slice("a", ep("10.0.0.1", "ready", "")))
	if set := s.change(); set.Len() != 1 || set.Status.Err != nil {
		t.Errorf("Set = %v, %+v; want the Endpoint back", set.Identities(), set.Status)
	}
}

func TestServiceSourceKeepsTheSetWhileTheAPIFails(t *testing.T) {
	// A failed list or watch keeps the last Endpoints with discovery_stale
	// on the Node and the Upstream; the next answer clears it.
	api := newFakeSlices(slice("a", ep("10.0.0.1", "ready", "")))
	n := newServiceNode(t, api)
	s := n.source(orders(), nil)
	s.Refresh(t.Context())
	s.start()
	f := api.next(t)
	n.clk.Advance(time.Minute)
	f.o.Failed(errors.New("the service account may not read it"))
	f.o.Failed(errors.New("the connection was refused"))
	st := s.waitStatus("two failures", func(st Status) bool { return st.Failures == 2 })
	if !st.Stale || !st.LastRefresh.Equal(epoch()) || !strings.Contains(st.Err.Error(), "refused") || s.Current().Len() != 1 {
		t.Errorf("status = %+v with %d Endpoints, want stale since the last answer with the Endpoint kept", st, s.Current().Len())
	}
	if !s.stale() || !n.status.held(catalog.ReasonDiscoveryStale, s.holder) {
		t.Error("discovery_stale is not raised on both gauges")
	}
	f.o.Current()
	st = s.waitStatus("the recovery", func(st Status) bool { return !st.Stale })
	if st.Failures != 0 || st.Err != nil || s.stale() || n.status.stale() {
		t.Errorf("status after the recovery = %+v", st)
	}
	f.o.Failed(errors.New("again"))
	waitFor(t, "discovery_stale", s.stale)
	s.Close()
	if n.status.stale() {
		t.Error("a closed source holds discovery_stale")
	}
}

func TestServiceSourceFirstListFails(t *testing.T) {
	// A Service whose first list fails starts without Endpoints and stale;
	// the watch lists it after the backoff the failure earns.
	api := newFakeSlices()
	api.err = errors.New("the API server answered 503")
	n := newServiceNode(t, api)
	s := n.source(orders(), nil)
	set, _ := s.Refresh(t.Context())
	if set.Len() != 0 || !set.Status.Stale || set.Status.Failures != 1 || !strings.Contains(set.Status.Err.Error(), "503") {
		t.Errorf("Set = %v, %+v", set.Identities(), set.Status)
	}
	s.start()
	f := api.next(t)
	if f.start != (kube.Start{Failures: 1}) {
		t.Errorf("Follow from %+v, want a list after one failure", f.start)
	}
	f.o.Listed([]kube.EndpointSlice{slice("a", ep("10.0.0.1", "ready", ""))}, false)
	if set := s.change(); set.Len() != 1 || set.Status.Stale {
		t.Errorf("Set = %v, %+v", set.Identities(), set.Status)
	}
	if got := api.lists(); len(got) != 1 {
		t.Errorf("lists = %v; a source must not list a Service whose watch retries", got)
	}
}

// confirm waits for the list that repeats an answer without an
// EndpointSlice, due within the failure backoff, and returns its Follow.
func (n *serviceNode) confirm(f *fakeFollow, limit time.Duration) *fakeFollow {
	n.t.Helper()
	ctx, cancel := context.WithTimeout(n.t.Context(), waitLimit)
	defer cancel()
	if err := n.clk.BlockUntil(ctx, 1); err != nil {
		n.t.Fatal("no other list is scheduled")
	}
	n.clk.Advance(BackoffMin - time.Millisecond)
	if f.ctx.Err() != nil {
		n.t.Fatal("the next list did not wait for the backoff")
	}
	n.clk.Advance(limit)
	f.ended(n.t)
	next := n.api.next(n.t)
	if next.start != (kube.Start{Latest: true}) {
		n.t.Errorf("Follow from %+v, want a list of the latest state", next.start)
	}
	return next
}

func TestServiceSourceMissingServiceIsRepeated(t *testing.T) {
	// An answer without an EndpointSlice, the Service being gone, is a
	// failure that keeps the set until 3 in a row repeat it; accepted, it
	// empties the set and clears discovery_stale, and the watch shows the
	// Service when it comes back.
	api := newFakeSlices(slice("a", ep("10.0.0.1", "ready", "")))
	n := newServiceNode(t, api)
	s := n.source(orders(), nil)
	s.Refresh(t.Context())
	s.start()
	f := api.next(t)
	f.o.Deleted("a")
	for i := 1; i < NotFoundLimit; i++ {
		st := s.waitStatus("the missing Service", func(st Status) bool { return st.Failures == i })
		if !st.Stale || !strings.Contains(st.Err.Error(), "Service shop/orders has no EndpointSlice") || s.Current().Len() != 1 || !s.stale() {
			t.Errorf("answer %d: %+v with %d Endpoints, want stale with the Endpoint kept", i, st, s.Current().Len())
		}
		f = n.confirm(f, BackoffMin<<i)
		f.o.Listed(nil, false)
	}
	set := s.change()
	if set.Len() != 0 || set.Status.Stale || set.Status.Failures != 0 || set.Status.Err == nil || s.stale() {
		t.Errorf("accepted: %v, %+v; want empty and not stale, with the reason", set.Identities(), set.Status)
	}
	if n.clk.Pending() != 0 || f.ctx.Err() != nil {
		t.Error("an accepted answer is listed again; the watch is enough")
	}
	f.o.Changed(slice("b", ep("10.0.0.2", "ready", "")))
	if set := s.change(); !slices.Equal(set.Identities(), []string{"10.0.0.2:8080"}) || set.Status.Err != nil {
		t.Errorf("the Service is back: %v, %+v", set.Identities(), set.Status)
	}
}

func TestServiceSourceMissingFromTheStart(t *testing.T) {
	// The first list counts as the first answer, and the watch ends the
	// wait when the Service appears meanwhile.
	api := newFakeSlices()
	n := newServiceNode(t, api)
	s := n.source(orders(), nil)
	if set, _ := s.Refresh(t.Context()); !set.Status.Stale || set.Status.Failures != 1 {
		t.Errorf("status = %+v, want the first of 3 answers", set.Status)
	}
	s.start()
	f := api.next(t)
	f = n.confirm(f, 2*BackoffMin)
	f.o.Listed(nil, false)
	f.o.Changed(slice("a", ep("10.0.0.1", "ready", "")))
	if set := s.change(); set.Len() != 1 || set.Status.Stale {
		t.Errorf("Set = %v, %+v", set.Identities(), set.Status)
	}
	if n.clk.Pending() != 0 || f.ctx.Err() != nil {
		t.Error("the Service is listed again though it appeared")
	}
}

func TestServiceSourceFailureEndsTheRepetition(t *testing.T) {
	// A failure between answers without an EndpointSlice starts their count
	// again: only 3 in a row empty the set.
	api := newFakeSlices(slice("a", ep("10.0.0.1", "ready", "")))
	n := newServiceNode(t, api)
	s := n.source(orders(), nil)
	s.Refresh(t.Context())
	s.start()
	f := api.next(t)
	f.o.Deleted("a")
	f = n.confirm(f, 2*BackoffMin)
	f.o.Listed(nil, false)
	f.o.Failed(errors.New("the connection was refused"))
	s.waitStatus("the failure", func(st Status) bool { return st.Err != nil && strings.Contains(st.Err.Error(), "refused") })
	if n.clk.Pending() != 0 {
		t.Error("a list is scheduled while the Follow retries on its own")
	}
	f.o.Listed(nil, false)
	st := s.waitStatus("the answer after the failure", func(st Status) bool { return st.Failures == 1 && strings.Contains(st.Err.Error(), "no EndpointSlice") })
	if !st.Stale || s.Current().Len() != 1 {
		t.Errorf("status = %+v with %d Endpoints, want the count started again", st, s.Current().Len())
	}
}

// full returns an EndpointSlice of n ready Endpoints.
func full(name string, n int) kube.EndpointSlice {
	eps := make([]kube.SliceEndpoint, n)
	for i := range eps {
		eps[i] = ep(fmt.Sprintf("10.%d.%d.%d", name[0], i>>8, i&255), "ready", "")
	}
	return slice(name, eps...)
}

// atTheBound returns the EndpointSlices, from b on, of a Service with as
// many Endpoints as are kept.
func atTheBound() []kube.EndpointSlice {
	var kept []kube.EndpointSlice
	for i := range kube.MaxServiceEndpoints / 1000 {
		kept = append(kept, full(string(rune('b'+i)), 1000))
	}
	return kept
}

func TestServicesOverTheBounds(t *testing.T) {
	// A Service with more than is kept serves the first Endpoints by
	// EndpointSlice name and says so. It is listed again 30 s after its
	// last list once others may fit: a kept EndpointSlice shrank or went,
	// or one past them changed.
	kept := atTheBound()
	for _, tc := range []struct {
		name   string
		change func(o kube.SliceObserver)
		want   int
	}{
		{"one shrinks", func(o kube.SliceObserver) { o.Changed(full("c", 999)) }, 9999},
		{"one goes", func(o kube.SliceObserver) { o.Deleted("c") }, 9000},
		{"one past them changes", func(o kube.SliceObserver) { o.Changed(full("z", 1)) }, 10000},
		{"one before them appears", func(o kube.SliceObserver) { o.Changed(full("a", 1)); o.Changed(full("z", 1)) }, 9001},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeSlices(kept...)
			api.more = true
			n := newServiceNode(t, api)
			s := n.source(orders(), nil)
			set, _ := s.Refresh(t.Context())
			if set.Len() != kube.MaxServiceEndpoints || set.Status.Stale || set.Status.Err == nil {
				t.Fatalf("%d Endpoints, %+v; want the bound, its reason and not stale", set.Len(), set.Status)
			}
			s.start()
			f := api.next(t)
			n.clk.Advance(10 * time.Second)
			if n.clk.Pending() != 0 {
				t.Fatal("the Service is listed again before any may fit")
			}
			tc.change(f.o)
			waitFor(t, "the change", func() bool { return s.Current().Len() == tc.want })
			ctx, cancel := context.WithTimeout(t.Context(), waitLimit)
			defer cancel()
			if err := n.clk.BlockUntilDue(ctx, epoch().Add(RefreshInterval)); err != nil {
				t.Fatal("no list is scheduled 30 s after the last one")
			}
			n.clk.Advance(20 * time.Second)
			f.ended(t)
			f = api.next(t)
			f.o.Listed(kept[:1], false)
			waitFor(t, "the list", func() bool { return s.Current().Len() == 1000 && s.Current().Status.Err == nil })
			if n.clk.Pending() != 0 {
				t.Error("a Service within the bounds is listed again")
			}
		})
	}
}

func TestServicesOverTheBoundsAreListedOnTime(t *testing.T) {
	// The 30 s count from the last list, whatever passes after either
	// reading of the clock as the change is taken.
	for n := 1; n <= 2; n++ {
		t.Run(fmt.Sprintf("held up after reading %d", n), func(t *testing.T) {
			api := newFakeSlices(atTheBound()...)
			api.more = true
			node := newServiceNode(t, api)
			s := node.source(orders(), nil)
			if set, _ := s.Refresh(t.Context()); set.Len() != kube.MaxServiceEndpoints {
				t.Fatalf("%d Endpoints, want the bound", set.Len())
			}
			s.start()
			f := api.next(t)
			node.clk.Hold(n, 10*time.Second)
			f.o.Changed(full("c", 999))
			node.clk.Set(epoch().Add(RefreshInterval))
			f.ended(t)
		})
	}
}

func TestServicesDoNotWaitForASilentAPI(t *testing.T) {
	// Once the API server left a first list unanswered, those of the next
	// 5 s fail without a request; then one asks again.
	api := newFakeSlices(slice("a", ep("10.0.0.1", "ready", "")))
	api.err = fmt.Errorf("the EndpointSlices of Service shop/a: %w", kube.ErrTimeout)
	n := newServiceNode(t, api)
	refresh := func(service string) Status {
		s := n.source(KubernetesSpec{Service: service, PortName: "http"}, nil)
		set, _ := s.Refresh(t.Context())
		return set.Status
	}
	for _, service := range []string{"a", "b", "c"} {
		if st := refresh(service); !st.Stale || !errors.Is(st.Err, kube.ErrTimeout) {
			t.Errorf("Service %s: %+v, want the timeout", service, st)
		}
	}
	if got := api.lists(); !slices.Equal(got, []string{"shop/a"}) {
		t.Errorf("lists = %v, want the first one only", got)
	}
	n.clk.Advance(kube.RequestTimeout)
	api.mu.Lock()
	api.err = nil
	api.mu.Unlock()
	for _, service := range []string{"d", "e"} {
		if st := refresh(service); st.Stale {
			t.Errorf("Service %s after the API answers: %+v", service, st)
		}
	}
	if got := api.lists(); !slices.Equal(got, []string{"shop/a", "shop/d", "shop/e"}) {
		t.Errorf("lists = %v, want the API asked again", got)
	}
}

func TestServicesWithoutAnAPI(t *testing.T) {
	// A Node without an API client keeps its kubernetes sources empty and
	// stale with the reason, and asks nobody.
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"outside a Pod", kube.ErrNotInCluster, "not running in a Kubernetes Pod"},
		{"no reason given", nil, "no Kubernetes API client"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := &serviceNode{t: t, clk: &clocktest.Held{Fake: clocktest.New(epoch())}, status: &fakeStatus{}}
			n.hub = NewServices(ServicesOptions{Unavailable: tc.err, Clock: n.clk})
			n.hub.Run(t.Context())
			s := n.source(orders(), nil)
			set, _ := s.Refresh(t.Context())
			if set.Len() != 0 || !set.Status.Stale || set.Status.Failures != 1 || !strings.Contains(set.Status.Err.Error(), tc.want) {
				t.Errorf("Set = %v, %+v; want empty, stale and %q", set.Identities(), set.Status, tc.want)
			}
			if !s.stale() {
				t.Error("discovery_stale is not raised")
			}
			s.start()()
		})
	}
}

func TestServiceSourceStartsFromThePreviousSet(t *testing.T) {
	// A source of the same Service and port as the one it replaces keeps
	// its Endpoints until the Service answers, and takes over the Upstream
	// gauge at activation.
	api := newFakeSlices(slice("a", ep("10.0.0.1", "ready", "")))
	n := newServiceNode(t, api)
	old := n.source(orders(), nil)
	old.Refresh(t.Context())
	other := newServiceNode(t, newFakeSlices())
	other.api.err = errors.New("the connection was refused")
	named := orders()
	named.Namespace = "shop"
	nw := other.source(named, func(o *Options) { o.Previous, o.Metrics = old.Current(), nil })
	if set := nw.Current(); set.Len() != 1 || set.Version != 1 {
		t.Errorf("first Set = %v, want the previous Endpoints", set.Identities())
	}
	if set, _ := nw.Refresh(t.Context()); set.Len() != 1 || !set.Status.Stale {
		t.Errorf("after a failed list: %v, %+v", set.Identities(), set.Status)
	}
	if nw.stale() || old.stale() {
		t.Error("a source not active yet wrote the Upstream gauge")
	}
	m, gs := newMetrics()
	nw.SetMetrics(m)
	if gs[emit.UpDegradedDiscoveryStale].v.Load() != 1 {
		t.Error("activation does not report the stale state")
	}
	old.mu.Lock()
	superseded := old.metrics == nil
	old.mu.Unlock()
	if !superseded {
		t.Error("the replaced source still writes the Upstream gauge")
	}
}

func TestServiceSourceRefusesOtherSpecs(t *testing.T) {
	// A ServiceSource needs a valid kubernetes spec and the Node's
	// Services; a Source takes no kubernetes spec.
	k := orders()
	hub := NewServices(ServicesOptions{})
	for name, tc := range map[string]struct {
		spec Spec
		hub  *Services
	}{
		"no Services":    {Spec{Kubernetes: &k}, nil},
		"dns discovery":  {Spec{DNS: &DNSSpec{Service: "orders", Port: 80}}, hub},
		"no port":        {Spec{Kubernetes: &KubernetesSpec{Service: "orders"}}, hub},
		"a Service path": {Spec{Kubernetes: &KubernetesSpec{Service: "shop/orders", Port: 80}}, hub},
	} {
		if _, err := NewServiceSource(tc.spec, Options{Services: tc.hub}); !errors.Is(err, ErrInvalidSpec) {
			t.Errorf("%s: NewServiceSource = %v, want ErrInvalidSpec", name, err)
		}
	}
	if p, err := NewProvider(Spec{Kubernetes: &k}, Options{}); !errors.Is(err, ErrInvalidSpec) || p != nil {
		t.Errorf("NewProvider = %v, %v; want ErrInvalidSpec and no Provider", p, err)
	}
	if p, err := NewProvider(Spec{Static: []StaticEndpoint{{Address: "x"}}}, Options{}); !errors.Is(err, ErrInvalidSpec) || p != nil {
		t.Errorf("NewProvider = %v, %v; want ErrInvalidSpec and no Provider", p, err)
	}
	if _, err := New(Spec{Kubernetes: &k}, Options{}); !errors.Is(err, ErrInvalidSpec) {
		t.Errorf("New = %v, want ErrInvalidSpec", err)
	}
}
