// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/rollout"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/problem"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// toolHost is the host of the Routes the internal requests of these tests are
// for.
const toolHost = "api.example"

// callerPolicy names the Policy that makes the internal requests.
const callerPolicy = "tools"

// dispatcher is a Filter that makes reqs as internal requests, one after the
// other, in the first Phase it runs in, keeps what each of them returned and
// answers 200 "done".
type dispatcher struct {
	reqs  []filter.InternalRequest
	resps []*filter.InternalResponse
	errs  []error
}

func (d *dispatcher) Handle(ctx context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
	for i := range d.reqs {
		r, err := x.Internal(ctx, &d.reqs[i])
		d.resps, d.errs = append(d.resps, r), append(d.errs, err)
	}
	return filter.Reply(&filter.Response{Status: http.StatusOK, Body: []byte("done")})
}

// one returns the response of the only internal request, failing the test when
// there is none.
func (d *dispatcher) one(t *testing.T) *filter.InternalResponse {
	t.Helper()
	if len(d.resps) != 1 || d.errs[0] != nil {
		t.Fatalf("internal requests = %d with errors %v, want one response", len(d.resps), d.errs)
	}
	return d.resps[0]
}

// get returns the internal request GET path for the Route named route.
func get(route, path string) filter.InternalRequest {
	return filter.InternalRequest{Route: route, Method: http.MethodGet, Host: toolHost, Path: path}
}

// callerRoute returns the Route mcp, on /mcp: its Policies are ps and then one
// that runs f in onRequestBody, whose internal requests may be for targets,
// each with the header fields that authenticate a client there.
func callerRoute(f filter.Filter, targets map[string][]string, ps ...*snapshot.Policy) handlertest.Route {
	in := &snapshot.Internal{Targets: targets}
	for _, fields := range targets {
		in.Keep = append(in.Keep, fields...)
	}
	slices.Sort(in.Keep)
	in.Keep = slices.Compact(in.Keep)
	return handlertest.Route{
		Name: "mcp", Match: exact("/mcp"), Internal: in, Body: snapshot.BodyNeeds{RequestGate: true},
		Policies: append(ps, handlertest.Policy(callerPolicy, phase.ClassTransform, v1alpha1.PolicyTypeAIMCP, f, phase.OnRequestBody)),
	}
}

// exact matches path alone.
func exact(path string) *v1alpha1.RouteMatch {
	return &v1alpha1.RouteMatch{Path: &v1alpha1.PathMatch{Exact: path}}
}

// toolRoute returns the Route named name that serves path of toolHost.
func toolRoute(name, path string, f snapshot.Forwarder, ps ...*snapshot.Policy) handlertest.Route {
	m := exact(path)
	if strings.Contains(path, "{") {
		m = &v1alpha1.RouteMatch{Path: &v1alpha1.PathMatch{Template: path}}
	}
	m.Hosts = []string{toolHost}
	return handlertest.Route{Name: name, Match: m, Forward: f, Policies: ps}
}

// anyone are the targets of a Route whose internal requests are for route,
// which reads no credential but Authorization.
func anyone(route string) map[string][]string {
	return map[string][]string{route: {headerAuth}}
}

// headerAuth is the field of the bearer and basic credentials.
const headerAuth = "Authorization"

// mcpCall is a client's POST of a tool call to the Route mcp.
func mcpCall(ctx context.Context) *http.Request {
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", strings.NewReader("{}"))
	r.Host = "gw.example"
	r.Header.Set("Content-Type", "application/json")
	return r
}

// call serves mcpCall, whose answer must be the dispatcher's.
func (k *kit) call() {
	k.t.Helper()
	if res := k.do(mcpCall(k.t.Context())); res.Code != http.StatusOK || res.Body.String() != "done" {
		k.t.Fatalf("the client got %d %q, want the Filter's 200 done", res.Code, res.Body.String())
	}
}

// idle checks that nothing of the finished requests is held any more.
func (k *kit) idle(s *snapshot.Snapshot) {
	k.t.Helper()
	if p, u, b := pins(s), k.units.InUse(), k.budget.Used(); p != 0 || u != 0 || b != 0 {
		k.t.Errorf("pins %d, in-flight units %d, buffered bytes %d after the request, want none", p, u, b)
	}
}

// problemOf decodes the problem document of an internal response, which must
// have status and code.
func problemOf(t *testing.T, r *filter.InternalResponse, status int, code string) problem.Document {
	t.Helper()
	if r.Status != status || r.Code != code || r.Header.Get("Content-Type") != problem.ContentType {
		t.Fatalf("internal response = %d %s %q (%s), want %d %s as a problem document", r.Status, r.Code, r.Body, r.Header.Get("Content-Type"), status, code)
	}
	d, err := problem.Decode(r.Body)
	if err != nil || d.Code != code || d.Status != status {
		t.Fatalf("problem = %+v (%v), want %d %s", d, err, status, code)
	}
	return d
}

