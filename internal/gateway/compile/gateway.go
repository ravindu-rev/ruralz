// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"cmp"
	"crypto/tls"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/brokermsg"
	"github.com/ravindu-rev/ruralz/internal/clientaddr"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter/header"
	"github.com/ravindu-rev/ruralz/internal/filter/transform/request"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/listener"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/identity"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The schema defaults of the Gateway fields the compiler reads
// (docs/architecture/02-configuration-model.md "Gateway"). Stage G
// materializes them in every Revision; the compiler applies them only to
// a field it finds absent.
const (
	defaultMaxRequestBodyBytes   = 10 << 20
	defaultMaxRequestHeaderBytes = 64 << 10
	defaultMaxResponseBodyBytes  = 10 << 20
	defaultMaxCompositionSteps   = 16
	defaultMaxBufferedBytes      = 512 << 20
	defaultMaxChunkBytes         = 1 << 20
	defaultMaxLongLivedPercent   = 50
	defaultAdminPort             = 9901
	defaultTraceSampling         = 0.01
)

// claimsBytes bounds auth.claims for the CEL cost estimate: auth.jwt
// decodes a token of at most 16 KiB into at most four times that
// (expr.InputCaps.ClaimsBytes).
const claimsBytes = 4 * 16 << 10

// codeSchema is RZ-CFG-005, the code of a Gateway setting validation
// refuses first.
const codeSchema = "RZ-CFG-005"

// limitsOf returns the effective limits of Gateway spec.limits: each
// field, else its schema default, with limits.maxRequestHeaderBytes capped
// at the 256 KiB process ceiling, which the activation reports as
// header_limit_capped (docs/architecture/03-data-plane.md "Listeners and
// protocols"), and limits.maxChunkBytes at the stream share of
// limits.maxBufferedBytes, to which the default is lowered where that
// limit is small, while validation refuses a set value above it
// (docs/architecture/02-configuration-model.md "Gateway").
func limitsOf(gl *v1alpha1.Limits) snapshot.Limits {
	l := snapshot.Limits{
		MaxRequestBodyBytes: defaultMaxRequestBodyBytes, MaxResponseBodyBytes: defaultMaxResponseBodyBytes,
		MaxBufferedBytes: defaultMaxBufferedBytes, MaxCompositionSteps: defaultMaxCompositionSteps,
		MaxRequestHeaderBytes: defaultMaxRequestHeaderBytes,
		MaxChunkBytes:         defaultMaxChunkBytes, MaxLongLivedPercent: defaultMaxLongLivedPercent,
	}
	if gl != nil {
		if v := gl.MaxRequestBodyBytes; v != nil {
			l.MaxRequestBodyBytes = int64(*v)
		}
		if v := gl.MaxResponseBodyBytes; v != nil {
			l.MaxResponseBodyBytes = int64(*v)
		}
		if v := gl.MaxBufferedBytes; v != nil {
			l.MaxBufferedBytes = int64(*v)
		}
		if v := gl.MaxCompositionSteps; v != nil {
			l.MaxCompositionSteps = int(*v)
		}
		if v := gl.MaxRequestHeaderBytes; v != nil {
			l.MaxRequestHeaderBytes = int64(*v)
		}
		if v := gl.MaxChunkBytes; v != nil {
			l.MaxChunkBytes = int64(*v)
		}
		if v := gl.MaxLongLivedPercent; v != nil {
			l.MaxLongLivedPercent = int(*v)
		}
	}
	l.MaxChunkBytes = min(l.MaxChunkBytes, body.StreamShareOf(l.MaxBufferedBytes))
	if l.MaxRequestHeaderBytes > listener.MaxHeaderBytes {
		l.MaxRequestHeaderBytes, l.HeaderLimitCapped = listener.MaxHeaderBytes, true
	}
	return l
}

// prepare compiles what every program and Filter of the snapshot reads:
// the Consumers and Route views, each prepared for CEL once, the input
// caps of the snapshot's CEL Builder and the Builder itself, over the
// previous snapshot's programs.
func (b *build) prepare() {
	b.limits = limitsOf(b.gw.Spec.Limits)
	consumers := identity.CompileBundle(b.b)
	b.consumers, b.tiers = consumers.Map(), consumers.Tiers()
	for _, name := range slices.Sorted(maps.Keys(b.consumers)) {
		b.c.d.CEL.PrepareConsumer(b.consumers[name])
	}
	routes := b.b.Routes()
	b.views = make(map[string]*expr.Route, len(routes))
	caps := expr.InputCaps{
		RequestHeaderBytes: b.limits.MaxRequestHeaderBytes, AddedHeaderBytes: b.addedHeaderBytes(),
		MessageBodyBytes: b.limits.MaxRequestBodyBytes, ClaimsBytes: claimsBytes,
	}
	caps.Routes.Add(nil)
	for _, rt := range routes {
		v := &expr.Route{Name: rt.Metadata.Name, Labels: maps.Clone(rt.Metadata.Labels)}
		b.c.d.CEL.PrepareRoute(v)
		b.views[v.Name] = v
		caps.Routes.Add(v)
	}
	caps.Consumers.Add(nil)
	for _, c := range b.consumers {
		caps.Consumers.Add(c)
	}
	var prev expr.ProgramSet
	if p := b.in.Previous; p != nil {
		prev = p.Programs
	}
	b.builder = b.c.d.CEL.NewBuilder(prev, caps)
	b.shared = &shared{}
	b.carry = carryOverOf(b.in.Previous)
}

