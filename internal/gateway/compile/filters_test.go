// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// compositionRoute is the Route c whose sequential composition calls
// Upstream audit.
const compositionRoute = "apiVersion: ruralz/v1alpha1\nkind: Route\nmetadata:\n  name: c\nspec:\n  match:\n    path:\n      prefix: /c\n" +
	"  composition:\n    mode: sequential\n    steps:\n      - name: s1\n        upstream: audit\n        path: /x\n"

// built is one Build: its Policy and scope.
type builtAt struct {
	policy string
	scope  phase.Scope
}

// TestBuildsReachedAttachmentsOnce covers what step 10 builds: a Filter for
// each Policy some Route's effective chain runs, client and upstream legs
// alike, once per attachment (Policy, scope, Phase set) however many
// Routes share it; nothing for a Policy no chain runs, an Upstream-scope
// Policy of an Upstream no Route names among them; and the Upstream
// runtimes and metric label sets of the Upstreams the Routes name in
// upstreams or a composition step only.
func TestBuildsReachedAttachmentsOnce(t *testing.T) {
	h := newHarness(t)
	c := h.mustCompile(h.validate(
		gateway(attach("gw-cors")),
		upstreamDoc("orders", "127.0.0.1:9001", attach("up-hdr")),
		upstreamDoc("audit", "127.0.0.1:9002", attach("audit-hdr")),
		upstreamDoc("idle", "127.0.0.1:9003", attach("idle-hdr")),
		routeDoc("a", "/a", "orders", attach("hdr", "rl")),
		routeDoc("b", "/b", "orders", attach("hdr")),
		compositionRoute,
		policyDoc("gw-cors", "cors", corsConfig, ""),
		policyDoc("hdr", "headers", headersConfig, ""),
		policyDoc("rl", "ratelimit", rateLimitConfig, ""),
		policyDoc("up-hdr", "headers", headersConfig, ""),
		policyDoc("audit-hdr", "headers", headersConfig, ""),
		policyDoc("idle-hdr", "headers", headersConfig, ""),
		policyDoc("unused", "headers", headersConfig, ""),
	), nil)
	var got []builtAt
	for _, env := range h.builds() {
		got = append(got, builtAt{env.Policy.Metadata.Name, env.Scope})
	}
	want := []builtAt{
		{"audit-hdr", phase.ScopeUpstream},
		{"gw-cors", phase.ScopeGateway},
		{"hdr", phase.ScopeRoute},
		{"rl", phase.ScopeRoute},
		{"up-hdr", phase.ScopeUpstream},
	}
	if !slices.Equal(got, want) {
		t.Errorf("builds = %v, want %v", got, want)
	}
	if got := h.runtimes(); !slices.Equal(got, []string{"audit", "orders"}) {
		t.Errorf("Upstream runtimes = %v, want [audit orders]", got)
	}
	if _, ok := c.Upstreams.Upstream("idle"); ok {
		t.Error("the Upstream set holds idle, which no Route names")
	}
	s := h.meter.lastShape(t)
	if !slices.Equal(s.Upstreams, []string{"audit", "orders"}) || !slices.Equal(s.Routes, []string{"a", "b", "c"}) || !slices.Equal(s.Listeners, []string{"http"}) {
		t.Errorf("shape: Upstreams %v, Routes %v, Listeners %v", s.Upstreams, s.Routes, s.Listeners)
	}
	var policies []string
	for _, p := range s.Policies {
		policies = append(policies, p.Name)
	}
	if !slices.Equal(policies, []string{"audit-hdr", "gw-cors", "hdr", "rl", "up-hdr"}) {
		t.Errorf("shape Policies = %v", policies)
	}
}

