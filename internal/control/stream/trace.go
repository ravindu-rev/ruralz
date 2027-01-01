// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"errors"

	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/telemetry/tracing"
)

// Tracer starts the spans of the RPCs, as the telemetry runtime's tracer
// does.
type Tracer interface {
	// StartRPC returns the context an RPC runs in and what ends its span.
	StartRPC(ctx context.Context, r tracing.RPC) (context.Context, func(tracing.RPCEnd))
}

// traced serves a Service's RPCs, each under a server span
// (docs/architecture/10-observability.md "Span model").
type traced struct {
	s *Service
	t Tracer
}

// errPanicked is how the span of an RPC ends that panics.
var errPanicked = errors.New("the RPC panicked")

// Enroll serves the unary RPC.
func (h traced) Enroll(ctx context.Context, source string, req *controlv1.EnrollRequest) (resp *controlv1.EnrollResponse, err error) {
	rctx, end := h.t.StartRPC(ctx, tracing.RPC{Header: controlstream.RequestHeader(ctx), Method: controlstream.MethodEnroll, Client: source})
	err = errPanicked
	defer func() {
		e := rpcEnd(err)
		if err == nil {
			e.Cluster, e.Node = resp.GetCluster(), req.GetNodeId()
		}
		end(e)
	}()
	resp, err = h.s.Enroll(rctx, source, req)
	return resp, err
}

// Stream serves one Node's stream, whose span lasts as long as it.
func (h traced) Stream(ctx context.Context, p controlstream.Peer, conn controlstream.ServerStream) (err error) {
	rctx, end := h.t.StartRPC(ctx, tracing.RPC{Header: controlstream.RequestHeader(ctx), Method: controlstream.MethodStream, Client: p.Source})
	err = errPanicked
	defer func() {
		e := rpcEnd(err)
		e.Cluster, e.Node = p.Cluster, p.NodeID
		end(e)
	}()
	err = h.s.Stream(rctx, p, conn)
	return err
}

// rpcEnd returns how an RPC ended that its handler answered with err.
func rpcEnd(err error) tracing.RPCEnd {
	code, _ := errcode.CodeOf(err)
	return tracing.RPCEnd{Status: controlstream.StatusOf(err), Code: code}
}
