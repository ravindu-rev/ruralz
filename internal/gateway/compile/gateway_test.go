// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"crypto/tls"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/discovery/discoverytest"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestLimitsOf covers the effective limits: each spec.limits field, else
// its schema default, maxRequestHeaderBytes capped at the 256 KiB process
// ceiling, which marks the limits capped, and maxChunkBytes lowered to the
// stream share of a small maxBufferedBytes.
func TestLimitsOf(t *testing.T) {
	defaults := snapshot.Limits{
		MaxRequestBodyBytes: 10 << 20, MaxResponseBodyBytes: 10 << 20, MaxBufferedBytes: 512 << 20,
		MaxCompositionSteps: 16, MaxRequestHeaderBytes: 64 << 10, MaxChunkBytes: 1 << 20, MaxLongLivedPercent: 50,
	}
	b := func(n int64) *v1alpha1.ByteSize { v := v1alpha1.ByteSize(n); return &v }
	steps, percent := int32(4), int32(80)
	for _, tc := range []struct {
		name string
		in   *v1alpha1.Limits
		want snapshot.Limits
	}{
		{"absent", nil, defaults},
		{"empty", &v1alpha1.Limits{}, defaults},
		{"set", &v1alpha1.Limits{
			MaxRequestBodyBytes: b(1 << 20), MaxResponseBodyBytes: b(2 << 20), MaxBufferedBytes: b(64 << 20),
			MaxCompositionSteps: &steps, MaxRequestHeaderBytes: b(32 << 10), MaxChunkBytes: b(4 << 20), MaxLongLivedPercent: &percent,
		}, snapshot.Limits{
			MaxRequestBodyBytes: 1 << 20, MaxResponseBodyBytes: 2 << 20, MaxBufferedBytes: 64 << 20,
			MaxCompositionSteps: 4, MaxRequestHeaderBytes: 32 << 10, MaxChunkBytes: 4 << 20, MaxLongLivedPercent: 80,
		}},
		{"small buffers", &v1alpha1.Limits{MaxBufferedBytes: b(2 << 20)}, func() snapshot.Limits {
			l := defaults
			l.MaxBufferedBytes, l.MaxChunkBytes = 2<<20, 512<<10
			return l
		}()},
		{"at the ceiling", &v1alpha1.Limits{MaxRequestHeaderBytes: b(256 << 10)}, func() snapshot.Limits {
			l := defaults
			l.MaxRequestHeaderBytes = 256 << 10
			return l
		}()},
		{"above the ceiling", &v1alpha1.Limits{MaxRequestHeaderBytes: b(1 << 20)}, func() snapshot.Limits {
			l := defaults
			l.MaxRequestHeaderBytes, l.HeaderLimitCapped = 256<<10, true
			return l
		}()},
	} {
		if got := limitsOf(tc.in); got != tc.want {
			t.Errorf("%s: limitsOf = %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

// TestDefaultsMatchSchema covers the compiler's defaults against the
// schema's: a Gateway whose limits, admin and telemetry blocks are empty
// gets every default materialized by stage G, and compiles to what a
// Gateway without them compiles to.
func TestDefaultsMatchSchema(t *testing.T) {
	compile := func(extra string) snapshot.Gateway {
		h := newHarness(t)
		return h.mustCompile(h.validate(gateway(extra), upstreamDoc("up", "127.0.0.1:9000", ""), routeDoc("r", "/", "up", "")), nil).Snapshot.Gateway
	}
	absent := compile("")
	materialized := compile("  limits: {}\n  admin: {}\n  telemetry: {}\n  stateStore: {}\n")
	if !gatewayEqual(absent, materialized) {
		t.Errorf("Gateway without blocks = %+v, with empty blocks = %+v; want equal", absent, materialized)
	}
	want := snapshot.Gateway{
		AdminPort: 9901, TraceSampling: 0.01, StateStoreTimeout: 50 * time.Millisecond,
		Limits: snapshot.Limits{
			MaxRequestBodyBytes: 10 << 20, MaxResponseBodyBytes: 10 << 20, MaxBufferedBytes: 512 << 20, MaxCompositionSteps: 16,
			MaxRequestHeaderBytes: 64 << 10, MaxChunkBytes: 1 << 20, MaxLongLivedPercent: 50,
		},
	}
	if !gatewayEqual(absent, want) {
		t.Errorf("Gateway defaults = %+v, want %+v", absent, want)
	}
}

// gatewayEqual compares the comparable settings of two compiled Gateways.
func gatewayEqual(a, b snapshot.Gateway) bool {
	return a.AdminPort == b.AdminPort && slices.Equal(a.TrustedProxies, b.TrustedProxies) && a.Limits == b.Limits &&
		a.TraceSampling == b.TraceSampling && a.OTLPEndpoint == b.OTLPEndpoint && (a.AccessLogWhen == nil) == (b.AccessLogWhen == nil) &&
		a.StateStoreTimeout == b.StateStoreTimeout
}

// TestGatewaySettings covers the Node-wide settings: the admin port, the
// trusted proxies sorted by address and length, the trace sampling ratio,
// the OTLP endpoint, the compiled accessLog.when and the default
// stateStoreTimeout; a trusted proxy that does not parse, which
// validation refuses first, is a finding at its entry, and an
// accessLog.when the Builder refuses one at that field.
func TestGatewaySettings(t *testing.T) {
	const extra = "  admin:\n    port: 9911\n  trustedProxies: [\"192.168.1.1\", \"10.0.0.0/16\", \"10.0.0.0/8\"]\n" +
		"  telemetry:\n    traceSampling: 0.5\n    otlp:\n      endpoint: http://otel.internal:4317\n" +
		"    accessLog:\n      when: response.status >= 400\n  stateStore:\n    timeout: 30ms\n"
	h := newHarness(t)
	res := h.validate(gateway(extra), upstreamDoc("up", "127.0.0.1:9000", ""), routeDoc("r", "/", "up", ""))
	g := h.mustCompile(res, nil).Snapshot.Gateway
	wantProxies := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("10.0.0.0/16"), netip.MustParsePrefix("192.168.1.1/32")}
	if g.AdminPort != 9911 || !slices.Equal(g.TrustedProxies, wantProxies) || g.TraceSampling != 0.5 ||
		g.OTLPEndpoint != "http://otel.internal:4317" || g.AccessLogWhen == nil || g.StateStoreTimeout != 30*time.Millisecond {
		t.Errorf("Gateway = %+v, want admin 9911, proxies %v, sampling 0.5, the endpoint, accessLog.when, 30ms", g, wantProxies)
	}

	h = newHarness(t)
	h.cel.refuse("response.status >= 400", "RZ-CFG-015")
	res = h.validate(gateway(extra), upstreamDoc("up", "127.0.0.1:9000", ""), routeDoc("r", "/", "up", ""))
	gw := gatewayOf(t, res.Validated)
	gw.Spec.TrustedProxies = append(gw.Spec.TrustedProxies, "office")
	got := h.rejects(res)
	want := []string{
		"error RZ-CFG-005 Gateway/edge spec.trustedProxies[item=office]:",
		"error RZ-CFG-015 Gateway/edge spec.telemetry.accessLog.when: " + refusedMessage,
	}
	if len(got) != len(want) {
		t.Fatalf("findings\n%s\nwant %d", strings.Join(got, "\n"), len(want))
	}
	for i := range want {
		if !strings.Contains(got[i], want[i]) {
			t.Errorf("finding %d = %q, want %q", i, got[i], want[i])
		}
	}
}

// TestInputCaps covers the input caps of the snapshot's CEL Builder: the
// effective maxRequestHeaderBytes, the most bytes the client-leg headers
// and transform.request Policies of any one Route add before an
// expression reads the request, maxRequestBodyBytes for the body of a
// message, 4 × 16 KiB of claims, and Route and
// Consumer caps covering every Route and Consumer, each view prepared for
// CEL once per snapshot; a first compile builds over no previous program
// set.
func TestInputCaps(t *testing.T) {
	h := newHarness(t)
	s := h.mustCompile(h.validate(
		gateway("  limits:\n    maxRequestHeaderBytes: 32Ki\n    maxRequestBodyBytes: 3Mi\n"+attach("gw-hdr")),
		upstreamDoc("orders", "127.0.0.1:9001", attach("up-hdr")),
		"apiVersion: ruralz/v1beta1\nkind: Route\nmetadata:\n  name: long-route-name\n  labels:\n    team: storefront\n    tier: gold\nspec:\n"+
			"  match:\n    path:\n      prefix: /a\n  upstreams:\n    - name: orders\n"+attach("hdr", "tr"),
		routeDoc("b", "/b", "orders", ""),
		policyDoc("gw-hdr", "headers", headersConfig, ""),
		policyDoc("hdr", "headers", `{"request":{"set":[{"name":"x-user","valueExpression":"request.method"}],"add":[{"name":"x-b","value":"12345"}]}}`, ""),
		policyDoc("tr", "transform.request", `{"set":[{"target":"query","name":"page","valueExpression":"\"1\""}]}`, ""),
		policyDoc("up-hdr", "headers", `{"request":{"set":[{"name":"x-up","value":"0123456789"}]}}`, ""),
		doc("Consumer", "acme-corporation", "  tier: gold\n  tags: [a, bb]\n  credentials:\n    apiKeys:\n      - name: k1\n        hash: \"sha256:"+strings.Repeat("ab", 32)+"\"\n"),
	), nil).Snapshot
	caps, prev := h.cel.lastCaps(t)
	// gw-hdr: x-a, "1"; hdr: x-user computed, x-b "12345"; tr: page at the
	// query value bound; up-hdr runs on the upstream leg.
	added := int64(3+1+4) + int64(6+httpfield.MaxComputedValueBytes+4) + int64(3+5+4) + int64(4+httpfield.MaxQueryValueBytes+4)
	if caps.RequestHeaderBytes != 32<<10 || caps.AddedHeaderBytes != added || caps.MessageBodyBytes != 3<<20 || caps.ClaimsBytes != 4*16<<10 {
		t.Errorf("caps = header %d, added %d, body of a message %d, claims %d; want %d, %d, %d, %d",
			caps.RequestHeaderBytes, caps.AddedHeaderBytes, caps.MessageBodyBytes, caps.ClaimsBytes, 32<<10, added, 3<<20, 4*16<<10)
	}
	if r := caps.Routes; !r.Known || r.NameBytes != int64(len("long-route-name")) || r.Labels != 2 || r.LabelBytes != int64(len("storefront")) {
		t.Errorf("Route caps = %+v", r)
	}
	if c := caps.Consumers; !c.Known || c.NameBytes != int64(len("acme-corporation")) || c.TierBytes != 4 || c.Tags != 2 || c.TagBytes != 2 {
		t.Errorf("Consumer caps = %+v", c)
	}
	if prev != nil {
		t.Errorf("first compile built over %v, want no previous programs", prev)
	}
	if len(h.cel.consumers) != 1 || h.cel.consumers[0] != s.Consumers["acme-corporation"] {
		t.Errorf("prepared Consumers = %v, want the snapshot's one", h.cel.consumers)
	}
	if len(h.cel.routes) != 2 {
		t.Errorf("prepared %d Route views, want 2", len(h.cel.routes))
	}

	h = newHarness(t)
	h.mustCompile(h.validate(gateway("  limits:\n    maxRequestHeaderBytes: 1Mi\n"), upstreamDoc("up", "127.0.0.1:9000", ""), routeDoc("r", "/", "up", "")), nil)
	if caps, _ := h.cel.lastCaps(t); caps.RequestHeaderBytes != 256<<10 || caps.AddedHeaderBytes != 0 || caps.MessageBodyBytes != 10<<20 || !caps.Consumers.Known {
		t.Errorf("caps = header %d, added %d, body of a message %d, consumers %+v; want the 256 KiB ceiling, 0, the default of 10 MiB, known without Consumers",
			caps.RequestHeaderBytes, caps.AddedHeaderBytes, caps.MessageBodyBytes, caps.Consumers)
	}
}

// TestInputCapsOfAPlugin: a Plugin that may write header fields of the client's
// request writes as many as it has time for, so no bound holds for that request.
func TestInputCapsOfAPlugin(t *testing.T) {
	const writes = "  capabilities: [request.headers.write]\n"
	for _, tc := range []struct {
		name, phase, capabilities string
		route, upstream           string // the Policies of the Route and of its Upstream
		want                      int64
	}{
		{name: "in onRequestHeaders", phase: "onRequestHeaders", capabilities: writes, route: attach("edit"), want: -1},
		{name: "in onRequestBody", phase: "onRequestBody", capabilities: writes, route: attach("edit"), want: -1},
		{name: "without the capability", phase: "onRequestHeaders", route: attach("edit")},
		{name: "on the Upstream leg", phase: "onUpstreamRequest", capabilities: writes, upstream: attach("edit")},
		{name: "on no Route", phase: "onRequestHeaders", capabilities: writes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.mustCompile(h.validate(
				gateway(""), upstreamDoc("orders", "127.0.0.1:9001", tc.upstream), routeDoc("a", "/a", "orders", tc.route),
				pluginDoc("editor", tc.phase, tc.capabilities), pluginPolicyDoc("edit", "editor"),
			), nil)
			if caps, _ := h.cel.lastCaps(t); caps.AddedHeaderBytes != tc.want {
				t.Errorf("AddedHeaderBytes = %d, want %d", caps.AddedHeaderBytes, tc.want)
			}
		})
	}
}

// TestListeners covers the compiled listeners: in name order, each with
// its protocol, port, PROXY protocol, hostnames and metric handles; an
// https listener with its TLS settings: the minimum version (1.3 unless
// set to 1.2) and its certificates in name order as secret references,
// requesting a client certificate when a Route bound to it holds auth.mtls
// in its effective chain.
func TestListeners(t *testing.T) {
	ca, err := pki.NewCA(pki.CAOptions{NotBefore: t0.Add(-time.Hour), NotAfter: t0.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t)
	for _, n := range []string{"RURALZ_SECRET_A_CRT", "RURALZ_SECRET_B_CRT", "RURALZ_SECRET_C_CRT"} {
		h.env.set(n, string(ca.CertPEM))
	}
	for _, n := range []string{"RURALZ_SECRET_A_KEY", "RURALZ_SECRET_B_KEY", "RURALZ_SECRET_C_KEY"} {
		h.env.set(n, string(ca.KeyPEM))
	}
	h.env.set("RURALZ_SECRET_MTLS_CA", string(ca.CertPEM))
	cert := func(name, n string) string {
		return "          - name: " + name + "\n            certificate: {secretRef: {provider: env, name: RURALZ_SECRET_" + n + "_CRT}}\n" +
			"            privateKey: {secretRef: {provider: env, name: RURALZ_SECRET_" + n + "_KEY}}\n"
	}
	s := h.mustCompile(h.validate(
		doc("Gateway", "edge", "  listeners:\n"+
			"    - name: web\n      protocol: http\n      port: 8080\n      proxyProtocol: true\n      hostnames: [api.shop.example]\n"+
			"    - name: legacy\n      protocol: https\n      port: 8443\n      tls:\n        minVersion: \"1.2\"\n        certificates:\n"+cert("b", "B")+cert("a", "A")+
			"    - name: secure\n      protocol: https\n      port: 8444\n      tls:\n        certificates:\n"+cert("c", "C")),
		upstreamDoc("up", "127.0.0.1:9000", ""),
		doc("Route", "mutual", "  match:\n    path:\n      prefix: /m\n  listeners: [secure]\n  upstreams:\n    - name: up\n"+attach("mtls")),
		doc("Route", "open", "  match:\n    path:\n      prefix: /o\n  listeners: [web, legacy]\n  upstreams:\n    - name: up\n"),
		policyDoc("mtls", "auth.mtls", `{"caCertificate":{"secretRef":{"provider":"env","name":"RURALZ_SECRET_MTLS_CA"}}}`, ""),
	), nil).Snapshot
	var got []string
	for _, l := range s.Listeners {
		got = append(got, l.Name)
		if l.Metrics == nil || l.Metrics != s.Metrics.Listener(l.Name) {
			t.Errorf("listener %s: Metrics are not the plan's handles", l.Name)
		}
	}
	if !slices.Equal(got, []string{"legacy", "secure", "web"}) {
		t.Fatalf("Listeners = %v, want name order", got)
	}
	legacy, secure, web := s.Listeners[0], s.Listeners[1], s.Listeners[2]
	if web.Protocol != v1alpha1.ListenerProtocolHTTP || web.Port != 8080 || !web.ProxyProtocol || !slices.Equal(web.Hostnames, []string{"api.shop.example"}) || web.TLS != nil {
		t.Errorf("web = %+v", *web)
	}
	ref := func(n string) secret.Ref {
		return secret.Ref{Provider: v1alpha1.SecretProviderEnv, Name: "RURALZ_SECRET_" + n}
	}
	wantLegacy := snapshot.ListenerTLS{MinVersion: tls.VersionTLS12, Certificates: []snapshot.Certificate{
		{Name: "a", Certificate: ref("A_CRT"), PrivateKey: ref("A_KEY")}, {Name: "b", Certificate: ref("B_CRT"), PrivateKey: ref("B_KEY")},
	}}
	if legacy.TLS == nil || legacy.TLS.MinVersion != wantLegacy.MinVersion || !slices.Equal(legacy.TLS.Certificates, wantLegacy.Certificates) || legacy.TLS.RequestClientCert {
		t.Errorf("legacy TLS = %+v, want %+v", legacy.TLS, wantLegacy)
	}
	if secure.TLS == nil || secure.TLS.MinVersion != tls.VersionTLS13 || !secure.TLS.RequestClientCert || len(secure.TLS.Certificates) != 1 || secure.Port != 8444 {
		t.Errorf("secure TLS = %+v, want TLS 1.3 requesting a client certificate", secure.TLS)
	}
}

// TestListenerHTTP3 covers the HTTP/3 side of an https listener: off without
// http3, and with it the Alt-Svc value naming http3AdvertisedPort, by
// default the listener's port, neither of which makes it another listener
// to a Hot Reload.
func TestListenerHTTP3(t *testing.T) {
	ca, err := pki.NewCA(pki.CAOptions{NotBefore: t0.Add(-time.Hour), NotAfter: t0.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	h := newHarnessOf(t, m3Toolchain)
	h.env.set("RURALZ_SECRET_CRT", string(ca.CertPEM))
	h.env.set("RURALZ_SECRET_KEY", string(ca.KeyPEM))
	key := snapshot.ListenerKey{Name: "edge", Port: 8443, Protocol: v1alpha1.ListenerProtocolHTTPS}
	for _, tt := range []struct {
		fields string
		http3  bool
		altSvc []string
	}{
		{"", false, nil},
		{"      http3: false\n", false, nil},
		{"      http3: true\n", true, []string{`h3=":8443"; ma=3600`}},
		{"      http3: true\n      http3AdvertisedPort: 443\n", true, []string{`h3=":443"; ma=3600`}},
	} {
		s := h.mustCompile(h.validate(
			doc("Gateway", "edge", "  listeners:\n    - name: edge\n      protocol: https\n      port: 8443\n"+tt.fields+"      tls:\n        certificates:\n"+
				"          - name: c\n            certificate: {secretRef: {provider: env, name: RURALZ_SECRET_CRT}}\n"+
				"            privateKey: {secretRef: {provider: env, name: RURALZ_SECRET_KEY}}\n"),
			upstreamDoc("up", "127.0.0.1:9000", ""), routeDoc("r", "/", "up", ""),
		), nil).Snapshot
		l := s.Listeners[0]
		if l.HTTP3 != tt.http3 || !slices.Equal(l.AltSvc, tt.altSvc) || l.Key() != key {
			t.Errorf("%q: HTTP3 %v, AltSvc %q, key %+v; want %v, %q, %+v", tt.fields, l.HTTP3, l.AltSvc, l.Key(), tt.http3, tt.altSvc, key)
		}
	}
}

// TestWarnings covers the activation warnings: a Revision whose Routes
// reach cache or ai.semantic-cache, whichever Routes these are, and a limit
// Policy (ratelimit, quota or ai.token-budget) on a redis State Store without
// stateStore.cache gets one, naming the Gateway and each of the caches,
// whether stateStore or RURALZ_STATE_STORE_URL names the server; with
// stateStore.cache, on the memory driver, declared or the fallback, or
// without either reached, none; and each Upstream the balancer budget
// falls back for gets one naming it.
func TestWarnings(t *testing.T) {
	const quotaConsumer = "apiVersion: ruralz/v1beta1\nkind: Consumer\nmetadata:\n  name: acme\nspec:\n  credentials:\n    apiKeys:\n" +
		"      - name: k1\n        hash: \"sha256:abababababababababababababababababababababababababababababababab\"\n" +
		"  quotas:\n    - name: daily\n      unit: requests\n      limit: 1000\n      window: 24h\n"
	const (
		redisSpec  = "  stateStore:\n    driver: redis\n    url: {secretRef: {provider: env, name: RURALZ_SECRET_REDIS}}\n"
		memorySpec = "  stateStore:\n    driver: memory\n"
		cacheSpec  = "    cache:\n      url: {secretRef: {provider: env, name: RURALZ_SECRET_CACHE}}\n"
	)
	none := []string{"hdr"}
	for _, tc := range []struct {
		name, spec string
		// env is the value of RURALZ_STATE_STORE_URL.
		env string
		// attached are the Policies of the http Route, and chat those of the ai
		// Route.
		attached, chat []string
		// types and caches are what the warning names, "" for none.
		types, caches string
	}{
		{name: "cache and ratelimit", spec: redisSpec, attached: []string{"cache", "rl"}, chat: none, types: "cache", caches: "Response Cache"},
		{name: "cache and quota", spec: redisSpec, attached: []string{"cache", "quota"}, chat: none, types: "cache", caches: "Response Cache"},
		{name: "cache and ai.token-budget", spec: redisSpec, attached: []string{"cache"}, chat: []string{"budget"}, types: "cache", caches: "Response Cache"},
		{name: "ai.semantic-cache and ratelimit", spec: redisSpec, attached: []string{"rl"}, chat: []string{"semantic"}, types: "ai.semantic-cache", caches: "Semantic Cache"},
		{name: "ai.semantic-cache and quota", spec: redisSpec, attached: none, chat: []string{"quota", "semantic"}, types: "ai.semantic-cache", caches: "Semantic Cache"},
		{name: "ai.semantic-cache and ai.token-budget", spec: redisSpec, attached: none, chat: []string{"budget", "semantic"}, types: "ai.semantic-cache", caches: "Semantic Cache"},
		{name: "both caches", spec: redisSpec, attached: []string{"cache", "rl"}, chat: []string{"budget", "semantic"}, types: "cache, ai.semantic-cache", caches: "Response Cache and Semantic Cache"},
		{name: "both caches on RURALZ_STATE_STORE_URL", env: "redis://127.0.0.1:6379", attached: []string{"cache", "rl"}, chat: []string{"budget", "semantic"}, types: "cache, ai.semantic-cache", caches: "Response Cache and Semantic Cache"},
		{name: "cache connection", spec: redisSpec + cacheSpec, attached: []string{"cache", "rl"}, chat: []string{"budget", "semantic"}},
		{name: "memory driver", spec: memorySpec, attached: []string{"cache", "rl"}, chat: []string{"budget", "semantic"}},
		{name: "memory driver and RURALZ_STATE_STORE_URL", spec: memorySpec, env: "redis://127.0.0.1:6379", attached: []string{"cache", "rl"}, chat: []string{"budget", "semantic"}},
		{name: "memory driver with a cache connection", spec: memorySpec + cacheSpec, attached: []string{"cache", "rl"}, chat: []string{"budget", "semantic"}},
		{name: "memory fallback", attached: []string{"cache", "rl"}, chat: []string{"budget", "semantic"}},
		{name: "cache alone", spec: redisSpec, attached: []string{"cache"}, chat: none},
		{name: "ai.semantic-cache alone", spec: redisSpec, attached: none, chat: []string{"semantic"}},
		{name: "limits alone", spec: redisSpec, attached: []string{"rl"}, chat: []string{"budget"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := aiHarness(t)
			h.env.set("RURALZ_SECRET_REDIS", "redis://u:p@main.internal:6379")
			h.env.set("RURALZ_SECRET_CACHE", "redis://u:p@cache.internal:6379")
			if tc.env != "" {
				h.env.set("RURALZ_STATE_STORE_URL", tc.env)
			}
			c := h.mustCompile(h.validate(
				gateway(tc.spec), upstreamDoc("up", "127.0.0.1:9000", ""), aiProviderDoc("openai", "openai", ""),
				aiModelDoc("chat", "  limits: {maxOutputTokens: 256}\n  cache: {semantic: {similarityThreshold: 0.9, ttl: 1h}}\n", "name: only, provider: openai, model: gpt-4.1-mini"),
				aiUpstreamDoc("llm", "chat"),
				routeDoc("r", "/", "up", attach(tc.attached...)), routeDoc("chat", "/v1", "llm", attach(tc.chat...)),
				policyDoc("cache", "cache", cacheConfig, ""), policyDoc("rl", "ratelimit", rateLimitConfig, ""), policyDoc("hdr", "headers", headersConfig, ""),
				policyDoc("semantic", "ai.semantic-cache", "{embedding: {provider: openai, model: text-small, dimensions: 256}}", ""),
				policyDoc("budget", "ai.token-budget", `{key: '"all"', limits: [{tokens: 1000, window: 1h}]}`, ""),
				policyDoc("quota", "quota", `{"consumerQuota":"daily"}`, ""), quotaConsumer,
			), nil)
			if tc.types != "" {
				want := Warning{
					Resource: &diag.ResourceID{Kind: "Gateway", Name: "edge"},
					Message: "the Revision attaches " + tc.types + " and limit Policies (ratelimit, quota or ai.token-budget) without stateStore.cache: " +
						tc.caches + " entries share the State Store that holds limit keys",
				}
				if len(c.Warnings) != 1 || *c.Warnings[0].Resource != *want.Resource || c.Warnings[0].Message != want.Message {
					t.Errorf("Warnings = %+v, want %+v", c.Warnings, want)
				}
			} else if len(c.Warnings) != 0 {
				t.Errorf("Warnings = %+v, want none", c.Warnings)
			}
		})
	}

	t.Run("balancer budget", func(t *testing.T) {
		h := newHarness(t, func(d *Deps) {
			d.Upstreams = upstream.NewManager(upstream.Options{Clock: d.Clock, Resolver: discoverytest.NoNames{}, Rand: fixedSource{}, Dial: noDial, BalancerBudget: 1})
		})
		h.ups = h.deps.Upstreams
		c := h.mustCompile(h.validate(gateway(""), upstreamDoc("orders", "127.0.0.1:9001", ""), upstreamDoc("audit", "127.0.0.1:9002", ""),
			routeDoc("a", "/a", "orders", ""), routeDoc("b", "/b", "audit", "")), nil)
		var named []string
		for _, w := range c.Warnings {
			if w.Resource == nil || w.Resource.Kind != "Upstream" || w.Message == "" {
				t.Errorf("warning %+v, want one naming an Upstream", w)
				continue
			}
			named = append(named, w.Resource.Name)
		}
		if len(named) == 0 || len(c.Upstreams.Warnings()) != len(named) {
			t.Errorf("warnings name %v, want one per balancer budget warning %v", named, c.Upstreams.Warnings())
		}
	})
}
