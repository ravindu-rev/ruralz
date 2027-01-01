// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package exchange

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Tests for what the exchange keeps and does for the Response Cache
// (docs/architecture/09-traffic-management-and-resilience.md "Response
// caching"; docs/architecture/03-data-plane.md "Short-circuit"): the
// request as received, the leg response kept for the store, its final
// status, responses the cache serves, and the tee of the leg's body.

// teeRoute is a Route that tees, and gates when gate is set.
func teeRoute(gate bool) *snapshot.Route {
	return testRoute("cached", snapshot.BodyNeeds{ResponseTee: true, ResponseGate: gate})
}

// cachePolicy enters the cache Policy in onResponse, counting its skipped
// stores.
func cachePolicy(x *Request) (size, budget *counterFake) {
	p := testPolicy("cache", 1, phase.ClassCache, phase.ScopeRoute, 1)
	p.Metrics = &emit.PolicyMetrics{}
	size, budget = &counterFake{}, &counterFake{}
	p.Metrics.StoreSkipped[emit.SkipSizeLimit] = size
	p.Metrics.StoreSkipped[emit.SkipBufferBudget] = budget
	x.Enter(p, phase.OnResponse, nil)
	return size, budget
}

func TestReceived(t *testing.T) {
	// Received is the client request as it arrived: the Host it named,
	// port included, its raw query even after a Policy rewrote the query,
	// its declared body length, -1 for a body of unknown length, its version
	// of HTTP, whether it carried Authorization, even after a Policy removed
	// the field, and whether a Policy of its Route reads the body of the
	// client response; a leg view sees the same.
	f := newFixture(t)
	r := serverRequest(http.MethodPost, "/v1/items?b=2&a=%41", `{"x":1}`, http.Header{"Authorization": {"Bearer t"}})
	r.Host, r.ProtoMajor = "API.example.com:8443", 2
	x := f.routed(r, testRoute("r", snapshot.BodyNeeds{}))
	defer f.pool.Put(x)
	x.Enter(testPolicy("tr", 0, phase.ClassTransform, phase.ScopeRoute, 0), phase.OnRequestBody, nil)
	x.Exchange().Message().SetRawQuery("rewritten=1")
	x.Exchange().Header().Del("Authorization")
	want := filter.Received{Authority: "API.example.com:8443", RawQuery: "b=2&a=%41", ContentLength: 7, Version: "HTTP/2", Authorized: true}
	if got := x.Exchange().Received(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Received() = %+v, want %+v", got, want)
	}
	l := x.Leg("orders", "")
	defer l.Release()
	if got := l.Exchange().Received(); !reflect.DeepEqual(got, want) {
		t.Fatalf("leg Received() = %+v, want %+v", got, want)
	}
	chunked := serverRequest(http.MethodGet, "/", "", nil)
	chunked.ContentLength, chunked.Body = -1, io.NopCloser(strings.NewReader("x"))
	y := f.begin(chunked)
	defer f.pool.Put(y)
	y.Exchange().Header().Set("Authorization", "Bearer of-the-node")
	if got := y.Exchange().Received(); got.ContentLength != -1 || got.Internal || got.Authorized {
		t.Fatalf("Received() of a chunked body = %+v, want the length -1, no internal request and no Authorization", got)
	}
	for needs, want := range map[snapshot.BodyNeeds]bool{
		{ResponseGate: true, Readable: true}:               true,
		{DocumentGate: true, Chunks: true, Readable: true}: true,
		// A Policy of an Upstream alone reads its leg's response, not the client's.
		{Readable: true}: false,
	} {
		z := f.routed(serverRequest(http.MethodGet, "/", "", nil), testRoute("r", needs))
		if got := z.Exchange().Received().Whole; got != want {
			t.Errorf("Received().Whole = %t on a Route with %+v, want %t", got, needs, want)
		}
		f.pool.Put(z)
	}
}

