// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package tracing

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"

	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// record is an attempt of a Kafka record that an event source has read.
func record() emit.MessageAttrs {
	return emit.MessageAttrs{
		Listener: "orders-events", System: "kafka", Topic: "orders.created", ID: "orders.created/3/42", Group: "billing",
		Partition: "3", Offset: 42, Tentative: true,
	}
}

// TestConsumerSpan: the span of an attempt of a message is of kind CONSUMER, takes its
// name from the Route, and has the attributes of the messaging conventions instead of
// those for HTTP.
func TestConsumerSpan(t *testing.T) {
	str := attribute.StringValue
	kafka := map[attribute.Key]attribute.Value{
		semconv.MessagingSystemKey: str("kafka"), semconv.MessagingOperationNameKey: str("process"), semconv.MessagingOperationTypeKey: str("process"),
		semconv.MessagingDestinationNameKey: str("orders.created"), semconv.MessagingMessageIDKey: str("orders.created/3/42"),
		semconv.MessagingDestinationPartitionIDKey: str("3"), semconv.MessagingKafkaOffsetKey: attribute.Int64Value(42),
		semconv.MessagingConsumerGroupNameKey: str("billing"), catalog.AttrListener: str("orders-events"),
	}
	for _, tt := range []struct {
		name, route string
		in          emit.MessageAttrs
		status      int
		code, span  string
		want        map[attribute.Key]attribute.Value
		failed      bool
	}{
		{"of Kafka", "orders", record(), http.StatusNoContent, "", "process orders", with(kafka, catalog.AttrRoute, str("orders")), false},
		{
			"of NATS", "orders",
			emit.MessageAttrs{Listener: "events", System: "nats", Topic: "orders.created", ID: "a1", Group: "billing", Tentative: true},
			http.StatusOK, "", "process orders",
			map[attribute.Key]attribute.Value{
				semconv.MessagingSystemKey: str("nats"), semconv.MessagingOperationNameKey: str("process"), semconv.MessagingOperationTypeKey: str("process"),
				semconv.MessagingDestinationNameKey: str("orders.created"), semconv.MessagingMessageIDKey: str("a1"),
				semconv.MessagingConsumerGroupNameKey: str("billing"), catalog.AttrListener: str("events"), catalog.AttrRoute: str("orders"),
			},
			false,
		},
		{
			"of a device", "sensors",
			emit.MessageAttrs{Listener: "devices", System: "mqtt", Topic: "site/1/temp"},
			http.StatusAccepted, "", "process sensors",
			map[attribute.Key]attribute.Value{
				semconv.MessagingSystemKey: str("mqtt"), semconv.MessagingOperationNameKey: str("process"), semconv.MessagingOperationTypeKey: str("process"),
				semconv.MessagingDestinationNameKey: str("site/1/temp"), catalog.AttrListener: str("devices"), catalog.AttrRoute: str("sensors"),
			},
			false,
		},
		{
			"without a Route", UnmatchedRoute, record(), http.StatusNotFound, "RZ-RT-001", "process",
			with(kafka, catalog.AttrRoute, str(UnmatchedRoute), catalog.AttrCode, str("RZ-RT-001"), semconv.ErrorTypeKey, str("RZ-RT-001")), true,
		},
		{"before the Router", "", record(), http.StatusBadRequest, "RZ-RT-017", "process", with(kafka, catalog.AttrCode, str("RZ-RT-017"), semconv.ErrorTypeKey, str("RZ-RT-017")), true},
		{"refused by the Upstream", "orders", record(), http.StatusConflict, "", "process orders", with(kafka, catalog.AttrRoute, str("orders"), semconv.ErrorTypeKey, str("409")), true},
		{"a redirect", "orders", record(), http.StatusFound, "", "process orders", with(kafka, catalog.AttrRoute, str("orders"), semconv.ErrorTypeKey, str("302")), true},
		{"cut off", "orders", record(), 0, "", "process orders", with(kafka, catalog.AttrRoute, str("orders")), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tr, mem := newMemTracer(t, Options{})
			var d emit.Decision
			tr.Decide(header(HeaderTraceparent, tpSampled), 0, &d)
			_, s := tr.StartMessage(t.Context(), &d, tt.in)
			if s.SpanID() != d.ServerSpanID {
				t.Errorf("the span has the ID %x, want that of the decision, %x", s.SpanID(), d.ServerSpanID)
			}
			if tt.route != "" {
				s.SetAttr(catalog.AttrRoute, slog.StringValue(tt.route))
			}
			s.End(tt.status, tt.code, "")
			got, ok := byName(flushed(t.Context(), t, tr, mem), tt.span)
			if !ok {
				t.Fatalf("no span %q among %v", tt.span, names(mem.GetSpans()))
			}
			if got.SpanKind != trace.SpanKindConsumer || got.SpanContext.SpanID() != d.ServerSpanID || got.Parent.SpanID() != d.ParentSpanID || !got.Parent.IsRemote() {
				t.Errorf("the span is of kind %v, with the context %v and the parent %v", got.SpanKind, got.SpanContext, got.Parent)
			}
			if !equalAttrs(attrs(got), tt.want) {
				t.Errorf("attributes\n got %v\nwant %v", attrs(got), tt.want)
			}
			if (got.Status.Code == codes.Error) != tt.failed {
				t.Errorf("the span has the status %v", got.Status)
			}
		})
	}
}