// addedHeaderBytes returns the most bytes the client-leg Policies of any
// one Route can add to its request's headers, query and path before an
// expression reads them (expr.InputCaps.AddedHeaderBytes): over the
// Route's effective chain, the request side of each headers Policy
// (header.AddedRequestBytes) and each transform.request Policy
// (request.AddedRequestBytes). It is -1, for no bound, where a Plugin may write
// header fields of that request.
func (b *build) addedHeaderBytes() int64 {
	var most int64
	for _, ch := range b.v.Chains {
		if ch == nil {
			continue
		}
		var sum int64
		for _, e := range distinct(&ch.Client) {
			r := b.byKey[attachKey{policy: e.Policy, scope: e.Scope, phases: e.Phases}]
			if r == nil {
				continue
			}
			if b.writesRequest(r) {
				return -1
			}
			switch cfg := r.res.Config.(type) {
			case *v1alpha1.HeadersConfig:
				sum += header.AddedRequestBytes(cfg)
			case *v1alpha1.TransformRequestConfig:
				sum += request.AddedRequestBytes(cfg)
			}
		}
		most = max(most, sum)
	}
	return most
}

// writesRequest reports whether a, of a client leg, runs a Plugin that may write
// header fields of the client's request.
func (b *build) writesRequest(a *attachment) bool {
	if a.pol.Spec.Type != v1alpha1.PolicyTypePlugin ||
		!a.key.phases.Has(phase.OnRequestHeaders) && !a.key.phases.Has(phase.OnRequestBody) {
		return false
	}
	p, ok := b.b.Plugin(a.pol.Spec.Plugin)
	return ok && slices.Contains(p.Spec.Capabilities, v1alpha1.CapabilityRequestHeadersWrite)
}

// compileGateway compiles the Node-wide settings of the Revision: the
// admin port, trusted proxies, limits, trace sampling, OTLP endpoint,
// access log condition and State Store timeout default.
func (b *build) compileGateway() error {
	sp := &b.gw.Spec
	g := snapshot.Gateway{AdminPort: defaultAdminPort, Limits: b.limits, TraceSampling: defaultTraceSampling, StateStoreTimeout: b.stateTimeout}
	if a := sp.Admin; a != nil && a.Port != nil {
		g.AdminPort = int(*a.Port)
	}
	for _, e := range sp.TrustedProxies {
		p, err := clientaddr.ParsePrefix(e)
		if err != nil {
			path := specPath("trustedProxies").Append(diag.Item(e))
			if err := b.refuse(refusal{res: b.gwRes, path: path, err: errcode.Wrap(codeSchema, err)}); err != nil {
				return err
			}
			continue
		}
		g.TrustedProxies = append(g.TrustedProxies, p)
	}
	slices.SortFunc(g.TrustedProxies, func(x, y netip.Prefix) int {
		return cmp.Or(x.Addr().Compare(y.Addr()), cmp.Compare(x.Bits(), y.Bits()))
	})
	if t := sp.Telemetry; t != nil {
		if t.TraceSampling != nil {
			g.TraceSampling = *t.TraceSampling
		}
		if t.OTLP != nil {
			g.OTLPEndpoint = t.OTLP.Endpoint
		}
		if al := t.AccessLog; al != nil && al.When != "" {
			prg, iss := b.builder.Compile(expr.Site{Place: expr.PlaceAccessLogWhen}, al.When)
			if prg == nil {
				path := specPath("telemetry", "accessLog", "when")
				if err := b.refuse(refusal{res: b.gwRes, path: path, err: celError(iss)}); err != nil {
					return err
				}
			}
			g.AccessLogWhen = prg
		}
	}
	b.gateway = g
	return nil
}

