// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package tracing

import (
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
)

// pauseRequest is a request of the REST API, whose credentials no span may
// tell.
func pauseRequest() Request {
	return Request{
		Header: http.Header{"Authorization": {"Bearer s3cret"}, "Cookie": {"ruralz-session=s3cret"}, "X-Ruralz-Totp": {"123456"}}, Method: http.MethodPost, Route: "/api/v1/rollouts/{id}/pause", Operation: "rollouts.pause",
		Scheme: "https", Host: "control.example:8090", Protocol: "HTTP/2.0", Client: "192.0.2.7:52110", UserAgent: "ruralz/0.2.0",
	}
}

// TestStartRequest: a request has one SERVER span, which the context it is
// served in names, with the HTTP attributes, the pattern of its path, its
// operation and how it was answered, and no other header field. Its status
// is Error only where Ruralz Control failed.
func TestStartRequest(t *testing.T) {
	str, num := attribute.StringValue, attribute.IntValue
	base := map[attribute.Key]attribute.Value{
		"http.request.method":      str("POST"),
		"http.route":               str("/api/v1/rollouts/{id}/pause"),
		"ruralz.operation":         str("rollouts.pause"),
		"url.scheme":               str("https"),
		"server.address":           str("control.example"),
		"server.port":              num(8090),
		"client.address":           str("192.0.2.7"),
		"client.port":              num(52110),
		"network.protocol.version": str("2"),
		"user_agent.original":      str("ruralz/0.2.0"),
	}
	for _, tc := range []struct {
		name   string
		change func(*Request)
		end    RequestEnd
		span   string
		more   map[attribute.Key]attribute.Value
		less   []attribute.Key
		state  codes.Code
	}{
		{
			name: "served", end: RequestEnd{Status: http.StatusOK}, span: "POST /api/v1/rollouts/{id}/pause",
			more: map[attribute.Key]attribute.Value{"http.response.status_code": num(200)},
		},
		{
			name: "refused", end: RequestEnd{Status: http.StatusConflict, Code: "RZ-CP-008"}, span: "POST /api/v1/rollouts/{id}/pause",
			more: map[attribute.Key]attribute.Value{"http.response.status_code": num(409), "ruralz.code": str("RZ-CP-008")},
		},
		{
			name: "failed", end: RequestEnd{Status: http.StatusServiceUnavailable, Code: "RZ-CP-004"}, span: "POST /api/v1/rollouts/{id}/pause",
			more: map[attribute.Key]attribute.Value{
				"http.response.status_code": num(503), "ruralz.code": str("RZ-CP-004"), "error.type": str("503"),
			},
			state: codes.Error,
		},
		{
			name: "broken off", end: RequestEnd{Status: http.StatusOK, Code: "RZ-CP-015", Aborted: true}, span: "POST /api/v1/rollouts/{id}/pause",
			more: map[attribute.Key]attribute.Value{
				"http.response.status_code": num(200), "ruralz.code": str("RZ-CP-015"), "error.type": str(ErrorAborted),
			},
			state: codes.Error,
		},
		{
			name: "broken off without a status", end: RequestEnd{Aborted: true}, span: "POST /api/v1/rollouts/{id}/pause",
			more: map[attribute.Key]attribute.Value{"error.type": str(ErrorAborted)}, state: codes.Error,
		},
		{
			name: "no operation", change: func(r *Request) { r.Route, r.Operation = "", "_unmatched" },
			end: RequestEnd{Status: http.StatusNotFound, Code: "RZ-CP-025"}, span: "POST",
			more: map[attribute.Key]attribute.Value{
				"http.response.status_code": num(404), "ruralz.code": str("RZ-CP-025"), "ruralz.operation": str("_unmatched"),
			},
			less: []attribute.Key{"http.route"},
		},
		{
			name: "another method", change: func(r *Request) { r.Method, r.Route, r.Operation = "BREW", "", "_unmatched" },
			end: RequestEnd{Status: http.StatusMethodNotAllowed}, span: MethodOther,
			more: map[attribute.Key]attribute.Value{
				"http.request.method": str(MethodOther), "http.request.method_original": str("BREW"),
				"http.response.status_code": num(405), "ruralz.operation": str("_unmatched"),
			},
			less: []attribute.Key{"http.route"},
		},
		{
			name: "a Host with a user and no port", change: func(r *Request) { r.Host = "ana:S3cret@control.example" },
			end: RequestEnd{Status: http.StatusOK}, span: "POST /api/v1/rollouts/{id}/pause",
			more: map[attribute.Key]attribute.Value{"http.response.status_code": num(200)}, less: []attribute.Key{"server.port"},
		},
		{
			name: "IPv6", change: func(r *Request) { r.Host, r.Client = "[2001:db8::1]", "[2001:db8::7]:52110" },
			end: RequestEnd{Status: http.StatusOK}, span: "POST /api/v1/rollouts/{id}/pause",
			more: map[attribute.Key]attribute.Value{
				"http.response.status_code": num(200), "server.address": str("2001:db8::1"), "client.address": str("2001:db8::7"),
			},
			less: []attribute.Key{"server.port"},
		},
		{
			name: "nothing known of the client", change: func(r *Request) { r.Host, r.Client, r.UserAgent = "", "", "" },
			end: RequestEnd{Status: http.StatusOK}, span: "POST /api/v1/rollouts/{id}/pause",
			more: map[attribute.Key]attribute.Value{"http.response.status_code": num(200)},
			less: []attribute.Key{"server.address", "server.port", "client.address", "client.port", "user_agent.original"},
		},
		{
			name: "a long User-Agent", change: func(r *Request) { r.UserAgent = strings.Repeat("a", 300) },
			end: RequestEnd{Status: http.StatusOK}, span: "POST /api/v1/rollouts/{id}/pause",
			more: map[attribute.Key]attribute.Value{
				"http.response.status_code": num(200), "user_agent.original": str(strings.Repeat("a", MaxAttributeValueLen)),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr, mem := newMemTracer(t, Options{})
			r := pauseRequest()
			if tc.change != nil {
				tc.change(&r)
			}
			ctx, served := tr.StartRequest(t.Context(), r)
			running := trace.SpanContextFromContext(ctx)
			served.End(tc.end)
			spans := flushed(t.Context(), t, tr, mem)
			if len(spans) != 1 {
				t.Fatalf("%d spans, want 1", len(spans))
			}
			s := spans[0]
			if s.Name != tc.span || s.SpanKind != trace.SpanKindServer || s.Parent.IsValid() {
				t.Errorf("the span is %s %q with the parent %v, want a root SERVER span %q", s.SpanKind, s.Name, s.Parent.SpanID(), tc.span)
			}
			if running.SpanID() != s.SpanContext.SpanID() || running.TraceID() != s.SpanContext.TraceID() || served.ID != s.SpanContext.TraceID().String() {
				t.Errorf("the request %s runs under %s of %s, want the span %s of %s", served.ID, running.SpanID(), running.TraceID(), s.SpanContext.SpanID(), s.SpanContext.TraceID())
			}
			want := maps.Clone(base)
			maps.Copy(want, tc.more)
			for _, k := range tc.less {
				delete(want, k)
			}
			got := map[attribute.Key]attribute.Value{}
			for _, kv := range s.Attributes {
				got[kv.Key] = kv.Value
			}
			if !maps.Equal(got, want) {
				t.Errorf("the attributes are %v, want %v", got, want)
			}
			if s.Status.Code != tc.state {
				t.Errorf("the status is %s, want %s", s.Status.Code, tc.state)
			}
		})
	}
}