func TestReceivedVersion(t *testing.T) {
	// A version without minor versions is named without one.
	f := newFixture(t)
	for _, tt := range []struct {
		major, minor int
		want         string
	}{{1, 0, "HTTP/1.0"}, {1, 1, "HTTP/1.1"}, {2, 0, "HTTP/2"}, {3, 0, "HTTP/3"}} {
		r := serverRequest(http.MethodGet, "/", "", nil)
		r.ProtoMajor, r.ProtoMinor = tt.major, tt.minor
		x := f.begin(r)
		if got := x.Exchange().Received().Version; got != tt.want {
			t.Errorf("Received().Version of a request by %d.%d = %q, want %q", tt.major, tt.minor, got, tt.want)
		}
		f.pool.Put(x)
	}
}

func TestReceivedInternal(t *testing.T) {
	// Received tells an internal request from a client's, on its legs too, and
	// the next request of the pooled state is a client's again.
	f := newFixture(t)
	x := f.pool.Get()
	s := start("/orders")
	s.Made = true
	x.Begin(serverRequest(http.MethodGet, "/orders", "", nil), s)
	x.SetRoute(testRoute("orders", snapshot.BodyNeeds{}), nil)
	l := x.Leg("orders", "")
	if !x.Exchange().Received().Internal || !l.Exchange().Received().Internal {
		t.Errorf("Received().Internal = %t, on a leg %t, want both", x.Exchange().Received().Internal, l.Exchange().Received().Internal)
	}
	l.Release()
	f.pool.Put(x)
	if x.made {
		t.Error("the pooled state is still that of an internal request")
	}
}

func TestReceivedUpgrade(t *testing.T) {
	// Received tells the handshake of a WebSocket session that the Route serves from
	// any other request, on its legs too, and not one more request of the pooled state.
	f := newFixture(t)
	x := f.pool.Get()
	x.Begin(serverRequest(http.MethodGet, "/chat", "", http.Header{"Upgrade": {"websocket"}}), start("/chat"))
	x.SetRoute(testRoute("chat", snapshot.BodyNeeds{}), nil)
	if x.Exchange().Received().Upgrade {
		t.Error("Received().Upgrade = true for a request that nobody serves a session for")
	}
	x.SetUpgrade(nil)
	l := x.Leg("chat", "")
	if !x.Exchange().Received().Upgrade || !l.Exchange().Received().Upgrade {
		t.Errorf("Received().Upgrade = %t, on a leg %t, want both", x.Exchange().Received().Upgrade, l.Exchange().Received().Upgrade)
	}
	l.Release()
	f.pool.Put(x)
	if x.upgrade {
		t.Error("the pooled state is still that of a handshake")
	}
}

func TestReceivedConnect(t *testing.T) {
	// Received has the CONNECT of a device that signs in, the very one of its Start, so
	// whoever runs the Policy finds the Grant there, and the next request of the pooled
	// state has none.
	f := newFixture(t)
	x, s := f.pool.Get(), start("")
	s.Connect = &filter.Connect{UserName: "meter-7", Password: "k1"}
	x.Begin(&http.Request{Method: http.MethodConnect, URL: &url.URL{}, Body: http.NoBody}, s)
	got := x.Exchange().Received().Connect
	if got != s.Connect {
		t.Fatalf("Received().Connect = %+v, want the CONNECT of the Start", got)
	}
	f.pool.Put(x)
	if x.connect != nil {
		t.Error("the pooled state still has the CONNECT of a device")
	}
}