// TestInternalRequest checks a request a Filter makes for its client, on HTTP/1.1
// and on HTTP/2 (docs/architecture/03-data-plane.md "Internal requests"): the
// Route it is for gets the method, host, path, query and content it was given,
// on the client's listener and from the client's address, by nobody the Route
// of the Filter authenticated, and runs its whole Filter Chain; the Filter
// gets the whole response. Each of the two requests has an in-flight unit, an
// access record, its metrics and a server span of its own, the internal one's
// under the client's request in the same trace.
func TestInternalRequest(t *testing.T) {
	type seen struct {
		id, method, scheme, host, path, query, listener, route, source, body string
		known                                                                bool
	}
	for _, version := range []int{1, 2} {
		t.Run(protoLabel(map[int]int{1: emit.ProtoHTTP1, 2: emit.ProtoHTTP2}[version]), func(t *testing.T) {
			k := newKit(t)
			var (
				got    seen
				rcv    filter.Received
				phases []string
				units  int64
				out    snapshot.Outbound
			)
			look := filterFunc(func(ctx context.Context, p phase.Phase, x filter.Exchange) filter.Result {
				phases = append(phases, p.String())
				if p == phase.OnRequestBody {
					b, err := x.Message().Body(ctx)
					if err != nil {
						t.Errorf("Body: %v", err)
					}
					got = seen{
						x.RequestID(), x.Method(), x.Scheme(), x.Host(), x.Path(), x.Message().RawQuery(), x.Listener(),
						x.Route().Name, x.Source().IP.String(), string(b), x.Identity() != nil,
					}
					rcv = x.Received()
				}
				return filter.Next()
			})
			login := filterFunc(func(_ context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
				if err := x.SetIdentity(&filter.Identity{Method: filter.MethodAPIKey, Consumer: &expr.Consumer{Name: "alice"}}); err != nil {
					t.Errorf("SetIdentity: %v", err)
				}
				return filter.Next()
			})
			forward := handlertest.ForwardFunc(func(_ context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
				out, units = *o, k.units.InUse()
				u := textResp(http.StatusCreated, "created")
				u.Header.Set("X-Up", "1")
				return u, nil
			})
			d := &dispatcher{reqs: []filter.InternalRequest{{
				Route: "orders", Method: http.MethodPut, Host: toolHost, Path: "/orders/a%2Fb", RawQuery: "x=1&x=2",
				ContentType: "application/json", Body: []byte(`{"n":1}`),
			}}}
			tool := toolRoute("orders", "/orders/{id}", forward,
				handlertest.Policy("look", phase.ClassTransform, "", look, phase.OnRequestHeaders, phase.OnRequestBody, phase.OnRoute, phase.OnResponse, phase.OnLog))
			tool.Body.RequestGate = true
			snap := k.publish(handlertest.Spec{TraceSampling: 1, Routes: []handlertest.Route{
				callerRoute(d, anyone("orders"), handlertest.Policy("keys", phase.ClassAuth, v1alpha1.PolicyTypeAuthAPIKey, login, phase.OnRequestHeaders)),
				tool,
			}})
			r := mcpCall(t.Context())
			r.ProtoMajor, r.ProtoMinor = version, 2-version
			r.Host = "gw.example:8443"
			if res := k.do(r); res.Code != http.StatusOK || res.Body.String() != "done" {
				t.Fatalf("the client got %d %q, want the Filter's 200 done", res.Code, res.Body.String())
			}

			resp := d.one(t)
			if resp.Status != http.StatusCreated || resp.Code != "" || string(resp.Body) != "created" || resp.Header.Get("X-Up") != "1" {
				t.Errorf("response = %d %q %q %v, want the Upstream's 201 created with X-Up", resp.Status, resp.Code, resp.Body, resp.Header)
			}
			recs := k.alog.Records()
			if len(recs) != 2 {
				t.Fatalf("access records = %d, want one of each request", len(recs))
			}
			in, client := recs[0], recs[1]
			want := seen{
				k.requestID(client), http.MethodPut, "http", toolHost, "/orders/a%2Fb", "x=1&x=2", handlertest.ListenerName, "orders", "192.0.2.10", `{"n":1}`, false,
			}
			if got != want {
				t.Errorf("the Route got %+v, want %+v", got, want)
			}
			by := map[int]string{1: "HTTP/1.1", 2: "HTTP/2"}[version]
			if w := (filter.Received{Authority: toolHost + ":8443", RawQuery: "x=1&x=2", ContentLength: 7, Version: by, Internal: true}); !reflect.DeepEqual(rcv, w) {
				t.Errorf("Received = %+v, want %+v, on the port of the client's request and by its version", rcv, w)
			}
			if all := []string{"onRequestHeaders", "onRequestBody", "onRoute", "onResponse", "onLog"}; !slices.Equal(phases, all) {
				t.Errorf("Phases of the Route's chain = %v, want %v", phases, all)
			}
			if units != 2 {
				t.Errorf("in-flight units while the Route forwards = %d, want one of each request", units)
			}
			if out.Via != map[int]string{1: "1.1 ruralz", 2: "2 ruralz"}[version] || out.Hints != nil || !out.Readable {
				t.Errorf("Outbound = Via %q, hints %v, readable %t; want the client hop's Via, no 103 relay and a response the Node can read", out.Via, out.Hints, out.Readable)
			}
			if in.Route != "orders" || in.Status != http.StatusCreated || in.Consumer != "" || in.RequestBytes != 7 || in.ResponseBytes != 7 || in.ClientAddress != "192.0.2.10" {
				t.Errorf("record of the internal request = %+v, want orders 201 for nobody, 7 bytes each way, from 192.0.2.10", in)
			}
			if client.Route != "mcp" || client.Status != http.StatusOK || client.Consumer != "alice" || client.ShortCircuitPolicy != callerPolicy {
				t.Errorf("record of the client's request = %+v, want mcp 200 for alice by the Policy tools", client)
			}
			if in.TraceID != client.TraceID || in.SpanID == client.SpanID || !in.Sampled {
				t.Errorf("records = trace %x span %x sampled %t beside trace %x span %x, want one sampled trace and two spans", in.TraceID, in.SpanID, in.Sampled, client.TraceID, client.SpanID)
			}
			spans := k.tracer.Spans("server")
			if len(spans) != 2 || spans[1].Parent != spans[0].ID || spans[1].ID != in.SpanID || spans[1].Attr(catalog.AttrRoute) != "orders" {
				t.Fatalf("server spans = %+v, want the internal request's under the client's", spans)
			}
			if ended, status, _ := spans[1].Done(); !ended || status != http.StatusCreated {
				t.Errorf("span of the internal request = ended %t with %d, want 201", ended, status)
			}
			if s := k.plan.RouteHandles("orders").Requests.Statuses(); !slices.Equal(s, []int{http.StatusCreated}) {
				t.Errorf("requests of the Route orders = %v, want [201]", s)
			}
			if s := k.plan.RouteHandles("mcp").Requests.Statuses(); !slices.Equal(s, []int{http.StatusOK}) {
				t.Errorf("requests of the Route mcp = %v, want [200]", s)
			}
			proto := protoIndex(r)
			events := []handlertest.ListenerRequest{
				{Protocol: proto, Status: http.StatusCreated, Origin: emit.OriginUpstream},
				{Protocol: proto, Status: http.StatusOK, Origin: emit.OriginNode},
			}
			lh := k.plan.ListenerHandles(handlertest.ListenerName)
			if ev := lh.Requests.Events(); !slices.Equal(ev, events) || lh.Active.Value() != 0 {
				t.Errorf("listener requests = %+v with %d active, want %+v and none", ev, lh.Active.Value(), events)
			}
			k.idle(snap)
		})
	}
}

// TestPortOf checks what an internal request takes from the authority of the
// client's request: a port, and nothing that is none.
func TestPortOf(t *testing.T) {
	for authority, want := range map[string]string{
		"gw.example":         "",
		"gw.example:8443":    ":8443",
		"gw.example:443":     ":443",
		"192.0.2.1:8080":     ":8080",
		"[2001:db8::1]:8443": ":8443",
		"[2001:db8::1]":      "",
		"2001:db8::1":        "",
		"gw.example:":        "",
		"gw.example:0":       "",
		"gw.example:65536":   "",
		"gw.example:+80":     "",
		"gw.example:80@x":    "",
		"gw.example:http":    "",
		"":                   "",
	} {
		if got := portOf(authority); got != want {
			t.Errorf("portOf(%q) = %q, want %q", authority, got, want)
		}
	}
}

