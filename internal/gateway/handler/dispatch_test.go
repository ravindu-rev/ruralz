// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// serverNamed is a Server that answers 200 with its name and records that it
// ran.
func serverNamed(seen *[]string, name string) snapshot.Server {
	return handlertest.ServerFunc(func(ctx context.Context, c snapshot.Call) {
		*seen = append(*seen, name)
		c.Refuse(ctx, &filter.Response{Status: http.StatusOK, Body: []byte(name)})
		c.Answer(ctx)
	})
}

// TestDispatch checks what serves a matched request
// (docs/architecture/07-multi-protocol.md "One listener, dispatch after the
// match"): the Route's Upgrade Server a WebSocket upgrade, its Calls Server
// every request, its Forwarder an HTTP exchange; an upgrade no session serves
// is 400 RZ-RT-023, a plain request on a websocket Route 426 RZ-RT-030, both
// before onRequestHeaders and through onResponse, and a protocol nothing
// serves 500 RZ-RT-025.
func TestDispatch(t *testing.T) {
	var served []string
	upgrades, calls := serverNamed(&served, "upgrade"), serverNamed(&served, "calls")
	decoder := handlertest.DecoderFunc(func(context.Context, filter.Exchange) (any, *filter.Response) {
		served = append(served, "decoder")
		return struct{}{}, nil
	})
	transcoder := handlertest.TranscoderFunc(func(context.Context, *snapshot.Outbound) error {
		served = append(served, "transcoder")
		return nil
	})
	forward := handlertest.ForwardFunc(func(context.Context, *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		served = append(served, "forward")
		return textResp(http.StatusOK, "hello"), nil
	})
	gated := snapshot.BodyNeeds{RequestGate: true}
	const (
		http10 = 10
		http11 = 11
		http2  = 20
	)
	tests := []struct {
		name    string
		route   handlertest.Route
		version int
		upgrade string
		// status and code are the answer; served what ran; request whether
		// onRequestHeaders ran.
		status  int
		code    string
		served  []string
		request bool
	}{
		{"http request", handlertest.Route{Forward: forward}, http11, "", 200, "", []string{"forward"}, true},
		{"http upgrade", handlertest.Route{Forward: forward}, http11, "websocket", 400, codeWebSocket, nil, false},
		{"http other upgrade", handlertest.Route{Forward: forward}, http11, "h2c", 200, "", []string{"forward"}, true},
		{"http 1.0 upgrade", handlertest.Route{Forward: forward}, http10, "websocket", 200, "", []string{"forward"}, true},
		{"websocket upgrade", handlertest.Route{Protocol: v1alpha1.UpstreamProtocolWebSocket, Upgrade: upgrades}, http11, "websocket", 200, "", []string{"upgrade"}, false},
		{"websocket request", handlertest.Route{Protocol: v1alpha1.UpstreamProtocolWebSocket, Upgrade: upgrades}, http11, "", 426, codeUpgradeRequired, nil, false},
		{"websocket request over HTTP/2", handlertest.Route{Protocol: v1alpha1.UpstreamProtocolWebSocket, Upgrade: upgrades}, http2, "", 426, codeUpgradeRequired, nil, false},
		{"websocket 1.0 upgrade", handlertest.Route{Protocol: v1alpha1.UpstreamProtocolWebSocket, Upgrade: upgrades}, http10, "websocket", 426, codeUpgradeRequired, nil, false},
		{"graphql upgrade", handlertest.Route{Protocol: v1alpha1.UpstreamProtocolGraphQL, Upgrade: upgrades, Decoder: decoder, Forward: forward, Body: gated}, http11, "websocket", 200, "", []string{"upgrade"}, false},
		{"graphql request", handlertest.Route{Protocol: v1alpha1.UpstreamProtocolGraphQL, Upgrade: upgrades, Decoder: decoder, Forward: forward, Body: gated}, http11, "", 200, "", []string{"decoder", "forward"}, true},
		{"graphql fixed operation", handlertest.Route{Protocol: v1alpha1.UpstreamProtocolGraphQL, Forward: forward}, http11, "", 200, "", []string{"forward"}, true},
		{"graphql fixed operation upgrade", handlertest.Route{Protocol: v1alpha1.UpstreamProtocolGraphQL, Forward: forward}, http11, "websocket", 400, codeWebSocket, nil, false},
		{"graphql that nothing serves", handlertest.Route{Protocol: v1alpha1.UpstreamProtocolGraphQL}, http11, "", 500, codeFault, nil, false},
		{"grpc call", handlertest.Route{Protocol: v1alpha1.UpstreamProtocolGRPC, Calls: calls}, http2, "", 200, "", []string{"calls"}, false},
		{"grpc upgrade", handlertest.Route{Protocol: v1alpha1.UpstreamProtocolGRPC, Calls: calls}, http11, "websocket", 400, codeWebSocket, nil, false},
		{"transcoded request", handlertest.Route{Protocol: v1alpha1.UpstreamProtocolGRPC, Transcoder: transcoder, Forward: forward, Body: gated}, http11, "", 200, "", []string{"transcoder", "forward"}, true},
		{"transcoded upgrade", handlertest.Route{Protocol: v1alpha1.UpstreamProtocolGRPC, Transcoder: transcoder, Forward: forward, Body: gated}, http11, "websocket", 400, codeWebSocket, nil, false},
		{"ai request", handlertest.Route{Protocol: v1alpha1.UpstreamProtocolAI, Decoder: decoder, Forward: forward, Body: gated}, http11, "", 200, "", []string{"decoder", "forward"}, true},
		{"ai upgrade", handlertest.Route{Protocol: v1alpha1.UpstreamProtocolAI, Decoder: decoder, Forward: forward, Body: gated}, http11, "websocket", 400, codeWebSocket, nil, false},
		{"published request", handlertest.Route{Protocol: v1alpha1.UpstreamProtocolKafka, Forward: forward, Body: gated}, http11, "", 200, "", []string{"forward"}, true},
		{"published upgrade", handlertest.Route{Protocol: v1alpha1.UpstreamProtocolNATS, Forward: forward, Body: gated}, http11, "websocket", 400, codeWebSocket, nil, false},
		{"message that nothing publishes", handlertest.Route{Protocol: v1alpha1.UpstreamProtocolMQTT}, http11, "", 500, codeFault, nil, false},
		{"unserved protocol", handlertest.Route{Protocol: v1alpha1.UpstreamProtocolAI, Forward: forward}, http11, "", 500, codeFault, nil, false},
		{"unserved protocol upgrade", handlertest.Route{Protocol: v1alpha1.UpstreamProtocolWebSocket}, http11, "websocket", 500, codeFault, nil, false},
		{"nothing to forward", handlertest.Route{}, http11, "", 500, codeFault, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			served = nil
			var phases []string
			tt.route.Name = "r"
			tt.route.Policies = []*snapshot.Policy{
				handlertest.Policy("log", phase.ClassTransform, v1alpha1.PolicyTypeHeaders, phaseLog(&phases, "log"), phase.OnRequestHeaders, phase.OnResponse),
			}
			k := newKit(t)
			k.publish(handlertest.Spec{Routes: []handlertest.Route{tt.route}})
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader("{}"))
			r.ProtoMajor, r.ProtoMinor = tt.version/10, tt.version%10
			if tt.upgrade != "" {
				r.Header.Set("Connection", "Upgrade")
				r.Header.Set("Upgrade", tt.upgrade)
			}
			res := k.do(r)
			if tt.code != "" {
				wantProblem(t, res, tt.status, tt.code)
			} else if res.Code != tt.status {
				t.Fatalf("status = %d, want %d (body %q)", res.Code, tt.status, res.Body.String())
			}
			if !slices.Equal(served, tt.served) {
				t.Errorf("served by %v, want %v", served, tt.served)
			}
			want := []string{"log " + phase.OnResponse.String()}
			if tt.request {
				want = append([]string{"log " + phase.OnRequestHeaders.String()}, want...)
			}
			if !slices.Equal(phases, want) {
				t.Errorf("Phases ran = %v, want %v", phases, want)
			}
			upgrade, connection := res.Header().Get("Upgrade"), res.Header().Get("Connection")
			if named := tt.code == codeUpgradeRequired && tt.version < http2; named != (upgrade == "websocket") || named != (connection == "Upgrade") {
				t.Errorf("Upgrade %q, Connection %q, want them named: %t", upgrade, connection, named)
			}
		})
	}
}