func TestReceivedCredentials(t *testing.T) {
	// Received tells the handshake that came with credentials of a user from one that
	// came without, on its legs too, whatever a Policy makes of the fields since, and
	// nothing of any other request, nor of the next one of the pooled state.
	f := newFixture(t)
	certificate := &filter.ConnTLS{State: &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{}}}}
	for _, tt := range []struct {
		name  string
		h     http.Header
		tls   *filter.ConnTLS
		plain bool
		want  bool
	}{
		{name: "none", h: http.Header{"Sec-Websocket-Protocol": {"chat"}}},
		{name: "none over TLS", tls: &filter.ConnTLS{State: &tls.ConnectionState{}}},
		{name: "a cookie", h: http.Header{"Cookie": {"session=1"}}, want: true},
		{name: "an empty cookie", h: http.Header{"Cookie": {""}}, want: true},
		{name: "a user", h: http.Header{"Authorization": {"Basic YTpi"}}, want: true},
		{name: "a certificate", tls: certificate, want: true},
		{name: "no handshake", h: http.Header{"Cookie": {"session=1"}, "Authorization": {"Basic YTpi"}}, tls: certificate, plain: true},
	} {
		x, s := f.pool.Get(), start("/chat")
		s.TLS = tt.tls
		x.Begin(serverRequest(http.MethodGet, "/chat", "", tt.h), s)
		x.SetRoute(testRoute("chat", snapshot.BodyNeeds{}), nil)
		if !tt.plain {
			x.SetUpgrade(nil)
		}
		h := x.Exchange().Header()
		h.Del("Cookie")
		h.Del("Authorization")
		if !tt.want {
			h.Set("Cookie", "session=of-the-node")
			h.Set("Authorization", "Bearer of-the-node")
		}
		l := x.Leg("chat", "")
		if got, onLeg := x.Exchange().Received().Credentials, l.Exchange().Received().Credentials; got != tt.want || onLeg != tt.want {
			t.Errorf("%s: Received().Credentials = %t, on a leg %t, want %t", tt.name, got, onLeg, tt.want)
		}
		l.Release()
		f.pool.Put(x)
		if x.credentials {
			t.Errorf("%s: the pooled state still has credentials", tt.name)
		}
	}
}

func TestReceivedPageCredentials(t *testing.T) {
	// Received has the credentials that a page sent with its handshake, on its legs too.
	// They are none that a browser sends for its user, and the next request of the pooled
	// state has none of them.
	f := newFixture(t)
	x, page := f.pool.Get(), []string{"azE", ""}
	x.Begin(serverRequest(http.MethodGet, "/chat", "", nil), start("/chat"))
	x.SetRoute(testRoute("chat", snapshot.BodyNeeds{}), nil)
	x.SetUpgrade(page)
	l := x.Leg("chat", "")
	for _, got := range []filter.Received{x.Exchange().Received(), l.Exchange().Received()} {
		if !slices.Equal(got.PageCredentials, page) || got.Credentials || got.Authorized {
			t.Errorf("Received() = %+v, want the credentials %q of a page and no others", got, page)
		}
	}
	l.Release()
	f.pool.Put(x)
	if x.page != nil {
		t.Errorf("the pooled state still has the credentials %q", x.page)
	}
}

func TestReceivedMutates(t *testing.T) {
	// Received tells the requests of a Route that runs a mutation for each of them, on
	// their legs too, and those of no other Route.
	f := newFixture(t)
	changing, plain := testRoute("changing", snapshot.BodyNeeds{}), testRoute("plain", snapshot.BodyNeeds{})
	changing.Mutates = true
	for _, rt := range []*snapshot.Route{changing, plain} {
		x := f.routed(serverRequest(http.MethodGet, "/", "", nil), rt)
		l := x.Leg("orders", "")
		if got, onLeg := x.Exchange().Received().Mutates, l.Exchange().Received().Mutates; got != rt.Mutates || onLeg != rt.Mutates {
			t.Errorf("Route %s: Received().Mutates = %t, on a leg %t, want %t", rt.Name, got, onLeg, rt.Mutates)
		}
		l.Release()
		f.pool.Put(x)
	}
}

// asked is a Decoder that has some requests kept out of the Response Cache.
type asked struct {
	snapshot.Decoder
	n int
}

// Cacheable implements snapshot.Cacheable: a GET with a query string, for which there is
// room.
func (d *asked) Cacheable(r *http.Request, m jsonval.Budget) bool {
	d.n++
	if err := m.Reserve(1); err != nil {
		return false
	}
	defer m.Release(1)
	return r.Method == http.MethodGet && r.URL.RawQuery != ""
}

// Recheck implements snapshot.Cacheable.
func (*asked) Recheck(context.Context, filter.Exchange) (any, error) { return nil, nil }