// TestRequestSampling: a valid traceparent decides on a request's trace
// within the parent cap, a trace that starts here is sampled within the root
// cap, and the decision of a replica that sent the request on takes from
// neither. A request has its ID, and its log records the trace, whatever was
// decided.
func TestRequestSampling(t *testing.T) {
	for _, tc := range []struct {
		name         string
		header       http.Header
		forwarded    bool
		off          bool
		spans        int
		root, parent uint64
	}{
		{name: "no trace context", header: header(), spans: 2, root: 3},
		{name: "a sampled parent", header: header(HeaderTraceparent, tpSampled), spans: 2, parent: 3},
		{name: "a parent that is not sampled", header: header(HeaderTraceparent, tpUnsampled)},
		{name: "a malformed parent", header: header(HeaderTraceparent, tpSampled+"-"), spans: 2, root: 3},
		{name: "two parents", header: header(HeaderTraceparent, tpSampled, HeaderTraceparent, tpSampled), spans: 2, root: 3},
		{name: "sampled by a replica", header: header(HeaderTraceparent, tpSampled), forwarded: true, spans: 5},
		{name: "not sampled by a replica", header: header(HeaderTraceparent, tpUnsampled), forwarded: true},
		{name: "a replica without a trace", header: header(), forwarded: true, spans: 2, root: 3},
		{name: "without an exporter", header: header(HeaderTraceparent, tpSampled), forwarded: true, off: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var c testCounters
			clk := clocktest.New(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
			tr, mem := newMemTracer(t, Options{Clock: clk, Counters: c.wire(), RootPerSecond: 2, ParentPerSecond: 2})
			if tc.off {
				tr.SetExporter(nil)
			}
			_, pid, flags, valid := ParseTraceparent(tc.header.Get(HeaderTraceparent))
			valid = valid && len(tc.header[HeaderTraceparent]) == 1
			ids := map[string]bool{}
			for range 5 {
				r := pauseRequest()
				r.Header, r.Forwarded = tc.header, tc.forwarded
				ctx, served := tr.StartRequest(t.Context(), r)
				if sc := trace.SpanContextFromContext(ctx); sc.TraceID().String() != served.ID || !sc.SpanID().IsValid() || sc.SpanID() == trace.SpanID(pid) {
					t.Errorf("the request %s runs under the span %s of %s", served.ID, sc.SpanID(), sc.TraceID())
				} else if ids[sc.SpanID().String()] {
					t.Errorf("two requests are the span %s", sc.SpanID())
				} else {
					ids[sc.SpanID().String()] = true
				}
				if (served.ID == testTraceIDHex) != valid || len(served.ID) != 32 {
					t.Errorf("the request's ID is %s, want the client's trace: %t", served.ID, valid)
				}
				sent := header()
				served.Inject(sent)
				if _, _, fl, ok := ParseTraceparent(sent.Get(HeaderTraceparent)); !ok || !strings.HasPrefix(sent.Get(HeaderTraceparent), "00-"+served.ID+"-") ||
					tc.forwarded && valid && fl != flags {
					t.Errorf("the request is sent on with %q", sent.Get(HeaderTraceparent))
				}
				served.End(RequestEnd{Status: http.StatusOK})
			}
			spans := flushed(t.Context(), t, tr, mem)
			for _, s := range spans {
				if s.Parent.IsValid() != valid || valid && (s.Parent.SpanID() != trace.SpanID(pid) || !s.Parent.IsRemote()) {
					t.Errorf("the span has the parent %v, want the client's: %t", s.Parent.SpanID(), valid)
				}
			}
			if len(spans) != tc.spans || c.root.Load() != tc.root || c.parent.Load() != tc.parent {
				t.Errorf("%d spans, %d over the root cap and %d over the parent cap, want %d, %d and %d",
					len(spans), c.root.Load(), c.parent.Load(), tc.spans, tc.root, tc.parent)
			}
		})
	}
}