// TestMetricShape covers the admission shape: each reached Policy once,
// with its type, every scope and Phase it runs in and whether it is
// attached at Gateway scope, and the Routes whose chain holds a cache
// Policy as CachedRoutes.
func TestMetricShape(t *testing.T) {
	h := newHarness(t)
	h.mustCompile(h.validate(
		gateway(attach("gw-hdr")),
		upstreamDoc("orders", "127.0.0.1:9001", attach("shared")),
		routeDoc("a", "/a", "orders", attach("shared", "cache")),
		routeDoc("b", "/b", "orders", ""),
		policyDoc("gw-hdr", "headers", headersConfig, ""),
		policyDoc("shared", "headers", `{"request":{"set":[{"name":"x-a","value":"1"}]},"response":{"set":[{"name":"x-b","value":"2"}]}}`, ""),
		policyDoc("cache", "cache", cacheConfig, ""),
	), nil)
	s := h.meter.lastShape(t)
	byName := map[string]emit.PolicyShape{}
	for _, p := range s.Policies {
		byName[p.Name] = p
	}
	envs := h.buildsOf("shared")
	if len(envs) != 2 {
		t.Fatalf("shared built %d times, want 2", len(envs))
	}
	shared := byName["shared"]
	if shared.Type != "headers" || shared.Scopes != phase.Scopes(phase.ScopeRoute)|phase.Scopes(phase.ScopeUpstream) ||
		shared.Phases != envs[0].Phases|envs[1].Phases || shared.Gateway {
		t.Errorf("shared shape = %+v, want headers at Route and Upstream scope, the union of its Phases, not Gateway", shared)
	}
	if gw := byName["gw-hdr"]; !gw.Gateway || gw.Scopes != phase.Scopes(phase.ScopeGateway) {
		t.Errorf("gw-hdr shape = %+v, want Gateway scope, striped", gw)
	}
	if !slices.Equal(s.CachedRoutes, []string{"a"}) {
		t.Errorf("CachedRoutes = %v, want [a]", s.CachedRoutes)
	}
}

// TestFetchedCredentials covers which Policies count failed fetches and report the age
// of what the Node fetches for them: an auth.upstream-oauth2 and an auth.upstream-sigv4
// without keys, and none that signs with static keys.
func TestFetchedCredentials(t *testing.T) {
	h := newHarness(t)
	h.env.set("RURALZ_SECRET_OAUTH", "k1")
	h.env.set("RURALZ_SECRET_AWS", "k2")
	const sigv4 = `{"region":"eu-central-1","service":"execute-api",`
	docs := []string{
		gateway(""),
		policyDoc("token", "auth.upstream-oauth2", `{"tokenUrl":"https://id.example.com/token","clientId":"ruralz","clientSecret":{"secretRef":{"provider":"env","name":"RURALZ_SECRET_OAUTH"}}}`, ""),
		policyDoc("web", "auth.upstream-sigv4", sigv4+`"credentials":"web-identity","roleArn":"arn:aws:iam::123456789012:role/gateway"}`, ""),
		policyDoc("instance", "auth.upstream-sigv4", sigv4+`"credentials":"instance-metadata"}`, ""),
		policyDoc("static", "auth.upstream-sigv4", sigv4+`"credentials":"static","accessKeyId":"AKIAEXAMPLE","secretAccessKey":{"secretRef":{"provider":"env","name":"RURALZ_SECRET_AWS"}}}`, ""),
	}
	policies := []string{"token", "web", "instance", "static"}
	for _, name := range policies {
		docs = append(docs, upstreamDoc(name, "127.0.0.1:9001", attach(name)), routeDoc(name, "/"+name, name, ""))
	}
	c := h.mustCompile(h.validate(docs...), nil)
	t.Cleanup(h.meter.Bind(c.Snapshot.Metrics).Release)
	for i, name := range policies {
		m := h.buildsOf(name)[0].Metrics
		m.UpstreamRefreshes.Add(0, uint64(i+1))
		m.UpstreamTokenAge.Set(int64(10 * (i + 1)))
	}
	for i, name := range policies[:3] {
		h.counted(float64(i+1), catalog.AuthUpstreamRefreshFailuresTotal, name)
		h.counted(float64(10*(i+1)), catalog.AuthUpstreamTokenAgeSeconds, name)
	}
	for _, name := range []string{catalog.AuthUpstreamRefreshFailuresTotal, catalog.AuthUpstreamTokenAgeSeconds} {
		if v, ok := h.series(name, "static"); ok {
			t.Errorf("%s of a Policy with static keys = %v, want no such series", name, v)
		}
	}
}