// TestInternalRequestFields checks which header fields of the client's request
// cross into an internal one (docs/architecture/06-ai-llm-gateway.md "MCP
// Server"): the credentials the Route it is for reads, as the client sent them
// although a Policy before took them out of the request, and the client
// address and the client's scheme where a trusted proxy named them, as that
// proxy sent them too. Nothing else crosses, whatever the client sent, and the
// trace context is the Node's own.
func TestInternalRequestFields(t *testing.T) {
	const apiKey = "X-Api-Key" //nolint:gosec // G101: the name of a field, not a credential.
	keys := []string{headerAuth, apiKey}
	json := http.Header{"Content-Type": {"application/json"}, "Content-Length": {"2"}}
	tests := []struct {
		name string
		// takes are the fields the Route reads a credential from, and client
		// those of the client's request.
		takes  []string
		client http.Header
		// trusted makes the client's peer a trusted proxy.
		trusted bool
		// content gives the internal request a body.
		content bool
		want    http.Header
	}{
		{name: "no field"},
		{
			name: "the credentials the Route reads", takes: keys,
			client: http.Header{headerAuth: {"Bearer t"}, apiKey: {"k"}},
			want:   http.Header{headerAuth: {"Bearer t"}, apiKey: {"k"}},
		},
		{
			name: "no credential of another Route", takes: []string{headerAuth},
			client: http.Header{headerAuth: {"Bearer t"}, apiKey: {"k"}},
			want:   http.Header{headerAuth: {"Bearer t"}},
		},
		{
			name: "every line of a repeated credential", takes: keys,
			client: http.Header{headerAuth: {"Bearer a", "Bearer b"}},
			want:   http.Header{headerAuth: {"Bearer a", "Bearer b"}},
		},
		{
			name: "no credential the client's Connection names", takes: keys,
			client: http.Header{"Connection": {"X-Api-Key"}, headerAuth: {"Bearer t"}, apiKey: {"k"}},
			want:   http.Header{headerAuth: {"Bearer t"}},
		},
		{
			name: "no other field", takes: keys,
			client: http.Header{
				"Cookie": {"session=1"}, "Origin": {"https://app.example"}, "Referer": {"https://app.example/"},
				"Proxy-Authorization": {"Basic x"}, "X-Consumer": {"root"}, "X-Forwarded-User": {"root"},
				"Range": {"bytes=0-1"}, "If-None-Match": {`"1"`}, "If-Match": {`"2"`}, "Expect": {"100-continue"},
				"Accept": {"text/event-stream"}, "Accept-Encoding": {"gzip"}, "Cache-Control": {"no-cache"}, "User-Agent": {"client/1"},
				"X-Http-Method-Override": {"DELETE"}, "X-Original-Url": {"/admin"}, "Te": {"trailers"}, "Upgrade": {"h2c"},
				"Mcp-Method": {"tools/call"}, "Mcp-Session-Id": {"1"}, "Baggage": {"a=b"}, "Tracestate": {"v=1"},
			},
		},
		{
			name: "no forwarding field of a peer that is no trusted proxy",
			client: http.Header{
				"X-Forwarded-For": {"203.0.113.9"}, "X-Forwarded-Host": {"admin.example"}, "X-Forwarded-Proto": {"https"}, "Forwarded": {"for=203.0.113.9"},
			},
		},
		{
			name: "the client and the scheme a trusted proxy names, alone", trusted: true,
			client: http.Header{"X-Forwarded-For": {"198.51.100.7, 203.0.113.9"}, "X-Forwarded-Host": {"admin.example"}, "X-Forwarded-Proto": {"https"}},
			want:   http.Header{"X-Forwarded-For": {"203.0.113.9"}, "X-Forwarded-Proto": {"https"}},
		},
		{
			name: "the scheme of the first of two proxies", trusted: true,
			client: http.Header{"X-Forwarded-For": {"203.0.113.9, 192.0.2.77"}, "X-Forwarded-Proto": {"https, http"}},
			want:   http.Header{"X-Forwarded-For": {"203.0.113.9"}, "X-Forwarded-Proto": {"https"}},
		},
		{
			name: "what a trusted proxy says in Forwarded", trusted: true,
			client: http.Header{"Forwarded": {"for=203.0.113.9;proto=https;host=admin.example"}},
			want:   http.Header{"X-Forwarded-For": {"203.0.113.9"}, "X-Forwarded-Proto": {"https"}},
		},
		{
			name: "no scheme that is neither http nor https", trusted: true,
			client: http.Header{"X-Forwarded-For": {"203.0.113.9"}, "X-Forwarded-Proto": {"gopher"}},
			want:   http.Header{"X-Forwarded-For": {"203.0.113.9"}},
		},
		{
			name: "no scheme the client's Connection names", trusted: true,
			client: http.Header{"Connection": {"X-Forwarded-Proto"}, "X-Forwarded-For": {"203.0.113.9"}, "X-Forwarded-Proto": {"https"}},
			want:   http.Header{"X-Forwarded-For": {"203.0.113.9"}},
		},
		{name: "a trusted proxy that names nobody", trusted: true},
		{name: "the fields of its content", content: true, want: json},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			var (
				got    http.Header
				source string
			)
			forward := handlertest.ForwardFunc(func(_ context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
				got, source = o.X.Header().Clone(), o.X.Source().IP.String()
				return textResp(http.StatusOK, ""), nil
			})
			strip := filterFunc(func(_ context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
				for _, f := range append([]string{headerForwardedProto, "Forwarded"}, keys...) {
					x.Message().Header().Del(f)
				}
				return filter.Next()
			})
			q := get("orders", "/orders")
			if tt.content {
				q.Method, q.ContentType, q.Body = http.MethodPost, "application/json", []byte("{}")
			}
			d := &dispatcher{reqs: []filter.InternalRequest{q}}
			spec := handlertest.Spec{Routes: []handlertest.Route{
				callerRoute(d, map[string][]string{"orders": tt.takes, "other": keys},
					handlertest.Policy("auth", phase.ClassAuth, v1alpha1.PolicyTypeAuthAPIKey, strip, phase.OnRequestHeaders)),
				toolRoute("orders", "/orders", forward),
			}}
			client := "192.0.2.10"
			if tt.trusted {
				spec.TrustedProxies = mustPrefixes(t, "192.0.2.0/24")
				if tt.want != nil {
					client = "203.0.113.9"
				}
			}
			k.publish(spec)
			r := mcpCall(t.Context())
			maps.Copy(r.Header, tt.client)
			if res := k.do(r); res.Code != http.StatusOK {
				t.Fatalf("the client got %d %q, want 200", res.Code, res.Body.String())
			}
			spans := k.tracer.Spans("server")
			if len(spans) != 2 {
				t.Fatalf("server spans = %d, want 2", len(spans))
			}
			want := maps.Clone(tt.want)
			if want == nil {
				want = http.Header{}
			}
			var dec emit.Decision
			dec.TraceID, dec.ServerSpanID = k.alog.Records()[1].TraceID, spans[0].ID
			k.tracer.Inject(t.Context(), &dec, want)
			if !maps.EqualFunc(got, want, slices.Equal) {
				t.Errorf("the Route got the fields %v, want %v", got, want)
			}
			if source != client {
				t.Errorf("source of the internal request = %s, want %s", source, client)
			}
		})
	}
}

// TestInternalRequestTLS checks that an internal request has the TLS state of
// its client's connection, so auth.mtls of the Route it is for verifies the
// certificate the client presented there, and the scheme that goes with it.
func TestInternalRequestTLS(t *testing.T) {
	k := newKit(t)
	k.conn.CertRequested = true
	var (
		got    filter.ConnTLS
		scheme string
	)
	look := filterFunc(func(_ context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
		got, scheme = *x.TLS(), x.Scheme()
		return filter.Next()
	})
	d := &dispatcher{reqs: []filter.InternalRequest{get("orders", "/orders")}}
	k.publish(handlertest.Spec{Routes: []handlertest.Route{
		callerRoute(d, anyone("orders")),
		toolRoute("orders", "/orders", ok(), handlertest.Policy("mtls", phase.ClassAuth, v1alpha1.PolicyTypeAuthMTLS, look, phase.OnRequestHeaders)),
	}})
	r := mcpCall(t.Context())
	r.TLS = &tls.ConnectionState{Version: tls.VersionTLS13, PeerCertificates: []*x509.Certificate{{Raw: []byte("leaf")}}}
	k.do(r)
	d.one(t)
	if got.State != r.TLS || !got.ClientCertRequested || got.Cache != k.conn.Cache() || scheme != "https" {
		t.Errorf("TLS of the internal request = %+v over %s, want the client connection's", got, scheme)
	}
}