// with returns m with the pairs of a key and a value in kv.
func with(m map[attribute.Key]attribute.Value, kv ...any) map[attribute.Key]attribute.Value {
	out := map[attribute.Key]attribute.Value{}
	for k, v := range m {
		out[k] = v
	}
	for i := 0; i+1 < len(kv); i += 2 {
		k, ok := kv[i].(attribute.Key)
		if s, is := kv[i].(string); is {
			k, ok = attribute.Key(s), true
		}
		if v, is := kv[i+1].(attribute.Value); is && ok {
			out[k] = v
		}
	}
	return out
}

// attemptOf runs an attempt of a message up to its end: its Router, a Policy and a leg
// with a Policy of its own. It returns the span of the attempt and the time at which the
// last of the others had ended.
func attemptOf(tb testing.TB, tr *Tracer, a emit.MessageAttrs) (s emit.Span, over time.Time) {
	tb.Helper()
	var d emit.Decision
	tr.Decide(nil, 1, &d)
	ctx, s := tr.StartMessage(context.Background(), &d, a)
	_, match := tr.StartRouteMatch(ctx)
	match.End(0, "", "")
	filterCall(ctx, tr, "ruralz.filter.limit", "ratelimit", phase.OnRequestHeaders)
	leg(ctx, tr, &d, "ruralz.upstream.orders", "", "10.0.0.1:8080", func(lctx context.Context) {
		filterCall(lctx, tr, "ruralz.filter.oauth", "auth.upstream-oauth2", phase.OnUpstreamRequest)
	})
	over = time.Now()
	for !time.Now().After(over) {
		// The attempt ends later than what ran below it, by the clock of the spans.
		runtime.Gosched()
	}
	return s, over
}

// tentativeNames are the names of the spans of attemptOf, in their order.
func tentativeNames() []string {
	return []string{"process", "ruralz.filter.limit", "ruralz.filter.oauth", "ruralz.route.match", "ruralz.upstream.orders"}
}

