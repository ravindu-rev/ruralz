// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/mcpclient"
	"github.com/ravindu-rev/ruralz/internal/testkit/otlpsink"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
)

// mcpRequestsDoc is the rule about the telemetry of an MCP Server.
const mcpRequestsDoc = "docs/architecture/10-observability.md#mcp-requests"

// TestMCPServerTelemetry checks what the Node tells of the messages to an MCP
// Server, in the names of the OpenTelemetry conventions for MCP: the span of the
// Policy has the method, the version, the tool and the kind of error of each, and
// the metrics count them. What only the client wrote stands in neither: an
// argument, the id of a message, and a method, a tool or a version that the server
// does not have.
func TestMCPServerTelemetry(t *testing.T) {
	t.Parallel()
	node.NeedServed(t, agentTraffic())
	t.Logf("rule: %s", mcpRequestsDoc)
	top := newTopology(t)
	sink, err := top.StartOTLPSink(otlpsink.Config{})
	if err != nil {
		t.Fatal(err)
	}
	g := startTools(t, top, "  telemetry:\n    otlp: {endpoint: \""+sink.URL()+"\"}\n    traceSampling: 1\n")
	const (
		// written is a word of the client's alone, and server the Policy.
		written = "wr1tten"
		server  = "tools"
		july    = mcpclient.Stateless
		// failed is the status of a span that tells of an error.
		failed = "STATUS_CODE_ERROR"
	)
	message := func(method, params string) string {
		return `{"jsonrpc":"2.0","id":"` + written + `","method":"` + method + `","params":{` + params + `}}`
	}
	call := func(tool, arguments string) string {
		return message("tools/call", `"name":"`+tool+`","arguments":{`+arguments+`}`)
	}
	stateless := func(method string) string {
		return message(method, `"_meta":{"io.modelcontextprotocol/protocolVersion":"`+july+`","io.modelcontextprotocol/clientCapabilities":{}}`)
	}
	messages := func(method, version string) string {
		return catalog.AIMCPMessagesTotal + promtext.L("policy", server, "method", method, "version", version).String()
	}
	refused := func(code string) string {
		return catalog.AIMCPRPCErrorsTotal + promtext.L("policy", server, "error", code).String()
	}
	of := func(family, tool string) string { return family + promtext.L("policy", server, "tool", tool).String() }
	const calls, failures = catalog.AIMCPToolDurationSeconds + "_count", catalog.AIMCPToolErrorsTotal
	counted := map[string]float64{}
	for _, tc := range []struct {
		name    string
		version string
		// method is the field Mcp-Method, which 2026-07-28 asks for.
		method string
		body   string
		status int
		// span are the attributes about the message, and counts the metrics that it
		// raises by one.
		span   map[string]string
		counts []string
		// tool is the Route that the call asks, "" for none.
		tool string
	}{
		{
			name: "discovery", version: july, method: "server/discover", body: stateless("server/discover"), status: http.StatusOK,
			span:   map[string]string{catalog.AttrMCPMethod: "server/discover", catalog.AttrMCPVersion: july},
			counts: []string{messages("server/discover", july)},
		},
		{
			name: "a list", version: mcpclient.June, body: message("tools/list", ""), status: http.StatusOK,
			span:   map[string]string{catalog.AttrMCPMethod: "tools/list", catalog.AttrMCPVersion: mcpclient.June},
			counts: []string{messages("tools/list", mcpclient.June)},
		},
		{
			name: "a call", version: mcpclient.November, body: call("find", `"case":"CASE","q":"`+written+`"`), status: http.StatusOK, tool: "find",
			span: map[string]string{
				catalog.AttrMCPMethod: "tools/call", catalog.AttrMCPVersion: mcpclient.November,
				catalog.AttrGenAIOperation: "execute_tool", catalog.AttrMCPTool: "find",
			},
			counts: []string{messages("tools/call", mcpclient.November), of(calls, "find")},
		},
		{
			name: "arguments that the schema refuses", version: mcpclient.November, body: call("add", `"case":"CASE","sku":["`+written+`"]`), status: http.StatusOK,
			span: map[string]string{
				catalog.AttrMCPMethod: "tools/call", catalog.AttrMCPVersion: mcpclient.November,
				catalog.AttrGenAIOperation: "execute_tool", catalog.AttrMCPTool: "add", catalog.AttrErrorType: "tool_error",
			},
			counts: []string{messages("tools/call", mcpclient.November), of(calls, "add"), of(failures, "add")},
		},
		{
			name: "a Route that refuses the caller", version: mcpclient.November, body: call("denied", `"case":"CASE"`), status: http.StatusOK, tool: "denied",
			span: map[string]string{
				catalog.AttrMCPMethod: "tools/call", catalog.AttrMCPVersion: mcpclient.November,
				catalog.AttrGenAIOperation: "execute_tool", catalog.AttrMCPTool: "denied", catalog.AttrErrorType: "tool_error",
			},
			counts: []string{messages("tools/call", mcpclient.November), of(calls, "denied"), of(failures, "denied")},
		},
		{
			name: "a tool that the server does not have", version: mcpclient.November, body: call(written, ""), status: http.StatusOK,
			span: map[string]string{
				catalog.AttrMCPMethod: "tools/call", catalog.AttrMCPVersion: mcpclient.November,
				catalog.AttrGenAIOperation: "execute_tool", catalog.AttrMCPStatus: "-32602",
			},
			counts: []string{messages("tools/call", mcpclient.November), refused("-32602")},
		},
		{
			name: "a method that the server does not have", version: mcpclient.November, body: message(written+"/list", ""), status: http.StatusOK,
			span:   map[string]string{catalog.AttrMCPMethod: "_OTHER", catalog.AttrMCPVersion: mcpclient.November, catalog.AttrMCPStatus: "-32601"},
			counts: []string{messages("_OTHER", mcpclient.November), refused("-32601")},
		},
		{
			name: "a field that differs from the body", version: july, method: written, body: stateless("tools/list"), status: http.StatusBadRequest,
			span: map[string]string{
				catalog.AttrMCPMethod: "tools/list", catalog.AttrMCPVersion: july,
				catalog.AttrMCPStatus: "-32020", catalog.AttrErrorType: "-32020",
			},
			counts: []string{messages("tools/list", july), refused("-32020")},
		},
		{
			name: "a version that the server does not speak", version: written, body: message("ping", ""), status: http.StatusBadRequest,
			span:   map[string]string{catalog.AttrMCPMethod: "ping", catalog.AttrMCPStatus: "-32022", catalog.AttrErrorType: "-32022"},
			counts: []string{messages("ping", "_OTHER"), refused("-32022")},
		},
		{
			name: "no message", version: mcpclient.November, body: `{"` + written + `"`, status: http.StatusBadRequest,
			span:   map[string]string{catalog.AttrMCPStatus: "-32700"},
			counts: []string{refused("-32700")},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, trace := guard(t, spanWait), newTraceID(t)
			header := [][2]string{
				{"Content-Type", jsonType},
				{"X-Api-Key", g.creds.apiKey},
				{"MCP-Protocol-Version", tc.version},
				{"Traceparent", "00-" + trace + "-00f067aa0ba902b7-01"},
			}
			if tc.method != "" {
				header = append(header, [2]string{"Mcp-Method", tc.method})
			}
			body := strings.ReplaceAll(tc.body, "CASE", g.origin.newCase())
			if r := g.do(t, h1, request{Method: http.MethodPost, Target: "/mcp", Header: header, Body: []byte(body)}); r.Status != tc.status {
				t.Fatalf("answer %v, want status %d", r, tc.status)
			}
			for _, name := range tc.counts {
				counted[name]++
			}
			// The span of the Policy, and that of the request, which ends last.
			ours := func(s otlpsink.Span) bool {
				return s.TraceID() == trace && s.Name() == catalog.SpanFilterPrefix+server && s.AttrString(catalog.AttrPhase) == phase.OnRequestBody.String()
			}
			requests := func(s otlpsink.Span) bool {
				return s.TraceID() == trace && s.Kind().String() == "SPAN_KIND_SERVER"
			}
			client := func(s otlpsink.Span) bool { return requests(s) && s.AttrString(catalog.AttrRoute) == "mcp" }
			if err := advancing(ctx, top, func() error {
				_, err := sink.WaitSpans(ctx, 2, func(s otlpsink.Span) bool { return ours(s) || client(s) })
				return err
			}); err != nil {
				t.Fatalf("no span of the Policy: %v\n%s", err, sink.FormatTree(trace))
			}
			spans, whole := sink.FindSpans(ours), sink.FindSpans(client)
			if len(spans) != 1 || len(whole) != 1 {
				t.Fatalf("%d spans of the Policy and %d of the request, want one of each:\n%s", len(spans), len(whole), sink.FormatTree(trace))
			}
			got := map[string]string{}
			for _, key := range []string{
				catalog.AttrMCPMethod, catalog.AttrMCPVersion, catalog.AttrGenAIOperation, catalog.AttrMCPTool, catalog.AttrMCPStatus, catalog.AttrErrorType,
			} {
				if v, ok := spans[0].Attr(key); ok {
					got[key] = otlpsink.ValueString(v)
				}
			}
			if !maps.Equal(got, tc.span) {
				t.Errorf("the span says %v, want %v", got, tc.span)
			}
			if status := spans[0].Proto.GetStatus().GetCode().String(); (status == failed) != (tc.span[catalog.AttrErrorType] != "") {
				t.Errorf("the span ends with %s, want an error where it has %s alone", status, catalog.AttrErrorType)
			}
			// The request that a call makes of its Route is one of the same trace.
			var ran []string
			for _, s := range sink.FindSpans(requests) {
				if s.ParentSpanID() == whole[0].SpanID() {
					ran = append(ran, s.AttrString(catalog.AttrRoute))
				}
			}
			if got := strings.Join(ran, " "); got != tc.tool {
				t.Errorf("the requests under that of the client are of the Routes %q, want %q:\n%s", got, tc.tool, sink.FormatTree(trace))
			}
			for _, s := range sink.Trace(trace) {
				if strings.Contains(s.Proto.String(), written) {
					t.Errorf("the span %s holds a text of the client: %v", s.Name(), s.Proto)
				}
			}
		})
	}
	set, got := g.metrics(guard(t, exchangeGuard), t), map[string]float64{}
	for _, name := range []string{catalog.AIMCPMessagesTotal, catalog.AIMCPRPCErrorsTotal, calls, failures} {
		for _, s := range set.Samples(name, nil) {
			if s.Value != 0 {
				got[name+s.Labels.String()] = s.Value
			}
		}
	}
	if !maps.Equal(got, counted) {
		t.Errorf("the metrics count\n%s\nwant\n%s", listed(got), listed(counted))
	}
}

// listed writes the values of m on a line each, by name.
func listed(m map[string]float64) string {
	var b strings.Builder
	for _, name := range slices.Sorted(maps.Keys(m)) {
		fmt.Fprintf(&b, "%s %v\n", name, m[name])
	}
	return b.String()
}