// TestGatedRoutes covers Shape.GatedRoutes: the Routes on which a Policy
// reads a response body whole, a transform.response at Gateway or Route scope
// or on a leg, by its config or its when, and an auth.jwt-sign Policy, but
// neither one that writes headers only nor a redirect Route, which has no
// Upstream response.
func TestGatedRoutes(t *testing.T) {
	const (
		body   = `{"remove":[{"target":"body","name":"secret"}]}`
		header = `{"set":[{"target":"header","name":"x-r","valueExpression":"\"1\""}]}`
	)
	h := newHarness(t)
	h.env.set(signingKeyEnv, "unread")
	h.mustCompile(h.validate(
		gateway(""), upstreamDoc("orders", "127.0.0.1:9001", ""), upstreamDoc("legs", "127.0.0.1:9002", attach("body")),
		routeDoc("config", "/config", "orders", attach("body")), routeDoc("header", "/header", "orders", attach("header")),
		routeDoc("leg", "/leg", "legs", ""), routeDoc("none", "/none", "orders", ""),
		routeDoc("sign", "/sign", "orders", attach("sign")), routeDoc("when", "/when", "orders", attach("when")),
		policyDoc("body", "transform.response", body, ""), policyDoc("header", "transform.response", header, ""),
		policyDoc("when", "transform.response", header, "  when: response.body.ok == true\n"),
		policyDoc("sign", "auth.jwt-sign", signConfig("ES256"), ""),
	), nil)
	if s, want := h.meter.lastShape(t), []string{"config", "leg", "sign", "when"}; !slices.Equal(s.GatedRoutes, want) {
		t.Errorf("GatedRoutes = %v, want %v", s.GatedRoutes, want)
	}

	h.mustCompile(h.validate(
		gateway(attach("body")), upstreamDoc("orders", "127.0.0.1:9001", ""),
		routeDoc("a", "/a", "orders", ""), redirectRouteDoc("    prefix: /v2\n"),
		policyDoc("body", "transform.response", body, ""),
	), nil)
	if s, want := h.meter.lastShape(t), []string{"a"}; !slices.Equal(s.GatedRoutes, want) {
		t.Errorf("GatedRoutes under a Gateway Policy = %v, want %v", s.GatedRoutes, want)
	}
}

