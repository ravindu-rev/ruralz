// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/problem"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// speaker is a client of calls, by what its requests say and where its answers have
// their status.
type speaker struct {
	name, media string
	// versioned has a request name the version of Connect, and get makes it a GET.
	versioned, get bool
	// read returns the gRPC status and its message in an answer.
	read func(t *testing.T, header, trailer http.Header, body string) (code, message string)
	// unary has the answer to an error an HTTP status of its own.
	unary bool
}

// speakers returns the clients of the three protocols.
func speakers() []speaker {
	fields := func(h http.Header) (string, string) { return h.Get("Grpc-Status"), h.Get("Grpc-Message") }
	trailers := func(_ *testing.T, _, trailer http.Header, _ string) (string, string) { return fields(trailer) }
	header := func(_ *testing.T, header, _ http.Header, _ string) (string, string) { return fields(header) }
	inJSON := func(t *testing.T, body string, v any) {
		t.Helper()
		if err := json.Unmarshal([]byte(body), v); err != nil {
			t.Fatalf("the answer %q: %v", body, err)
		}
	}
	type connectError struct{ Code, Message string }
	envelope := func(t *testing.T, _, _ http.Header, body string) (string, string) {
		t.Helper()
		var end struct{ Error connectError }
		if len(body) < 5 || body[0] != 2 {
			t.Fatalf("the answer %q is no envelope that ends a stream", body)
		}
		inJSON(t, body[5:], &end)
		return end.Error.Code, end.Error.Message
	}
	whole := func(t *testing.T, _, _ http.Header, body string) (string, string) {
		t.Helper()
		var e connectError
		inJSON(t, body, &e)
		return e.Code, e.Message
	}
	return []speaker{
		{name: "gRPC", media: "application/grpc", read: trailers},
		{name: "gRPC-Web", media: "application/grpc-web+proto", read: header},
		{name: "Connect", media: "application/connect+json", read: envelope},
		{name: "unary Connect", media: "application/proto", read: whole, unary: true},
		{name: "unary Connect in JSON", media: "application/json", versioned: true, read: whole, unary: true},
		{name: "a Connect GET", get: true, read: whole, unary: true},
	}
}

// call returns a call of s.
func (s speaker) call(ctx context.Context) *http.Request {
	const target = "http://api.example/shop.v1.Cart/Get"
	if s.get {
		return httptest.NewRequestWithContext(ctx, http.MethodGet, target+"?connect=v1&encoding=proto&message=", nil)
	}
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader("message"))
	r.Header.Set("Content-Type", s.media)
	if s.versioned {
		r.Header.Set("Connect-Protocol-Version", "1")
	}
	return r
}

// refusal is why the handler answers a call itself, and what each protocol has for it.
type refusal struct {
	name string
	// units is the in-flight ceiling, and publish readies the kit.
	units   int64
	publish func(k *kit)
	// code and status are the RZ code and its HTTP status, which the metrics count;
	// grpc is the gRPC status, connect its name there, and unary the HTTP status of
	// that name.
	code    string
	status  int
	grpc    int
	text    string
	connect string
	unary   int
	// recorded is false for what leaves no access record.
	recorded bool
}

// refusals returns every answer that the handler has for a call without its Server.
func refusals(t *testing.T) []refusal {
	serving := func(f handlertest.ServerFunc) func(k *kit) {
		return func(k *kit) { k.publish(handlertest.Spec{Routes: []handlertest.Route{callRoute(f)}}) }
	}
	unreachable := serving(func(context.Context, snapshot.Call) { t.Error("the call reached its Server") })
	return []refusal{
		{
			name: "no Route", units: 1, code: codeNoRoute, status: 404, grpc: 12, text: "RZ-RT-001: No matching Route", connect: "unimplemented", unary: 501, recorded: true,
			publish: func(k *kit) {
				k.publish(handlertest.Spec{Routes: []handlertest.Route{{Name: "r", Match: exact("/else"), Forward: ok()}}})
			},
		},
		{
			name: "a header section over its limit", units: 1, code: codeHeaderTooLarge, status: 431, grpc: 8, text: "RZ-RT-002: Request header block too large", connect: "resource_exhausted", unary: 429, recorded: true,
			publish: func(k *kit) {
				k.publish(handlertest.Spec{Limits: snapshot.Limits{MaxRequestHeaderBytes: 8}, Routes: []handlertest.Route{callRoute(nil)}})
			},
		},
		{name: "no in-flight unit", code: codeFull, status: 503, grpc: 14, text: "RZ-RT-005: Node at capacity", connect: "unavailable", unary: 503, publish: unreachable},
		{name: "no snapshot", units: 1, code: codeDrain, status: 503, grpc: 14, text: "RZ-RT-016: Node draining", connect: "unavailable", unary: 503, publish: func(*kit) {}},
		{
			name: "after the Drain deadline", units: 1, code: codeDrain, status: 503, grpc: 14, text: "RZ-RT-016: Node draining", connect: "unavailable", unary: 503, recorded: true,
			publish: func(k *kit) {
				unreachable(k)
				k.ended(t.Context())
			},
		},
		{
			name: "a Server without an answer", units: 1, code: codeFault, status: 500, grpc: 13, text: "RZ-RT-025: Internal fault", connect: "internal", unary: 500, recorded: true,
			publish: serving(func(context.Context, snapshot.Call) {}),
		},
		{
			name: "a Server that panics", units: 1, code: codeFault, status: 500, grpc: 13, text: "RZ-RT-025: Internal fault", connect: "internal", unary: 500,
			publish: serving(func(context.Context, snapshot.Call) { panic("boom") }),
		},
	}
}