// TestForwardedRequest: a request that a replica sends on to another is one
// trace with a span of each, the second under the first, and one ID. What
// the client sent of its own goes no further.
func TestForwardedRequest(t *testing.T) {
	const state = "congo=t61rcWkgMzE"
	for _, tc := range []struct {
		name   string
		client http.Header
		state  string
		spans  int
	}{
		{"a trace of the client", header(HeaderTraceparent, tpSampled, HeaderTracestate, state), state, 1},
		{"a trace that starts here", header(HeaderTracestate, state), "", 1},
		{"a trace the client does not sample", header(HeaderTraceparent, tpUnsampled), "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			follower, first := newMemTracer(t, Options{})
			leader, second := newMemTracer(t, Options{})
			r := pauseRequest()
			r.Header = tc.client
			_, in := follower.StartRequest(t.Context(), r)
			sent := tc.client.Clone()
			in.Inject(sent)
			if sent.Get(HeaderTracestate) != tc.state || sent.Get(HeaderTraceparent) == tc.client.Get(HeaderTraceparent) {
				t.Errorf("the request is sent on with %v", sent)
			}
			r.Header, r.Forwarded = sent, true
			_, on := leader.StartRequest(t.Context(), r)
			on.End(RequestEnd{Status: http.StatusOK})
			in.End(RequestEnd{Status: http.StatusOK})
			if in.ID != on.ID {
				t.Errorf("the request is %s on one replica and %s on the other", in.ID, on.ID)
			}
			outer, inner := flushed(t.Context(), t, follower, first), flushed(t.Context(), t, leader, second)
			if len(outer) != tc.spans || len(inner) != tc.spans {
				t.Fatalf("%d and %d spans, want %d of each", len(outer), len(inner), tc.spans)
			}
			if tc.spans == 0 {
				return
			}
			if a, b := outer[0].SpanContext, inner[0]; b.SpanContext.TraceID() != a.TraceID() || b.Parent.SpanID() != a.SpanID() {
				t.Errorf("the leader's span is under %s of %s, want %s of %s", b.Parent.SpanID(), b.SpanContext.TraceID(), a.SpanID(), a.TraceID())
			}
		})
	}
}
