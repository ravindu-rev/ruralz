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
	"time"

	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/otlpsink"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// phasesDoc is the document of the Phase mapping.
const phasesDoc = "docs/architecture/07-multi-protocol.md#filter-chain-applicability-per-protocol"

// phasesGuest returns the Plugin of the Phase mapping: it exports onRoute and
// onChunk, the Phases only a Plugin subscribes among the served Policy types,
// and continues from both.
func phasesGuest() []byte {
	guest := pluginhosttest.NewGuest()
	for _, export := range []string{"rz_on_route", "rz_on_chunk"} {
		guest.Phase(export, nil, pluginhosttest.I32Const(0))
	}
	return guest.Encode()
}

// phasesBundle renders the Bundle of the Phase mapping: a Route whose
// effective Filter Chain subscribes every Phase, onRoute and onChunk through
// the Plugin of image, to an Upstream that answers 503 to a case's first
// attempt and 200 to the retry, and OTLP trace export to sink. A Node that
// serves WebSocket sessions gets a second Route, /sessions/, to a websocket
// Upstream with the same Policies, but for the two that read a body, which
// validation refuses there, and one that serves GraphQL a Route /operations/ to
// a graphql Upstream with all of them. The Route timeouts and the connectTimeouts
// run on the Node clock, which the test moves while the request runs, so they are
// set well beyond it.
func phasesBundle(o *origin, sink *otlpsink.Sink, apiKey, image string) []byte {
	b := fmt.Appendf(nil, `apiVersion: ruralz/v1alpha1
kind: Gateway
metadata:
  name: phases
spec:
  admin:
    port: 9901
  listeners:
    - name: web
      protocol: http
      port: 8080
  telemetry:
    otlp:
      endpoint: "%s"
    traceSampling: 1
---
apiVersion: ruralz/v1alpha1
kind: Consumer
metadata:
  name: alice
spec:
  credentials:
    apiKeys:
      - name: primary
        hash: "%s"
  quotas:
    - name: daily
      unit: requests
      limit: 1000
      window: 24h
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: ph-auth}
spec:
  type: auth.api-key
  config: {header: x-api-key}
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: ph-quota}
spec:
  type: quota
  config: {consumerQuota: daily}
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: ph-route-headers}
spec:
  type: headers
  config:
    request:
      set: [{name: x-phase-request, value: route}]
    response:
      set: [{name: x-phase-response, value: route}]
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: ph-body}
spec:
  type: transform.request
  config:
    set:
      - target: header
        name: x-phase-body
        valueExpression: '"route"'
---
apiVersion: ruralz/v1alpha1
kind: Plugin
metadata: {name: ph-guest}
spec:
  image: "%s"
  abi: ruralz.plugin.v1
  phases: [onRoute, onChunk]
  capabilities: []
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: ph-route}
spec:
  type: plugin
  plugin: ph-guest
  config: {}
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: ph-up-headers}
spec:
  type: headers
  config:
    request:
      set: [{name: x-phase-attempt, value: upstream}]
    response:
      set: [{name: x-phase-attempt-response, value: upstream}]
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: ph-up-body}
spec:
  type: transform.response
  config:
    set:
      - target: header
        name: x-phase-upstream-body
        valueExpression: '"upstream"'
---
apiVersion: ruralz/v1alpha1
kind: Upstream
metadata:
  name: phases
spec:
  protocol: http
  connectTimeout: %s
  endpoints:
    - address: "%s"
  retries:
    attempts: 1
  policies:
    - name: ph-up-headers
    - name: ph-up-body
---
apiVersion: ruralz/v1alpha1
kind: Route
metadata:
  name: phases
spec:
  match:
    path: {prefix: /phases/}
  timeout: 120s
  policies:
    - name: ph-auth
    - name: ph-quota
    - name: ph-route-headers
    - name: ph-body
    - name: ph-route
  upstreams:
    - name: phases
`, sink.URL(), apiKeyHash(apiKey), image, originConnectTimeout, o.addr(upH1))
	if node.Serves(graphQLRoutes()) {
		b = fmt.Appendf(b, `---
apiVersion: ruralz/v1alpha1
kind: Upstream
metadata:
  name: operations
spec:
  protocol: graphql
  connectTimeout: %s
  endpoints:
    - address: "%s"
  retries:
    attempts: 1
  policies:
    - name: ph-up-headers
    - name: ph-up-body
---
apiVersion: ruralz/v1alpha1
kind: Route
metadata:
  name: operations
spec:
  match:
    path: {prefix: /operations/}
  timeout: 120s
  policies:
    - name: ph-auth
    - name: ph-quota
    - name: ph-route-headers
    - name: ph-body
    - name: ph-route
  upstreams:
    - name: operations
`, originConnectTimeout, o.addr(upH1))
	}
	if !node.Serves(webSockets()) {
		return b
	}
	return fmt.Appendf(b, `---
apiVersion: ruralz/v1alpha1
kind: Upstream
metadata:
  name: sessions
spec:
  protocol: websocket
  connectTimeout: %s
  endpoints:
    - address: "%s"
  retries:
    attempts: 1
  policies:
    - name: ph-up-headers
---
apiVersion: ruralz/v1alpha1
kind: Route
metadata:
  name: sessions
spec:
  match:
    path: {prefix: /sessions/}
  timeout: 120s
  policies:
    - name: ph-auth
    - name: ph-quota
    - name: ph-route-headers
    - name: ph-route
  upstreams:
    - name: sessions
`, originConnectTimeout, o.addr(upH1))
}

