// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package aggregate

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Listener families exist at 0 once the listener is admitted, and they
// never fold.
func TestListenerFamiliesPrecreated(t *testing.T) {
	r, clk := newTestRegistry(t, func(o *Options) { o.Limits = Limits{CounterFamily: 1, HistogramFamily: 1, Revision: 1} })
	pl, bind := admitBind(t, r, emit.Shape{Listeners: []string{"admin-b", "public-a"}})
	defer bind.Release()
	pts := collectNow(t, r, clk)
	for _, l := range []string{"admin-b", "public-a"} {
		want := map[string]int{
			catalog.HTTPListenerRequestsTotal:           httpRequestSets,
			catalog.HTTPSessionDurationSeconds:          emit.NumSessionProtocols,
			catalog.HTTPGatewayDurationSeconds:          1,
			catalog.HTTPRequestBodyBytes:                1,
			catalog.HTTPResponseBodyBytes:               1,
			catalog.HTTPActiveRequests:                  1,
			catalog.ListenerOpenConnections:             3,
			catalog.ListenerConnectionsTotal:            9,
			catalog.ListenerTLSHandshakeDurationSeconds: 1,
			catalog.MQTTConnections:                     0,
			catalog.MQTTConnectsTotal:                   0,
			catalog.MQTTDisconnectsTotal:                0,
			catalog.IngressMessagesTotal:                0,
			catalog.IngressLagMessages:                  0,
			catalog.IngressHoldsTotal:                   0,
			catalog.IngressHeldMessages:                 0,
			catalog.IngressPausedPartitions:             0,
			catalog.IngressHoldExpiriesTotal:            0,
		}
		for name, n := range want {
			got := 0
			for k, p := range familySeries(pts, name) {
				if strings.Contains(k, fmt.Sprintf("listener=%q", l)) {
					got++
					if p.value != 0 || p.count != 0 {
						t.Errorf("%s not at 0: %+v", k, p)
					}
				}
			}
			if got != n {
				t.Errorf("%s{listener=%q}: %d label sets, want %d", name, l, got, n)
			}
		}
	}
	for _, f := range r.fams {
		if f.role == roleListener && pl.folded[f.idx] != 0 {
			t.Errorf("listener family %s folded", f.cat.Name)
		}
	}
	m := pl.Listener("public-a")
	m.Requests.Inc(1, emit.ProtoHTTP2, 503, emit.OriginDependency)
	m.Requests.Inc(0, emit.ProtoSSE, 200, emit.OriginUpstream)
	m.Requests.Inc(0, emit.ProtoWebSocket, 101, emit.OriginUpstream)
	m.Requests.Inc(0, emit.ProtoGraphQL, 400, emit.OriginNode)
	m.Requests.Inc(1, emit.NumRequestProtocols, 200, emit.OriginNode) // invalid protocol: dropped
	m.Requests.Inc(1, emit.ProtoHTTP1, 200, 9)                        // invalid origin: dropped
	m.Session(emit.ProtoSSE).Record(0, uint64(90*time.Second))
	m.Session(emit.ProtoWebSocket).Record(1, uint64(2*time.Hour))
	m.Conns[emit.ProtoHTTP1][emit.ConnTLSFailure].Add(0, 2)
	m.OpenConns[emit.ProtoHTTP2].Add(0, 3)
	pts = collectNow(t, r, clk)
	for k, v := range map[string]float64{
		catalog.HTTPListenerRequestsTotal + `{listener="public-a",origin="dependency",protocol="http2",status_class="5xx"}`:   1,
		catalog.HTTPListenerRequestsTotal + `{listener="public-a",origin="upstream",protocol="sse",status_class="2xx"}`:       1,
		catalog.HTTPListenerRequestsTotal + `{listener="public-a",origin="upstream",protocol="websocket",status_class="1xx"}`: 1,
		catalog.HTTPListenerRequestsTotal + `{listener="public-a",origin="node",protocol="graphql",status_class="4xx"}`:       1,
		catalog.ListenerConnectionsTotal + `{listener="public-a",protocol="http1",result="tls_failure"}`:                      2,
		catalog.ListenerOpenConnections + `{listener="public-a",protocol="http2"}`:                                            3,
	} {
		if got := mustGet(t, pts, k).value; got != v {
			t.Errorf("%s = %v, want %v", k, got, v)
		}
	}
	var total float64
	for _, p := range familySeries(pts, catalog.HTTPListenerRequestsTotal) {
		total += p.value
	}
	if total != 4 {
		t.Errorf("listener requests total = %v, want 4 (invalid indexes dropped)", total)
	}
	if p := mustGet(t, pts, catalog.HTTPSessionDurationSeconds+`{listener="public-a",protocol="sse"}`); p.count != 1 || p.sum != 90 {
		t.Errorf("event stream duration = %d records of %v s, want one of 90 s", p.count, p.sum)
	}
	if p := mustGet(t, pts, catalog.HTTPSessionDurationSeconds+`{listener="public-a",protocol="websocket"}`); p.count != 1 || p.sum != 7200 {
		t.Errorf("WebSocket session duration = %d records of %v s, want one of 7200 s", p.count, p.sum)
	}
}