// TestBuildEnv covers the BuildEnv of each attachment: the typed Policy
// and config, the attachment's scope and Phase set, the Revision and its
// compiled Consumers, the snapshot's one CEL Builder with the sites stage
// J checked, the resolved secrets, both State Store connections with
// their queues, the effective stateStoreTimeout (spec.stateStoreTimeout,
// else the Gateway's stateStore.timeout), the effective limits, the
// Policy's metric handles, the Node's status, clock, logger and replayer,
// one Shared memo per compile, and no Previous on a first compile.
func TestBuildEnv(t *testing.T) {
	h := newHarness(t)
	h.env.set("RURALZ_SECRET_REDIS", "redis://u:p@main.internal:6379")
	h.env.set("RURALZ_SECRET_CACHE", "redis://u:p@cache.internal:6379")
	res := h.validate(
		gateway("  limits:\n    maxRequestBodyBytes: 1Mi\n    maxResponseBodyBytes: 2Mi\n    maxBufferedBytes: 64Mi\n"+
			"  stateStore:\n    driver: redis\n    url: {secretRef: {provider: env, name: RURALZ_SECRET_REDIS}}\n    timeout: 20ms\n"+
			"    cache:\n      url: {secretRef: {provider: env, name: RURALZ_SECRET_CACHE}}\n"),
		upstreamDoc("orders", "127.0.0.1:9001", ""),
		routeDoc("a", "/a", "orders", attach("rl", "cache")),
		policyDoc("rl", "ratelimit", rateLimitConfig, "  stateStoreTimeout: 30ms\n"),
		policyDoc("cache", "cache", cacheConfig, ""),
		consumerDoc,
	)
	c := h.mustCompile(res, nil)
	s := c.Snapshot
	envs := h.builds()
	if len(envs) != 2 {
		t.Fatalf("%d builds, want cache and rl", len(envs))
	}
	timeouts := map[string]time.Duration{"cache": 20 * time.Millisecond, "rl": 30 * time.Millisecond}
	for _, env := range envs {
		name := env.Policy.Metadata.Name
		r, _ := res.Validated.Bundle.Get(hub.ID{Kind: v1alpha1.KindPolicy, Name: name})
		pol, _ := hub.Object[v1alpha1.Policy](r)
		if env.Policy != pol || env.Config != r.Config || env.Bundle != res.Validated.Bundle {
			t.Errorf("%s: Policy, Config or Bundle is not the Revision's", name)
		}
		var sp *snapshotPolicy
		for _, p := range s.Routes[0].Chain.Policies {
			if p.Name == name {
				sp = &snapshotPolicy{scope: p.Scope, phases: p.Phases, timeout: p.StateStoreTimeout, metrics: p.Metrics}
			}
		}
		if sp == nil || env.Scope != sp.scope || env.Phases != sp.phases || env.Scope != phase.ScopeRoute {
			t.Errorf("%s: scope %v, Phases %v; want the chain's Route attachment %+v", name, env.Scope, env.Phases, sp)
			continue
		}
		if env.Consumers["acme"] == nil || env.Consumers["acme"] != s.Consumers["acme"] {
			t.Errorf("%s: Consumers are not the snapshot's", name)
		}
		if env.CEL == nil || env.CEL != envs[0].CEL || env.Shared == nil || env.Shared != envs[0].Shared {
			t.Errorf("%s: CEL Builder or Shared memo is not the compile's one", name)
		}
		for _, place := range []expr.PlaceID{expr.PlacePolicyWhen, expr.PlaceRateLimitKey, expr.PlaceCacheKey} {
			want := h.tc.pipe.PolicySite(r, place, nil, env.Scope, env.Phases)
			if got := env.Site(place); !reflect.DeepEqual(got, want) {
				t.Errorf("%s: Site(%s) = %+v, want stage J's %+v", name, place, got, want)
			}
		}
		if env.Secrets != c.Secrets {
			t.Errorf("%s: Secrets are not the snapshot's table", name)
		}
		if env.StateStore != s.StateStore.Store() || env.Enqueuer != s.StateStore.Enqueuer() ||
			env.CacheStore != s.CacheStore.Store() || env.CacheEnqueuer != s.CacheStore.Enqueuer() || env.StateStore == env.CacheStore {
			t.Errorf("%s: State Store connections are not the snapshot's two", name)
		}
		if env.StateStoreTimeout != timeouts[name] || sp.timeout != timeouts[name] {
			t.Errorf("%s: stateStoreTimeout %v, chain %v; want %v", name, env.StateStoreTimeout, sp.timeout, timeouts[name])
		}
		if want := (filter.Limits{MaxRequestBodyBytes: 1 << 20, MaxResponseBodyBytes: 2 << 20, MaxBufferedBytes: 64 << 20, MaxRequestHeaderBytes: 64 << 10}); env.Limits != want {
			t.Errorf("%s: Limits %+v, want %+v", name, env.Limits, want)
		}
		if env.Metrics == nil || env.Metrics != s.Metrics.Policy(name) || sp.metrics != env.Metrics {
			t.Errorf("%s: Metrics are not the plan's handles", name)
		}
		if env.Status != h.deps.Status || env.Clock != h.clk || env.Logger != h.deps.Logger || env.Replayer != h.deps.Replayer {
			t.Errorf("%s: Status, Clock, Logger or Replayer is not the Node's", name)
		}
		if env.Previous != nil {
			t.Errorf("%s: Previous %v on a first compile", name, env.Previous)
		}
	}
	if len(h.cel.caps) != 1 {
		t.Errorf("%d Builders, want one per compile", len(h.cel.caps))
	}
	h.mustCompile(res, nil)
	if envs := h.builds(); envs[len(envs)-1].Shared == envs[0].Shared {
		t.Error("a second compile shares the first one's Shared memo")
	}
}

// snapshotPolicy is what TestBuildEnv compares of a compiled Policy.
type snapshotPolicy struct {
	scope   phase.Scope
	phases  phase.Set
	timeout time.Duration
	metrics *emit.PolicyMetrics
}

