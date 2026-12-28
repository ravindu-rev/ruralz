// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/otlpsink"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// Services of the gRPC columns of the Phase mapping. The Route of the first goes
// through a Policy of every Phase and lets only mPut pass, which its descriptors prove
// unary, and that of the second through those that a stream may have. The two others
// have the Policies of the first: a Route that makes calls of the requests of an HTTP
// API, and one that makes such requests of the calls.
const (
	sWhole    = "Whole"
	sStream   = "Stream"
	sRequests = "Requests"
	sAPI      = "API"
)

// callPhasesBundle returns base, the Bundle of the Phase mapping, with the Routes of
// sWhole, sStream, sRequests and sAPI behind the Policies of base, and an Upstream of
// each, at the address shop or api, whose first attempt fails and whose second one does
// not. pins are the descriptors of the services.
func callPhasesBundle(base []byte, pins pinned, shop, api string) []byte {
	const (
		whole    = "[{name: ph-auth}, {name: ph-quota}, {name: ph-route-headers}, {name: ph-body}, {name: ph-route}]"
		upstream = "[{name: ph-up-headers}, {name: ph-up-body}]"
		service  = "{grpc: {service: " + shopPackage + "."
	)
	for _, r := range []struct{ service, match, protocol, address, file, policies, upstream string }{
		{sWhole, service + sWhole + ", method: " + mPut + "}}", "grpc", shop, shopFile, whole, upstream},
		{sStream, service + sStream + "}}", "grpc", shop, shopFile, "[{name: ph-auth}, {name: ph-quota}, {name: ph-route-headers}, {name: ph-route}]", "[{name: ph-up-headers}]"},
		{sRequests, "{path: {prefix: " + apiPath(sRequests) + "/}}", "grpc", shop, nextFile, whole, upstream},
		{sAPI, service + sAPI + "}}", "http", api, nextFile, whole, upstream},
	} {
		base = fmt.Appendf(base, `---
apiVersion: ruralz/v1alpha1
kind: Upstream
metadata: {name: %[1]s}
spec:
  protocol: %[2]s
  connectTimeout: %[3]s
  endpoints: [{address: %[4]q}]
%[5]s  retries:
    attempts: 1
    retryOn: 'response != null && response.status == 503'
  policies: %[6]s
---
apiVersion: ruralz/v1alpha1
kind: Route
metadata: {name: %[1]s}
spec:
  match: %[7]s
  timeout: %[8]s
  policies: %[9]s
  upstreams: [{name: %[1]s}]
`, strings.ToLower(r.service), r.protocol, originConnectTimeout, r.address, describedBy(r.file, pins[r.file]), r.upstream, r.match, callTimeout, r.policies)
	}
	return base
}