// TestCallRefused: a call that no Server answers gets the status and the RZ code of its
// refusal in the words of its protocol. The metrics count the HTTP status that the
// code has, whatever the protocol sends, and the records have the gRPC status, both
// as gRPC (docs/architecture/03-data-plane.md "Error response format").
func TestCallRefused(t *testing.T) {
	for _, tt := range refusals(t) {
		for _, s := range speakers() {
			t.Run(tt.name+" "+s.name, func(t *testing.T) {
				k := newKit(t, func(o *kitOptions) { o.units = tt.units })
				accepted := handlertest.NewListener()
				k.conn.MetricsV = accepted.M
				tt.publish(k)
				res := k.do(s.call(t.Context()))
				status, code := http.StatusOK, strconv.Itoa(tt.grpc)
				if s.unary {
					status = tt.unary
				}
				if !strings.HasPrefix(s.media, "application/grpc") {
					code = tt.connect
				}
				if res.aborted || res.Code != status {
					t.Fatalf("the answer has the status %d (aborted %t), want %d", res.Code, res.aborted, status)
				}
				if got, message := s.read(t, res.Header(), res.Result().Trailer, res.Body.String()); got != code || message != tt.text {
					t.Errorf("the client reads %q %q, want %q %q", got, message, code, tt.text)
				}
				if h := res.Header(); h.Get("Cache-Control") != noStore || h.Get("Date") == "" {
					t.Errorf("the header section is %v, want a Date and no store", h)
				}
				want := handlertest.ListenerRequest{Protocol: emit.ProtoGRPC, Status: tt.status, Origin: emit.OriginNode}
				if ev := append(accepted.Requests.Events(), k.plan.ListenerHandles(handlertest.ListenerName).Requests.Events()...); !slices.Equal(ev, []handlertest.ListenerRequest{want}) {
					t.Errorf("the listener counts %+v, want %+v", ev, want)
				}
				if c := k.node.Responses.Codes(); !slices.Equal(c, []string{tt.code}) {
					t.Errorf("the Node counts the answers %v, want %s", c, tt.code)
				}
				recs := k.alog.Records()
				if len(recs) != 0 != tt.recorded {
					t.Fatalf("there are %d access records, want one: %t", len(recs), tt.recorded)
				}
				if tt.recorded && (recs[0].Status != tt.grpc || recs[0].Code != tt.code || recs[0].Protocol != protoGRPC) {
					t.Errorf("the record has the status %d, the code %s and the protocol %s, want %d, %s and grpc", recs[0].Status, recs[0].Code, recs[0].Protocol, tt.grpc, tt.code)
				}
				for _, span := range k.tracer.Spans("server") {
					ended, status, code := span.Done()
					if !ended || status != tt.status || code != tt.code {
						t.Errorf("the span ended %t with %d %s, want %d %s", ended, status, code, tt.status, tt.code)
					}
					if method := span.Attr(catalog.AttrRPCMethod); tt.recorded && method != "shop.v1.Cart/Get" {
						t.Errorf("the span has the method %q", method)
					}
				}
				if k.units.InUse() != 0 {
					t.Errorf("%d in-flight units are held after the call", k.units.InUse())
				}
			})
		}
	}
}

