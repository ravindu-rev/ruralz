// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package tracing

import (
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// TestRecordBatch records the batches of one Rollout as root spans of one
// trace, over the time each ran, and none without an exporter.
func TestRecordBatch(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	first := RolloutBatch{
		Trace: [16]byte{1, 2, 3}, Start: at, End: at.Add(15 * time.Minute), Cluster: "prod-eu", Environment: "production", Rollout: "01JROLLOUT",
		Revision: "rev-0123456789ab", Batch: 0, Nodes: 5, Outcome: "passed",
	}
	second := first
	second.Batch, second.Nodes, second.Start, second.End = 1, 24, first.End, first.End.Add(time.Minute)
	second.Outcome, second.Code, second.Failed = "failed", "RZ-CFG-045", true
	// The leader that saw the end of the third has a clock that is behind.
	third := first
	third.Batch, third.Start, third.End = 2, second.End, second.End.Add(-time.Second)

	off := newTracer(t, Options{})
	off.RecordBatch(t.Context(), first)

	tr, mem := newMemTracer(t, Options{})
	for _, b := range []RolloutBatch{first, second, third} {
		tr.RecordBatch(t.Context(), b)
	}
	spans := flushed(t.Context(), t, tr, mem)
	if len(spans) != 3 {
		t.Fatalf("%d spans, want 3", len(spans))
	}
	ids := map[trace.SpanID]bool{}
	for i, s := range spans {
		if s.Name != catalog.SpanRolloutBatch || s.SpanKind != trace.SpanKindInternal || s.Parent.HasSpanID() {
			t.Errorf("span %d is %s %q with the parent %v, want a root INTERNAL span", i, s.SpanKind, s.Name, s.Parent.SpanID())
		}
		if s.SpanContext.TraceID() != trace.TraceID(first.Trace) || !s.SpanContext.IsSampled() {
			t.Errorf("span %d is of trace %s, want the Rollout's", i, s.SpanContext.TraceID())
		}
		ids[s.SpanContext.SpanID()] = true
	}
	if len(ids) != 3 {
		t.Errorf("the spans share IDs: %v", ids)
	}
	if s := spans[0]; !s.StartTime.Equal(first.Start) || !s.EndTime.Equal(first.End) || s.Status.Code != codes.Unset {
		t.Errorf("the first batch runs from %s to %s with status %s", s.StartTime, s.EndTime, s.Status.Code)
	}
	if s := spans[1]; s.Status.Code != codes.Error {
		t.Errorf("a failed batch has the status %s", s.Status.Code)
	}
	if s := spans[2]; !s.EndTime.Equal(s.StartTime) {
		t.Errorf("a batch that ended before it began runs from %s to %s", s.StartTime, s.EndTime)
	}
	want := map[attribute.Key]attribute.Value{
		catalog.AttrCluster:      attribute.StringValue("prod-eu"),
		catalog.AttrEnvironment:  attribute.StringValue("production"),
		catalog.AttrRollout:      attribute.StringValue("01JROLLOUT"),
		catalog.AttrRevision:     attribute.StringValue("rev-0123456789ab"),
		catalog.AttrRolloutBatch: attribute.IntValue(1),
		catalog.AttrRolloutNodes: attribute.IntValue(24),
		catalog.AttrOutcome:      attribute.StringValue("failed"),
		catalog.AttrCode:         attribute.StringValue("RZ-CFG-045"),
	}
	got := map[attribute.Key]attribute.Value{}
	for _, kv := range spans[1].Attributes {
		got[kv.Key] = kv.Value
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k].String(), v.String())
		}
	}
	if len(got) != len(want) || len(spans[0].Attributes) != len(want)-1 {
		t.Errorf("%d attributes, and %d without a code, want %d and one less", len(got), len(spans[0].Attributes), len(want))
	}
}