// TestCallPhases checks the gRPC columns of
// docs/architecture/07-multi-protocol.md "Filter Chain applicability per protocol",
// each read from the ruralz.filter spans of one sampled call whose first attempt is
// retried. A unary call runs the Phases that an HTTP exchange does, those of the bodies
// among them, and never onChunk, which the Plugin subscribes, and so do a request that
// becomes a call and a call that becomes a request. A stream runs those of the header
// sections, the request ones before its client sent a message, and onChunk for each
// message of either side, under one span. The Node writes one access record of each,
// that of a stream with the number of its messages.
func TestCallPhases(t *testing.T) {
	t.Parallel()
	node.NeedServed(t, grpcRoutes())
	pins := pinned{shopFile: shopSet(t, sWhole, sStream), nextFile: restSet(t, "items", sRequests, sAPI)}
	top := newTopology(t, pins)
	s, o := startShop(t, top, pins[shopFile]), startOrigin(t, top)
	sink, err := top.StartOTLPSink(otlpsink.Config{})
	if err != nil {
		t.Fatal(err)
	}
	apiKey := top.Canary()
	image, trust := pushPlugin(t, top, phasesGuest())
	nodes, err := top.AddNodes(t.Context(), 1, topology.NodeOptions{
		Bundle: callPhasesBundle(phasesBundle(o, sink, apiKey, image), pins, s.addr(shopPlain), o.addr(upH1)), Pinned: pins, Env: trust,
	})
	if err != nil {
		t.Fatal(err)
	}
	g := &callNode{gateway: &gateway{top: top, node: nodes[0], origin: o, tls: top.ClientTLS()}, shop: s, apiKey: apiKey}
	whole := []phaseCall{
		{"ph-auth", "onRequestHeaders", 0},
		{"ph-quota", "onRequestHeaders", 0},
		{"ph-route-headers", "onRequestHeaders", 0},
		{"ph-body", "onRequestBody", 0},
		{"ph-route", "onRoute", 0},
		{"ph-up-headers", "onUpstreamRequest", 1},
		{"ph-up-headers", "onUpstreamResponseHeaders", 1},
		{"ph-up-headers", "onUpstreamRequest", 2},
		{"ph-up-headers", "onUpstreamResponseHeaders", 2},
		{"ph-up-body", "onUpstreamResponseBody", 2},
		{"ph-route-headers", "onResponse", 0},
	}
	t.Run("a request that becomes a call", func(t *testing.T) {
		t.Logf("rule: %s, columns HTTP and gRPC unary", phasesDoc)
		ctx, trace := guard(t, spanWait), newTraceID(t)
		req := request{Method: http.MethodPut, Target: apiPath(sRequests) + "/items/pen", Header: append(g.traced(trace), jsonBody()), Body: []byte("{}")}
		var r *response
		if err := advancing(ctx, top, func() error { r = g.do(t, h2c, req); return nil }); err != nil {
			t.Fatal(err)
		}
		wantJSON(t, r, http.StatusOK, `{"name":"pen","tags":["Put"]}`)
		g.wantPhases(t, sink, trace, 0, whole)
	})
	for _, by := range speakers() {
		t.Run("a call that becomes a request in "+by.String(), func(t *testing.T) {
			t.Logf("rule: %s, columns HTTP and gRPC unary", phasesDoc)
			ctx, trace := guard(t, spanWait), newTraceID(t)
			a := jsonAnswer(http.StatusOK, `{"count":3}`)
			a.flaky = true
			o.answers(trace, a)
			c := rpc{by: by, service: sAPI, method: mPut, header: g.traced(trace), msgs: []string{item("pen", 2)}}
			var got *outcome
			if err := advancing(ctx, top, func() error { got = g.invoke(t, h2c, c); return nil }); err != nil {
				t.Fatal(err)
			}
			c.wantReplies(t, got, []string{counted(3)})
			g.wantPhases(t, sink, trace, 0, whole)
		})
		t.Run("gRPC unary in "+by.String(), func(t *testing.T) {
			t.Logf("rule: %s, column gRPC unary", phasesDoc)
			ctx, trace := guard(t, spanWait), newTraceID(t)
			c := rpc{by: by, service: sWhole, method: mPut, header: g.traced(trace), msgs: []string{item("pen", 2)}}
			var o *outcome
			if err := advancing(ctx, top, func() error { o = g.invoke(t, h2c, c); return nil }); err != nil {
				t.Fatal(err)
			}
			c.wantReplies(t, o, replies(mPut, c.msgs))
			g.wantPhases(t, sink, trace, 0, whole)
		})
		t.Run("gRPC stream in "+by.String(), func(t *testing.T) {
			t.Logf("rule: %s, column gRPC stream", phasesDoc)
			ctx, trace := guard(t, spanWait), newTraceID(t)
			c := rpc{by: by, service: sStream, method: mChat, header: g.traced(trace)}
			l := g.openCall(ctx, t, h2c, c)
			// The client is silent until the second attempt is there, so its first
			// message is what onChunk runs for first.
			if err := advancing(ctx, top, func() error { s.visit(ctx, t, trace, 2); return nil }); err != nil {
				t.Fatal(err)
			}
			for _, m := range []string{"a", "b"} {
				l.say(m)
				l.hear(ctx, replies(mChat, []string{m})[0])
			}
			l.finish()
			c.wantReplies(t, l.ended(ctx), nil)
			g.wantPhases(t, sink, trace, 2, []phaseCall{
				{"ph-auth", "onRequestHeaders", 0},
				{"ph-quota", "onRequestHeaders", 0},
				{"ph-route-headers", "onRequestHeaders", 0},
				{"ph-route", "onRoute", 0},
				{"ph-up-headers", "onUpstreamRequest", 1},
				{"ph-up-headers", "onUpstreamResponseHeaders", 1},
				{"ph-up-headers", "onUpstreamRequest", 2},
				{"ph-route", "onChunk", 0},
				{"ph-up-headers", "onUpstreamResponseHeaders", 2},
				{"ph-route-headers", "onResponse", 0},
			})
		})
	}
}

// traced returns the fields of a call that the trace ID trace names, with the
// credential of its Route, whose first attempt the shop refuses.
func (g *callNode) traced(trace string) [][2]string {
	return append(asCase(trace, doBusy), [2]string{"X-Api-Key", g.apiKey}, [2]string{"Traceparent", "00-" + trace + "-00f067aa0ba902b7-01"})
}

// wantPhases fails the test unless the ruralz.filter spans of the trace are want in
// order, under two attempts, with one onChunk span for the messages each way of a
// stream, and the Node wrote one access record of it, with that many messages each way.
func (g *callNode) wantPhases(t *testing.T, sink *otlpsink.Sink, trace string, messages int, want []phaseCall) {
	t.Helper()
	ctx := guard(t, spanWait)
	// Beside them there are the server span and one of each attempt.
	if err := advancing(ctx, g.top, func() error {
		_, err := sink.WaitSpans(ctx, len(want)+3, func(s otlpsink.Span) bool { return s.TraceID() == trace })
		return err
	}); err != nil {
		t.Fatalf("spans of trace %s: %v\n%s", trace, err, sink.FormatTree(trace))
	}
	spans := sink.Trace(trace)
	calls, attempts := phaseCalls(t, spans)
	if !slices.Equal(calls, want) || !slices.Equal(attempts, []int{1, 2}) {
		t.Errorf("ruralz.filter spans in order:\n  %v\nunder the attempts %v, want\n  %v\nunder 1 and 2; trace:\n%s", calls, attempts, want, sink.FormatTree(trace))
	}
	for _, s := range spans {
		if s.AttrString(catalog.AttrPhase) != "onChunk" {
			continue
		}
		if n := s.AttrString(catalog.AttrChunkCount); n != strconv.Itoa(2*messages) {
			t.Errorf("the onChunk span covers %q calls, want one for each of %d messages each way", n, messages)
		}
	}
	re := regexp.MustCompile(`"msg":"access","trace_id":"` + trace + `".*`)
	if _, err := g.node.Process().WaitOutput(ctx, re); err != nil {
		t.Fatalf("no access record of trace %s: %v", trace, err)
	}
	out, _ := g.node.Process().Output()
	records := re.FindAllString(string(out), -1)
	if len(records) != 1 {
		t.Fatalf("%d access records of trace %s, want one: onLog runs once", len(records), trace)
	}
	if want := fmt.Sprintf(`"messages_in":%d,"messages_out":%d`, messages, messages); strings.Contains(records[0], want) != (messages > 0) {
		t.Errorf("access record %s, want %s in that of a stream alone", records[0], want)
	}
}