// TestInternalRequestKeepsNoCredential checks that the credential one client
// sent and the scheme it used never reach an internal request made for another,
// whatever request state the Node reuses.
func TestInternalRequestKeepsNoCredential(t *testing.T) {
	k := newKit(t)
	var got []string
	forward := handlertest.ForwardFunc(func(_ context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		got = append(got, o.X.Header().Get(headerAuth)+o.X.Header().Get(headerForwardedProto))
		return textResp(http.StatusOK, ""), nil
	})
	k.publish(handlertest.Spec{TrustedProxies: mustPrefixes(t, "192.0.2.0/24"), Routes: []handlertest.Route{
		callerRoute(&dispatcher{reqs: []filter.InternalRequest{get("orders", "/orders")}}, anyone("orders")),
		toolRoute("orders", "/orders", forward),
	}})
	var want []string
	for _, token := range []string{"Bearer alice", "", "Bearer bob", ""} {
		r := mcpCall(t.Context())
		if token != "" {
			r.Header.Set(headerAuth, token)
			r.Header.Set(headerForwardedProto, "https")
			token += "https"
		}
		k.do(r)
		want = append(want, token)
	}
	if !slices.Equal(got, want) {
		t.Errorf("credentials and schemes of the internal requests = %q, want each client's own %q", got, want)
	}
}

// TestInternalRequestRefused checks the requests the Node answers itself
// before a Route's chain runs, as it does a client's: one the Router gives to
// another Route than the one it is for, although that Route exists and would
// serve a client, one that matches none, one whose method, path or header
// block request hardening refuses and one whose content is over
// limits.maxRequestBodyBytes. Each is recorded, and no Route forwards.
func TestInternalRequestRefused(t *testing.T) {
	long := get("orders", "/orders/"+strings.Repeat("a", 4<<10))
	big := get("orders", "/orders/1")
	big.Method, big.ContentType, big.Body = http.MethodPost, "application/json", []byte(strings.Repeat(" ", 65))
	tunnel := get("orders", "/orders/1")
	tunnel.Method = http.MethodConnect
	for _, tt := range []struct {
		name   string
		req    filter.InternalRequest
		status int
		code   string
		route  string
	}{
		{"a more specific Route", get("orders", "/orders/export"), http.StatusNotFound, codeNoRoute, unmatchedRoute},
		{"the Route of the Filter itself", get("orders", "/mcp"), http.StatusNotFound, codeNoRoute, unmatchedRoute},
		{"no Route", get("orders", "/none"), http.StatusNotFound, codeNoRoute, unmatchedRoute},
		{"another host", filter.InternalRequest{Route: "orders", Method: http.MethodGet, Host: "other.example", Path: "/orders/1"}, http.StatusNotFound, codeNoRoute, unmatchedRoute},
		{"CONNECT to a Route that lists no method", tunnel, http.StatusNotFound, codeNoRoute, unmatchedRoute},
		{"a NUL in the path", get("orders", "/orders/%00"), http.StatusBadRequest, codeRejected, unmatchedRoute},
		{"an encoded backslash in the path", get("orders", "/orders/..%5Cadmin"), http.StatusBadRequest, codeRejected, unmatchedRoute},
		{"a target over the header limit", long, http.StatusRequestHeaderFieldsTooLarge, codeHeaderTooLarge, unmatchedRoute},
		{"content over the body limit", big, http.StatusRequestEntityTooLarge, codeBodyTooLarge, "orders"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			forward := handlertest.ForwardFunc(func(context.Context, *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
				t.Error("a Route forwarded the internal request")
				return textResp(http.StatusOK, ""), nil
			})
			d := &dispatcher{reqs: []filter.InternalRequest{tt.req}}
			snap := k.publish(handlertest.Spec{
				Limits: snapshot.Limits{MaxRequestHeaderBytes: 2 << 10, MaxRequestBodyBytes: 64},
				Routes: []handlertest.Route{
					callerRoute(d, map[string][]string{"orders": nil, "export": nil}),
					toolRoute("orders", "/orders/{id}", forward), toolRoute("export", "/orders/export", forward),
				},
			})
			k.call()
			problemOf(t, d.one(t), tt.status, tt.code)
			recs := k.alog.Records()
			if len(recs) != 2 || recs[0].Route != tt.route || recs[0].Status != tt.status || recs[0].Code != tt.code {
				t.Errorf("records = %+v, want the refusal %d %s under %s first", recs, tt.status, tt.code, tt.route)
			}
			if c := k.node.Responses.Codes(); !slices.Equal(c, []string{tt.code}) {
				t.Errorf("node responses = %v, want [%s]", c, tt.code)
			}
			k.idle(snap)
		})
	}
}

// TestInternalRequestDenied checks that the Policies of the Route an internal
// request is for decide on it as on any request: a denial is the response the
// Filter gets, with its code, and nothing is forwarded.
func TestInternalRequestDenied(t *testing.T) {
	k := newKit(t)
	deny := filterFunc(func(context.Context, phase.Phase, filter.Exchange) filter.Result {
		return filter.Deny(http.StatusForbidden, "RZ-AUTH-003", nil)
	})
	forward := handlertest.ForwardFunc(func(context.Context, *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		t.Error("a denied internal request reached the Forwarder")
		return textResp(http.StatusOK, ""), nil
	})
	d := &dispatcher{reqs: []filter.InternalRequest{get("orders", "/orders")}}
	k.publish(handlertest.Spec{Routes: []handlertest.Route{
		callerRoute(d, anyone("orders")),
		toolRoute("orders", "/orders", forward, handlertest.Policy("rule", phase.ClassAuthz, v1alpha1.PolicyTypeAuthzCEL, deny, phase.OnRequestHeaders)),
	}})
	k.call()
	doc := problemOf(t, d.one(t), http.StatusForbidden, "RZ-AUTH-003")
	recs := k.alog.Records()
	if len(recs) != 2 || recs[0].ShortCircuitPolicy != "rule" || recs[0].Status != http.StatusForbidden {
		t.Fatalf("records = %+v, want the denial by the Policy rule first", recs)
	}
	if doc.RequestID == "" || doc.RequestID != k.requestID(recs[1]) {
		t.Errorf("requestId = %q, want the trace ID both requests have", doc.RequestID)
	}
}

// requestID returns the requestId of the request with record r.
func (*kit) requestID(r emit.AccessRecord) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 0, 2*len(r.TraceID))
	for _, b := range r.TraceID {
		out = append(out, digits[b>>4], digits[b&15])
	}
	return string(out)
}

