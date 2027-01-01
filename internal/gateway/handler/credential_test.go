// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/apikey"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/jwt"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/jwt/jwks"
	"github.com/ravindu-rev/ruralz/internal/filter/header"
	"github.com/ravindu-rev/ruralz/internal/filter/transform/request"
	"github.com/ravindu-rev/ruralz/internal/gateway/composition"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/discovery/discoverytest"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/forward"
	"github.com/ravindu-rev/ruralz/internal/identity"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockidp"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The credentials an internal request carries, over the real Filters, the
// real Upstream layer and Upstreams on loopback that keep what they get
// (docs/architecture/06-ai-llm-gateway.md "MCP Server"): the Policies of the
// tool's Route judge the caller by them, and no Upstream sees them.

// The fields the caller's credentials are in, and the one the tests' Policies
// name the caller in.
const (
	headerToolKey = "X-Tool-Key"
	headerUser    = "X-User"
)

// callerKey is the caller's API key, 32 base64url characters.
const callerKey = "acme-0123456789abcdefghijklmnopq"

// audience is the audience of the caller's token.
const audience = "https://api.example"

// wire is one request as an Upstream received it.
type wire struct {
	upstream string
	header   http.Header
	// text is all of it: the request line, the header section and the body.
	text string
}

// wires are Upstreams on loopback that keep every request.
type wires struct {
	set *upstream.Set
	mu  sync.Mutex
	got []wire
	// refuse is how many requests get 503 before one gets 200.
	refuse int
}

// newWires starts the Upstreams named and compiles them for the kit's Node.
func newWires(t *testing.T, k *kit, refuse int, names ...string) *wires {
	t.Helper()
	ws := &wires{refuse: refuse}
	var cfgs []upstream.Config
	for _, name := range names {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			text := fmt.Sprintf("%s %s\n%v\n%s", r.Method, r.RequestURI, r.Header, b)
			ws.mu.Lock()
			ws.got = append(ws.got, wire{name, r.Header.Clone(), text})
			refused := ws.refuse > 0
			ws.refuse--
			ws.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if refused {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
			_, _ = io.WriteString(w, `{"from":"`+name+`"}`)
		}))
		t.Cleanup(srv.Close)
		cfgs = append(cfgs, upstream.Config{Upstream: &v1alpha1.Upstream{
			Metadata: v1alpha1.ObjectMeta{Name: name},
			Spec: v1alpha1.UpstreamSpec{
				Protocol: v1alpha1.UpstreamProtocolHTTP, Endpoints: []v1alpha1.Endpoint{{Address: srv.Listener.Addr().String()}},
			},
		}})
	}
	var d net.Dialer
	set, err := upstream.NewManager(upstream.Options{Clock: k.clk, Resolver: discoverytest.NoNames{}, Rand: lowDraws{}, Dial: d.DialContext}).Compile(t.Context(), upstream.Input{Upstreams: cfgs})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = set.Close() })
	set.Activate()
	ws.set = set
	return ws
}

// requests returns what the Upstreams received, in the order of their names.
func (ws *wires) requests() []wire {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	got := slices.Clone(ws.got)
	slices.SortStableFunc(got, func(a, b wire) int { return cmp.Compare(a.upstream, b.upstream) })
	return got
}

// memo is a filter.Shared.
type memo struct {
	mu   sync.Mutex
	vals map[any]any
}

func (m *memo) Get(key any, build func() (any, error)) (any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if v, ok := m.vals[key]; ok {
		return v, nil
	}
	v, err := build()
	if err == nil {
		m.vals[key] = v
	}
	return v, err
}