// TestTentativeSpans: below the span of an attempt that may be a hold nothing is exported
// before it has ended. An attempt is then exported whole, each span with its own end and
// under its own parent, and of a hold nothing is, and nothing counts.
func TestTentativeSpans(t *testing.T) {
	var c testCounters
	tr, mem := newMemTracer(t, Options{Counters: c.wire()})
	hold, _ := attemptOf(t, tr, record())
	s, over := attemptOf(t, tr, record())
	if got := flushed(t.Context(), t, tr, mem); len(got) != 0 || c.spans.Load() != 0 {
		t.Fatalf("before the end %v are exported and %d count", names(got), c.spans.Load())
	}
	message, ok := hold.(emit.MessageSpan)
	if !ok {
		t.Fatalf("the span of an attempt is a %T, which nobody can discard", hold)
	}
	message.Discard()
	if got := flushed(t.Context(), t, tr, mem); len(got) != 0 || c.spans.Load() != 0 || tr.proc.waiting.Load() != 4 {
		t.Fatalf("of a hold %v are exported, %d count and %d wait, want none but the 4 of the attempt", names(got), c.spans.Load(), tr.proc.waiting.Load())
	}
	s.End(http.StatusOK, "", "")
	spans := flushed(t.Context(), t, tr, mem)
	if got := names(spans); !slices.Equal(slices.Sorted(slices.Values(got)), tentativeNames()) || c.spans.Load() != 5 || tr.proc.waiting.Load() != 0 {
		t.Fatalf("%v are exported, %d count and %d wait, want each of %v once", got, c.spans.Load(), tr.proc.waiting.Load(), tentativeNames())
	}
	root, _ := byName(spans, "process")
	up, _ := byName(spans, "ruralz.upstream.orders")
	for _, got := range spans {
		parent := root.SpanContext.SpanID()
		switch got.Name {
		case "process":
			if !got.EndTime.After(over) {
				t.Errorf("the span of the attempt ended at %s, before %s", got.EndTime, over)
			}
			continue
		case "ruralz.filter.oauth":
			parent = up.SpanContext.SpanID()
		default:
		}
		if got.Parent.SpanID() != parent || got.SpanContext.TraceID() != root.SpanContext.TraceID() {
			t.Errorf("%s has the parent %v", got.Name, got.Parent)
		}
		if got.EndTime.After(over) || got.EndTime.Before(got.StartTime) {
			t.Errorf("%s runs from %s to %s, and ended before %s", got.Name, got.StartTime, got.EndTime, over)
		}
	}
}

// TestSpansOfADevice: the message of a device has one attempt, which is one however it
// ends, so its spans are exported as they end.
func TestSpansOfADevice(t *testing.T) {
	tr, mem := newMemTracer(t, Options{})
	s, _ := attemptOf(t, tr, emit.MessageAttrs{Listener: "devices", System: "mqtt", Topic: "site/1/temp"})
	if got := flushed(t.Context(), t, tr, mem); len(got) != 4 || tr.proc.waiting.Load() != 0 {
		t.Errorf("%v are exported and %d wait, want all 4 that have ended exported", names(got), tr.proc.waiting.Load())
	}
	s.End(http.StatusServiceUnavailable, "RZ-RT-005", "")
	if got := flushed(t.Context(), t, tr, mem); len(got) != 5 {
		t.Errorf("%v are exported in the end", names(got))
	}
}

// TestSpanOutlastsItsAttempt: what runs on below an attempt that is over, as a leg that
// nobody waits for, is exported as it ends, and below a hold never.
func TestSpanOutlastsItsAttempt(t *testing.T) {
	for _, hold := range []bool{false, true} {
		t.Run(fmt.Sprintf("hold %v", hold), func(t *testing.T) {
			tr, mem := newMemTracer(t, Options{})
			var d emit.Decision
			tr.Decide(nil, 1, &d)
			ctx, s := tr.StartMessage(t.Context(), &d, record())
			lctx, up := tr.StartUpstream(ctx, "ruralz.upstream.orders", emit.UpstreamAttrs{Attempt: 1})
			if message, ok := s.(emit.MessageSpan); ok && hold {
				message.Discard()
			} else {
				s.End(http.StatusOK, "", "")
			}
			filterCall(lctx, tr, "ruralz.filter.late", "headers", phase.OnUpstreamResponseHeaders)
			// A Phase of the leg that runs on another context.
			filterCall(tr.ContextWithSpan(t.Context(), up), tr, "ruralz.filter.later", "headers", phase.OnUpstreamResponseBody)
			up.End(http.StatusOK, "", "")
			want := 4
			if hold {
				want = 0
			}
			if got := flushed(t.Context(), t, tr, mem); len(got) != want || tr.proc.waiting.Load() != 0 {
				t.Errorf("%v are exported and %d wait, want %d and 0", names(got), tr.proc.waiting.Load(), want)
			}
		})
	}
}

