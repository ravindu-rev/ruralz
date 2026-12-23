// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package tracing

import (
	"context"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// RolloutBatch is one batch of a Rollout that ended.
type RolloutBatch struct {
	// Trace is the Rollout's ULID, the trace its batches share whichever
	// leaders record them.
	Trace [16]byte
	// Start is when the batch was dispatched, End when it ended.
	Start, End time.Time
	// Cluster, Environment, Rollout and Revision, the short form of its
	// digest, say what was delivered where.
	Cluster, Environment, Rollout, Revision string
	// Batch is which batch, zero the first, and Nodes how many it holds.
	Batch, Nodes int
	// Outcome is how it ended, Code the RZ code that failed it, empty
	// without one, and Failed whether the span has the status Error.
	Outcome, Code string
	Failed        bool
}

// RecordBatch records the INTERNAL span of a batch that ended, while spans
// are enabled (docs/architecture/10-observability.md "Span model"). A batch
// takes minutes and may outlive the leader that dispatched it, so its span
// is made at its end from committed times, never held open. Batches are
// few, so none is sampled away.
func (t *Tracer) RecordBatch(ctx context.Context, b RolloutBatch) {
	if !t.enabled.Load() {
		return
	}
	attrs := []attribute.KeyValue{
		attribute.String(catalog.AttrCluster, b.Cluster),
		attribute.String(catalog.AttrEnvironment, b.Environment),
		attribute.String(catalog.AttrRollout, b.Rollout),
		attribute.String(catalog.AttrRevision, b.Revision),
		attribute.Int(catalog.AttrRolloutBatch, b.Batch),
		attribute.Int(catalog.AttrRolloutNodes, b.Nodes),
		attribute.String(catalog.AttrOutcome, b.Outcome),
	}
	if b.Code != "" {
		attrs = append(attrs, attribute.String(catalog.AttrCode, b.Code))
	}
	// A parent with a trace ID and no span ID makes a root span of that
	// trace.
	ctx = trace.ContextWithSpanContext(ctx, trace.NewSpanContext(trace.SpanContextConfig{TraceID: b.Trace, TraceFlags: trace.FlagsSampled}))
	_, span := t.provider.Load().tracer.Start(ctx, catalog.SpanRolloutBatch,
		trace.WithSpanKind(trace.SpanKindInternal), trace.WithTimestamp(b.Start), trace.WithAttributes(attrs...))
	if b.Failed {
		span.SetStatus(codes.Error, "")
	}
	end := b.End
	if end.Before(b.Start) {
		// The clock of the leader that saw the end is behind the one of the
		// leader that dispatched the batch.
		end = b.Start
	}
	span.End(trace.WithTimestamp(end))
}