// TestInternalRequestNotAvailable checks where a Filter cannot make an
// internal request: on a Route that makes none, for a Route none of its
// Filters names, outside the request Phases, and in an internal request
// itself, which never starts another. None of these attempts runs anything.
func TestInternalRequestNotAvailable(t *testing.T) {
	never := handlertest.ForwardFunc(func(context.Context, *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		return nil, errors.New("the Route orders ran")
	})
	orders := toolRoute("orders", "/orders", never)
	request := get("orders", "/orders")
	t.Run("on a Route that makes none", func(t *testing.T) {
		k, d := newKit(t), &dispatcher{reqs: []filter.InternalRequest{request}}
		rt := callerRoute(d, nil)
		rt.Internal = nil
		k.publish(handlertest.Spec{Routes: []handlertest.Route{rt, orders}})
		k.call()
		k.unavailable(d.errs)
	})
	t.Run("for a Route no Filter names", func(t *testing.T) {
		k, d := newKit(t), &dispatcher{reqs: []filter.InternalRequest{request}}
		k.publish(handlertest.Spec{Routes: []handlertest.Route{callerRoute(d, anyone("other")), orders}})
		k.call()
		k.unavailable(d.errs)
	})
	t.Run("in onResponse", func(t *testing.T) {
		k, d := newKit(t), &dispatcher{reqs: []filter.InternalRequest{request}}
		late := filterFunc(func(ctx context.Context, p phase.Phase, x filter.Exchange) filter.Result {
			_ = d.Handle(ctx, p, x)
			return filter.Next()
		})
		rt := callerRoute(late, anyone("orders"))
		rt.Forward = ok()
		rt.Policies = []*snapshot.Policy{handlertest.Policy(callerPolicy, phase.ClassTransform, v1alpha1.PolicyTypeAIMCP, late, phase.OnResponse)}
		k.publish(handlertest.Spec{Routes: []handlertest.Route{rt, orders}})
		k.do(mcpCall(t.Context()))
		k.unavailable(d.errs)
	})
	t.Run("in an internal request", func(t *testing.T) {
		k := newKit(t)
		inner := &dispatcher{reqs: []filter.InternalRequest{request}}
		outer := &dispatcher{reqs: []filter.InternalRequest{get("inner", "/inner")}}
		second := callerRoute(inner, anyone("orders"))
		second.Name, second.Match = "inner", exact("/inner")
		k.publish(handlertest.Spec{Routes: []handlertest.Route{callerRoute(outer, anyone("inner")), second, orders}})
		k.call()
		if r := outer.one(t); r.Status != http.StatusOK || string(r.Body) != "done" {
			t.Errorf("the internal request got %d %q, want the inner Route's 200 done", r.Status, r.Body)
		}
		k.unavailable(inner.errs)
	})
}

// TestSkippedServer checks what a client gets from a Route that forwards
// nothing when the when of its ai.mcp Policy skips the request: the server
// refuses it with 403 RZ-AI-002, in every method, which is no fault of the
// Node; the response Phases run on the answer, and no tool does.
func TestSkippedServer(t *testing.T) {
	never := handlertest.ForwardFunc(func(context.Context, *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		return nil, errors.New("the Route orders ran")
	})
	for _, method := range []string{http.MethodPost, http.MethodGet} {
		t.Run(method, func(t *testing.T) {
			k, d := newKit(t), &dispatcher{reqs: []filter.InternalRequest{get("orders", "/orders")}}
			var phases []string
			rt := callerRoute(d, anyone("orders"), handlertest.Policy("log", phase.ClassTransform, v1alpha1.PolicyTypeHeaders, phaseLog(&phases, "log"), phase.OnRequestHeaders, phase.OnResponse))
			rt.Policies[1].When = celtest.Program(t, celtest.At(expr.PlacePolicyWhen), `"x-agent" in request.headers`)
			snap := k.publish(handlertest.Spec{Routes: []handlertest.Route{rt, toolRoute("orders", "/orders", never)}})

			r := mcpCall(t.Context())
			r.Method = method
			wantProblem(t, k.do(r), http.StatusForbidden, codeUnserved)
			if len(d.errs) != 0 {
				t.Errorf("the skipped Policy ran, and its request ended with %v", d.errs)
			}
			if want := []string{"log onRequestHeaders", "log onResponse"}; !slices.Equal(phases, want) {
				t.Errorf("Phases = %v, want %v", phases, want)
			}
			recs := k.alog.Records()
			if len(recs) != 1 || recs[0].Status != http.StatusForbidden || recs[0].Code != codeUnserved || recs[0].Route != "mcp" {
				t.Errorf("records = %+v, want one 403 %s of the Route mcp", recs, codeUnserved)
			}
			k.idle(snap)

			r = mcpCall(t.Context())
			r.Header.Set("X-Agent", "yes")
			if res := k.do(r); res.Code != http.StatusOK || res.Body.String() != "done" {
				t.Errorf("a request the Policy runs on got %d %q, want its 200 done", res.Code, res.Body.String())
			}
		})
	}
}

// unavailable checks that the one internal request a Filter tried was refused
// with filter.ErrNotAvailable, and that the Route orders ran none.
func (k *kit) unavailable(errs []error) {
	k.t.Helper()
	if len(errs) != 1 || !errors.Is(errs[0], filter.ErrNotAvailable) {
		k.t.Errorf("Internal = %v, want ErrNotAvailable", errs)
	}
	if s := k.plan.RouteHandles("orders").Requests.Statuses(); len(s) != 0 {
		k.t.Errorf("requests of the Route orders = %v, want none", s)
	}
}

// TestInternalRequestUnits checks the in-flight units of internal requests:
// each takes one of its own for as long as it runs, so many calls one after
// the other need no more than two, and one that finds the ceiling full is
// answered 503 RZ-RT-005 as a client's is, counted but neither recorded nor
// forwarded, while the request it is made for goes on.
func TestInternalRequestUnits(t *testing.T) {
	t.Run("one at a time", func(t *testing.T) {
		k := newKit(t, func(o *kitOptions) { o.units = 2 })
		var most int64
		forward := handlertest.ForwardFunc(func(context.Context, *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
			most = max(most, k.units.InUse())
			return textResp(http.StatusOK, "x"), nil
		})
		d := &dispatcher{reqs: slices.Repeat([]filter.InternalRequest{get("orders", "/orders")}, 5)}
		snap := k.publish(handlertest.Spec{Routes: []handlertest.Route{callerRoute(d, anyone("orders")), toolRoute("orders", "/orders", forward)}})
		k.call()
		for i, r := range d.resps {
			if d.errs[i] != nil || r.Status != http.StatusOK {
				t.Errorf("internal request %d = %+v (%v), want 200", i, r, d.errs[i])
			}
		}
		if most != 2 {
			t.Errorf("in-flight units = %d at most, want 2", most)
		}
		k.idle(snap)
	})
	t.Run("full", func(t *testing.T) {
		k := newKit(t, func(o *kitOptions) { o.units = 1 })
		var forwarded bool
		forward := handlertest.ForwardFunc(func(context.Context, *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
			forwarded = true
			return textResp(http.StatusOK, "x"), nil
		})
		d := &dispatcher{reqs: []filter.InternalRequest{get("orders", "/orders")}}
		snap := k.publish(handlertest.Spec{Routes: []handlertest.Route{callerRoute(d, anyone("orders")), toolRoute("orders", "/orders", forward)}})
		k.call()
		problemOf(t, d.one(t), http.StatusServiceUnavailable, codeFull)
		if forwarded {
			t.Error("a Route forwarded an internal request without an in-flight unit")
		}
		if rec := k.record(); rec.Route != "mcp" {
			t.Errorf("record = %+v, want the client's request alone", rec)
		}
		if c := k.node.Responses.Codes(); !slices.Equal(c, []string{codeFull}) {
			t.Errorf("node responses = %v, want [RZ-RT-005]", c)
		}
		if s := k.plan.RouteHandles(unmatchedRoute).Requests.Statuses(); !slices.Equal(s, []int{http.StatusServiceUnavailable}) {
			t.Errorf("_unmatched requests = %v, want [503]", s)
		}
		k.idle(snap)
	})
}