// Each Policy records only its type's families, per Phase where the
// family has a phase label, pre-created at 0.
func TestPolicyFamiliesByType(t *testing.T) {
	r, clk := newTestRegistry(t, nil)
	all := phases(phase.OnRequestHeaders, phase.OnRequestBody, phase.OnUpstreamResponseHeaders, phase.OnResponse, phase.OnLog)
	shape := emit.Shape{Policies: []emit.PolicyShape{
		{Name: "jwt", Type: "auth.jwt", Phases: all, Codes: []string{"RZ-AUTH-003", "RZ-AUTH-001", "RZ-AUTH-003"}},
		{Name: "oauth", Type: "auth.upstream-oauth2", Phases: phases(phase.OnUpstreamRequest), Fetches: true},
		{Name: "keyless", Type: "auth.upstream-sigv4", Phases: phases(phase.OnUpstreamRequest), Fetches: true},
		{Name: "static", Type: "auth.upstream-sigv4", Phases: phases(phase.OnUpstreamRequest)},
		{Name: "ipallow", Type: "authz.ip", Phases: phases(phase.OnRequestHeaders), Codes: []string{"RZ-AUTH-013"}},
		{Name: "rl", Type: "ratelimit", Phases: phases(phase.OnRequestHeaders)},
		{Name: "q", Type: "quota", Phases: phases(phase.OnRequestHeaders, phase.OnLog)},
		{Name: "c", Type: "cache", Phases: phases(phase.OnRequestHeaders, phase.OnResponse)},
		{Name: "h", Type: "headers", Phases: phases(phase.OnResponse)},
		{Name: "none", Type: "cors"},
	}}
	pl, bind := admitBind(t, r, shape)
	defer bind.Release()
	pts := collectNow(t, r, clk)
	count := func(name, policy string) int {
		n := 0
		for k := range familySeries(pts, name) {
			if strings.Contains(k, fmt.Sprintf("policy=%q", policy)) {
				n++
			}
		}
		return n
	}
	tests := []struct {
		name, policy string
		want         int
	}{
		{catalog.FilterDurationSeconds, "jwt", 5},
		{catalog.FilterShortCircuitsTotal, "jwt", 2 * 5}, // onRequestHeaders, onRequestBody
		{catalog.FilterFailuresTotal, "jwt", 4 * 2},      // not onLog
		{catalog.AuthDecisionsTotal, "jwt", 1},           // allow; codes appear on first record
		{catalog.AuthJWKSAgeSeconds, "jwt", 1},
		{catalog.AuthUpstreamTokenAgeSeconds, "jwt", 0},
		{catalog.AuthDecisionsTotal, "oauth", 0},
		{catalog.AuthUpstreamTokenAgeSeconds, "oauth", 1},
		{catalog.AuthUpstreamRefreshFailuresTotal, "oauth", 1},
		{catalog.FilterShortCircuitsTotal, "oauth", 5},
		{catalog.AuthUpstreamTokenAgeSeconds, "keyless", 1},
		{catalog.AuthUpstreamRefreshFailuresTotal, "keyless", 1},
		{catalog.AuthUpstreamTokenAgeSeconds, "static", 0},
		{catalog.AuthUpstreamRefreshFailuresTotal, "static", 0},
		{catalog.FilterShortCircuitsTotal, "static", 5},
		{catalog.AuthDecisionsTotal, "ipallow", 1},
		{catalog.RateLimitDecisionsTotal, "rl", 6},
		{catalog.RateLimitBucketEvictionsTotal, "rl", 2}, // main, local_only
		{catalog.QuotaDecisionsTotal, "q", 5},
		{catalog.FilterFailuresTotal, "q", 2},
		{catalog.CacheStoreSkippedTotal, "c", 3},
		{catalog.FilterShortCircuitsTotal, "c", 5},
		{catalog.FilterDurationSeconds, "h", 1},
		{catalog.FilterShortCircuitsTotal, "h", 0},
		{catalog.RateLimitDecisionsTotal, "h", 0},
		{catalog.FilterDurationSeconds, "none", 0},
	}
	for _, tt := range tests {
		if got := count(tt.name, tt.policy); got != tt.want {
			t.Errorf("%s{policy=%q}: %d series, want %d", tt.name, tt.policy, got, tt.want)
		}
	}
	// Recording through the handles lands on the right label sets; Phases
	// a Policy does not run in are no-ops.
	jwt := pl.Policy("jwt")
	jwt.Duration[phase.OnRequestHeaders].Record(0, 50_000)
	jwt.Duration[phase.OnRoute].Record(0, 50_000)
	jwt.ShortCircuits[phase.OnRequestHeaders].Inc(2, 401)
	jwt.Failures[phase.OnResponse][emit.ModeClosed].Add(1, 1)
	jwt.Auth.Allow(3)
	jwt.Auth.Deny(0, "RZ-AUTH-003")
	jwt.Auth.Deny(0, "RZ-AUTH-003")
	jwt.Auth.Deny(0, "RZ-AUTH-002") // registered but undeclared: installed in the spare room
	jwt.Auth.Deny(0, "RZ-NOPE-001") // unregistered: dropped
	jwt.JWKSAge.Set(42)
	pl.Policy("rl").RateLimit[emit.RateLimitDenyGlobal].Add(0, 1)
	pl.Policy("q").Quota[emit.QuotaNoQuota].Add(0, 1)
	pl.Policy("c").StoreSkipped[emit.SkipMemory].Add(0, 1)
	pl.Policy("oauth").UpstreamRefreshes.Add(0, 1)
	pl.Policy("oauth").UpstreamTokenAge.Set(5)
	pl.Policy("keyless").UpstreamRefreshes.Add(0, 2)
	pl.Policy("keyless").UpstreamTokenAge.Set(7)
	pl.Policy("static").UpstreamRefreshes.Add(0, 1) // records nothing
	pl.Policy("rl").BucketEvictions[emit.BucketSegmentMain].Add(0, 3)
	pl.Policy("rl").BucketEvictions[emit.BucketSegmentLocalOnly].Add(0, 2)
	pts = collectNow(t, r, clk)
	for k, v := range map[string]float64{
		catalog.FilterShortCircuitsTotal + `{phase="onRequestHeaders",policy="jwt",status_class="4xx"}`: 1,
		catalog.FilterFailuresTotal + `{mode="closed",phase="onResponse",policy="jwt"}`:                 1,
		catalog.AuthDecisionsTotal + `{code="",policy="jwt",result="allow"}`:                            1,
		catalog.AuthDecisionsTotal + `{code="RZ-AUTH-003",policy="jwt",result="deny"}`:                  2,
		catalog.AuthDecisionsTotal + `{code="RZ-AUTH-002",policy="jwt",result="deny"}`:                  1,
		catalog.AuthJWKSAgeSeconds + `{policy="jwt"}`:                                                   42,
		catalog.RateLimitDecisionsTotal + `{policy="rl",result="deny_global"}`:                          1,
		catalog.QuotaDecisionsTotal + `{policy="q",result="no_quota"}`:                                  1,
		catalog.CacheStoreSkippedTotal + `{policy="c",reason="memory"}`:                                 1,
		catalog.AuthUpstreamRefreshFailuresTotal + `{policy="oauth"}`:                                   1,
		catalog.AuthUpstreamTokenAgeSeconds + `{policy="oauth"}`:                                        5,
		catalog.AuthUpstreamRefreshFailuresTotal + `{policy="keyless"}`:                                 2,
		catalog.AuthUpstreamTokenAgeSeconds + `{policy="keyless"}`:                                      7,
		catalog.RateLimitBucketEvictionsTotal + `{policy="rl",segment="main"}`:                          3,
		catalog.RateLimitBucketEvictionsTotal + `{policy="rl",segment="local_only"}`:                    2,
	} {
		if got := mustGet(t, pts, k).value; got != v {
			t.Errorf("%s = %v, want %v", k, got, v)
		}
	}
	if n := count(catalog.AuthDecisionsTotal, "jwt"); n != 3 {
		t.Errorf("auth decision series for jwt = %d, want 3 (allow and two codes)", n)
	}
	if p := mustGet(t, pts, catalog.FilterDurationSeconds+`{phase="onRequestHeaders",policy="jwt"}`); p.count != 1 {
		t.Errorf("duration count = %d", p.count)
	}
	if _, ok := pts[catalog.FilterDurationSeconds+`{phase="onRoute",policy="jwt"}`]; ok {
		t.Error("onRoute label set exists for a Policy without that Phase")
	}
}