// TestTentativeSpansAreBounded: all attempts together have room for as many spans that
// wait as the queue holds. One that finds no room is lost and counts as one that finds the
// queue full, but for that of a hold, and what an attempt had is free once it is over.
func TestTentativeSpansAreBounded(t *testing.T) {
	var c testCounters
	tr, mem := newMemTracer(t, Options{QueueSize: 6, Counters: c.wire()})
	first, _ := attemptOf(t, tr, record())
	second, _ := attemptOf(t, tr, record())
	hold, _ := attemptOf(t, tr, record())
	if n := tr.proc.waiting.Load(); n != 6 {
		t.Fatalf("%d spans wait, want 6", n)
	}
	if message, ok := hold.(emit.MessageSpan); ok {
		message.Discard()
	}
	if spans, lost := c.spans.Load(), c.full.Load(); spans != 0 || lost != 0 {
		t.Errorf("%d spans count and %d are lost before an attempt has ended", spans, lost)
	}
	first.End(http.StatusOK, "", "")
	if got := flushed(t.Context(), t, tr, mem); len(got) != 5 || c.full.Load() != 0 {
		t.Errorf("of the first attempt %v are exported and %d lost, want all", names(got), c.full.Load())
	}
	second.End(http.StatusOK, "", "")
	if got := flushed(t.Context(), t, tr, mem); len(got) != 8 || c.full.Load() != 2 || c.spans.Load() != 10 || tr.proc.waiting.Load() != 0 {
		t.Errorf("of both attempts %d spans are exported, %d lost and %d count, and %d wait, want 8, 2, 10 and 0", len(got), c.full.Load(), c.spans.Load(), tr.proc.waiting.Load())
	}
	third, _ := attemptOf(t, tr, record())
	third.End(http.StatusOK, "", "")
	if got := flushed(t.Context(), t, tr, mem); len(got) != 13 {
		t.Errorf("once the others are over %d spans are exported, want the 5 of the next one too", len(got))
	}
}

// TestTextOfATentativeAttempt: the text of a span that waits is exported with it, and its
// memory given back once, whatever becomes of the attempt and whenever the text comes.
func TestTextOfATentativeAttempt(t *testing.T) {
	type order int
	const (
		before order = iota // the text, the end of the span, the end of the attempt
		between
		behind
	)
	for _, tt := range []struct {
		name     string
		text     order
		hold     bool
		exported int
	}{
		{"before the span ends", before, false, 1},
		{"between the two ends", between, false, 1},
		{"behind both ends", behind, false, 1},
		{"before the span of a hold ends", before, true, 0},
		{"between the two ends of a hold", between, true, 0},
		{"behind both ends of a hold", behind, true, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tr, mem := newMemTracer(t, Options{})
			var d emit.Decision
			tr.Decide(nil, 1, &d)
			ctx, s := tr.StartMessage(t.Context(), &d, record())
			_, up := tr.StartUpstream(ctx, "ruralz.upstream.chat", emit.UpstreamAttrs{Attempt: 1})
			cs, ok := up.(emit.ContentSpan)
			message, is := s.(emit.MessageSpan)
			if !ok || !is {
				t.Fatalf("the spans are %T and %T", s, up)
			}
			var released atomic.Int64
			cs.Await()
			if tt.text == before {
				cs.SetContent(textOf(&released, "a"))
			}
			up.End(http.StatusOK, "", "")
			if tt.text == between {
				cs.SetContent(textOf(&released, "a"))
			}
			if tt.hold {
				message.Discard()
			} else {
				s.End(http.StatusOK, "", "")
			}
			if tt.text == behind {
				cs.SetContent(textOf(&released, "a"))
			}
			got := 0
			for _, sp := range flushed(t.Context(), t, tr, mem) {
				if _, ok := attrs(sp)[catalog.AttrGenAIInputMessages]; ok {
					got++
				}
			}
			if got != tt.exported || released.Load() != 1 || tr.proc.waiting.Load() != 0 {
				t.Errorf("%d texts are exported, %d released and %d spans wait, want %d, 1 and 0", got, released.Load(), tr.proc.waiting.Load(), tt.exported)
			}
		})
	}
}