// TestInternalRequestDeadline checks that an internal request ends at the
// earlier of the two Routes' timeouts, counted from the start of the request
// whose timeout it is: past it the response is 504, and a client's request
// with time left goes on.
func TestInternalRequestDeadline(t *testing.T) {
	for _, tt := range []struct {
		name         string
		caller, tool time.Duration
		// before passes before the internal request starts, and end is when
		// that one ends, from the start of the client's.
		before, end time.Duration
		// over tells that the client's request is over by then too.
		over bool
	}{
		{"the Route's own", 10 * time.Second, 2 * time.Second, 3 * time.Second, 5 * time.Second, false},
		{"the client request's", 4 * time.Second, 10 * time.Second, 3 * time.Second, 4 * time.Second, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			entered := make(chan time.Time, 1)
			forward := handlertest.ForwardFunc(func(ctx context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
				entered <- o.Deadline
				<-ctx.Done()
				return nil, errcode.Wrap("RZ-UP-003", context.Cause(ctx))
			})
			var left error
			d := &dispatcher{reqs: []filter.InternalRequest{get("orders", "/orders")}}
			f := filterFunc(func(ctx context.Context, p phase.Phase, x filter.Exchange) filter.Result {
				k.clk.Advance(tt.before)
				res := d.Handle(ctx, p, x)
				left = ctx.Err()
				return res
			})
			caller, tool := callerRoute(f, anyone("orders")), toolRoute("orders", "/orders", forward)
			caller.Timeout, tool.Timeout = tt.caller, tt.tool
			snap := k.publish(handlertest.Spec{Routes: []handlertest.Route{caller, tool}})
			done := make(chan result, 1)
			go func() { done <- k.do(mcpCall(t.Context())) }()
			if at := <-entered; !at.Equal(epoch().Add(tt.end)) {
				t.Errorf("deadline of the internal request = %v, want %v", at, epoch().Add(tt.end))
			}
			k.clk.Advance(tt.end - tt.before)
			if res := <-done; res.Code != http.StatusOK || res.Body.String() != "done" {
				t.Errorf("the client got %d %q, want the Filter's 200 done", res.Code, res.Body.String())
			}
			problemOf(t, d.one(t), http.StatusGatewayTimeout, "RZ-UP-003")
			if (left != nil) != tt.over {
				t.Errorf("context of the client's request = %v after the internal one, want it over: %t", left, tt.over)
			}
			k.idle(snap)
		})
	}
}

// TestInternalRequestClientLeaves checks that a client that leaves ends the
// internal request made for it, whose Filter gets no response, and that its
// own request aborts without one; both records have status 0.
func TestInternalRequestClientLeaves(t *testing.T) {
	k := newKit(t)
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	var cause error
	forward := handlertest.ForwardFunc(func(c context.Context, _ *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		leave()
		<-c.Done()
		cause = context.Cause(c)
		return nil, errcode.Wrap("RZ-UP-004", c.Err())
	})
	d := &dispatcher{reqs: []filter.InternalRequest{get("orders", "/orders")}}
	snap := k.publish(handlertest.Spec{Routes: []handlertest.Route{callerRoute(d, anyone("orders")), toolRoute("orders", "/orders", forward)}})
	res := k.do(mcpCall(ctx))
	if !res.aborted || res.Body.Len() != 0 {
		t.Errorf("aborted %t with body %q, want an abort that writes nothing", res.aborted, res.Body.String())
	}
	if len(d.errs) != 1 || !errors.Is(d.errs[0], filter.ErrNoResponse) {
		t.Errorf("Internal = %v, want ErrNoResponse", d.errs)
	}
	if !errors.Is(cause, context.Canceled) {
		t.Errorf("cause of the internal request's end = %v, want the client's", cause)
	}
	recs := k.alog.Records()
	if len(recs) != 2 || recs[0].Status != 0 || recs[1].Status != 0 {
		t.Errorf("records = %+v, want both requests with status 0", recs)
	}
	k.idle(snap)
}

// TestInternalRequestEnded checks the ending protocol while an internal
// request runs: it ends with the request it is made for, whose client gets
// the 503 of a request ended by it, and nothing else of the snapshot is held.
func TestInternalRequestEnded(t *testing.T) {
	k := newKit(t)
	forward := handlertest.ForwardFunc(func(ctx context.Context, _ *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		if _, err := k.holder.EndAll(context.WithoutCancel(ctx), snapshot.EndDrain); err != nil {
			t.Errorf("EndAll: %v", err)
		}
		<-ctx.Done()
		return nil, errcode.Wrap("RZ-UP-004", ctx.Err())
	})
	d := &dispatcher{reqs: slices.Repeat([]filter.InternalRequest{get("orders", "/orders")}, 2)}
	snap := k.publish(handlertest.Spec{Routes: []handlertest.Route{callerRoute(d, anyone("orders")), toolRoute("orders", "/orders", forward)}})
	res := k.do(mcpCall(t.Context()))
	wantProblem(t, res, http.StatusServiceUnavailable, codeDrain)
	if len(d.resps) != 2 {
		t.Fatalf("internal requests = %d, want 2", len(d.resps))
	}
	for i, r := range d.resps {
		// The second starts after the end and does no work.
		if d.errs[i] != nil {
			t.Fatalf("internal request %d: %v", i, d.errs[i])
		}
		problemOf(t, r, http.StatusServiceUnavailable, codeDrain)
	}
	if s := k.plan.RouteHandles("orders").Requests.Statuses(); !slices.Equal(s, []int{http.StatusServiceUnavailable}) {
		t.Errorf("requests of the Route orders = %v, want the first alone", s)
	}
	k.idle(snap)
}

// TestInternalRequestFault checks that a fault in an internal request stays
// its own: it is logged and answered 500 RZ-RT-025 to the Filter, whose
// client's request goes on, and holds nothing back.
func TestInternalRequestFault(t *testing.T) {
	k := newKit(t)
	d := &dispatcher{reqs: []filter.InternalRequest{get("orders", "/orders")}}
	snap := k.publish(handlertest.Spec{Routes: []handlertest.Route{
		callerRoute(d, anyone("orders")),
		toolRoute("orders", "/orders", handlertest.ForwardFunc(func(context.Context, *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
			panic("boom")
		})),
	}})
	k.call()
	problemOf(t, d.one(t), http.StatusInternalServerError, codeFault)
	if !k.logs.has("ERROR request handling panic recovered") {
		t.Errorf("logs = %v, want the panic at error", k.logs.recs)
	}
	if s := k.plan.RouteHandles("orders").Requests.Statuses(); !slices.Equal(s, []int{http.StatusInternalServerError}) {
		t.Errorf("requests of the Route orders = %v, want [500]", s)
	}
	k.idle(snap)
}