// Beyond the family limit, resources fold into _overflow, whose label
// sets exist at 0 from the family's first admission; Plan.Folded and the
// folded gauge count them.
func TestFoldingIntoOverflow(t *testing.T) {
	r, clk := newTestRegistry(t, func(o *Options) { o.Limits = Limits{CounterFamily: 10, HistogramFamily: 1} })
	pl, bind := admitBind(t, r, emit.Shape{Routes: []string{"c", "a", "b"}})
	defer bind.Release()
	// Two Routes of five status classes fit in 10; the histogram family
	// admits one Route.
	if got := pl.Folded(catalog.HTTPRequestsTotal); got != 5 {
		t.Errorf("requests folded = %d, want 5", got)
	}
	if got := pl.Folded(catalog.HTTPRequestDurationSeconds); got != 2 {
		t.Errorf("duration folded = %d, want 2", got)
	}
	if got := pl.Folded("ruralz_bogus"); got != 0 {
		t.Errorf("unknown family folded = %d", got)
	}
	pts := collectNow(t, r, clk)
	for _, cls := range []string{"1xx", "2xx", "3xx", "4xx", "5xx"} {
		mustGet(t, pts, fmt.Sprintf(`%s{route="_overflow",status_class=%q}`, catalog.HTTPRequestsTotal, cls))
		mustGet(t, pts, fmt.Sprintf(`%s{route="a",status_class=%q}`, catalog.HTTPRequestsTotal, cls))
		mustGet(t, pts, fmt.Sprintf(`%s{route="b",status_class=%q}`, catalog.HTTPRequestsTotal, cls))
		if _, ok := pts[fmt.Sprintf(`%s{route="c",status_class=%q}`, catalog.HTTPRequestsTotal, cls)]; ok {
			t.Errorf("folded Route c exported")
		}
	}
	mustGet(t, pts, catalog.HTTPRequestDurationSeconds+`{route="_overflow"}`)
	if got := mustGet(t, pts, catalog.TelemetryFoldedLabelSets+`{instrument="ruralz_http_requests_total"}`).value; got != 5 {
		t.Errorf("folded gauge = %v, want 5", got)
	}
	pl.Route("c").Requests.Inc(0, 200)
	pl.Route("c").Duration.Record(0, 1)
	pl.Route("b").Duration.Record(0, 1)
	pts = collectNow(t, r, clk)
	if got := mustGet(t, pts, catalog.HTTPRequestsTotal+`{route="_overflow",status_class="2xx"}`).value; got != 1 {
		t.Errorf("overflow 2xx = %v, want 1", got)
	}
	if got := mustGet(t, pts, catalog.HTTPRequestDurationSeconds+`{route="_overflow"}`).count; got != 2 {
		t.Errorf("overflow duration count = %v, want 2", got)
	}
}

// Attempts without a response count as 5xx with their error; error
// series are unsharded, error="none" ones striped.
func TestUpstreamAttempts(t *testing.T) {
	r, clk := newTestRegistry(t, nil)
	pl, bind := admitBind(t, r, emit.Shape{Upstreams: []string{"svc"}})
	defer bind.Release()
	a := pl.Upstream("svc").Attempts
	a.Inc(0, 200, emit.ErrNone)
	a.Inc(1, 503, emit.ErrNone)
	a.Inc(2, 0, emit.ErrConnect)
	a.Inc(3, 0, emit.ErrTLS)
	a.Inc(3, 0, emit.ErrTLS)
	a.Inc(1, 0, emit.ErrRefused)
	a.Inc(0, 200, 99) // outside the enumeration: dropped
	a.Inc(0, 200, -1)
	pts := familySeries(collectNow(t, r, clk), catalog.UpstreamAttemptsTotal)
	if len(pts) != 2*10 {
		t.Fatalf("attempt label sets = %d, want 10 for svc and 10 for _overflow", len(pts))
	}
	want := map[string]float64{
		`{error="none",status_class="2xx",upstream="svc"}`:    1,
		`{error="none",status_class="5xx",upstream="svc"}`:    1,
		`{error="connect",status_class="5xx",upstream="svc"}`: 1,
		`{error="tls",status_class="5xx",upstream="svc"}`:     2,
		`{error="refused",status_class="5xx",upstream="svc"}`: 1,
		`{error="timeout",status_class="5xx",upstream="svc"}`: 0,
	}
	for k, v := range want {
		if got := pts[catalog.UpstreamAttemptsTotal+k].value; got != v {
			t.Errorf("%s = %v, want %v", k, got, v)
		}
	}
	g := r.byName[catalog.UpstreamAttemptsTotal].groups[groupKey{res: "svc", phase: -1}]
	if g.attempts.none.c.stride != lineWords || g.attempts.errs.c.stride != 0 {
		t.Errorf("strides none %d errs %d, want one line and unsharded", g.attempts.none.c.stride, g.attempts.errs.c.stride)
	}
}

// The Revision limit bounds the admitted series.
func TestRevisionLimit(t *testing.T) {
	r, _ := newTestRegistry(t, func(o *Options) { o.Limits = Limits{Revision: 40} })
	units := decideShape(t, r, emit.Shape{Upstreams: []string{"u1", "u2"}})
	series := 0
	for _, u := range units {
		if u.admitted {
			series += u.series
		}
	}
	if series > 40 {
		t.Errorf("admitted %d series, limit 40", series)
	}
	folded := false
	for _, u := range units {
		folded = folded || !u.admitted
	}
	if !folded {
		t.Error("nothing folded under a 40-series Revision limit")
	}
}

// Requests no Route matched record route="_unmatched".
func TestUnmatchedRoute(t *testing.T) {
	r, clk := newTestRegistry(t, nil)
	pl, bind := admitBind(t, r, emit.Shape{})
	defer bind.Release()
	pl.Route(Unmatched).Requests.Inc(0, 404)
	pl.Route(Unmatched).Duration.Record(0, 1000)
	pl.Route(Unmatched).Cache[emit.CacheHit].Add(0, 1)
	pts := collectNow(t, r, clk)
	if got := mustGet(t, pts, catalog.HTTPRequestsTotal+`{route="_unmatched",status_class="4xx"}`).value; got != 1 {
		t.Errorf("unmatched 4xx = %v", got)
	}
	mustGet(t, pts, catalog.HTTPRequestDurationSeconds+`{route="_unmatched"}`)
	if got := familySeries(pts, catalog.CacheRequestsTotal); len(got) != 0 {
		t.Errorf("cache series for _unmatched: %v", got)
	}
}

// A Bundle that mixes cached and uncached Routes pre-creates the Response
// Cache label sets, ruralz_cache_requests_total and
// ruralz_cache_revalidations_total, for the cached ones only. The uncached
// Routes' cache handles record nothing and spend none of the families'
// budget; a cached name that is not a Route is rejected, and a repeated one
// counts once.
func TestCachedRoutes(t *testing.T) {
	// Each cache family fits one Route; the uncached a and b come first in
	// admission order but take none of it.
	r, clk := newTestRegistry(t, func(o *Options) { o.Limits = Limits{CounterFamily: emit.NumCacheResults} })
	pl, bind := admitBind(t, r, emit.Shape{Routes: []string{"c", "a", "b"}, CachedRoutes: []string{"c"}})
	defer bind.Release()
	for _, fam := range []string{catalog.CacheRequestsTotal, catalog.CacheRevalidationsTotal} {
		if got := pl.Folded(fam); got != 0 {
			t.Errorf("%s folded = %d, want 0", fam, got)
		}
	}
	for _, name := range []string{"a", "b", "c"} {
		pl.Route(name).Cache[emit.CacheHit].Add(0, 1)
		pl.Route(name).Revalidations[emit.RevalidationRefreshed].Add(0, 1)
	}
	pts := collectNow(t, r, clk)
	for _, fam := range []struct {
		name   string
		values []string
		hit    string
	}{
		{catalog.CacheRequestsTotal, catalog.CacheResults(), "hit"},
		{catalog.CacheRevalidationsTotal, catalog.CacheRevalidationResults(), "refreshed"},
	} {
		got := familySeries(pts, fam.name)
		for _, res := range fam.values {
			mustGet(t, pts, fmt.Sprintf(`%s{result=%q,route="c"}`, fam.name, res))
			mustGet(t, pts, fmt.Sprintf(`%s{result=%q,route="_overflow"}`, fam.name, res))
		}
		if len(got) != 2*len(fam.values) {
			t.Errorf("%s label sets = %d, want %d for c and _overflow", fam.name, len(got), 2*len(fam.values))
		}
		if v := mustGet(t, pts, fmt.Sprintf(`%s{result=%q,route="c"}`, fam.name, fam.hit)).value; v != 1 {
			t.Errorf("%s c %s = %v, want 1", fam.name, fam.hit, v)
		}
		if v := mustGet(t, pts, fmt.Sprintf(`%s{result=%q,route="_overflow"}`, fam.name, fam.hit)).value; v != 0 {
			t.Errorf("%s _overflow %s = %v, want 0 (uncached Routes record nothing)", fam.name, fam.hit, v)
		}
	}
	// Without a cached Route the families have no label set at all.
	r2, clk2 := newTestRegistry(t, nil)
	_, bind2 := admitBind(t, r2, emit.Shape{Routes: []string{"a"}})
	defer bind2.Release()
	pts2 := collectNow(t, r2, clk2)
	for _, fam := range []string{catalog.CacheRequestsTotal, catalog.CacheRevalidationsTotal} {
		if got := familySeries(pts2, fam); len(got) != 0 {
			t.Errorf("%s label sets without a cached Route: %v", fam, got)
		}
	}
	for _, s := range []emit.Shape{
		{Routes: []string{"a"}, CachedRoutes: []string{"b"}},
		{CachedRoutes: []string{"a"}},
		{Routes: []string{"a"}, CachedRoutes: []string{""}},
		{Routes: []string{"a"}, CachedRoutes: []string{"_overflow"}},
	} {
		if _, err := r.Admit(s); !errors.Is(err, ErrShape) {
			t.Errorf("Admit(%+v) err = %v, want ErrShape", s, err)
		}
	}
	// A Route with cache Policies at two scopes may be listed twice.
	once := decisionString(decideShape(t, r, emit.Shape{Routes: []string{"a", "b"}, CachedRoutes: []string{"a"}}))
	twice := decisionString(decideShape(t, r, emit.Shape{Routes: []string{"a", "b"}, CachedRoutes: []string{"a", "a"}}))
	if once != twice {
		t.Errorf("repeated cached Route admits\n%s\nwant\n%s", twice, once)
	}
}

