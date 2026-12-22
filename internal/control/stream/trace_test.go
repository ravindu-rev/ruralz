// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/telemetry/tracing"
)

// spans is a Tracer that keeps what each span says.
type spans struct {
	mu   sync.Mutex
	open int
	rpcs []tracing.RPC
	ends []tracing.RPCEnd
}

// StartRPC notes an RPC once it ended, with how.
func (r *spans) StartRPC(ctx context.Context, rpc tracing.RPC) (context.Context, func(tracing.RPCEnd)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.open++
	return ctx, func(e tracing.RPCEnd) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.open--
		r.rpcs, r.ends = append(r.rpcs, rpc), append(r.ends, e)
	}
}

// ended returns the span that ended as the i-th, waiting for it.
func (r *spans) ended(t *testing.T, i int) (tracing.RPC, tracing.RPCEnd) {
	t.Helper()
	waitFor(t, "a span to end", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return len(r.ends) > i
	})
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rpcs[i], r.ends[i]
}

// count returns how many spans run and how many ended.
func (r *spans) count() (running, ended int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.open, len(r.ends)
}

// TestRPCSpans: each Enroll and each stream has one server span, over the
// time it runs, that names the Node once it proved who it is, and how the
// RPC ended: the gRPC status and the RZ code a Node reads.
func TestRPCSpans(t *testing.T) {
	rec := &spans{}
	d := deploy(t, options{tracer: rec})
	r := d.replicas[0]
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	n, text := d.newcomer(prod), d.mint(prod)
	if _, err := r.client(nil).Enroll(t.Context(), n.request(text)); err != nil {
		t.Fatal(err)
	}
	refused := d.newcomer(prod)
	if _, err := r.client(nil).Enroll(t.Context(), refused.request(text)); code(err) != controlstream.CodeToken {
		t.Fatalf("a used token: %v", err)
	}
	next := 0
	ends := func(what, method string, want tracing.RPCEnd) {
		t.Helper()
		rpc, end := rec.ended(t, next)
		next++
		if rpc.Method != "ruralz.control.v1.ControlStream/"+method || !strings.HasPrefix(rpc.Client, "127.0.0.1:") {
			t.Errorf("%s: the span is of %+v", what, rpc)
		}
		if !strings.HasPrefix(rpc.Header.Get("Content-Type"), "application/grpc") {
			t.Errorf("%s: the span is not told the header, which holds the trace context: %v", what, rpc.Header)
		}
		if end != want {
			t.Errorf("%s: the span ended with %+v, want %+v", what, end, want)
		}
	}
	ends("an enrollment", "Enroll", tracing.RPCEnd{Status: "OK", Cluster: prod, Node: n.id.NodeID})
	ends("a refused enrollment", "Enroll", tracing.RPCEnd{Status: "UNAUTHENTICATED", Code: controlstream.CodeToken})

	// A stream has one span however many messages it carries.
	node, l := d.running(r, ref)
	stream := func(end tracing.RPCEnd) tracing.RPCEnd {
		end.Cluster, end.Node = prod, node.id.NodeID
		return end
	}
	l.beat()
	l.reply()
	if running, ended := rec.count(); running != 1 || ended != next {
		t.Errorf("%d spans run and %d ended beside one stream", running, ended)
	}
	l.conn.Close()
	ends("a Node that went away", "Stream", stream(tracing.RPCEnd{Status: "CANCELLED"})) //nolint:misspell // gRPC spells the status with two letters l.

	l = node.open(r)
	l.sync()
	l.send(&controlv1.StreamRequest{Message: &controlv1.StreamRequest_Ack{Ack: &controlv1.Ack{Nonce: []byte{1, 2, 3}}}})
	if err := l.end(); err == nil {
		t.Error("a malformed message ended the stream without an error")
	}
	ends("a malformed message", "Stream", stream(tracing.RPCEnd{Status: "INVALID_ARGUMENT"}))

	l = node.open(r)
	l.sync()
	gone := d.record(node.id.NodeID)
	gone.RevokedAt = d.clk.Now()
	d.put(fleet.BucketNodes, node.id.NodeID, gone)
	l.refused(controlstream.CodeIdentity)
	ends("a revoked Node", "Stream", stream(tracing.RPCEnd{Status: "PERMISSION_DENIED", Code: controlstream.CodeIdentity}))

	node, l = d.running(r, ref)
	r.s.Drain()
	l.reconnected()
	ends("a drained replica", "Stream", stream(tracing.RPCEnd{Status: "OK"}))
	if running, ended := rec.count(); running != 0 || ended != next {
		t.Errorf("%d spans still run and %d ended, want 0 and %d", running, ended, next)
	}
}