// TestInternalResponse checks what of a Route's response the Filter gets: the
// whole of it, however the Upstream sent it, within
// limits.maxResponseBodyBytes and the buffer budget. The limit does not cut
// the problem document of a response the Node generated.
func TestInternalResponse(t *testing.T) {
	const limit = 64
	reply := func(status int, h http.Header, body string) snapshot.Forwarder {
		return handlertest.Respond("orders", status, h, body)
	}
	write := func(n int) *snapshot.Policy {
		return handlertest.Policy("write", phase.ClassTransform, v1alpha1.PolicyTypeTransformResponse, filterFunc(func(ctx context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
			if err := x.Message().SetBody(ctx, []byte(strings.Repeat("w", n))); err != nil {
				return filter.Undecided("", err)
			}
			return filter.Next()
		}), phase.OnResponse)
	}
	for _, tt := range []struct {
		name    string
		method  string
		forward snapshot.Forwarder
		policy  *snapshot.Policy
		// spent leaves less of the buffer budget than the response takes.
		spent  bool
		status int
		code   string
		body   string
		err    error
	}{
		{name: "whole at the limit", forward: reply(200, http.Header{}, strings.Repeat("x", limit)), status: 200, body: strings.Repeat("x", limit)},
		{name: "in parts", forward: answer(func() *snapshot.UpstreamResponse {
			return &snapshot.UpstreamResponse{Status: 200, Header: http.Header{}, Body: &partBody{parts: []string{"a", "bc", "d"}}}
		}), status: 200, body: "abcd"},
		{name: "an event stream", forward: events(eventHeader(), nil, "data: 1\n\n", "data: 2\n\n"), status: 200, body: "data: 1\n\ndata: 2\n\n"},
		{name: "no content", forward: reply(204, http.Header{}, ""), status: 204},
		{name: "of a HEAD request", method: http.MethodHead, forward: reply(200, http.Header{"Content-Length": {"5"}}, ""), status: 200},
		{name: "an Upstream's error", forward: reply(500, http.Header{}, "oops"), status: 500, body: "oops"},
		{name: "over the limit", forward: reply(200, http.Header{}, strings.Repeat("x", limit+1)), status: 502, code: "RZ-UP-010"},
		{name: "cut short", forward: answer(func() *snapshot.UpstreamResponse {
			return &snapshot.UpstreamResponse{Status: 200, Header: http.Header{}, Body: &errReader{data: []byte("ab"), err: errors.New("connection reset")}}
		}), status: 502, code: codeUpstreamReset},
		{name: "written by a Policy at the limit", forward: ok(), policy: write(limit), status: 200, body: strings.Repeat("w", limit)},
		{name: "written by a Policy over the limit", forward: ok(), policy: write(limit + 1), err: filter.ErrTooLarge},
		{name: "a failed leg", forward: handlertest.ForwardFunc(func(context.Context, *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
			return nil, errUpstream("RZ-UP-005")
		}), status: 503, code: "RZ-UP-005"},
		{name: "without room in the budget", forward: reply(200, http.Header{}, strings.Repeat("x", limit)), spent: true, err: filter.ErrBudget},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			tool := toolRoute("orders", "/orders", tt.forward)
			if tt.policy != nil {
				tool.Policies = []*snapshot.Policy{tt.policy}
			}
			q := get("orders", "/orders")
			if tt.method != "" {
				q.Method = tt.method
			}
			d := &dispatcher{reqs: []filter.InternalRequest{q}}
			f := filterFunc(func(ctx context.Context, p phase.Phase, x filter.Exchange) filter.Result {
				if tt.spent {
					// Room for the response once, as the exchange of the
					// internal request reads it, and not for the copy its
					// Filter gets.
					hold := k.budget.Effective() - k.budget.StreamShare() - k.budget.GateUsed() - body.Increment
					if err := x.Reserve(hold); err != nil {
						t.Errorf("Reserve(%d): %v", hold, err)
					}
				}
				return d.Handle(ctx, p, x)
			})
			snap := k.publish(handlertest.Spec{Limits: snapshot.Limits{MaxResponseBodyBytes: limit}, Routes: []handlertest.Route{callerRoute(f, anyone("orders")), tool}})
			k.call()
			if tt.err != nil {
				if len(d.errs) != 1 || !errors.Is(d.errs[0], tt.err) {
					t.Errorf("Internal = %v, want %v", d.errs, tt.err)
				}
			} else if r := d.one(t); tt.code != "" {
				problemOf(t, r, tt.status, tt.code)
			} else if r.Status != tt.status || string(r.Body) != tt.body || r.Code != "" {
				t.Errorf("response = %d %q %q, want %d %q", r.Status, r.Code, r.Body, tt.status, tt.body)
			}
			k.idle(snap)
		})
	}
}

// TestInternalRequestBudget checks that the bytes of the responses a Filter
// got stay in the buffer budget until its client's request ends, so many calls
// cannot hold more than limits.maxBufferedBytes.
func TestInternalRequestBudget(t *testing.T) {
	k := newKit(t)
	const size = 32 << 10
	var held []int64
	d := &dispatcher{reqs: []filter.InternalRequest{get("orders", "/orders")}}
	f := filterFunc(func(ctx context.Context, p phase.Phase, x filter.Exchange) filter.Result {
		for range 3 {
			d.Handle(ctx, p, x)
			held = append(held, k.budget.Used())
		}
		return filter.Reply(&filter.Response{Status: http.StatusOK, Body: []byte("done")})
	})
	snap := k.publish(handlertest.Spec{Routes: []handlertest.Route{
		callerRoute(f, anyone("orders")),
		toolRoute("orders", "/orders", handlertest.Respond("orders", http.StatusOK, http.Header{}, strings.Repeat("x", size))),
	}})
	k.call()
	for i, n := range held {
		if least := int64(i+1) * size; n < least || n > least+size {
			t.Errorf("buffered bytes after %d calls = %d, want the %d bytes of their responses", i+1, n, least)
		}
	}
	k.idle(snap)
}

// TestInternalAnswerMemory checks that the array of an internal response's body is
// reserved before it is made, with its spare room and with the one it replaces
// while the body moves over, whether the body comes whole or in parts; and that a
// response the budget has no room for, at whatever point, leaves nothing reserved.
func TestInternalAnswerMemory(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	const size = 1 << 20
	content := []byte(strings.Repeat("0123456789abcdef", size/16))
	send := func(b *allocs.Ledger, part int) (*filter.InternalResponse, error) {
		w := &internalAnswer{}
		w.body.Reset(b, 0)
		for p := range slices.Chunk(content, part) {
			if n, err := w.Write(p); err != nil {
				if n != 0 || !errors.Is(err, filter.ErrBudget) {
					t.Errorf("Write = %d, %v", n, err)
				}
				break
			}
		}
		return w.response("")
	}
	for _, tt := range []struct {
		name string
		part int
		// most is how many bytes are reserved for each of the body at most.
		most float64
	}{
		{"whole", size, 1},
		{"in the parts an Upstream's body is copied in", CopyBufferBytes, 2.3},
		{"in small parts", 100, 2.3},
	} {
		b := &allocs.Ledger{Refusal: filter.ErrBudget}
		if !raceEnabled {
			b.Heap = allocs.Watch()
		}
		r, err := send(b, tt.part)
		if err != nil || string(r.Body) != string(content) || r.Status != http.StatusOK {
			t.Fatalf("%s: response = %+v, %v", tt.name, r, err)
		}
		if b.Reserved != int64(cap(r.Body)) || float64(b.Peak) > tt.most*size {
			t.Errorf("%s: %d bytes reserved with a peak of %d for an array of %d", tt.name, b.Reserved, b.Peak, cap(r.Body))
		}
		if b.Heap != nil && b.Heap.Over > 1<<10 {
			t.Errorf("%s: the heap was %d bytes above what was reserved", tt.name, b.Heap.Over)
		}
		calls := b.Calls
		for after := 1; after < calls; after++ {
			b := &allocs.Ledger{After: after, Refusal: filter.ErrBudget}
			if r, err := send(b, tt.part); r != nil || !errors.Is(err, filter.ErrBudget) || b.Reserved != 0 {
				t.Errorf("%s: refused after %d reservations: response %v, %v, with %d bytes still reserved", tt.name, after, r, err, b.Reserved)
			}
		}
	}
}