// Only the Routes with a response body gate can buffer an event stream, so
// only they have a ruralz_sse_buffered_total label set: the others record
// nothing and spend none of the family's budget; a gated name that is not a
// Route is rejected, and a repeated one counts once.
func TestGatedRoutes(t *testing.T) {
	r, clk := newTestRegistry(t, func(o *Options) { o.Limits = Limits{CounterFamily: 5} })
	pl, bind := admitBind(t, r, emit.Shape{
		Routes:      []string{"f", "e", "d", "c", "b", "a", "g"},
		GatedRoutes: []string{"c", "f", "c"},
	})
	defer bind.Release()
	if got := pl.Folded(catalog.SSEBufferedTotal); got != 0 {
		t.Errorf("folded = %d, want 0", got)
	}
	for _, name := range []string{"a", "c", "f"} {
		pl.Route(name).SSEBuffered.Add(0, 1)
	}
	pl.Route("f").SSEBuffered.Add(1, 1)
	got := familySeries(collectNow(t, r, clk), catalog.SSEBufferedTotal)
	for route, want := range map[string]float64{"c": 1, "f": 2, Overflow: 0} {
		if v := mustGet(t, got, fmt.Sprintf(`%s{route=%q}`, catalog.SSEBufferedTotal, route)).value; v != want {
			t.Errorf("%s = %v, want %v", route, v, want)
		}
	}
	if len(got) != 3 {
		t.Errorf("label sets %v, want those of c, f and _overflow", got)
	}
	for _, s := range []emit.Shape{
		{Routes: []string{"a"}, GatedRoutes: []string{"b"}},
		{GatedRoutes: []string{"a"}},
		{Routes: []string{"a"}, GatedRoutes: []string{""}},
		{Routes: []string{"a"}, GatedRoutes: []string{Overflow}},
	} {
		if _, err := r.Admit(s); !errors.Is(err, ErrShape) {
			t.Errorf("Admit(%+v) err = %v, want ErrShape", s, err)
		}
	}
}

// Only the Routes whose clients have GraphQL sessions have label sets of what
// becomes of their operations and of how long these last. Those of one Route fold
// together, every other Route records nothing, and a request that no Route matched
// counts in the families of requests alone.
func TestSessionRoutes(t *testing.T) {
	// Each of the two families fits two Routes: a and c come first, and e folds.
	r, clk := newTestRegistry(t, func(o *Options) {
		o.Limits = Limits{CounterFamily: 2 * emit.NumOperationResults, HistogramFamily: 2 * emit.NumOperationTypes}
	})
	pl, bind := admitBind(t, r, emit.Shape{
		Routes: []string{"e", "d", "c", "b", "a"}, SessionRoutes: []string{"e", "a", "c", "a"},
	})
	defer bind.Release()
	for i, name := range []string{"a", "b", "c", "d", "e", Unmatched} {
		m := pl.Route(name)
		m.Operations.Results[emit.OperationFailed].Add(0, uint64(i+1))
		m.Operations.Durations[emit.OperationMutation].Record(0, 1)
		m.Duration.Record(0, 1)
	}
	points := collectNow(t, r, clk)
	for _, tt := range []struct {
		family, label string
		sets          int
		// at are the points of a, c and _overflow under the label.
		at [3]float64
	}{
		{catalog.GraphQLSessionOperationsTotal, `result="failed",route=%q`, emit.NumOperationResults, [3]float64{1, 3, 5}},
		{catalog.GraphQLSessionOperationSeconds, `route=%q,type="mutation"`, emit.NumOperationTypes, [3]float64{1, 1, 1}},
	} {
		if got := pl.Folded(tt.family); got != tt.sets {
			t.Errorf("%s: %d label sets folded, want the %d of e", tt.family, got, tt.sets)
		}
		if got := familySeries(points, tt.family); len(got) != 3*tt.sets {
			t.Errorf("%s has %d label sets, want those of a, c and _overflow, %d", tt.family, len(got), 3*tt.sets)
		}
		for i, route := range []string{"a", "c", Overflow} {
			p := mustGet(t, points, fmt.Sprintf("%s{"+tt.label+"}", tt.family, route))
			if got := p.value + float64(p.count); got != tt.at[i] {
				t.Errorf("%s of %s = %v, want %v", tt.family, route, got, tt.at[i])
			}
		}
	}
	if p := mustGet(t, points, fmt.Sprintf(`%s{route=%q}`, catalog.HTTPRequestDurationSeconds, Unmatched)); p.count != 1 {
		t.Errorf("%d requests without a Route were timed, want 1", p.count)
	}
	for _, s := range []emit.Shape{
		{Routes: []string{"a"}, SessionRoutes: []string{"b"}},
		{SessionRoutes: []string{"a"}},
		{Routes: []string{"a"}, SessionRoutes: []string{""}},
		{Routes: []string{"a"}, SessionRoutes: []string{Overflow}},
	} {
		if _, err := r.Admit(s); !errors.Is(err, ErrShape) {
			t.Errorf("Admit(%+v) err = %v, want ErrShape", s, err)
		}
	}
}