// TestTentativeSpansOfConcurrentLegs: the legs of a composition end their spans at the
// same time as others, and as the attempt does.
func TestTentativeSpansOfConcurrentLegs(t *testing.T) {
	var c testCounters
	tr, mem := newMemTracer(t, Options{Counters: c.wire()})
	const attempts, legs = 8, 8
	var all sync.WaitGroup
	for i := range attempts {
		all.Go(func() {
			var d emit.Decision
			tr.Decide(nil, 1, &d)
			ctx, s := tr.StartMessage(context.Background(), &d, record())
			for range legs {
				all.Go(func() {
					leg(ctx, tr, &d, "ruralz.upstream.orders", "", "10.0.0.1:8080", func(lctx context.Context) {
						filterCall(lctx, tr, "ruralz.filter.oauth", "auth.upstream-oauth2", phase.OnUpstreamRequest)
					})
				})
			}
			if message, ok := s.(emit.MessageSpan); ok && i%2 == 0 {
				message.Discard()
			} else {
				s.End(http.StatusOK, "", "")
			}
		})
	}
	all.Wait()
	// A leg that starts once its attempt has ended has no span, as below every span that
	// has ended.
	got := flushed(t.Context(), t, tr, mem)
	if n := uint64(len(got)); n != c.spans.Load() || n < attempts/2 || n > attempts/2*(1+2*legs) || tr.proc.waiting.Load() != 0 {
		t.Errorf("%d spans are exported, %d count and %d wait", n, c.spans.Load(), tr.proc.waiting.Load())
	}
	ids := map[trace.TraceID]int{}
	for _, s := range got {
		ids[s.SpanContext.TraceID()]++
	}
	if len(ids) != attempts/2 {
		t.Errorf("the spans are of %d attempts, want %d", len(ids), attempts/2)
	}
}

// TestUnsampledMessageAllocatesNothing: a message whose trace is not sampled, or that
// nothing exports, costs no more than such a request, and cannot be discarded, since there
// is nothing of it.
func TestUnsampledMessageAllocatesNothing(t *testing.T) {
	skipUnderRace(t)
	for _, tt := range []struct {
		name  string
		exp   bool
		ratio float64
	}{
		{"not sampled", true, 0},
		{"no exporter", false, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tr := newTracer(t, Options{RootPerSecond: 1 << 30})
			if tt.exp {
				tr.SetExporter(discardExporter{})
			}
			var d emit.Decision
			ctx, a := context.Background(), record()
			var last emit.Span
			if n := testing.AllocsPerRun(200, func() {
				tr.Decide(nil, tt.ratio, &d)
				sctx, s := tr.StartMessage(ctx, &d, a)
				_, f := tr.StartFilter(sctx, "ruralz.filter.limit", emit.FilterAttrs{Phase: phase.OnRequestHeaders})
				f.End(0, "", "")
				s.End(http.StatusOK, "", "")
				last = s
			}); n != 0 {
				t.Errorf("an attempt allocates %v times, want never", n)
			}
			if _, ok := last.(emit.MessageSpan); ok || last.SpanID() != d.ServerSpanID {
				t.Errorf("the span is a %T with the ID %x, want that of the decision, %x", last, last.SpanID(), d.ServerSpanID)
			}
		})
	}
	tr := newTracer(t, Options{})
	if ctx, s := tr.StartMessage(t.Context(), nil, record()); ctx != t.Context() || s.SpanID() != ([8]byte{}) {
		t.Error("without a decision there is a span")
	}
}