// TestRefusedRequestIsNoCall: what is no call, or no call for sure, gets a problem
// document: before a Route is matched a request has to say that it speaks one of the
// three protocols, and one of a Route for HTTP exchanges is never a call. On a Route
// for calls a plain JSON POST is one.
func TestRefusedRequestIsNoCall(t *testing.T) {
	failing := handlertest.Route{Name: "http", Match: exact("/http"), Forward: handlertest.ForwardFunc(func(context.Context, *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		return nil, errUpstream("RZ-UP-001")
	})}
	silent := handlertest.Route{Name: "calls", Match: exact("/calls"), Protocol: v1alpha1.UpstreamProtocolGRPC, Calls: handlertest.ServerFunc(func(context.Context, snapshot.Call) {})}
	for _, tt := range []struct {
		name, method, target, media string
		status                      int
		code                        string
		proto                       string
		call                        bool
	}{
		{"JSON without a Route", http.MethodPost, "/none", "application/json", 404, codeNoRoute, protoHTTP1, false},
		{"a form without a Route", http.MethodPost, "/none", "application/x-www-form-urlencoded", 404, codeNoRoute, protoHTTP1, false},
		{"a GET without a Route", http.MethodGet, "/none?encoding=proto", "", 404, codeNoRoute, protoHTTP1, false},
		{"a PUT without a Route", http.MethodPut, "/none", "application/grpc", 404, codeNoRoute, protoHTTP1, false},
		{"gRPC on a Route for HTTP exchanges", http.MethodPost, "/http", "application/grpc", 502, "RZ-UP-001", protoHTTP1, false},
		{"text on a Route for calls", http.MethodPost, "/calls", "text/plain", 500, codeFault, protoHTTP1, false},
		{"JSON on a Route for calls", http.MethodPost, "/calls", "application/json", 500, codeFault, protoGRPC, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			k.publish(handlertest.Spec{Routes: []handlertest.Route{failing, silent}})
			r := httptest.NewRequestWithContext(t.Context(), tt.method, "http://api.example"+tt.target, nil)
			if tt.media != "" {
				r.Header.Set("Content-Type", tt.media)
			}
			res := k.do(r)
			if ct := res.Header().Get("Content-Type"); (ct == problem.ContentType) == tt.call || res.Code != tt.status {
				t.Errorf("the answer is %d of the type %s, want %d and a problem document: %t", res.Code, ct, tt.status, !tt.call)
			}
			if rec := k.record(); rec.Code != tt.code || rec.Protocol != tt.proto {
				t.Errorf("the record has the code %s and the protocol %s, want %s and %s", rec.Code, rec.Protocol, tt.code, tt.proto)
			}
		})
	}
}

// TestRefusedCallNamesHTTP3: a call that is refused before a snapshot is pinned learns
// of the listener's HTTP/3 as any request does.
func TestRefusedCallNamesHTTP3(t *testing.T) {
	k := newKit(t, func(o *kitOptions) { o.units = 0 })
	const offer = `h3=":8443"; ma=60`
	k.publish(handlertest.Spec{Listeners: []*snapshot.Listener{http3Listener(offer)}, Routes: []handlertest.Route{callRoute(nil)}})
	if res := k.do(speakers()[0].call(t.Context())); res.Header().Get(headerAltSvc) != offer {
		t.Errorf("Alt-Svc is %q, want %q", res.Header().Get(headerAltSvc), offer)
	}
}

// TestCallOnOperationPath checks the calls that meet a Route with match.graphql
// (docs/architecture/07-multi-protocol.md "Route selection by operation"). One in
// JSON or in a query string is held to the forms of a GraphQL request, which another
// reader could take it for, and its client reads the refusal in the words of its
// protocol; any other carries no operation and goes past that Route.
func TestCallOnOperationPath(t *testing.T) {
	past := refusal{code: codeNoRoute, status: 404, grpc: 12, text: "RZ-RT-001: No matching Route", connect: "unimplemented", unary: 501}
	noJSON := refusal{code: "RZ-RT-028", status: 400, grpc: 3, text: "RZ-RT-028: Request body is not strict JSON", connect: "invalid_argument", unary: 400}
	noOperation := refusal{code: "RZ-RT-033", status: 400, grpc: 3, text: "RZ-RT-033: GraphQL operation refused", connect: "invalid_argument", unary: 400}
	for name, want := range map[string]refusal{
		"gRPC": past, "gRPC-Web": past, "unary Connect": past,
		"Connect": noJSON, "unary Connect in JSON": noJSON,
		"a Connect GET": noOperation,
	} {
		t.Run(name, func(t *testing.T) {
			s := speakers()[slices.IndexFunc(speakers(), func(s speaker) bool { return s.name == name })]
			k := newKit(t)
			k.publish(handlertest.Spec{Routes: []handlertest.Route{{
				Name: "operations", Protocol: v1alpha1.UpstreamProtocolGraphQL, Forward: ok(),
				Match: &v1alpha1.RouteMatch{GraphQL: &v1alpha1.GraphQLMatch{OperationType: "query"}},
			}}})
			res := k.do(s.call(t.Context()))
			status, code := http.StatusOK, strconv.Itoa(want.grpc)
			if s.unary {
				status = want.unary
			}
			if !strings.HasPrefix(s.media, "application/grpc") {
				code = want.connect
			}
			if res.aborted || res.Code != status {
				t.Fatalf("the answer has the status %d (aborted %t), want %d", res.Code, res.aborted, status)
			}
			if got, message := s.read(t, res.Header(), res.Result().Trailer, res.Body.String()); got != code || message != want.text {
				t.Errorf("the client reads %q %q, want %q %q", got, message, code, want.text)
			}
			if c := k.node.Responses.Codes(); !slices.Equal(c, []string{want.code}) {
				t.Errorf("the Node counts the answers %v, want %s", c, want.code)
			}
			if recs := k.alog.Records(); len(recs) != 1 || recs[0].Status != want.grpc || recs[0].Code != want.code || recs[0].Protocol != protoGRPC {
				t.Errorf("the access records are %+v, want one with %d, %s and grpc", recs, want.grpc, want.code)
			}
		})
	}
}