func TestReceivedUncached(t *testing.T) {
	// The Decoder of a Route with a cache Policy says which requests the
	// Response Cache is for: the request as the client sent it, for the client
	// view and the legs, and for that request alone. It reads the request with the
	// buffer budget of the Node.
	f := newFixture(t)
	d := &asked{}
	cached, plain := teeRoute(false), testRoute("plain", snapshot.BodyNeeds{})
	cached.Decoder, plain.Decoder = d, d
	for _, tt := range []struct {
		name, method, target string
		rt                   *snapshot.Route
		spent                bool
		want                 bool
		asks                 int
	}{
		{"for the cache", http.MethodGet, "/graphql?q=1", cached, false, false, 1},
		{"not for the cache", http.MethodGet, "/graphql", cached, false, true, 1},
		{"another method", http.MethodHead, "/graphql?q=1", cached, false, true, 1},
		{"for the cache of a Node without room", http.MethodGet, "/graphql?q=1", cached, true, true, 1},
		{"a Route without a cache Policy", http.MethodGet, "/graphql", plain, false, false, 0},
		{"a Route without a Decoder", http.MethodGet, "/graphql", teeRoute(false), false, false, 0},
	} {
		d.n = 0
		if tt.spent {
			f.bud.SetExternal(f.bud.Total())
		}
		x := f.routed(serverRequest(tt.method, tt.target, "", nil), tt.rt)
		f.bud.SetExternal(0)
		x.Enter(testPolicy("tr", 0, phase.ClassTransform, phase.ScopeRoute, 0), phase.OnRequestHeaders, nil)
		x.Exchange().Message().SetRawQuery("q=2")
		l := x.Leg("orders", "")
		if got, onLeg := x.Exchange().Received().Uncached, l.Exchange().Received().Uncached; got != tt.want || onLeg != tt.want || d.n != tt.asks {
			t.Errorf("%s: Received().Uncached = %t, on a leg %t, and the Decoder was asked %d times; want %t and %d", tt.name, got, onLeg, d.n, tt.want, tt.asks)
		}
		l.Release()
		f.pool.Put(x)
		if x.uncached {
			t.Errorf("%s: the pooled state keeps what was said of its last request", tt.name)
		}
	}
}

func TestUpstreamOfAComposition(t *testing.T) {
	// The response of a composition is no one Upstream's for the Response Cache,
	// but may be one step's, while CEL has the Upstream of its last step.
	f := newFixture(t)
	for _, want := range []expr.Upstream{
		{Name: "orders", Endpoint: "e:80", Composed: true, Step: "last"},
		{Name: "orders", Endpoint: "e:80", Composed: true},
		{Name: "orders", Endpoint: "e:80"},
	} {
		x := f.routed(serverRequest(http.MethodGet, "/", "", nil), teeRoute(false))
		x.SetResponse(&snapshot.UpstreamResponse{Status: http.StatusOK, Header: http.Header{}, Upstream: "orders", Endpoint: "e:80", Composed: want.Composed, Step: want.Step})
		x.Enter(testPolicy("cache", 1, phase.ClassCache, phase.ScopeRoute, 1), phase.OnResponse, nil)
		if got := x.Exchange().Vars().Upstream; got == nil || *got != want {
			t.Errorf("Vars().Upstream = %+v, want %+v", got, want)
		}
		f.pool.Put(x)
	}
}

func TestValidatorsReachTheLegs(t *testing.T) {
	// The Response Cache says in the client chain whose validators the preconditions of
	// a request are, which its legs go by. A leg view changes nothing, and the next
	// request on the pooled state knows nothing of it.
	f := newFixture(t)
	x := f.routed(serverRequest(http.MethodGet, "/", "", nil), teeRoute(false))
	wants := func(when string, validating bool, upstream, step string) {
		t.Helper()
		if o := x.Outbound(); o.Validating != validating || o.StoredUpstream != upstream || o.StoredStep != step {
			t.Errorf("%s: validating %v for the Upstream %q and the step %q, want %v for %q and %q",
				when, o.Validating, o.StoredUpstream, o.StoredStep, validating, upstream, step)
		}
	}
	wants("before", false, "", "")
	x.Exchange().SetValidators("", "last")
	wants("validated for a step", true, "", "last")
	l := x.Leg("inventory", "first")
	l.Exchange().SetValidators("inventory", "first")
	wants("behind a leg", true, "", "last")
	l.Release()
	f.pool.Put(x)
	x = f.routed(serverRequest(http.MethodGet, "/", "", nil), teeRoute(false))
	wants("the next request", false, "", "")
	x.Exchange().SetValidators("orders", "")
	wants("validated for an Upstream", true, "orders", "")
	x.Exchange().SetValidators("", "")
	wants("for nobody", true, "", "")
	f.pool.Put(x)
}