// phaseCall is one ruralz.filter span as the Phase mapping reads it.
type phaseCall struct {
	policy, phase string
	// attempt is the ruralz.upstream attempt the span runs under, 0 for a
	// span of the request.
	attempt int
}

// String prints the call for a failure.
func (c phaseCall) String() string {
	if c.attempt > 0 {
		return c.policy + " " + c.phase + " #" + strconv.Itoa(c.attempt)
	}
	return c.policy + " " + c.phase
}

// spanWait bounds the wait for a trace's spans, a hang guard only.
const spanWait = 60 * time.Second

// phaseColumn is a column of the Phase mapping.
type phaseColumn struct {
	name string
	// needs is the item that serves the column, zero for HTTP.
	needs milestone.Item
	// exchange sends the request of the column, sampled and with the API key
	// given, which the origin answers with 503 at first, sees it through to its
	// end and returns its case and its trace.
	exchange func(t *testing.T, g *gateway, apiKey string) (id, trace string)
	// noBody says that the column lacks the Phases that read a body.
	noBody bool
	// in and out are how many messages the exchange has in each direction, each
	// of which passes onChunk behind onResponse.
	in, out int
}

// phaseRequest returns the exchange of a GET of target, whose response is whole
// once it is read.
func phaseRequest(target string) func(t *testing.T, g *gateway, apiKey string) (id, trace string) {
	return func(t *testing.T, g *gateway, apiKey string) (id, trace string) {
		t.Helper()
		id, trace = g.origin.newCase(), newTraceID(t)
		wantOK(t, g.do(t, h1, request{Target: target, Header: withCase(id,
			[2]string{"X-Api-Key", apiKey}, [2]string{"Traceparent", "00-" + trace + "-00f067aa0ba902b7-01"})}))
		return id, trace
	}
}

// phaseSession is the exchange of a WebSocket session with two messages in and
// three out.
func phaseSession(t *testing.T, g *gateway, apiKey string) (id, trace string) {
	t.Helper()
	s := g.open(t, h1, "/sessions/"+bFlakySession, http.Header{"X-Api-Key": {apiKey}}, nil)
	s.works()
	s.works()
	s.passes(s.upstream, s.client, "one more", "one more")
	s.client.Bye(1000, "")
	s.client.WantGoodbye(1000, "")
	s.upstream.WantGoodbye(1000, "")
	return s.id, s.trace
}

// TestPhaseMapping checks the HTTP, GraphQL query, WebSocket and SSE columns of
// docs/architecture/07-multi-protocol.md "Filter Chain applicability per
// protocol", each read from the Phase and order of the ruralz.filter spans of
// one sampled request whose first attempt is retried: onRequestHeaders,
// onRequestBody and onRoute once, the last through a Plugin,
// onUpstreamRequest and onUpstreamResponseHeaders per attempt, under each
// attempt's ruralz.upstream span, onUpstreamResponseBody once, for the
// final response, and onResponse once, in the fixed Phase order with
// Policies in Filter class order. A WebSocket session, whose attempts are its
// dials, has neither Phase that reads a body. The Plugin subscribes onChunk too,
// which never runs on the HTTP response and runs for each event of the event
// stream and each message of the session, one span covering its calls
// (docs/architecture/10-observability.md "Span model"). onLog, which creates no
// span, runs once: the request's one access record, which the Node writes in
// onLog, for an event stream and a session at its end, with the messages in each
// direction.
func TestPhaseMapping(t *testing.T) {
	t.Parallel()
	top := newTopology(t)
	o := startOrigin(t, top)
	sink, err := top.StartOTLPSink(otlpsink.Config{})
	if err != nil {
		t.Fatal(err)
	}
	apiKey := top.Canary()
	image, trust := pushPlugin(t, top, phasesGuest())
	nodes, err := top.AddNodes(t.Context(), 1, topology.NodeOptions{Bundle: phasesBundle(o, sink, apiKey, image), Env: trust})
	if err != nil {
		t.Fatal(err)
	}
	g := &gateway{top: top, node: nodes[0], origin: o, tls: top.ClientTLS()}
	for _, c := range []phaseColumn{
		{name: "HTTP", exchange: phaseRequest("/phases/" + bFlaky)},
		{name: "GraphQL query", needs: graphQLRoutes(), exchange: phaseRequest("/operations/" + bFlaky + "?query={me}")},
		{name: "WebSocket", needs: webSockets(), exchange: phaseSession, noBody: true, in: 2, out: 3},
		{name: "SSE", needs: eventStreams(), exchange: phaseRequest("/phases/" + bFlakyEvents), out: 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			node.NeedServed(t, c.needs)
			t.Logf("rule: %s, column %s", phasesDoc, c.name)
			casePhases(t, g, sink, apiKey, c)
		})
	}
}