// TestFilterRefusals covers Factory refusals: each Build error with a
// registered RZ code is a finding at the Policy's spec.config, its message
// the cause without the code; every refusal is reported, sorted, and a
// Policy refused alike at two attachments is one finding.
func TestFilterRefusals(t *testing.T) {
	h := newHarness(t)
	h.behave(v1alpha1.PolicyTypeHeaders, "hdr", behavior{err: errcode.Errorf("RZ-CFG-005", "the header is refused")})
	h.behave(v1alpha1.PolicyTypeRateLimit, "rl", behavior{err: errcode.Errorf("RZ-CFG-037", "the limit is refused")})
	got := h.rejects(h.validate(
		gateway(""),
		upstreamDoc("orders", "127.0.0.1:9001", attach("hdr")),
		routeDoc("a", "/a", "orders", attach("hdr", "rl", "ok")),
		policyDoc("rl", "ratelimit", rateLimitConfig, ""),
		policyDoc("hdr", "headers", headersConfig, ""),
		policyDoc("ok", "headers", headersConfig, ""),
	))
	want := []string{
		"ruralz.yaml:43:11 error RZ-CFG-037 Policy/rl spec.config: the limit is refused",
		"ruralz.yaml:51:11 error RZ-CFG-005 Policy/hdr spec.config: the header is refused",
	}
	if !slices.Equal(got, want) {
		t.Errorf("findings\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if n := len(h.buildsOf("hdr")); n != 2 {
		t.Errorf("hdr built %d times, want once per attachment, 2", n)
	}
}

// TestPluginSignatureRefusal: the finding of a Plugin whose signature does not
// pass says so beside its code, and that of another Policy does not.
func TestPluginSignatureRefusal(t *testing.T) {
	h := newHarness(t)
	h.behave(v1alpha1.PolicyTypeHeaders, "hdr", behavior{err: errcode.Errorf("RZ-CFG-033", "no valid signature")})
	h.behave(v1alpha1.PolicyTypeRateLimit, "rl", behavior{err: errcode.Errorf("RZ-CFG-037", "the limit is refused")})
	_, ds, err := h.compile(h.validate(
		gateway(""), upstreamDoc("orders", "127.0.0.1:9001", ""), routeDoc("a", "/a", "orders", attach("hdr", "rl")),
		policyDoc("hdr", "headers", headersConfig, ""), policyDoc("rl", "ratelimit", rateLimitConfig, ""),
	), nil)
	if err != nil || len(ds) != 2 || !ds[0].SignatureFailed || ds[0].Code != "RZ-CFG-033" || ds[1].SignatureFailed {
		t.Errorf("Compile = %+v, %v, want the first of two findings of a failed signature", ds, err)
	}
}

// transientError is a refusal that says whether the Revision reproduces
// it, as the Plugin host's do.
type transientError struct{ transient bool }

func (e transientError) Error() string   { return "the artifact is unavailable" }
func (e transientError) Transient() bool { return e.transient }

// TestTransientRefusals: ErrTransient accompanies the findings only when
// the Revision reproduces none of them.
func TestTransientRefusals(t *testing.T) {
	outage := errcode.Wrap("RZ-CFG-028", transientError{transient: true})
	for _, tc := range []struct {
		name string
		errs []error
		want bool
	}{
		{name: "a registry outage", errs: []error{outage}, want: true},
		{name: "a value only this Node resolves", errs: []error{errcode.Errorf("RZ-CFG-026", "the key does not parse")}, want: true},
		{name: "a refused State Store URL", errs: []error{errcode.Errorf("RZ-CFG-042", "the URL is refused")}, want: true},
		{name: "both", errs: []error{outage, errcode.Errorf("RZ-CFG-026", "the key does not parse")}, want: true},
		{name: "an artifact that disagrees with its spec", errs: []error{errcode.Wrap("RZ-CFG-028", transientError{})}},
		{name: "an error that does not say", errs: []error{errcode.Errorf("RZ-CFG-028", "the digest differs")}},
		{name: "an outage beside a refused config", errs: []error{outage, errcode.Errorf("RZ-CFG-005", "the limit is refused")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.behave(v1alpha1.PolicyTypeHeaders, "hdr", behavior{err: tc.errs[0]})
			if len(tc.errs) > 1 {
				h.behave(v1alpha1.PolicyTypeRateLimit, "rl", behavior{err: tc.errs[1]})
			}
			c, ds, err := h.compile(h.validate(
				gateway(""), upstreamDoc("orders", "127.0.0.1:9001", ""), routeDoc("a", "/a", "orders", attach("hdr", "rl")),
				policyDoc("hdr", "headers", headersConfig, ""), policyDoc("rl", "ratelimit", rateLimitConfig, ""),
			), nil)
			if c != nil || len(ds) != len(tc.errs) {
				t.Fatalf("Compile = %v, %s, %v; want %d findings", c, text(ds), err, len(tc.errs))
			}
			if errors.Is(err, ErrTransient) != tc.want || (err != nil && !tc.want) {
				t.Errorf("err = %v, want ErrTransient %v", err, tc.want)
			}
			assertAllClosed(t, h)
		})
	}
}

// TestFilterFaults covers what a Build cannot be refused with: an error
// without an RZ code, an unregistered code, another area's code, a Build
// returning neither a Filter nor an error, and a served Policy type
// without a Factory are faults of the release, the compile's error with
// no findings.
func TestFilterFaults(t *testing.T) {
	plain := errors.New("plain failure")
	for _, tc := range []struct {
		name string
		b    behavior
		drop bool
		want string
	}{
		{name: "uncoded", b: behavior{err: plain}, want: "Policy/hdr spec.config: plain failure"},
		{name: "unregistered code", b: behavior{err: errcode.Errorf("RZ-CFG-"+"999", "made up")}, want: "made up"},
		{name: "runtime code", b: behavior{err: errcode.Errorf("RZ-RT-001", "a request code")}, want: "a request code"},
		{name: "no Filter", b: behavior{none: true}, want: "the headers Factory built no Filter for Policy \"hdr\""},
		{name: "no Factory", drop: true, want: "no Factory for the served Policy type \"headers\""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			if tc.drop {
				h = newHarness(t, func(d *Deps) {
					fs := map[v1alpha1.PolicyType]filter.Factory{}
					for typ, f := range h.facs {
						if typ != v1alpha1.PolicyTypeHeaders {
							fs[typ] = f
						}
					}
					d.Filters = filter.NewRegistry(fs)
				})
			}
			h.behave(v1alpha1.PolicyTypeHeaders, "hdr", tc.b)
			c, ds, err := h.compile(h.validate(
				gateway(""), upstreamDoc("orders", "127.0.0.1:9001", ""), routeDoc("a", "/a", "orders", attach("hdr", "rl")),
				policyDoc("hdr", "headers", headersConfig, ""), policyDoc("rl", "ratelimit", rateLimitConfig, ""),
			), nil)
			if c != nil || len(ds) != 0 || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Compile = %v, %s, %v; want a fault naming %q", c, text(ds), err, tc.want)
			}
			if tc.b.err != nil && !errors.Is(err, tc.b.err) {
				t.Errorf("fault %v does not wrap the Build error", err)
			}
			assertAllClosed(t, h)
		})
	}
}