// compileListeners returns the client listeners in name order, an https or
// mqtts listener with its TLS settings: the minimum version, the certificates
// in name order as secret references, and a client certificate request
// when a Route bound to the https listener holds auth.mtls in its effective
// chain, or when that is how the devices of the mqtts listener sign in. With
// http3 an https listener also serves HTTP/3, which its Alt-Svc value
// advertises on http3AdvertisedPort, by default the listener's port. One that
// takes devices gets what it signs them in with (devicesOf).
func (b *build) compileListeners() ([]*snapshot.Listener, error) {
	mtls := map[string]bool{}
	for _, rt := range b.routes {
		for _, p := range rt.Chain.Policies {
			if p.Type == v1alpha1.PolicyTypeAuthMTLS && p.Scope != phase.ScopeUpstream {
				for _, l := range rt.Listeners {
					mtls[l] = true
				}
				break
			}
		}
	}
	out := make([]*snapshot.Listener, 0, len(b.gw.Spec.Listeners))
	for _, l := range b.gw.Spec.Listeners {
		sl := &snapshot.Listener{
			Name: l.Name, Protocol: l.Protocol, Port: int(l.Port), Hostnames: slices.Clone(l.Hostnames),
			Metrics: b.plan.Listener(l.Name),
		}
		if l.ProxyProtocol != nil {
			sl.ProxyProtocol = *l.ProxyProtocol
		}
		certificate := mtls[l.Name]
		if hub.TakesDevices(l.Protocol) {
			m, err := b.devicesOf(&l)
			if err != nil {
				return nil, err
			}
			sl.MQTT, certificate = m, m.SignIn.Policies[0].Type == v1alpha1.PolicyTypeAuthMTLS
		}
		if hub.OverTLS(l.Protocol) && l.TLS != nil {
			t := &snapshot.ListenerTLS{MinVersion: tls.VersionTLS13, RequestClientCert: certificate}
			if v := l.TLS.MinVersion; v != nil && *v == v1alpha1.TLSVersion12 {
				t.MinVersion = tls.VersionTLS12
			}
			for _, c := range l.TLS.Certificates {
				t.Certificates = append(t.Certificates, snapshot.Certificate{
					Name: c.Name, Certificate: secret.RefOf(c.Certificate.SecretRef), PrivateKey: secret.RefOf(c.PrivateKey.SecretRef),
				})
			}
			slices.SortFunc(t.Certificates, func(x, y snapshot.Certificate) int { return cmp.Compare(x.Name, y.Name) })
			sl.TLS = t
			if l.Protocol == v1alpha1.ListenerProtocolHTTPS && l.HTTP3 != nil && *l.HTTP3 {
				port := l.Port
				if l.HTTP3AdvertisedPort != nil {
					port = *l.HTTP3AdvertisedPort
				}
				sl.HTTP3, sl.AltSvc = true, altSvc(port)
			}
		}
		out = append(out, sl)
	}
	slices.SortFunc(out, func(x, y *snapshot.Listener) int { return cmp.Compare(x.Name, y.Name) })
	return out, nil
}

// altSvcMaxAge is how many seconds a client may remember that a listener
// serves HTTP/3 (target) (docs/architecture/03-data-plane.md "Listeners
// and protocols").
const altSvcMaxAge = 3600

// altSvc returns the Alt-Svc field (RFC 7838) that offers HTTP/3 on port.
func altSvc(port int32) []string {
	return []string{fmt.Sprintf(`h3=":%d"; ma=%d`, port, altSvcMaxAge)}
}

// warningsOf returns the activation warnings: one when the Revision
// attaches cache or ai.semantic-cache and a limit Policy type without
// stateStore.cache, so that cache entries share the servers that hold limit
// keys (docs/architecture/11-scalability-and-distributed-state.md "Distributed
// caches"), which no entry does on the memory driver, then the balancer
// budget's warnings, by Upstream.
func (b *build) warningsOf() []Warning {
	var out []Warning
	var types, caches []string
	if b.cachePolicies {
		types, caches = append(types, string(v1alpha1.PolicyTypeCache)), append(caches, "Response Cache")
	}
	if b.semanticPolicies {
		types, caches = append(types, string(v1alpha1.PolicyTypeAISemanticCache)), append(caches, "Semantic Cache")
	}
	if len(types) > 0 && b.limitPolicies && b.sharedStore {
		out = append(out, Warning{
			Resource: b.gwRes.ResourceID(),
			Message: "the Revision attaches " + strings.Join(types, ", ") + " and limit Policies (ratelimit, quota or ai.token-budget) without stateStore.cache: " +
				strings.Join(caches, " and ") + " entries share the State Store that holds limit keys",
		})
	}
	if b.set != nil {
		for _, w := range b.set.Warnings() {
			out = append(out, Warning{Resource: &diag.ResourceID{Kind: string(v1alpha1.KindUpstream), Name: w.Upstream}, Message: w.Message})
		}
	}
	return out
}

// connectionsOf returns the summed circuitBreaker.maxConnections of the
// reached Upstreams, the default 1,024 for one that sets none; for an ai
// Upstream it bounds the connections of each candidate of its models. The
// AIProviders that Policies call themselves come on top. A broker Upstream adds
// nothing: its clients have a few connections each, whatever the load
// (docs/architecture/03-data-plane.md "Bounded resources").
func (b *build) connectionsOf() int {
	n := 0
	if b.ai != nil {
		n = b.ai.calls * accountConnections
	}
	for _, name := range b.upstreams {
		u, ok := b.b.Upstream(name)
		if !ok || brokermsg.IsBroker(u.Spec.Protocol) {
			continue
		}
		c := resilience.DefaultMaxConnections
		if cb := u.Spec.CircuitBreaker; cb != nil && cb.MaxConnections != nil {
			c = int(*cb.MaxConnections)
		}
		if u.Spec.Protocol == v1alpha1.UpstreamProtocolAI {
			c *= len(b.ai.upstreams[name].Targets)
		}
		n += c
	}
	return n
}