// TestDecoder checks where a Route's Decoder reads the request: after
// onRequestHeaders, with the body whole, before the first onRequestBody
// Policy; every later Phase reads its value from Exchange.Protocol, and no
// Filter of the next request does.
func TestDecoder(t *testing.T) {
	k := newKit(t)
	type decoded struct{ body string }
	var order []string
	read := func(p phase.Phase, x filter.Exchange) {
		v, _ := x.Protocol().(*decoded)
		if v == nil {
			order = append(order, p.String()+" nothing")
			return
		}
		order = append(order, p.String()+" "+v.body)
	}
	f := filterFunc(func(_ context.Context, p phase.Phase, x filter.Exchange) filter.Result {
		read(p, x)
		return filter.Next()
	})
	dec := handlertest.DecoderFunc(func(ctx context.Context, x filter.Exchange) (any, *filter.Response) {
		b, err := x.Message().Body(ctx)
		if err != nil {
			t.Errorf("Body in Decode: %v", err)
		}
		order = append(order, "decode")
		return &decoded{body: string(b)}, nil
	})
	k.publish(handlertest.Spec{Routes: []handlertest.Route{{
		Name: "r", Protocol: v1alpha1.UpstreamProtocolAI, Decoder: dec, Forward: ok(), Body: snapshot.BodyNeeds{RequestGate: true},
		Policies: []*snapshot.Policy{handlertest.Policy("p", phase.ClassTransform, v1alpha1.PolicyTypeHeaders, f,
			phase.OnRequestHeaders, phase.OnRequestBody, phase.OnRoute, phase.OnResponse, phase.OnLog)},
	}}})
	for _, body := range []string{"one", "two"} {
		order = nil
		if res := k.do(httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(body))); res.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", res.Code)
		}
		want := []string{"onRequestHeaders nothing", "decode", "onRequestBody " + body, "onRoute " + body, "onResponse " + body, "onLog " + body}
		if !slices.Equal(order, want) {
			t.Errorf("order = %v, want %v", order, want)
		}
	}
}