// TestPolicyWhen covers spec.when: it compiles once per attachment at the
// attachment's site into the compiled Policy's When; a when the snapshot's
// Builder refuses is a finding at spec.when with the first Issue's code
// and message, RZ-CFG-014 for an Issue without a registered code or a
// refusal without an Issue, and its Policy builds no Filter.
func TestPolicyWhen(t *testing.T) {
	h := newHarness(t)
	c := h.mustCompile(h.validate(
		gateway(""), upstreamDoc("orders", "127.0.0.1:9001", ""),
		routeDoc("a", "/a", "orders", attach("hdr")), routeDoc("b", "/b", "orders", attach("hdr")),
		policyDoc("hdr", "headers", headersConfig, "  when: request.method == \"GET\"\n"),
	), nil)
	wa, wb := c.Snapshot.Routes[0].Chain.Policies[0].When, c.Snapshot.Routes[1].Chain.Policies[0].When
	if wa == nil || wa != wb {
		t.Errorf("When = %v and %v, want one program shared by both Routes", wa, wb)
	}

	for _, tc := range []struct{ name, code, want string }{
		{"cost", "RZ-CFG-015", "error RZ-CFG-015 Policy/hdr spec.when: " + refusedMessage},
		{"unregistered", "bogus", "error RZ-CFG-014 Policy/hdr spec.when: " + refusedMessage},
		{"no Issue", "", "error RZ-CFG-014 Policy/hdr spec.when: CEL did not compile"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.cel.refuse(`request.method == "POST"`, tc.code)
			got := h.rejects(h.validate(
				gateway(""), upstreamDoc("orders", "127.0.0.1:9001", ""), routeDoc("a", "/a", "orders", attach("hdr")),
				policyDoc("hdr", "headers", headersConfig, "  when: request.method == \"POST\"\n"),
			))
			if len(got) != 1 || !strings.HasSuffix(got[0], tc.want) || !strings.HasPrefix(got[0], "ruralz.yaml:40:9 ") {
				t.Errorf("findings = %q, want %q at the when", got, tc.want)
			}
			if n := len(h.buildsOf("hdr")); n != 0 {
				t.Errorf("hdr built %d times after its when was refused", n)
			}
		})
	}
}