func TestLegResponseKeptForTheStore(t *testing.T) {
	// On a Route that tees, the leg response's status and a copy of its
	// header taken before onResponse are kept: edits by onResponse
	// Policies never reach the copy, and Final.LegStatus reports the
	// status even when the client went away before commit. A Route that
	// does not tee keeps the status only; a leg Filter's generated
	// response is no leg response.
	f := newFixture(t)
	x := f.routed(serverRequest(http.MethodPost, "/", "", nil), teeRoute(false))
	defer f.pool.Put(x)
	u, _ := upstreamReply(http.StatusCreated, "0123456789")
	u.Header.Set("Cache-Control", "max-age=60")
	x.SetResponse(u)
	responder(x)
	x.Exchange().Message().Header().Set("Cache-Control", "no-store")
	x.Exchange().Message().Header().Set("X-Added", "1")
	status, h := x.Exchange().LegResponse()
	if status != http.StatusCreated || h.Get("Cache-Control") != "max-age=60" || h.Get("X-Added") != "" {
		t.Fatalf("LegResponse() = %d %v, want 201 with the leg's own header", status, h)
	}
	x.SetFinal(filter.Final{Status: 0}, time.Second)
	x.Enter(testPolicy("cache", 1, phase.ClassCache, phase.ScopeRoute, 1), phase.OnLog, nil)
	if fin := x.Exchange().Final(); fin.LegStatus != http.StatusCreated || fin.Status != 0 {
		t.Fatalf("Final() = %+v, want leg status 201 with no client status", fin)
	}

	plain := f.routed(serverRequest(http.MethodGet, "/", "", nil), testRoute("r", snapshot.BodyNeeds{}))
	defer f.pool.Put(plain)
	plain.SetResponse(u)
	if status, h := plain.Exchange().LegResponse(); status != http.StatusCreated || h != nil {
		t.Fatalf("LegResponse() on a Route that does not tee = %d %v, want 201 without a header", status, h)
	}
	gen := f.routed(serverRequest(http.MethodGet, "/", "", nil), teeRoute(false))
	defer f.pool.Put(gen)
	gen.SetResponse(&snapshot.UpstreamResponse{Generated: &filter.Response{Status: 401, Code: "RZ-AUTH-020"}, Upstream: "orders"})
	if status, _ := gen.Exchange().LegResponse(); status != 0 || gen.Exchange().Final().LegStatus != 0 {
		t.Fatalf("a leg Filter's generated response reported leg status %d", status)
	}
	l := x.Leg("orders", "")
	defer l.Release()
	if status, h := l.Exchange().LegResponse(); status != 0 || h != nil {
		t.Fatal("a leg view reported a leg response")
	}
}

func TestCachedResponseIsNoGeneratedResponse(t *testing.T) {
	// A response the Response Cache serves is no generated response: its
	// message reports Generated false, its literal body is the body
	// Policies read and rewrite and CEL decodes, the reply is Cached and
	// buffered, and it gets no tee.
	f := newFixture(t)
	x := f.routed(serverRequest(http.MethodGet, "/", "", nil), teeRoute(true))
	defer f.pool.Put(x)
	x.SetGenerated(&filter.Response{
		Status: http.StatusOK, Body: []byte(`{"n":1}`), Cached: true, Code: "RZ-RT-" + "999",
		Header: http.Header{"Content-Type": {"application/json"}},
	})
	responder(x)
	m := x.Exchange().Message()
	if m.Generated() {
		t.Fatal("a Cached response reports Generated")
	}
	if b, err := m.Body(context.Background()); err != nil || string(b) != `{"n":1}` {
		t.Fatalf("Body() = %q, %v", b, err)
	}
	if v, err := m.Decoded(context.Background()); err != nil || v == nil {
		t.Fatalf("Decoded() = %v, %v; want the stored JSON", v, err)
	}
	cachePolicy(x)
	if x.Exchange().TeeResponse(1<<20) != nil {
		t.Fatal("a Cached response got a tee")
	}
	responder(x)
	if err := m.SetBody(context.Background(), []byte(`{"n":2}`)); err != nil {
		t.Fatalf("SetBody: %v", err)
	}
	rep := x.Reply()
	if !rep.Cached || rep.Generated || rep.Code != "" || !rep.Buffered || string(rep.Body) != `{"n":2}` {
		t.Fatalf("Reply() = %+v", rep)
	}
}