// TestRouteMirrors: ruralz_upstream_mirrors_total has one label set per
// result for each Route mirror the Shape names, keyed by the Route and the
// mirror's Upstream, admitted after the Routes' own families in (Route,
// Upstream) order and folded into the _overflow set whose route and
// upstream are both _overflow, exported at 0 from its first admission; a
// Route without mirrors gets none, and a mirror of a Route the Shape does
// not hold, an empty or reserved Upstream name and a repeated mirror are
// refused (docs/architecture/10-observability.md "Cardinality budget").
func TestRouteMirrors(t *testing.T) {
	// The family fits two mirrors: a/x and a/y come first, b/x folds.
	r, clk := newTestRegistry(t, func(o *Options) { o.Limits = Limits{CounterFamily: 2 * emit.NumMirrorResults} })
	pl, bind := admitBind(t, r, emit.Shape{
		Routes: []string{"b", "a", "c"},
		Mirrors: []emit.MirrorShape{
			{Route: "b", Upstream: "x"}, {Route: "a", Upstream: "y"}, {Route: "a", Upstream: "x"},
		},
	})
	defer bind.Release()
	if got := pl.Folded(catalog.UpstreamMirrorsTotal); got != emit.NumMirrorResults {
		t.Errorf("folded = %d, want %d (the label sets of b/x)", got, emit.NumMirrorResults)
	}
	pl.Mirror("a", "x").Results[emit.MirrorSent].Add(0, 2)
	pl.Mirror("a", "y").Results[emit.MirrorDropped].Add(1, 1)
	pl.Mirror("b", "x").Results[emit.MirrorFailed].Add(0, 3)
	// A mirror the Shape does not name records nothing.
	pl.Mirror("c", "x").Results[emit.MirrorSent].Add(0, 5)
	pl.Mirror("a", "z").Results[emit.MirrorSent].Add(0, 5)
	pts := collectNow(t, r, clk)
	got := familySeries(pts, catalog.UpstreamMirrorsTotal)
	if want := 3 * len(catalog.MirrorResults()); len(got) != want {
		t.Errorf("label sets = %d, want %d for a/x, a/y and _overflow: %v", len(got), want, got)
	}
	for _, tc := range []struct {
		route, upstream, result string
		want                    float64
	}{
		{"a", "x", "sent", 2},
		{"a", "x", "dropped", 0},
		{"a", "x", "failed", 0},
		{"a", "y", "sent", 0},
		{"a", "y", "dropped", 1},
		{"a", "y", "failed", 0},
		{Overflow, Overflow, "sent", 0},
		{Overflow, Overflow, "dropped", 0},
		{Overflow, Overflow, "failed", 3},
	} {
		key := fmt.Sprintf(`%s{result=%q,route=%q,upstream=%q}`, catalog.UpstreamMirrorsTotal, tc.result, tc.route, tc.upstream)
		if v := mustGet(t, pts, key).value; v != tc.want {
			t.Errorf("%s = %v, want %v", key, v, tc.want)
		}
	}
	// A Route's own families never key by a mirror Upstream, and a Route
	// without mirrors has no mirror label set.
	for k := range pts {
		if strings.Contains(k, `route="c"`) && strings.Contains(k, catalog.UpstreamMirrorsTotal) {
			t.Errorf("Route c without mirrors exports %s", k)
		}
	}
	units := decideShape(t, r, emit.Shape{
		Routes:  []string{"b", "a"},
		Mirrors: []emit.MirrorShape{{Route: "b", Upstream: "x"}, {Route: "a", Upstream: "y"}, {Route: "a", Upstream: "x"}},
	})
	var order []string
	for _, u := range units {
		if u.fam.cat.Name == catalog.UpstreamMirrorsTotal {
			order = append(order, strings.ReplaceAll(u.res, labelSep, "/"))
		}
	}
	if want := []string{"a/x", "a/y", "b/x"}; !slices.Equal(order, want) {
		t.Errorf("mirror admission order = %v, want %v", order, want)
	}
	for _, s := range []emit.Shape{
		{Routes: []string{"a"}, Mirrors: []emit.MirrorShape{{Route: "b", Upstream: "x"}}},
		{Routes: []string{"a"}, Mirrors: []emit.MirrorShape{{Route: "a", Upstream: ""}}},
		{Routes: []string{"a"}, Mirrors: []emit.MirrorShape{{Route: "a", Upstream: "_overflow"}}},
		{Routes: []string{"a"}, Mirrors: []emit.MirrorShape{{Route: "a", Upstream: "x"}, {Route: "a", Upstream: "x"}}},
	} {
		if _, err := r.Admit(s); !errors.Is(err, ErrShape) {
			t.Errorf("Admit(%+v) err = %v, want ErrShape", s, err)
		}
	}
}

// TestBrokerUpstreams: the Upstream of a message broker has a count of messages without
// confirmation and, where the Node fetches its credentials, their age and the failed
// fetches by reason, and it has nothing of a balancer, of health checks or of hedges. Any other
// Upstream has those alone. A broker that is not an Upstream and one named twice are
// refused.
func TestBrokerUpstreams(t *testing.T) {
	r, clk := newTestRegistry(t, nil)
	pl, bind := admitBind(t, r, emit.Shape{
		Upstreams: []string{"web", "orders", "events"},
		Brokers:   []emit.BrokerShape{{Upstream: "orders", Fetches: true}, {Upstream: "events"}},
	})
	defer bind.Release()
	for _, name := range []string{"web", "orders", "events"} {
		u := pl.Upstream(name)
		u.Attempts.Inc(0, 0, emit.ErrRefused)
		u.CELErrors[emit.CELTopicExpression].Add(0, 2)
		u.CELErrors[emit.CELMessageID].Add(0, 1)
		u.Degraded[emit.UpDegradedBrokerUnreachable].Set(1)
		u.Unconfirmed.Set(7)
		u.Credential.Age.Set(90)
		u.Credential.Failures[emit.RefreshDenied].Add(0, 3)
		u.Ejections[emit.EjectActive].Add(0, 1)
		u.HealthyEndpoints.Set(4)
		u.ProbesSkipped.Add(0, 1)
		u.Hedges[emit.HedgeWon].Add(0, 5)
	}
	pts := collectNow(t, r, clk)
	for _, tc := range []struct {
		family, labels string
		web            bool
		orders, events bool
		want           float64
	}{
		{catalog.UpstreamAttemptsTotal, `error="refused",status_class="5xx",`, true, true, true, 1},
		{catalog.UpstreamCELErrorsTotal, `field="topicExpression",`, true, true, true, 2},
		{catalog.UpstreamCELErrorsTotal, `field="messageId",`, true, true, true, 1},
		{catalog.UpstreamDegradedInfo, `reason="broker_unreachable",`, true, true, true, 1},
		{catalog.UpstreamUnconfirmedMessages, "", false, true, true, 7},
		{catalog.UpstreamSignInAgeSeconds, "", false, true, false, 90},
		{catalog.UpstreamRefreshFailuresTotal, `reason="denied",`, false, true, false, 3},
		{catalog.UpstreamEjectionsTotal, `reason="active",`, true, false, false, 1},
		{catalog.UpstreamHealthyEndpoints, "", true, false, false, 4},
		{catalog.UpstreamProbesSkippedTotal, "", true, false, false, 1},
		{catalog.UpstreamHedgesTotal, `result="won",`, true, false, false, 5},
	} {
		for name, has := range map[string]bool{"web": tc.web, "orders": tc.orders, "events": tc.events} {
			key := fmt.Sprintf(`%s{%supstream=%q}`, tc.family, tc.labels, name)
			if p, ok := pts[key]; ok != has || ok && p.value != tc.want {
				t.Errorf("%s = %v (exported %v), want %v (%v)", key, p.value, ok, tc.want, has)
			}
		}
	}
	for _, s := range []emit.Shape{
		{Upstreams: []string{"a"}, Brokers: []emit.BrokerShape{{Upstream: "b"}}},
		{Upstreams: []string{"a"}, Brokers: []emit.BrokerShape{{Upstream: ""}}},
		{Upstreams: []string{"a"}, Brokers: []emit.BrokerShape{{Upstream: "a"}, {Upstream: "a", Fetches: true}}},
	} {
		if _, err := r.Admit(s); !errors.Is(err, ErrShape) {
			t.Errorf("Admit(%+v) err = %v, want ErrShape", s, err)
		}
	}
}