// policyOf returns the Policy name whose Filter f builds from cfg, with the
// Consumer acme that callerKey is a credential of.
func policyOf(t *testing.T, k *kit, name string, class phase.Class, typ v1alpha1.PolicyType, f filter.Factory, cfg any, scope phase.Scope, ph phase.Phase) *snapshot.Policy {
	t.Helper()
	sum := sha256.Sum256([]byte(callerKey))
	acme := &v1alpha1.Consumer{
		Metadata: v1alpha1.ObjectMeta{Name: "acme"},
		Spec: v1alpha1.ConsumerSpec{Credentials: v1alpha1.Credentials{
			APIKeys: []v1alpha1.APIKey{{Name: "k1", Hash: "sha256:" + hex.EncodeToString(sum[:])}},
		}},
	}
	flt, err := f.Build(t.Context(), filter.BuildEnv{
		Policy:    &v1alpha1.Policy{Metadata: v1alpha1.ObjectMeta{Name: name}, Spec: v1alpha1.PolicySpec{Type: typ}},
		Config:    cfg,
		Scope:     scope,
		Phases:    phase.Of(ph),
		Bundle:    hub.NewBundle([]*hub.Resource{{ID: hub.ID{Kind: v1alpha1.KindConsumer, Name: "acme"}, Object: acme}}),
		Consumers: identity.CompileConsumers([]*v1alpha1.Consumer{acme}).Map(),
		CEL:       celtest.Compiler(t).NewBuilder(nil, expr.InputCaps{}),
		Site:      celtest.At,
		Clock:     k.clk,
		Shared:    &memo{vals: map[any]any{}},
	})
	if err != nil {
		t.Fatalf("Build %s: %v", name, err)
	}
	if c, ok := flt.(filter.Closer); ok {
		t.Cleanup(func() { _ = c.Close() })
	}
	p := handlertest.Policy(name, class, typ, flt, ph)
	p.Scope = scope
	return p
}

// headersPolicy returns a headers Policy of scope that applies ops to requests.
func headersPolicy(t *testing.T, k *kit, scope phase.Scope, ops v1alpha1.HeaderRequestOps) *snapshot.Policy {
	t.Helper()
	ph := phase.OnRequestHeaders
	if scope == phase.ScopeUpstream {
		ph = phase.OnUpstreamRequest
	}
	return policyOf(t, k, "edit", phase.ClassTransform, v1alpha1.PolicyTypeHeaders, header.Factory{}, &v1alpha1.HeadersConfig{Request: &ops}, scope, ph)
}

// literal is the headers entry that writes value into the field
// authorization.
func literal(value string) []v1alpha1.HeaderRequestSet {
	return []v1alpha1.HeaderRequestSet{{Name: "authorization", Value: &value}}
}

// computed is the headers entry that writes the result of src.
func computed(name, src string) []v1alpha1.HeaderRequestSet {
	return []v1alpha1.HeaderRequestSet{{Name: name, ValueExpression: src}}
}

// jwtPolicy returns an auth.jwt Policy that trusts a mock issuer on loopback,
// and a token of the issuer for the user alice.
func jwtPolicy(t *testing.T, k *kit) (p *snapshot.Policy, token string) {
	t.Helper()
	f, cfg, token := issued(t, k.clk)
	return policyOf(t, k, "jwt", phase.ClassAuth, v1alpha1.PolicyTypeAuthJWT, f, cfg, phase.ScopeRoute, phase.OnRequestHeaders), token
}

// issued starts a mock issuer on loopback with the time of clk, and returns a Factory of
// auth.jwt that fetches its keys, the config that trusts it, and a token of it for the
// user alice.
func issued(t *testing.T, clk clock.Clock) (f filter.Factory, cfg *v1alpha1.AuthJWTConfig, token string) {
	t.Helper()
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.Server("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	tlsConf, err := leaf.ServerTLS(nil)
	if err != nil {
		t.Fatal(err)
	}
	idp, err := mockidp.Start(context.Background(), mockidp.Config{TLS: tlsConf, Now: clk.Now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = idp.Close() })
	guard, err := egress.ParseAllow("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	keys := jwks.New(jwks.Options{Guard: guard, TLS: tlsconf.Client(ca.Pool()), Clock: clk})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- keys.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("JWKS manager: %v", err)
		}
	})
	f, err = jwt.NewFactory(keys, nil)
	if err != nil {
		t.Fatal(err)
	}
	token, err = idp.Mint(mockidp.RS256, map[string]any{"aud": audience, "sub": "alice"})
	if err != nil {
		t.Fatal(err)
	}
	cfg = &v1alpha1.AuthJWTConfig{Issuers: []v1alpha1.JWTIssuer{{Issuer: idp.Issuer(), JWKSURL: idp.JWKSURL(), Audiences: []string{audience}}}}
	return f, cfg, token
}

