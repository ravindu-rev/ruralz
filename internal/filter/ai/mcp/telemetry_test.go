// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// counter counts into a map: as a histogram the values, and what they add up to.
type counter struct {
	counts map[string]uint64
	name   string
}

// Add implements emit.Counter.
func (c counter) Add(_ emit.Stripe, n uint64) { c.counts[c.name] += n }

// Record implements emit.Histogram.
func (c counter) Record(_ emit.Stripe, n uint64) {
	c.counts[c.name]++
	c.counts[c.name+" took"] += n
}

// RecordExemplar implements emit.Histogram.
func (c counter) RecordExemplar(s emit.Stripe, n uint64, _ emit.Exemplar) { c.Record(s, n) }

// observed builds the server of the config doc with metrics that count into the
// map it returns, under the values of their labels, and with a clock that stands
// still but for a test that moves it.
func observed(t *testing.T, doc string) (*Filter, map[string]uint64, *clocktest.Fake) {
	t.Helper()
	counts, fake := map[string]uint64{}, clocktest.New(time.Unix(1, 0))
	env := envOf(t, doc)
	env.Clock, env.Metrics = fake, &emit.PolicyMetrics{AI: emit.NoopPolicyAI()}
	m := &env.Metrics.AI.MCP
	for i, method := range catalog.AIMCPMethods() {
		for j, version := range catalog.AIMCPVersions() {
			m.Messages[i][j] = counter{counts, method + " " + version}
		}
	}
	for i, code := range catalog.AIMCPErrors() {
		m.Errors[i] = counter{counts, "error " + code}
	}
	for _, tool := range configOf(t, doc).Tools {
		m.Tools = append(m.Tools, emit.AIMCPToolMetrics{
			Duration: counter{counts, "call " + tool.Name}, Errors: counter{counts, "failed " + tool.Name},
		})
	}
	return build(t, env), counts, fake
}

// told returns what m holds, each entry as its name and its value, by name.
func told[V any](m map[string]V) string {
	var out []string
	for _, k := range slices.Sorted(maps.Keys(m)) {
		out = append(out, fmt.Sprintf("%s=%v", k, m[k]))
	}
	return strings.Join(out, " | ")
}

// TestTelemetryNames: what the server serves are the values that the labels of its
// metrics have, in the same order, and the names of the conventions.
func TestTelemetryNames(t *testing.T) {
	served := []string{methodDiscover, methodInitialize, methodPing, methodList, methodCall}
	if got := catalog.AIMCPMethods(); !slices.Equal(got[:len(served)], served) || got[emit.AIMCPToolsCall] != methodCall {
		t.Errorf("methods of the metrics %q, want first those that the server answers %q", got, served)
	}
	if got, want := catalog.AIMCPVersions(), append(versions(), catalog.MCPOther); !slices.Equal(got, want) {
		t.Errorf("versions of the metrics %q, want %q", got, want)
	}
	codes := []int{rpcParse, rpcInvalidRequest, rpcMethodNotFound, rpcInvalidParams, rpcHeaderMismatch, rpcUnsupportedVersion}
	var want []string
	for _, code := range codes {
		want = append(want, strconv.Itoa(code))
	}
	if got := catalog.AIMCPErrors(); !slices.Equal(got, want) {
		t.Errorf("errors of the metrics %q, want the codes that the server answers with %q", got, want)
	}
}