// Unknown names record nothing; reserved, empty and duplicate names are
// rejected.
func TestAdmitNamesAndErrors(t *testing.T) {
	r, clk := newTestRegistry(t, nil)
	pl, bind := admitBind(t, r, emit.Shape{Routes: []string{"a"}})
	defer bind.Release()
	pl.Route("zz").Requests.Inc(0, 200)
	pl.Listener("zz").Requests.Inc(0, 0, 200, 0)
	pl.Upstream("zz").Attempts.Inc(0, 200, 0)
	pl.Policy("zz").Auth.Deny(0, "RZ-AUTH-001")
	pts := collectNow(t, r, clk)
	for k, p := range pts {
		if strings.Contains(k, `"zz"`) || (p.value != 0 && strings.Contains(k, "_overflow")) {
			t.Errorf("unknown name recorded: %s", k)
		}
	}
	bad := []emit.Shape{
		{Routes: []string{""}},
		{Routes: []string{"_overflow"}},
		{Listeners: []string{"a", "a"}},
		{Listeners: []string{"a"}, DeviceListeners: []string{"b"}},
		{Listeners: []string{"a"}, EventSources: []emit.EventSourceShape{{Name: "b", Protocol: emit.ProtoKafka}}},
		{Listeners: []string{"a"}, EventSources: []emit.EventSourceShape{{Name: "a", Protocol: emit.ProtoKafka}, {Name: "a", Protocol: emit.ProtoNATS}}},
		{Listeners: []string{"a"}, DeviceListeners: []string{"a"}, EventSources: []emit.EventSourceShape{{Name: "a", Protocol: emit.ProtoMQTT}}},
		{Listeners: []string{"a"}, EventSources: []emit.EventSourceShape{{Name: "a", Protocol: emit.ProtoHTTP1}}},
		{Listeners: []string{"a"}, EventSources: []emit.EventSourceShape{{Name: "a", Protocol: emit.ProtoSSE}}},
		{Listeners: []string{"a"}, EventSources: []emit.EventSourceShape{{Name: "a", Protocol: emit.NumRequestProtocols}}},
		{Listeners: []string{"a"}, EventSources: []emit.EventSourceShape{{Name: "a", Protocol: -1}}},
		{Upstreams: []string{"_x"}},
		{Policies: []emit.PolicyShape{{Name: "p"}, {Name: "p"}}},
	}
	for _, s := range bad {
		if _, err := r.Admit(s); !errors.Is(err, ErrShape) {
			t.Errorf("Admit(%+v) err = %v, want ErrShape", s, err)
		}
	}
}

// Striping of Gateway-scoped Policies and of the first admitted Routes
// and Upstreams, within caps.
func TestStripingDecisions(t *testing.T) {
	// The Node-wide and _overflow/_unmatched histogram label sets striped
	// at start, plus room for one listener histogram.
	base, _ := newTestRegistry(t, nil)
	r, _ := newTestRegistry(t, func(o *Options) {
		o.Limits = Limits{
			StripedRoutes: 2, StripedUpstreams: 1, PolicyStripedSeries: 10, PolicyStripedHistograms: 1,
			ListenerStripedHistograms: base.nodeStripedHists + 1,
		}
	})
	shape := emit.Shape{
		Listeners:    []string{"l1", "l2"},
		Routes:       []string{"r3", "r1", "r2"},
		CachedRoutes: []string{"r1"},
		Upstreams:    []string{"u2", "u1"},
		Policies: []emit.PolicyShape{
			{Name: "g-rl", Type: "ratelimit", Phases: phases(phase.OnRequestHeaders), Gateway: true},
			{Name: "g-q", Type: "quota", Phases: phases(phase.OnRequestHeaders), Gateway: true},
			{Name: "route-rl", Type: "ratelimit", Phases: phases(phase.OnRequestHeaders)},
		},
	}
	_, bind := admitBind(t, r, shape)
	defer bind.Release()
	striped := map[string]bool{}
	for _, u := range decideShape(t, r, shape) {
		if u.admitted {
			striped[u.fam.cat.Name+"/"+u.res] = u.striped
		}
	}
	for key, want := range map[string]bool{
		catalog.HTTPRequestsTotal + "/r1":                   true,
		catalog.HTTPRequestsTotal + "/r2":                   true,
		catalog.HTTPRequestsTotal + "/r3":                   false,
		catalog.HTTPRequestDurationSeconds + "/r2":          true,
		catalog.CacheRequestsTotal + "/r1":                  false,
		catalog.UpstreamAttemptsTotal + "/u1":               true,
		catalog.UpstreamAttemptsTotal + "/u2":               false,
		catalog.UpstreamRetriesTotal + "/u1":                false,
		catalog.FilterDurationSeconds + "/g-q":              true,
		catalog.FilterDurationSeconds + "/g-rl":             false, // one striped histogram label set
		catalog.QuotaDecisionsTotal + "/g-q":                true,
		catalog.RateLimitDecisionsTotal + "/g-rl":           false, // g-q's short circuits and decisions spent 10; 10 + 6 > 10
		catalog.RateLimitDecisionsTotal + "/route-rl":       false,
		catalog.FilterFailuresTotal + "/g-q":                false,
		catalog.HTTPGatewayDurationSeconds + "/l1":          true, // reserved histograms + 1 fit
		catalog.HTTPRequestBodyBytes + "/l1":                false,
		catalog.HTTPGatewayDurationSeconds + "/l2":          false,
		catalog.HTTPListenerRequestsTotal + "/l1":           true,
		catalog.ListenerConnectionsTotal + "/l1":            false,
		catalog.HTTPActiveRequests + "/l2":                  true,
		catalog.ListenerTLSHandshakeDurationSeconds + "/l1": false,
	} {
		got, ok := striped[key]
		if !ok || got != want {
			t.Errorf("%s striped = %v (admitted %v), want %v", key, got, ok, want)
		}
	}
	// A striped group really is striped.
	g := r.byName[catalog.HTTPRequestsTotal].groups[groupKey{res: "r1", phase: -1}]
	if g.cell.stride == 0 {
		t.Error("r1 requests cell not striped")
	}
}