func TestTeeCopiesTheLegBody(t *testing.T) {
	// The tee holds the body the leg delivered, whatever an earlier
	// onResponse Policy wrote: a gated body fills it at once, a copy is
	// kept when a Policy replaced the gated body before the cache ran,
	// and a tee already filled survives a later replacement.
	f := newFixture(t)
	x := f.routed(serverRequest(http.MethodGet, "/", "", nil), teeRoute(true))
	defer f.pool.Put(x)
	u, _ := upstreamReply(http.StatusOK, "0123456789")
	x.SetResponse(u)
	if err := x.GateResponse(context.Background()); err != nil {
		t.Fatal(err)
	}
	responder(x)
	if err := x.Exchange().Message().SetBody(context.Background(), []byte("transformed")); err != nil {
		t.Fatal(err)
	}
	size, _ := cachePolicy(x)
	tee := x.Exchange().TeeResponse(100)
	if tee == nil {
		t.Fatal("no tee")
	}
	if b, ok := tee.Result(); !ok || string(b) != "0123456789" {
		t.Fatalf("tee Result() = %q, %v; want the leg's body", b, ok)
	}
	if x.Exchange().TeeResponse(5) != nil || size.n != 1 {
		t.Fatalf("a 10-byte leg body teed under a 5-byte limit (size_limit %d)", size.n)
	}
	responder(x)
	if err := x.Exchange().Message().SetBody(context.Background(), []byte("again")); err != nil {
		t.Fatal(err)
	}
	if b, ok := tee.Result(); !ok || string(b) != "0123456789" {
		t.Fatalf("a filled tee lost its copy to a later replacement: %q, %v", b, ok)
	}
	if rep := x.Reply(); string(rep.Body) != "again" {
		t.Fatalf("client body %q", rep.Body)
	}
}

func TestTeeLegBodyLost(t *testing.T) {
	// A streamed leg body that a Policy replaced whole is never written,
	// so the store has nothing to copy (no tee, no skip counted), and a
	// gated one whose copy the budget refused is a buffer_budget skip.
	f := newFixture(t)
	x := f.routed(serverRequest(http.MethodGet, "/", "", nil), teeRoute(false))
	defer f.pool.Put(x)
	u, _ := upstreamReply(http.StatusOK, "0123456789")
	x.SetResponse(u)
	responder(x)
	if err := x.Exchange().Message().SetBody(context.Background(), []byte("whole")); err != nil {
		t.Fatal(err)
	}
	size, budget := cachePolicy(x)
	if x.Exchange().TeeResponse(100) != nil || size.n != 0 || budget.n != 0 {
		t.Fatalf("a replaced streamed body got a tee (size %d, budget %d)", size.n, budget.n)
	}

	// Four 32 KiB increments, one of them the stream share gates cannot
	// take: the response gate holds one and the request's account two, so
	// the copy of the leg's body finds no increment left.
	tight := newFixtureBudget(t, 128<<10)
	y := tight.routed(serverRequest(http.MethodGet, "/", "", nil), teeRoute(true))
	defer tight.pool.Put(y)
	v, _ := upstreamReply(http.StatusOK, "0123456789")
	y.SetResponse(v)
	if err := y.GateResponse(context.Background()); err != nil {
		t.Fatal(err)
	}
	responder(y)
	if err := y.Exchange().Reserve(64 << 10); err != nil {
		t.Fatal(err)
	}
	if err := y.Exchange().Message().SetBody(context.Background(), []byte("new")); err == nil {
		t.Fatal("SetBody with the budget spent succeeded")
	}
	_, budget = cachePolicy(y)
	if y.Exchange().TeeResponse(1<<20) != nil || !y.legLostBudget || budget.n != 1 {
		t.Fatalf("lost to the budget %v, buffer_budget skips %d; want no tee, true and 1", y.legLostBudget, budget.n)
	}
}