// casePhases checks column c of the Phase mapping.
func casePhases(t *testing.T, g *gateway, sink *otlpsink.Sink, apiKey string, c phaseColumn) {
	ctx := guard(t, spanWait)
	var id, trace string
	if err := advancing(ctx, g.top, func() error {
		id, trace = c.exchange(t, g, apiKey)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if n := len(g.origin.requests(id)); n != 2 {
		t.Fatalf("the origin saw %d attempts, want the 503 and its retry", n)
	}
	want := []phaseCall{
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
	if c.noBody {
		want = slices.DeleteFunc(want, func(c phaseCall) bool { return strings.HasSuffix(c.phase, "Body") })
	}
	messages := c.in + c.out
	if messages > 0 {
		want = append(want, phaseCall{"ph-route", "onChunk", 0})
	}
	// The Node exports the trace's spans in batches on its own clock: beside
	// the ruralz.filter spans the server span and a ruralz.upstream span per
	// attempt.
	if err := advancing(ctx, g.top, func() error {
		_, err := sink.WaitSpans(ctx, len(want)+3, func(s otlpsink.Span) bool { return s.TraceID() == trace })
		return err
	}); err != nil {
		t.Fatalf("spans of trace %s: %v\n%s", trace, err, sink.FormatTree(trace))
	}
	spans := sink.Trace(trace)
	calls, attempts := phaseCalls(t, spans)
	if !slices.Equal(calls, want) {
		t.Errorf("ruralz.filter spans in order:\n  %v\nwant\n  %v\ntrace:\n%s", calls, want, sink.FormatTree(trace))
	}
	if !slices.Equal(attempts, []int{1, 2}) {
		t.Errorf("ruralz.upstream attempts %v, want 1 and its retry 2", attempts)
	}
	for _, s := range spans {
		if s.AttrString(catalog.AttrPhase) != "onChunk" {
			continue
		}
		if n := s.AttrString(catalog.AttrChunkCount); n != strconv.Itoa(messages) {
			t.Errorf("the onChunk span covers %q calls, want one for each of the %d messages", n, messages)
		}
	}
	re := regexp.MustCompile(`"msg":"access","trace_id":"` + trace + `".*`)
	if _, err := g.node.Process().WaitOutput(guard(t, spanWait), re); err != nil {
		t.Fatalf("no access record of trace %s: %v", trace, err)
	}
	out, _ := g.node.Process().Output()
	records := re.FindAllString(string(out), -1)
	if len(records) != 1 {
		t.Fatalf("%d access records of trace %s, want one: onLog runs once", len(records), trace)
	}
	rec := g.record(t, trace)
	if messages > 0 {
		wantMessages(t, rec, c.in, c.out)
		return
	}
	for _, field := range []string{"messages_in", "messages_out"} {
		if n, ok := rec[field]; ok {
			t.Errorf("access record %v has %s %v, want none on an HTTP response", rec, field, n)
		}
	}
}

// phaseCalls returns the ruralz.filter spans of a trace in start order as
// Policy, Phase and the attempt whose ruralz.upstream span parents them,
// and the attempts of the ruralz.upstream spans in start order.
func phaseCalls(t testing.TB, spans []otlpsink.Span) ([]phaseCall, []int) {
	t.Helper()
	attemptOf := map[string]int{}
	var attempts []int
	for _, s := range spans {
		if strings.HasPrefix(s.Name(), catalog.SpanUpstreamPrefix) {
			n, err := strconv.Atoi(s.AttrString(catalog.AttrAttempt))
			if err != nil {
				t.Fatalf("%s carries attempt %q", s.Name(), s.AttrString(catalog.AttrAttempt))
			}
			attemptOf[s.SpanID()] = n
			attempts = append(attempts, n)
		}
	}
	var calls []phaseCall
	for _, s := range spans {
		if policy, ok := strings.CutPrefix(s.Name(), catalog.SpanFilterPrefix); ok {
			calls = append(calls, phaseCall{policy: policy, phase: s.AttrString(catalog.AttrPhase), attempt: attemptOf[s.ParentSpanID()]})
		}
	}
	return calls, attempts
}