// The _overflow and _unmatched groups of Striped families are hot label
// sets, striped within the listener and enumeration-only caps, which they
// share with the Node-wide groups; past the caps, or with one stripe,
// they stay unstriped.
func TestFixedGroupsStriped(t *testing.T) {
	shape := emit.Shape{Routes: []string{"a"}, Upstreams: []string{"u"}, Policies: gatewayPolicies()}
	fixed := func(r *Registry) map[string]*group {
		out := map[string]*group{}
		for _, name := range []string{catalog.HTTPRequestsTotal, catalog.HTTPRequestDurationSeconds} {
			out[name+"/"+Unmatched] = r.byName[name].unmatched
		}
		for _, name := range []string{
			catalog.HTTPRequestsTotal, catalog.HTTPRequestDurationSeconds, catalog.UpstreamAttemptsTotal,
			catalog.FilterDurationSeconds, catalog.FilterShortCircuitsTotal, catalog.RateLimitDecisionsTotal,
		} {
			f := r.byName[name]
			out[name+"/"+Overflow] = f.overflow[f.overflowKeys(nil)[0]]
		}
		return out
	}
	for _, tt := range []struct {
		name    string
		mod     func(*Options)
		striped bool
	}{
		{"default caps", nil, true},
		{"caps used up by the Node-wide groups", func(o *Options) { o.Limits = Limits{ListenerStripedSeries: 1, ListenerStripedHistograms: 1} }, false},
		{"one stripe", func(o *Options) { o.Stripes = 1 }, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, _ := newTestRegistry(t, tt.mod)
			_, b := admitBind(t, r, shape)
			defer b.Release()
			for key, g := range fixed(r) {
				if g == nil {
					t.Fatalf("%s not created", key)
				}
				if got := g.cell.stride != 0; got != tt.striped {
					t.Errorf("%s striped = %v, want %v", key, got, tt.striped)
				}
			}
			// Attempt error series stay unsharded even in _overflow.
			if a := r.byName[catalog.UpstreamAttemptsTotal].overflow[oneKey(Overflow)[0]]; a.slots[numClasses].c.stride != 0 {
				t.Error("_overflow attempt error series striped")
			}
		})
	}
	// The reservation does not depend on admission history: a registry
	// that admitted nothing reserves the same counts.
	r1, _ := newTestRegistry(t, nil)
	r2, _ := newTestRegistry(t, nil)
	admitBind(t, r2, shape)
	if r1.nodeStripedSeries != r2.nodeStripedSeries || r1.nodeStripedHists != r2.nodeStripedHists {
		t.Errorf("reservations %d/%d and %d/%d differ", r1.nodeStripedSeries, r1.nodeStripedHists, r2.nodeStripedSeries, r2.nodeStripedHists)
	}
}

// randomShape returns a random Shape of up to n resources per kind.
func randomShape(rng *rand.Rand, n int) emit.Shape {
	names := func(prefix string, k int) []string {
		out := make([]string, 0, k)
		seen := map[string]bool{}
		for range k {
			name := fmt.Sprintf("%s%d", prefix, rng.IntN(4*n+1))
			if !seen[name] {
				seen[name] = true
				out = append(out, name)
			}
		}
		return out
	}
	types := []string{
		"auth.jwt", "auth.api-key", "authz.cel", "auth.upstream-oauth2", "auth.upstream-sigv4", "ratelimit", "quota", "cache", "headers", "cors", "plugin",
		typeTokenBudget, typeGuardrail, "ai.semantic-cache", typeMCP,
	}
	codes := []string{"RZ-AUTH-001", "RZ-AUTH-002", "RZ-AUTH-003", "RZ-AUTH-010"}
	s := emit.Shape{
		Listeners: names("l", rng.IntN(3)),
		Routes:    names("r", rng.IntN(n+1)),
		Upstreams: names("u", rng.IntN(n+1)),
	}
	for _, name := range s.Listeners {
		switch rng.IntN(3) {
		case 0:
			s.DeviceListeners = append(s.DeviceListeners, name)
		case 1:
			p := []int{emit.ProtoMQTT, emit.ProtoKafka, emit.ProtoNATS}[rng.IntN(3)]
			s.EventSources = append(s.EventSources, emit.EventSourceShape{Name: name, Protocol: p})
		}
	}
	for _, name := range s.Routes {
		if rng.IntN(2) == 0 {
			s.CachedRoutes = append(s.CachedRoutes, name)
		}
		if rng.IntN(2) == 0 {
			s.GatedRoutes = append(s.GatedRoutes, name)
		}
		for _, up := range names("m", rng.IntN(3)) {
			s.Mirrors = append(s.Mirrors, emit.MirrorShape{Route: name, Upstream: up})
		}
	}
	for _, name := range s.Upstreams {
		if rng.IntN(3) == 0 {
			s.Brokers = append(s.Brokers, emit.BrokerShape{Upstream: name, Fetches: rng.IntN(2) == 0})
		}
	}
	for _, name := range names("p", rng.IntN(n+1)) {
		p := emit.PolicyShape{
			Name:    name,
			Type:    types[rng.IntN(len(types))],
			Gateway: rng.IntN(2) == 0,
		}
		if p.Type == typePlugin {
			p.Plugin = fmt.Sprintf("g%d", rng.IntN(n+1))
		}
		p.Fetches = strings.HasPrefix(p.Type, typeUpstreamPrefix) && rng.IntN(2) == 0
		for ph := range phase.Count {
			if rng.IntN(2) == 0 {
				p.Phases = p.Phases.Add(ph)
			}
		}
		for _, c := range codes {
			if rng.IntN(2) == 0 {
				p.Codes = append(p.Codes, c)
			}
		}
		if p.Type == typeGuardrail || p.Type == "ai.semantic-cache" {
			p.Calls = randomCalls(rng, rng.IntN(3))
		}
		if p.Type == typeMCP {
			p.Tools = names("t", 1+rng.IntN(5))
		}
		s.Policies = append(s.Policies, p)
	}
	s.AI = randomAI(rng, s, names("m", rng.IntN(n+1)))
	return s
}

// randomCalls returns n random provider calls, few enough that some repeat.
func randomCalls(rng *rand.Rand, n int) []emit.AICallShape {
	out := make([]emit.AICallShape, n)
	for i := range out {
		p, m := rng.IntN(3), rng.IntN(4)
		out[i] = emit.AICallShape{Provider: fmt.Sprintf("p%d", p), Model: fmt.Sprintf("x%d", m)}
		if m > 0 {
			out[i].Currency = []string{"EUR", "USD", "USD"}[p]
		}
	}
	return out
}

// randomAI returns random AI Routes of s over the AIModels models.
func randomAI(rng *rand.Rand, s emit.Shape, models []string) emit.AIShape {
	a := emit.AIShape{Tiers: []string{"", "gold", "silver"}[:rng.IntN(4)]}
	for _, name := range models {
		a.Models = append(a.Models, emit.AIModelShape{Name: name, Candidates: randomCalls(rng, 1+rng.IntN(4))})
	}
	for _, name := range s.Routes {
		if rng.IntN(2) == 0 {
			continue
		}
		r := emit.AIRouteShape{Route: name, SemanticCache: rng.IntN(2) == 0}
		for _, m := range models {
			if rng.IntN(3) == 0 {
				r.Models = append(r.Models, m)
			}
		}
		for _, p := range s.Policies {
			if len(p.Calls) > 0 && rng.IntN(3) == 0 {
				r.Policies = append(r.Policies, p.Name)
			}
		}
		a.Routes = append(a.Routes, r)
	}
	return a
}