// TestTelemetry pins what the metrics and the span of the Policy tell of each kind
// of request (docs/architecture/10-observability.md "MCP requests"): each message
// once with its method and version, the error of an answer, and each call of a tool
// with its time, whatever became of it. A method, a version and a tool that only
// the client named, and what it sent and got, stand nowhere.
func TestTelemetry(t *testing.T) {
	const (
		took = 250 * time.Millisecond
		call = "mcp.method.name=tools/call | mcp.protocol.version=2026-07-28"
	)
	withOutput := strings.Replace(orders, `"description": "Place an order.",`, `"description": "Place an order.", "outputSchema": {"type": "object", "required": ["id"]},`, 1)
	initialize := func(v string, fields ...string) *filtertest.Exchange {
		return request(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{`+v+`"capabilities":{}}}`, fields...)
	}
	create := func(arguments string) *filtertest.Exchange {
		return stateless("tools/call", `,"name":"create_order","arguments":`+arguments, headerName, "create_order")
	}
	exhausted := func(x *filtertest.Exchange) *filtertest.Exchange {
		x.Budget.Exhausted = true
		return x
	}
	for _, tc := range []struct {
		name string
		x    *filtertest.Exchange
		// answer is what the Routes answer, which takes them a while.
		answer        func(x *filtertest.Exchange) (*filter.InternalResponse, error)
		metrics, span string
		undecided     bool
	}{
		{
			name: "discovery", x: stateless("server/discover", ""),
			metrics: "server/discover 2026-07-28=1", span: "mcp.method.name=server/discover | mcp.protocol.version=2026-07-28",
		},
		{
			name: "a list in 2026-07-28", x: stateless("tools/list", ""),
			metrics: "tools/list 2026-07-28=1", span: "mcp.method.name=tools/list | mcp.protocol.version=2026-07-28",
		},
		{
			name: "a list in 2025-11-25", x: earlier("tools/list", ""),
			metrics: "tools/list 2025-11-25=1", span: "mcp.method.name=tools/list | mcp.protocol.version=2025-11-25",
		},
		{
			name: "a list in 2025-06-18", x: request(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, headerVersion, versionJune),
			metrics: "tools/list 2025-06-18=1", span: "mcp.method.name=tools/list | mcp.protocol.version=2025-06-18",
		},
		{
			name: "a ping", x: earlier("ping", ""),
			metrics: "ping 2025-11-25=1", span: "mcp.method.name=ping | mcp.protocol.version=2025-11-25",
		},
		{
			name: "a handshake", x: initialize(`"protocolVersion":"2025-06-18",`),
			metrics: "initialize 2025-06-18=1", span: "mcp.method.name=initialize | mcp.protocol.version=2025-06-18",
		},
		{
			name: "a handshake in a version not served, which the answer replaces", x: initialize(`"protocolVersion":"1999-01-01",`),
			metrics: "initialize 2025-11-25=1", span: "mcp.method.name=initialize | mcp.protocol.version=2025-11-25",
		},
		{
			name: "a handshake without a version", x: initialize(""),
			metrics: "error -32602=1 | initialize _OTHER=1", span: "mcp.method.name=initialize | rpc.status_code=-32602",
		},
		{
			name: "a client that is ready", x: request(`{"jsonrpc":"2.0","method":"notifications/initialized"}`, headerVersion, versionLatest),
			metrics: "notifications/initialized 2025-11-25=1", span: "mcp.method.name=notifications/initialized | mcp.protocol.version=2025-11-25",
		},
		{
			name: "a client that left", x: request(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"r-1","reason":"client text"}}`, headerVersion, versionStateless), //nolint:misspell // the word of MCP.
			metrics: "notifications/cancelled 2026-07-28=1", span: "mcp.method.name=notifications/cancelled | mcp.protocol.version=2026-07-28", //nolint:misspell // the word of MCP.
		},
		{
			name: "a method of MCP that the server does not have", x: stateless("resources/read", `,"uri":"file:///client-text"`),
			metrics: "_OTHER 2026-07-28=1 | error -32601=1", span: "mcp.method.name=resources/read | mcp.protocol.version=2026-07-28 | rpc.status_code=-32601",
		},
		{
			name: "a method of the client's own", x: earlier("client/text", ""),
			metrics: "_OTHER 2025-11-25=1 | error -32601=1", span: "mcp.method.name=_OTHER | mcp.protocol.version=2025-11-25 | rpc.status_code=-32601",
		},
		{
			name: "a notification of the client's own", x: request(`{"jsonrpc":"2.0","method":"notifications/client-text"}`, headerVersion, versionLatest),
			metrics: "_OTHER 2025-11-25=1", span: "mcp.method.name=_OTHER | mcp.protocol.version=2025-11-25",
		},
		{
			name: "a body that is no JSON", x: request(`client text`, headerVersion, versionLatest),
			metrics: "error -32700=1", span: "rpc.status_code=-32700",
		},
		{
			name: "a batch", x: request(`[{"jsonrpc":"2.0","id":1,"method":"tools/call"}]`, headerVersion, versionLatest),
			metrics: "error -32600=1", span: "rpc.status_code=-32600",
		},
		{
			name: "a body that is no JSON by its field", x: request(`{"jsonrpc":"2.0","id":1,"method":"ping"}`, headerVersion, versionLatest, "Content-Type", "text/plain"),
			metrics: "error -32600=1", span: "rpc.status_code=-32600",
		},
		{
			name: "a version not served", x: request(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, headerVersion, "client text"),
			metrics: "error -32022=1 | tools/list _OTHER=1", span: "error.type=-32022 | mcp.method.name=tools/list | rpc.status_code=-32022",
		},
		{
			name: "no version", x: request(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`),
			metrics: "error -32020=1 | tools/list _OTHER=1", span: "error.type=-32020 | mcp.method.name=tools/list | rpc.status_code=-32020",
		},
		{
			name: "a field that says something else than the body", x: stateless("tools/call", `,"name":"create_order"`, headerName, "client text"),
			metrics: "error -32020=1 | tools/call 2026-07-28=1",
			span:    "error.type=-32020 | gen_ai.operation.name=execute_tool | gen_ai.tool.name=create_order | " + call + " | rpc.status_code=-32020",
		},
		{
			name: "a tool that the server does not have", x: stateless("tools/call", `,"name":"client text","arguments":{}`, headerName, "client text"),
			metrics: "error -32602=1 | tools/call 2026-07-28=1", span: "gen_ai.operation.name=execute_tool | " + call + " | rpc.status_code=-32602",
		},
		{
			name: "arguments that are no object", x: create(`["client text"]`),
			metrics: "error -32602=1 | tools/call 2026-07-28=1",
			span:    "gen_ai.operation.name=execute_tool | gen_ai.tool.name=create_order | " + call + " | rpc.status_code=-32602",
		},
		{
			name: "a call", x: create(`{"sku":"client text"}`),
			answer: func(*filtertest.Exchange) (*filter.InternalResponse, error) {
				return &filter.InternalResponse{Status: http.StatusCreated, Body: []byte(`{"id":"answer text"}`)}, nil
			},
			metrics: "call create_order=1 | call create_order took=250000000 | tools/call 2026-07-28=1",
			span:    "gen_ai.operation.name=execute_tool | gen_ai.tool.name=create_order | " + call,
		},
		{
			name: "a call in an earlier version", x: earlier("tools/call", `{"name":"get_order","arguments":{"orderId":"client text"}}`),
			answer: func(*filtertest.Exchange) (*filter.InternalResponse, error) {
				return &filter.InternalResponse{Status: http.StatusOK, Body: []byte("answer text")}, nil
			},
			metrics: "call get_order=1 | call get_order took=250000000 | tools/call 2025-11-25=1",
			span:    "gen_ai.operation.name=execute_tool | gen_ai.tool.name=get_order | mcp.method.name=tools/call | mcp.protocol.version=2025-11-25",
		},
		{
			name: "arguments that the schema refuses", x: create(`{"sku":1}`),
			metrics: "call create_order=1 | call create_order took=0 | failed create_order=1 | tools/call 2026-07-28=1",
			span:    "error.type=tool_error | gen_ai.operation.name=execute_tool | gen_ai.tool.name=create_order | " + call,
		},
		{
			name: "a Route that refuses", x: create(`{}`),
			answer: func(*filtertest.Exchange) (*filter.InternalResponse, error) {
				return &filter.InternalResponse{Status: http.StatusNotFound, Body: []byte("answer text")}, nil
			},
			metrics: "call create_order=1 | call create_order took=250000000 | failed create_order=1 | tools/call 2026-07-28=1",
			span:    "error.type=tool_error | gen_ai.operation.name=execute_tool | gen_ai.tool.name=create_order | " + call,
		},
		{
			name: "a response that the output schema refuses", x: create(`{}`),
			answer: func(*filtertest.Exchange) (*filter.InternalResponse, error) {
				return &filter.InternalResponse{Status: http.StatusOK, Body: []byte(`{"answer":"text"}`)}, nil
			},
			metrics: "call create_order=1 | call create_order took=250000000 | failed create_order=1 | tools/call 2026-07-28=1",
			span:    "error.type=tool_error | gen_ai.operation.name=execute_tool | gen_ai.tool.name=create_order | " + call,
		},
		{
			name: "a request that ended before its Route answered", x: create(`{}`), undecided: true,
			answer:  func(*filtertest.Exchange) (*filter.InternalResponse, error) { return nil, errors.New("answer text") },
			metrics: "call create_order=1 | call create_order took=250000000 | tools/call 2026-07-28=1",
			span:    "gen_ai.operation.name=execute_tool | gen_ai.tool.name=create_order | " + call,
		},
		{
			name: "a failed call that the Node has no room to answer", x: create(`{}`), undecided: true,
			answer: func(x *filtertest.Exchange) (*filter.InternalResponse, error) {
				exhausted(x)
				return &filter.InternalResponse{Status: http.StatusNotFound, Body: []byte("answer text")}, nil
			},
			metrics: "call create_order=1 | call create_order took=250000000 | tools/call 2026-07-28=1",
			span:    "gen_ai.operation.name=execute_tool | gen_ai.tool.name=create_order | " + call,
		},
		{
			name: "a refusal that the Node has no room to answer", x: exhausted(request(`client text`, headerVersion, versionLatest)), undecided: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, counts, fake := observed(t, withOutput)
			tc.x.InternalFn = func(context.Context, *filter.InternalRequest) (*filter.InternalResponse, error) {
				if tc.answer == nil {
					t.Error("a Route ran, want none")
					return nil, filter.ErrNotAvailable
				}
				fake.Advance(took)
				return tc.answer(tc.x)
			}
			for _, p := range []phase.Phase{phase.OnRequestHeaders, phase.OnRequestBody} {
				r := f.Handle(t.Context(), p, tc.x)
				if p == phase.OnRequestBody && (r.Outcome == filter.CannotDecide) != tc.undecided {
					t.Errorf("Handle = %+v, want it undecided: %v", r, tc.undecided)
				}
			}
			if got := told(counts); got != tc.metrics {
				t.Errorf("metrics\n%s\nwant\n%s", got, tc.metrics)
			}
			if got := told(tc.x.Annotations); got != tc.span {
				t.Errorf("span\n%s\nwant\n%s", got, tc.span)
			}
		})
	}
}

// TestTelemetryOfHeaders: a request that is refused before its body is there is no
// message, and counts as none.
func TestTelemetryOfHeaders(t *testing.T) {
	for name, change := range map[string]func(x *filtertest.Exchange){
		"a GET":          func(x *filtertest.Exchange) { x.MethodV = http.MethodGet },
		"another origin": func(x *filtertest.Exchange) { x.Hdr.Set("Origin", "https://client-text.example") },
	} {
		f, counts, _ := observed(t, orders)
		x := stateless("tools/list", "")
		change(x)
		if r := f.Handle(t.Context(), phase.OnRequestHeaders, x); r.Outcome != filter.Respond {
			t.Errorf("%s: Handle = %+v, want a refusal", name, r)
		}
		if len(counts) != 0 || len(x.Annotations) != 0 {
			t.Errorf("%s: metrics %s, span %s, want nothing", name, told(counts), told(x.Annotations))
		}
	}
}

// TestWithoutMetrics: a Filter that is built without handles, or with those of
// another number of tools, answers as any other.
func TestWithoutMetrics(t *testing.T) {
	for name, m := range map[string]*emit.PolicyMetrics{
		"none": nil, "no tools": {AI: emit.NoopPolicyAI()},
		"more tools": {AI: emit.PolicyAIMetrics{MCP: emit.AIMCPMetrics{
			Messages: emit.NoopPolicyAI().MCP.Messages, Errors: emit.NoopPolicyAI().MCP.Errors, Tools: emit.NoopAIMCPTools(9),
		}}},
	} {
		env := envOf(t, orders)
		env.Metrics = m
		x := reply(earlier("tools/call", `{"name":"create_order"}`), http.StatusOK, "ok")
		if text, isError, _ := resultOf(t, handle(t, build(t, env), x)); isError || text != "ok" {
			t.Errorf("%s: result %q, isError %v", name, text, isError)
		}
	}
}