// keyPolicy returns an auth.api-key Policy that reads the key from
// headerToolKey.
func keyPolicy(t *testing.T, k *kit) *snapshot.Policy {
	t.Helper()
	name := headerToolKey
	return policyOf(t, k, "keys", phase.ClassAuth, v1alpha1.PolicyTypeAuthAPIKey, apikey.NewFactory(nil),
		&v1alpha1.AuthAPIKeyConfig{Header: &name}, phase.ScopeRoute, phase.OnRequestHeaders)
}

// TestInternalCredentialsStay checks that no Upstream gets a credential the
// caller of a tool sent (docs/architecture/06-ai-llm-gateway.md "MCP Server"),
// whatever the tool's Route does with it: not from a Route whose auth.jwt
// Policy forwards the token on a client's own request, not from one without an
// auth Policy or whose auth Policy its when skipped, not on a retry, in a step
// of a composition or to a mirror, and not through a Policy of the Upstream.
// The Policies of the Route still judge the caller by it, and a field that one
// of them writes goes out as written, Authorization included.
func TestInternalCredentialsStay(t *testing.T) {
	const orders, audit, shadow = "orders", "audit", "shadow"
	type given struct {
		upstream string
		header   http.Header
	}
	plain := []given{{orders, http.Header{}}}
	tests := []struct {
		name string
		// policies are those of the tool's Route and leg those of its Upstream,
		// for a caller with token.
		policies, leg func(t *testing.T, k *kit, jwt *snapshot.Policy, token string) []*snapshot.Policy
		// refuse has the Upstream answer 503 so often, and composed and mirrored
		// say how the Route forwards.
		refuse             int
		composed, mirrored bool
		// want is what the Upstreams get of the credential fields and X-User.
		want func(token string) []given
	}{
		{
			name: "auth.jwt on the target",
			policies: func(t *testing.T, k *kit, jwt *snapshot.Policy, _ string) []*snapshot.Policy {
				return []*snapshot.Policy{jwt, headersPolicy(t, k, phase.ScopeRoute, v1alpha1.HeaderRequestOps{Set: computed(headerUser, "auth.claims.sub")})}
			},
			want: func(string) []given { return []given{{orders, http.Header{headerUser: {"alice"}}}} },
		},
		{name: "no auth Policy on the target"},
		{
			name: "auth.api-key with a header of its own",
			policies: func(t *testing.T, k *kit, _ *snapshot.Policy, _ string) []*snapshot.Policy {
				return []*snapshot.Policy{keyPolicy(t, k), headersPolicy(t, k, phase.ScopeRoute, v1alpha1.HeaderRequestOps{Set: computed(headerUser, "consumer.name")})}
			},
			want: func(string) []given { return []given{{orders, http.Header{headerUser: {"acme"}}}} },
		},
		{
			name: "auth.api-key that its when skipped",
			policies: func(t *testing.T, k *kit, _ *snapshot.Policy, _ string) []*snapshot.Policy {
				p := keyPolicy(t, k)
				p.When = celtest.Program(t, celtest.At(expr.PlacePolicyWhen), "false")
				open := filterFunc(func(_ context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
					if err := x.SetIdentity(&filter.Identity{Method: filter.MethodAPIKey}); err != nil {
						t.Errorf("SetIdentity: %v", err)
					}
					return filter.Next()
				})
				return []*snapshot.Policy{p, handlertest.Policy("open", phase.ClassAuth, v1alpha1.PolicyTypeAuthAPIKey, open, phase.OnRequestHeaders)}
			},
		},
		{
			name: "a Policy that sets Authorization after auth",
			policies: func(t *testing.T, k *kit, jwt *snapshot.Policy, _ string) []*snapshot.Policy {
				return []*snapshot.Policy{jwt, headersPolicy(t, k, phase.ScopeRoute, v1alpha1.HeaderRequestOps{Set: literal("Bearer upstream")})}
			},
			want: func(string) []given { return []given{{orders, http.Header{headerAuth: {"Bearer upstream"}}}} },
		},
		{
			name: "a Policy that adds an Authorization line",
			policies: func(t *testing.T, k *kit, jwt *snapshot.Policy, _ string) []*snapshot.Policy {
				return []*snapshot.Policy{jwt, headersPolicy(t, k, phase.ScopeRoute, v1alpha1.HeaderRequestOps{Add: literal("Bearer upstream")})}
			},
			want: func(string) []given { return []given{{orders, http.Header{headerAuth: {"Bearer upstream"}}}} },
		},
		{
			name: "a transform that writes Authorization",
			policies: func(t *testing.T, k *kit, _ *snapshot.Policy, _ string) []*snapshot.Policy {
				cfg := &v1alpha1.TransformRequestConfig{Set: []v1alpha1.TransformRequestSet{{
					Target: v1alpha1.TransformRequestTargetHeader, Name: "authorization", ValueExpression: `"Bearer " + request.method`,
				}}}
				return []*snapshot.Policy{policyOf(t, k, "edit", phase.ClassTransform, v1alpha1.PolicyTypeTransformRequest, request.Factory{}, cfg, phase.ScopeRoute, phase.OnRequestBody)}
			},
			want: func(string) []given { return []given{{orders, http.Header{headerAuth: {"Bearer GET"}}}} },
		},
		{
			name: "a Policy whose own credential the caller has too",
			policies: func(t *testing.T, k *kit, _ *snapshot.Policy, token string) []*snapshot.Policy {
				return []*snapshot.Policy{headersPolicy(t, k, phase.ScopeRoute, v1alpha1.HeaderRequestOps{Set: literal("Bearer " + token)})}
			},
			want: func(token string) []given {
				return []given{{orders, http.Header{headerAuth: {"Bearer " + token}}}}
			},
		},
		{
			name: "a Policy of the Upstream that writes Authorization",
			leg: func(t *testing.T, k *kit, _ *snapshot.Policy, _ string) []*snapshot.Policy {
				return []*snapshot.Policy{headersPolicy(t, k, phase.ScopeUpstream, v1alpha1.HeaderRequestOps{Set: literal("Bearer upstream")})}
			},
			want: func(string) []given { return []given{{orders, http.Header{headerAuth: {"Bearer upstream"}}}} },
		},
		{
			name: "a Policy of the Upstream that reads the credential",
			leg: func(t *testing.T, k *kit, _ *snapshot.Policy, _ string) []*snapshot.Policy {
				return []*snapshot.Policy{headersPolicy(t, k, phase.ScopeUpstream, v1alpha1.HeaderRequestOps{
					Set: computed(headerUser, `"authorization" in request.headers || "x-tool-key" in request.headers ? "seen" : "none"`),
				})}
			},
			want: func(string) []given { return []given{{orders, http.Header{headerUser: {"none"}}}} },
		},
		{
			name: "a composition target", composed: true,
			want: func(string) []given { return []given{{audit, http.Header{}}, {orders, http.Header{}}} },
		},
		{
			name: "a retry", refuse: 1,
			want: func(string) []given { return []given{{orders, http.Header{}}, {orders, http.Header{}}} },
		},
		{
			name: "a mirror", mirrored: true,
			want: func(string) []given { return []given{{orders, http.Header{}}, {shadow, http.Header{}}} },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t, func(o *kitOptions) { o.mirrors = tt.mirrored })
			ws := newWires(t, k, tt.refuse, orders, audit, shadow)
			jwt, token := jwtPolicy(t, k)
			var fwd snapshot.Forwarder
			if tt.composed {
				fwd = composedOver(t, k, ws.set, orders, audit)
			} else {
				f, err := forward.New("orders", []v1alpha1.RouteUpstream{{Name: orders}}, ws.set, lowDraws{})
				if err != nil {
					t.Fatal(err)
				}
				fwd = f
			}
			var policies, leg []*snapshot.Policy
			if tt.policies != nil {
				policies = tt.policies(t, k, jwt, token)
			}
			if tt.leg != nil {
				leg = tt.leg(t, k, jwt, token)
			}
			d := &dispatcher{reqs: []filter.InternalRequest{get("orders", "/orders")}}
			tool := toolRoute("orders", "/orders", fwd, policies...)
			tool.Legs = map[string][]*snapshot.Policy{orders: leg}
			if tt.mirrored {
				tool.Mirrors = []*snapshot.Mirror{routeMirror(k, "orders")}
			}
			snap := k.publish(handlertest.Spec{MirrorLegs: ws.set, Routes: []handlertest.Route{
				callerRoute(d, map[string][]string{"orders": {headerAuth, headerToolKey}}), tool,
			}})
			r := mcpCall(t.Context())
			r.Header[headerAuth], r.Header[headerToolKey] = []string{"Bearer " + token}, []string{callerKey}
			k.do(r)
			if resp := d.one(t); resp.Status != http.StatusOK {
				t.Fatalf("the tool's Route answered %d %s %q, want 200", resp.Status, resp.Code, resp.Body)
			}
			waitUntil(t, "the end of every leg", func() bool { return pins(snap) == 0 })

			want := plain
			if tt.want != nil {
				want = tt.want(token)
			}
			got := ws.requests()
			if len(got) != len(want) {
				t.Fatalf("the Upstreams got %d requests, want %d", len(got), len(want))
			}
			for i, w := range want {
				if got[i].upstream != w.upstream {
					t.Fatalf("request %d went to %s, want %s", i, got[i].upstream, w.upstream)
				}
				h := http.Header{}
				for _, name := range []string{headerAuth, headerToolKey, headerUser} {
					if vs, ok := got[i].header[name]; ok {
						h[name] = vs
					}
				}
				if !maps.EqualFunc(h, w.header, slices.Equal) {
					t.Errorf("%s got %v of the caller's Authorization and X-Tool-Key and of X-User, want %v", w.upstream, h, w.header)
				}
				for _, secret := range []string{token, callerKey} {
					if !strings.Contains(fmt.Sprint(w.header), secret) && strings.Contains(got[i].text, secret) {
						t.Errorf("%s got a credential of the caller:\n%s", w.upstream, got[i].text)
					}
				}
			}
		})
	}
}