// permute returns s with every list shuffled whose order has no meaning, and
// with it the candidates of the AIModels and the calls of the Policies, whose
// order admission does not see. The order of the Tiers stays, and that of the tools
// of a Policy.
func permute(rng *rand.Rand, s emit.Shape) emit.Shape {
	shuffle := func(in []string) []string {
		out := slices.Clone(in)
		rng.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
		return out
	}
	o := emit.Shape{
		Listeners: shuffle(s.Listeners), Routes: shuffle(s.Routes), Upstreams: shuffle(s.Upstreams),
		DeviceListeners: shuffle(s.DeviceListeners),
		CachedRoutes:    shuffle(s.CachedRoutes), GatedRoutes: shuffle(s.GatedRoutes), Mirrors: slices.Clone(s.Mirrors),
		Brokers: slices.Clone(s.Brokers), EventSources: slices.Clone(s.EventSources),
	}
	rng.Shuffle(len(o.EventSources), func(i, j int) { o.EventSources[i], o.EventSources[j] = o.EventSources[j], o.EventSources[i] })
	rng.Shuffle(len(o.Mirrors), func(i, j int) { o.Mirrors[i], o.Mirrors[j] = o.Mirrors[j], o.Mirrors[i] })
	rng.Shuffle(len(o.Brokers), func(i, j int) { o.Brokers[i], o.Brokers[j] = o.Brokers[j], o.Brokers[i] })
	calls := func(in []emit.AICallShape) []emit.AICallShape {
		out := slices.Clone(in)
		rng.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
		return out
	}
	for _, p := range s.Policies {
		p.Codes, p.Calls = shuffle(p.Codes), calls(p.Calls)
		o.Policies = append(o.Policies, p)
	}
	rng.Shuffle(len(o.Policies), func(i, j int) { o.Policies[i], o.Policies[j] = o.Policies[j], o.Policies[i] })
	o.AI.Tiers = s.AI.Tiers
	for _, m := range s.AI.Models {
		o.AI.Models = append(o.AI.Models, emit.AIModelShape{Name: m.Name, Candidates: calls(m.Candidates)})
	}
	for _, r := range s.AI.Routes {
		r.Models, r.Policies = shuffle(r.Models), shuffle(r.Policies)
		o.AI.Routes = append(o.AI.Routes, r)
	}
	rng.Shuffle(len(o.AI.Models), func(i, j int) { o.AI.Models[i], o.AI.Models[j] = o.AI.Models[j], o.AI.Models[i] })
	rng.Shuffle(len(o.AI.Routes), func(i, j int) { o.AI.Routes[i], o.AI.Routes[j] = o.AI.Routes[j], o.AI.Routes[i] })
	return o
}

// decideShape returns the admission decisions of s.
func decideShape(t testing.TB, r *Registry, s emit.Shape) []unit {
	t.Helper()
	n, err := normalize(s)
	if err != nil {
		t.Fatal(err)
	}
	return r.decide(n)
}

// decisionString renders admission decisions.
func decisionString(units []unit) string {
	var b strings.Builder
	for _, u := range units {
		fmt.Fprintf(&b, "%s|%q|%v|%v|%v|%d\n", u.fam.cat.Name, u.res, u.keys, u.admitted, u.striped, u.fan)
	}
	return b.String()
}

// planSignature renders what a Plan admitted (its groups in order) and
// how many label sets it folded per family.
func planSignature(p *Plan) string {
	var b strings.Builder
	for _, e := range p.entries {
		fmt.Fprintf(&b, "%s|%q|%d|%d\n", e.g.fam.cat.Name, e.g.key.res, e.g.key.phase, e.g.key.kind)
	}
	for i, n := range p.folded {
		if n > 0 {
			fmt.Fprintf(&b, "folded %s %d\n", p.r.fams[i].cat.Name, n)
		}
	}
	return b.String()
}

// checkPlanLimits verifies the admission rules on one admission: family
// and Revision limits hold, listener families never fold.
func checkPlanLimits(t testing.TB, r *Registry, units []unit) {
	t.Helper()
	fam := make([]int, len(r.fams))
	series, listenerSeries := 0, 0
	for _, u := range units {
		if u.kind == roleListener && !u.admitted {
			t.Fatalf("listener family %s folded", u.fam.cat.Name)
		}
		if !u.admitted {
			continue
		}
		series += u.series
		if u.kind == roleListener {
			listenerSeries += u.series
			continue
		}
		fam[u.fam.idx] += u.fan
		limit := r.limits.CounterFamily
		if u.fam.hist {
			limit = r.limits.HistogramFamily
		}
		if fam[u.fam.idx] > limit {
			t.Fatalf("%s admitted %d label sets, limit %d", u.fam.cat.Name, fam[u.fam.idx], limit)
		}
	}
	// Listener families are admitted first and never fold, so only they
	// may take a Revision past its limit.
	if series > max(r.limits.Revision, listenerSeries) {
		t.Fatalf("admitted %d series, limit %d", series, r.limits.Revision)
	}
}

// TestAdmissionDeterminism is a property test: any permutation of a
// Shape's input order yields an identical Plan; limits are never exceeded;
// listener and enumeration families never fold.
func TestAdmissionDeterminism(t *testing.T) {
	rng := testRand(21, 55)
	for i := range 200 {
		limits := Limits{CounterFamily: 1 + rng.IntN(40), HistogramFamily: 1 + rng.IntN(10), Revision: 50 + rng.IntN(400)}
		r, _ := newTestRegistry(t, func(o *Options) { o.Limits = limits })
		s := randomShape(rng, 12)
		a, err := r.Admit(s)
		if err != nil {
			t.Fatalf("case %d: %v", i, err)
		}
		want := planSignature(a.(*Plan))
		wantDecisions := decisionString(decideShape(t, r, s))
		checkPlanLimits(t, r, decideShape(t, r, s))
		// A second registry (different history) and permutations agree.
		r2, _ := newTestRegistry(t, func(o *Options) { o.Limits = limits; o.Stripes = 8 })
		_, bind := admitBind(t, r2, randomShape(rng, 12))
		bind.Retire()
		for range 3 {
			ps := permute(rng, s)
			b, err := r2.Admit(ps)
			if err != nil {
				t.Fatal(err)
			}
			if got := planSignature(b.(*Plan)); got != want {
				t.Fatalf("case %d: permutation changed the plan:\n%s\nwant\n%s", i, got, want)
			}
			if got := decisionString(decideShape(t, r2, ps)); got != wantDecisions {
				t.Fatalf("case %d: permutation changed the decisions", i)
			}
		}
	}
}

// FuzzAdmission checks that random shapes never panic and admit
// deterministically.
func FuzzAdmission(f *testing.F) {
	f.Add(uint64(1), uint8(5), uint16(10))
	f.Add(uint64(2), uint8(20), uint16(3))
	f.Add(uint64(3), uint8(0), uint16(0))
	f.Add(uint64(0xfeed), uint8(64), uint16(500))
	f.Fuzz(func(t *testing.T, seed uint64, n uint8, limit uint16) {
		rng := testRand(seed, uint64(n))
		lim := Limits{CounterFamily: int(limit%200) + 1, HistogramFamily: int(limit%50) + 1, Revision: int(limit) + 1}
		r, _ := newTestRegistry(t, func(o *Options) { o.Limits = lim })
		s := randomShape(rng, int(n%64))
		a, err := r.Admit(s)
		if err != nil {
			t.Fatal(err)
		}
		checkPlanLimits(t, r, decideShape(t, r, s))
		ps := permute(rng, s)
		b, err := r.Admit(ps)
		if err != nil {
			t.Fatal(err)
		}
		if planSignature(a.(*Plan)) != planSignature(b.(*Plan)) ||
			decisionString(decideShape(t, r, s)) != decisionString(decideShape(t, r, ps)) {
			t.Fatal("permutation changed the plan")
		}
		bind := r.Bind(b)
		bind.Release()
	})
}
