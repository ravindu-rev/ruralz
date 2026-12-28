// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package tracing

import (
	"maps"
	"net/http"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// TestCallKeys: the keys by which a Node names the attributes of a call are those of
// the OpenTelemetry conventions for RPC.
func TestCallKeys(t *testing.T) {
	for got, want := range map[string]attribute.Key{
		catalog.AttrRPCSystem: semconv.RPCSystemNameKey, catalog.AttrRPCMethod: semconv.RPCMethodKey, catalog.AttrRPCStatus: semconv.RPCResponseStatusCodeKey,
	} {
		if got != string(want) {
			t.Errorf("key %q, want %q", got, want)
		}
	}
	if v := semconv.RPCSystemNameGRPC.Value.AsString(); v != catalog.RPCSystemGRPC {
		t.Errorf("system %q, want %q", catalog.RPCSystemGRPC, v)
	}
}

// enrollRPC is an RPC of the Control Stream.
func enrollRPC() RPC {
	return RPC{Method: "ruralz.control.v1.ControlStream/Enroll", Client: "192.0.2.7:52110"}
}

// TestStartRPC: an RPC has one root SERVER span over the time it ran, which
// the context it runs in names, with the attributes of its method, its
// caller, its end and the Node it served. Its status is Error only where the
// server failed.
func TestStartRPC(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	base := map[attribute.Key]attribute.Value{
		"rpc.system.name": attribute.StringValue("grpc"),
		"rpc.method":      attribute.StringValue("ruralz.control.v1.ControlStream/Enroll"),
		"client.address":  attribute.StringValue("192.0.2.7"),
		"client.port":     attribute.IntValue(52110),
	}
	for _, tc := range []struct {
		name  string
		end   RPCEnd
		more  map[attribute.Key]attribute.Value
		state codes.Code
	}{
		{"served", RPCEnd{Status: "OK", Cluster: "prod-eu", Node: "01J9ZK3M7Q8R2T4V6X8Y0A1B2C"}, map[attribute.Key]attribute.Value{
			"rpc.response.status_code": attribute.StringValue("OK"),
			"ruralz.cluster":           attribute.StringValue("prod-eu"),
			"ruralz.node":              attribute.StringValue("01J9ZK3M7Q8R2T4V6X8Y0A1B2C"),
		}, codes.Unset},
		{"refused", RPCEnd{Status: "UNAUTHENTICATED", Code: "RZ-CP-001"}, map[attribute.Key]attribute.Value{
			"rpc.response.status_code": attribute.StringValue("UNAUTHENTICATED"),
			"ruralz.code":              attribute.StringValue("RZ-CP-001"),
		}, codes.Unset},
		{"failed", RPCEnd{Status: "UNAVAILABLE", Code: "RZ-CP-004"}, map[attribute.Key]attribute.Value{
			"rpc.response.status_code": attribute.StringValue("UNAVAILABLE"),
			"ruralz.code":              attribute.StringValue("RZ-CP-004"),
			"error.type":               attribute.StringValue("UNAVAILABLE"),
		}, codes.Error},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr, mem := newMemTracer(t, Options{})
			// A span of the caller's own context is no parent.
			outer, endOuter := tr.StartRPC(t.Context(), enrollRPC())
			ctx, end := tr.StartRPC(outer, enrollRPC())
			running := trace.SpanContextFromContext(ctx)
			end(tc.end)
			endOuter(RPCEnd{Status: "OK"})
			spans := flushed(t.Context(), t, tr, mem)
			if len(spans) != 2 {
				t.Fatalf("%d spans, want 2", len(spans))
			}
			s := spans[0]
			if s.Name != "ControlStream/Enroll" || s.SpanKind != trace.SpanKindServer || s.Parent.IsValid() {
				t.Errorf("the span is %s %q with the parent %v, want a root SERVER span", s.SpanKind, s.Name, s.Parent.SpanID())
			}
			if !running.IsValid() || running.SpanID() != s.SpanContext.SpanID() || running.TraceID() != s.SpanContext.TraceID() {
				t.Errorf("the RPC runs under the span %s, want %s", running.SpanID(), s.SpanContext.SpanID())
			}
			if s.SpanContext.TraceID() == spans[1].SpanContext.TraceID() {
				t.Error("two RPCs share a trace")
			}
			want := maps.Clone(base)
			maps.Copy(want, tc.more)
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

	t.Run("without an exporter", func(t *testing.T) {
		tr := newTracer(t, Options{})
		ctx, end := tr.StartRPC(t.Context(), enrollRPC())
		end(RPCEnd{Status: "OK"})
		if trace.SpanFromContext(ctx).IsRecording() {
			t.Error("an RPC has a span nothing exports")
		}
		if !trace.SpanContextFromContext(ctx).IsValid() {
			t.Error("the log records of an RPC name no trace")
		}
	})

	t.Run("over the root cap", func(t *testing.T) {
		var c testCounters
		clk := clocktest.New(at)
		tr, mem := newMemTracer(t, Options{Clock: clk, Counters: c.wire(), RootPerSecond: 2})
		for range 5 {
			_, end := tr.StartRPC(t.Context(), enrollRPC())
			end(RPCEnd{Status: "OK"})
		}
		if got := len(flushed(t.Context(), t, tr, mem)); got != 2 || c.root.Load() != 3 {
			t.Errorf("%d spans and %d left out, want 2 and 3", got, c.root.Load())
		}
	})
}

// TestRPCsJoinTheirCallersTrace: a valid traceparent parents the span of an
// RPC and decides whether it is sampled, within the parent cap, and the
// context of an RPC names its trace either way.
func TestRPCsJoinTheirCallersTrace(t *testing.T) {
	const caller = "4bf92f3577b34da6a3ce929d0e0e4736"
	for _, tc := range []struct {
		name, traceparent string
		cap               int
		joins             bool
		spans             int
		over              uint64
	}{
		{name: "a sampled caller", traceparent: "00-" + caller + "-00f067aa0ba902b7-01", joins: true, spans: 3},
		{name: "a caller that is not sampled", traceparent: "00-" + caller + "-00f067aa0ba902b7-00", joins: true},
		{name: "sampled callers over the parent cap", traceparent: "00-" + caller + "-00f067aa0ba902b7-01", cap: 2, joins: true, spans: 2, over: 1},
		{name: "a caller with a malformed traceparent", traceparent: "00-" + caller + "-01", spans: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var c testCounters
			tr, mem := newMemTracer(t, Options{Clock: clocktest.New(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)), Counters: c.wire(), ParentPerSecond: tc.cap})
			for range 3 {
				rpc := enrollRPC()
				rpc.Header = http.Header{HeaderTraceparent: {tc.traceparent}}
				ctx, end := tr.StartRPC(t.Context(), rpc)
				end(RPCEnd{Status: "OK"})
				if in := trace.SpanContextFromContext(ctx); !in.IsValid() || in.TraceID().String() == caller != tc.joins {
					t.Errorf("the RPC runs in the trace %s", in.TraceID())
				}
			}
			spans := flushed(t.Context(), t, tr, mem)
			if len(spans) != tc.spans || c.parent.Load() != tc.over || c.root.Load() != 0 {
				t.Errorf("%d spans, %d and %d left out by the parent and the root cap, want %d, %d and 0", len(spans), c.parent.Load(), c.root.Load(), tc.spans, tc.over)
			}
			for _, s := range spans {
				if s.Parent.IsRemote() != tc.joins || tc.joins && s.Parent.SpanID().String() != "00f067aa0ba902b7" {
					t.Errorf("the span is under %s, remote %t", s.Parent.SpanID(), s.Parent.IsRemote())
				}
			}
		})
	}
}

// TestServerFailed: the gRPC statuses that say the server could not serve
// an RPC, against those that answer the caller.
func TestServerFailed(t *testing.T) {
	for status, want := range map[string]bool{
		"OK": false, "CANCELLED": false, "UNKNOWN": true, "INVALID_ARGUMENT": false, "DEADLINE_EXCEEDED": true, "NOT_FOUND": false, //nolint:misspell // gRPC spells it with two letters l.
		"ALREADY_EXISTS": false, "PERMISSION_DENIED": false, "RESOURCE_EXHAUSTED": false, "FAILED_PRECONDITION": false, "ABORTED": false,
		"OUT_OF_RANGE": false, "UNIMPLEMENTED": true, "INTERNAL": true, "UNAVAILABLE": true, "DATA_LOSS": true, "UNAUTHENTICATED": false,
	} {
		if got := serverFailed(status); got != want {
			t.Errorf("serverFailed(%s) = %t, want %t", status, got, want)
		}
	}
}