// TestInternalRequestTime checks that the time of an internal request is its
// own gateway-added time and not that of the request it is made for, which
// keeps what its Filter took besides.
func TestInternalRequestTime(t *testing.T) {
	k := newKit(t)
	d := &dispatcher{reqs: []filter.InternalRequest{get("orders", "/orders")}}
	f := filterFunc(func(ctx context.Context, p phase.Phase, x filter.Exchange) filter.Result {
		k.clk.Advance(2 * time.Millisecond)
		return d.Handle(ctx, p, x)
	})
	k.publish(handlertest.Spec{Routes: []handlertest.Route{
		callerRoute(f, anyone("orders")),
		toolRoute("orders", "/orders", handlertest.ForwardFunc(func(context.Context, *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
			k.clk.Advance(30 * time.Millisecond)
			return textResp(http.StatusOK, ""), nil
		})),
	}})
	k.call()
	recs := k.alog.Records()
	if len(recs) != 2 {
		t.Fatalf("records = %d, want 2", len(recs))
	}
	if in := recs[0]; in.Duration != 30*time.Millisecond || in.GatewayDuration != 30*time.Millisecond {
		t.Errorf("internal request = %v with %v gateway-added, want 30ms of both", in.Duration, in.GatewayDuration)
	}
	if c := recs[1]; c.Duration != 32*time.Millisecond || c.GatewayDuration != 2*time.Millisecond {
		t.Errorf("client's request = %v with %v gateway-added, want 32ms and the 2ms of its Filter", c.Duration, c.GatewayDuration)
	}
}

// TestInternalRequestCounts checks that an internal request counts for the
// Rollout of its snapshot by its own status: the response of the request it is
// made for tells nothing of a Route that fails.
func TestInternalRequestCounts(t *testing.T) {
	k := newKit(t)
	tr := rollout.New(1)
	h := tr.Handle("rollout")
	tr.Activate(h)
	d := &dispatcher{reqs: []filter.InternalRequest{get("orders", "/orders")}}
	k.publish(handlertest.Spec{Rollout: h, Routes: []handlertest.Route{
		callerRoute(d, anyone("orders")), toolRoute("orders", "/orders", handlertest.Respond("orders", http.StatusBadGateway, http.Header{}, "")),
	}})
	k.call()
	if got, want := tr.Counts()["rollout"], (rollout.Counts{Requests: 2, ServerErrors: 1}); got != want {
		t.Errorf("Rollout counts = %+v, want %+v", got, want)
	}
}

// TestInternalRequestShare checks that a Route that answers an internal
// request with an event stream holds the share of long-lived operations only
// while the Node reads it, and that a full share refuses it 503 RZ-RT-005.
func TestInternalRequestShare(t *testing.T) {
	stream := func() snapshot.Forwarder { return events(eventHeader(), nil, "data: 1\n\n") }
	for _, tt := range []struct {
		name  string
		units int64
		full  bool
	}{
		{"with room", 4, false},
		{"full", 1000, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t, func(o *kitOptions) { o.units = tt.units })
			percent := 50
			if tt.full {
				for range 500 {
					if !k.units.EnterLongLived(percent) {
						t.Fatal("the share is full too early")
					}
				}
			}
			before := k.units.LongLived()
			d := &dispatcher{reqs: []filter.InternalRequest{get("orders", "/orders")}}
			k.publish(handlertest.Spec{Routes: []handlertest.Route{callerRoute(d, anyone("orders")), toolRoute("orders", "/orders", stream())}})
			k.call()
			if r := d.one(t); tt.full {
				problemOf(t, r, http.StatusServiceUnavailable, codeFull)
			} else if string(r.Body) != "data: 1\n\n" {
				t.Errorf("response = %d %q, want the whole stream", r.Status, r.Body)
			}
			if n := k.units.LongLived(); n != before {
				t.Errorf("long-lived units = %d after the request, want %d", n, before)
			}
		})
	}
}

// TestInternalRequestMirrored checks that an internal request goes to the
// mirrors of the Route it is for as any of the Route's requests does, and to
// none of the Route of its Filter.
func TestInternalRequestMirrored(t *testing.T) {
	k := newKit(t, func(o *kitOptions) { o.mirrors = true })
	legs := newMirrorLegs()
	close(legs.release)
	var sinks []bool
	d := &dispatcher{reqs: []filter.InternalRequest{get("orders", "/orders")}}
	caller, tool := callerRoute(d, anyone("orders")), toolRoute("orders", "/orders", offering(&sinks))
	caller.Mirrors, tool.Mirrors = []*snapshot.Mirror{routeMirror(k, "mcp")}, []*snapshot.Mirror{routeMirror(k, "orders")}
	snap := k.publish(handlertest.Spec{MirrorLegs: legs, Routes: []handlertest.Route{caller, tool}})
	k.call()
	<-legs.started
	waitUntil(t, "the leg's end", func() bool { return pins(snap) == 0 })
	legs.mu.Lock()
	defer legs.mu.Unlock()
	if !slices.Equal(sinks, []bool{true}) || !slices.Equal(legs.keys, []string{"shadow /orders"}) {
		t.Errorf("mirror sinks %v, keys %q; want one offer of the internal request", sinks, legs.keys)
	}
}

// TestInternalRequestTapped checks that /tap shows an internal request beside
// the one it is made for, its credential redacted as a client's is.
func TestInternalRequestTapped(t *testing.T) {
	k := newKit(t)
	d := &dispatcher{reqs: []filter.InternalRequest{get("orders", "/orders")}}
	k.publish(handlertest.Spec{Routes: []handlertest.Route{callerRoute(d, anyone("orders")), toolRoute("orders", "/orders", ok())}})
	w := subscribe(t, k)
	r := mcpCall(t.Context())
	r.Header.Set(headerAuth, "Bearer token-secret")
	k.do(r)
	waitUntil(t, "both events", func() bool { return strings.Count(w.String(), "\n") >= 2 })
	got := w.String()
	if !strings.Contains(got, `"orders"`) || !strings.Contains(got, `"mcp"`) || strings.Contains(got, "token-secret") {
		t.Errorf("/tap = %s, want both requests without the credential", got)
	}
}

// TestInternalBodyReads checks that the content of an internal request is read
// from the bytes its Filter gave, whether the Route streams it or gates it.
func TestInternalBodyReads(t *testing.T) {
	for _, gated := range []bool{false, true} {
		k := newKit(t)
		var got string
		forward := handlertest.ForwardFunc(func(_ context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
			rd, err := o.Body.Open()
			if err != nil {
				return nil, err
			}
			b, err := io.ReadAll(rd)
			got = string(b)
			return textResp(http.StatusOK, ""), err
		})
		q := get("orders", "/orders")
		q.Method, q.ContentType, q.Body = http.MethodPost, "application/json", []byte(`{"n":1}`)
		d := &dispatcher{reqs: []filter.InternalRequest{q}}
		tool := toolRoute("orders", "/orders", forward)
		tool.Body.RequestGate = gated
		k.publish(handlertest.Spec{Routes: []handlertest.Route{callerRoute(d, anyone("orders")), tool}})
		k.call()
		if r := d.one(t); r.Status != http.StatusOK || got != `{"n":1}` {
			t.Errorf("gated %t: the Upstream got %q and the Filter %d, want the content and 200", gated, got, r.Status)
		}
	}
}
