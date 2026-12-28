// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package tracing

import (
	"context"
	"net/http"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// RPC is a gRPC call or session that Ruralz Control serves.
type RPC struct {
	// Header holds the trace context the RPC came with; nothing else of it
	// is read.
	Header http.Header
	// Method is its full name, "<package>.<Service>/<Method>".
	Method string
	// Client is the caller's address and port.
	Client string
}

// RPCEnd is how an RPC ended.
type RPCEnd struct {
	// Status is the name of its gRPC status code, "OK" without an error.
	Status string
	// Code is the RZ code of its error, empty without one.
	Code string
	// Cluster and Node name the Node it served, empty where the caller
	// proved no identity.
	Cluster, Node string
}

// StartRPC starts the SERVER span of an RPC, when its trace is sampled and
// while spans are enabled (docs/architecture/10-observability.md "Span
// model"): one for a call or a session, never one for a message. It returns
// the context the RPC runs in, whose log records name the trace, sampled or
// not, and what ends the span, to be called once. The trace is decided on as
// a request's of the REST API is: a Node sends no trace context, so its RPCs
// start traces, and RPCs are few, so only the root cap leaves any out.
func (t *Tracer) StartRPC(ctx context.Context, r RPC) (context.Context, func(RPCEnd)) {
	d := &emit.Decision{}
	t.accept(r.Header, false, d)
	sctx, s := t.startAccepted(ctx, d, rpcSpanName(r.Method), kindRPC)
	if s == nil {
		return sctx, func(RPCEnd) {}
	}
	s.rpcStart(&r)
	return sctx, s.endRPC
}

// rpcSpanName returns the name of an RPC's span: its Service and Method
// without the package, as the names below ruralz. are those of a request's
// spans.
func rpcSpanName(method string) string {
	service, _, _ := strings.Cut(method, "/")
	return method[strings.LastIndexByte(service, '.')+1:]
}

// rpcStart buffers what is known when an RPC starts.
func (s *span) rpcStart(r *RPC) {
	s.put(semconv.RPCSystemNameGRPC)
	s.put(semconv.RPCMethodKey.String(r.Method))
	if host, port := splitEndpoint(r.Client); host != "" {
		s.put(semconv.ClientAddressKey.String(host))
		if port > 0 {
			s.put(semconv.ClientPortKey.Int(port))
		}
	}
}

// endRPC sets the end attributes and status of an RPC's span and ends it.
func (s *span) endRPC(e RPCEnd) {
	s.put(semconv.RPCResponseStatusCodeKey.String(e.Status))
	for _, kv := range []struct{ key, value string }{{catalog.AttrCode, e.Code}, {catalog.AttrCluster, e.Cluster}, {catalog.AttrNode, e.Node}} {
		if kv.value != "" {
			s.put(attribute.String(kv.key, kv.value))
		}
	}
	failed := serverFailed(e.Status)
	if failed {
		s.put(semconv.ErrorTypeKey.String(e.Status))
	}
	s.flush()
	if failed {
		s.sdk.SetStatus(codes.Error, "")
	}
	s.sdk.End()
}

// rpcOK is the name of the gRPC status of a call without an error.
const rpcOK = "OK"

// serverFailed reports whether a gRPC status says that the server could not
// serve the RPC, and not that it refused what the caller asked for.
func serverFailed(status string) bool {
	switch status {
	case "UNKNOWN", "DEADLINE_EXCEEDED", "UNIMPLEMENTED", "INTERNAL", "UNAVAILABLE", "DATA_LOSS":
		return true
	}
	return false
}