// composedOver compiles an aggregate composition with a step to each of the
// Upstreams of set named.
func composedOver(t *testing.T, k *kit, set *upstream.Set, names ...string) snapshot.Forwarder {
	t.Helper()
	c := &v1alpha1.Composition{Mode: v1alpha1.CompositionModeAggregate}
	for _, name := range names {
		c.Steps = append(c.Steps, v1alpha1.CompositionStep{Name: name, Upstream: name, Path: "/" + name, Group: name})
	}
	e := composition.New(composition.Deps{Clock: k.clk, Budget: k.budget, Units: k.units, Decoder: celtest.Compiler(t)})
	comp, err := e.Compile(composition.Input{
		Route: "orders", Composition: c,
		Upstream: func(name string) (composition.Leg, bool) {
			u, ok := set.Upstream(name)
			return u, ok
		},
		Builder: celtest.Compiler(t).NewBuilder(nil, expr.InputCaps{}),
		Limits:  handlertest.DefaultLimits(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return comp
}

// TestClientCredentialForwards is the other side of TestInternalCredentialsStay:
// the same Route, called by the client itself, forwards the token auth.jwt
// verified, as docs/architecture/08-security-and-identity.md "Trade-offs"
// has it, so what the Upstreams of that test do not get is what they would have
// kept.
func TestClientCredentialForwards(t *testing.T) {
	k := newKit(t)
	ws := newWires(t, k, 0, "orders")
	jwt, token := jwtPolicy(t, k)
	fwd, err := forward.New("orders", []v1alpha1.RouteUpstream{{Name: "orders"}}, ws.set, lowDraws{})
	if err != nil {
		t.Fatal(err)
	}
	k.publish(handlertest.Spec{Routes: []handlertest.Route{toolRoute("orders", "/orders", fwd, jwt)}})
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/orders", nil)
	r.Host = toolHost
	r.Header[headerAuth] = []string{"Bearer " + token}
	if res := k.do(r); res.Code != http.StatusOK {
		t.Fatalf("status = %d %s, want 200", res.Code, res.Body.String())
	}
	if got := ws.requests(); len(got) != 1 || got[0].header.Get(headerAuth) != "Bearer "+token {
		t.Errorf("the Upstream got %+v, want the client's token", got)
	}
}

// TestInternalCredentialsUnseen checks that nothing the Node writes for an
// internal request holds a credential of the caller: no access record, span,
// process log or /tap event, no error the Filter gets and no response, of a
// Route that lets the caller in, that refuses its credential, that faults and
// whose Upstream fails.
func TestInternalCredentialsUnseen(t *testing.T) {
	const badToken = "eyJhbGciOiJub25lIn0.c2VjcmV0LWNhbmFyeQ.eA" //nolint:gosec // G101: a made-up token
	k := newKit(t)
	ws := newWires(t, k, 0, "orders")
	jwt, token := jwtPolicy(t, k)
	fwd, err := forward.New("orders", []v1alpha1.RouteUpstream{{Name: "orders"}}, ws.set, lowDraws{})
	if err != nil {
		t.Fatal(err)
	}
	fault := filterFunc(func(context.Context, phase.Phase, filter.Exchange) filter.Result { panic("fault") })
	down := handlertest.ForwardFunc(func(context.Context, *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		return nil, context.DeadlineExceeded
	})
	d := &dispatcher{reqs: []filter.InternalRequest{get("in", "/in"), get("keys", "/keys"), get("fault", "/fault"), get("down", "/down"), get("none", "/none")}}
	targets := map[string][]string{}
	for _, name := range []string{"in", "keys", "fault", "down"} {
		targets[name] = []string{headerAuth, headerToolKey}
	}
	k.publish(handlertest.Spec{TraceSampling: 1, Routes: []handlertest.Route{
		callerRoute(d, targets),
		toolRoute("in", "/in", fwd, jwt),
		toolRoute("keys", "/keys", fwd, keyPolicy(t, k)),
		toolRoute("fault", "/fault", fwd, handlertest.Policy("fault", phase.ClassTransform, "", fault, phase.OnRequestHeaders)),
		toolRoute("down", "/down", down),
	}})
	for _, sent := range []string{token, badToken} {
		w := subscribe(t, k)
		r := mcpCall(t.Context())
		r.Header[headerAuth], r.Header[headerToolKey] = []string{"Bearer " + sent}, []string{callerKey + "x"}
		d.resps, d.errs = nil, nil
		k.do(r)
		waitUntil(t, "an event of each request that ran", func() bool { return strings.Count(w.String(), "\n") >= len(d.reqs) })
		var all strings.Builder
		_, _ = fmt.Fprintf(&all, "/tap: %s\nerrors: %v\n", w.String(), d.errs)
		for _, resp := range d.resps {
			if resp != nil {
				_, _ = fmt.Fprintf(&all, "response: %d %s %v %s\n", resp.Status, resp.Code, resp.Header, resp.Body)
			}
		}
		for _, rec := range k.alog.Records() {
			_, _ = fmt.Fprintf(&all, "record: %+v\n", rec)
		}
		for _, s := range k.tracer.Spans("") {
			_, _ = fmt.Fprintf(&all, "span: %s %+v %v %v %s\n", s.Name, s.Server, s.Attrs, s.Events, s.Code)
		}
		k.logs.mu.Lock()
		_, _ = fmt.Fprintf(&all, "logs: %q\n", k.logs.recs)
		k.logs.mu.Unlock()
		for _, secret := range []string{sent, callerKey} {
			if strings.Contains(all.String(), secret) {
				t.Errorf("the credential %q is in what the Node wrote:\n%s", secret, all.String())
			}
		}
		if n := len(d.resps); n != len(d.reqs) {
			t.Errorf("internal requests = %d, want %d", n, len(d.reqs))
		}
	}
}

// TestUntouched covers which values of a credential field are still the
// caller's after the Policies of the tool's Route.
func TestUntouched(t *testing.T) {
	came := slices.Clip([]string{"a", "b"})
	tests := []struct {
		name string
		now  []string
		want int
	}{
		{"as it came", came, 2},
		{"removed", nil, 0},
		{"added to", append(came, "c"), 2},
		{"added to twice", append(append(came, "c"), "d"), 2},
		{"set", []string{"c"}, 0},
		{"set to as many others", []string{"c", "d"}, 0},
		{"set to more others", []string{"c", "d", "e"}, 0},
		{"set to the same", []string{"a", "b"}, 0},
	}
	for _, tt := range tests {
		if got := untouched(tt.now, came); got != tt.want {
			t.Errorf("%s: untouched(%q, %q) = %d, want %d", tt.name, tt.now, came, got, tt.want)
		}
	}
	if got := untouched([]string{"a"}, nil); got != 0 {
		t.Errorf("untouched of a field that came empty = %d, want 0", got)
	}
}