// TestDecoderRefuses checks a request the Decoder refuses: its response
// answers through onResponse, and neither onRequestBody, onRoute nor the
// Forwarder runs.
func TestDecoderRefuses(t *testing.T) {
	k := newKit(t)
	var phases []string
	dec := handlertest.DecoderFunc(func(context.Context, filter.Exchange) (any, *filter.Response) {
		return nil, &filter.Response{Status: http.StatusBadRequest, Code: "RZ-AI-002", Detail: "not strict JSON"}
	})
	forward := handlertest.ForwardFunc(func(context.Context, *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		t.Error("the Forwarder ran on a refused request")
		return textResp(http.StatusOK, ""), nil
	})
	k.publish(handlertest.Spec{Routes: []handlertest.Route{{
		Name: "r", Protocol: v1alpha1.UpstreamProtocolAI, Decoder: dec, Forward: forward, Body: snapshot.BodyNeeds{RequestGate: true},
		Policies: []*snapshot.Policy{handlertest.Policy("p", phase.ClassTransform, v1alpha1.PolicyTypeHeaders, phaseLog(&phases, "p"),
			phase.OnRequestHeaders, phase.OnRequestBody, phase.OnRoute, phase.OnResponse)},
	}}})
	res := k.do(httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader("{")))
	if d := wantProblem(t, res, http.StatusBadRequest, "RZ-AI-002"); d.Detail != "not strict JSON" {
		t.Errorf("detail = %q, want the Decoder's", d.Detail)
	}
	if want := []string{"p onRequestHeaders", "p onResponse"}; !slices.Equal(phases, want) {
		t.Errorf("Phases ran = %v, want %v", phases, want)
	}
}

// TestDecoderAfterBodyLimit checks that a body over
// limits.maxRequestBodyBytes is 413 RZ-RT-003 before the Decoder sees it.
func TestDecoderAfterBodyLimit(t *testing.T) {
	k := newKit(t)
	dec := handlertest.DecoderFunc(func(context.Context, filter.Exchange) (any, *filter.Response) {
		t.Error("the Decoder ran on a body over the limit")
		return nil, nil
	})
	k.publish(handlertest.Spec{Limits: snapshot.Limits{MaxRequestBodyBytes: 4}, Routes: []handlertest.Route{{
		Name: "r", Protocol: v1alpha1.UpstreamProtocolAI, Decoder: dec, Forward: ok(), Body: snapshot.BodyNeeds{RequestGate: true},
	}}})
	res := k.do(httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader("12345")))
	wantProblem(t, res, http.StatusRequestEntityTooLarge, codeBodyTooLarge)
}
