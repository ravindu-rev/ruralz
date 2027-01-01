// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package tracing

import (
	"context"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

var _ emit.MessageSpan = (*span)(nil)

// StartMessage starts the CONSUMER span of a sampled attempt of a message while spans
// are enabled, with the IDs of d and the attributes, named "process" until ruralz.route
// is set; otherwise it returns ctx and a no-op span whose SpanID is d's server span ID,
// allocating nothing. Below the span of a tentative attempt every span waits for its
// end.
func (t *Tracer) StartMessage(ctx context.Context, d *emit.Decision, a emit.MessageAttrs) (context.Context, emit.Span) {
	if d == nil {
		return ctx, noopSpan{}
	}
	if !d.Sampled || !t.enabled.Load() {
		return ctx, (*noopServer)(d)
	}
	pctx := trace.ContextWithSpan(ctx, &serverParent{d: d})
	sctx, sdk := t.provider.Load().tracer.Start(pctx, catalog.SpanProcess, t.consumerOpts...)
	s := newSpan(kindMessage, sdk, d.ServerSpanID, &t.direct)
	s.method = catalog.SpanProcess
	s.messageStart(&a)
	if a.Tentative {
		s.below = &outlet{proc: t.proc, held: &held{}}
		sctx = s.within(sctx)
	}
	return sctx, s
}

// messageStart buffers the attributes of an attempt of a message that are known at its
// start: those of the messaging conventions in place of those for HTTP, and
// ruralz.listener.
func (s *span) messageStart(a *emit.MessageAttrs) {
	s.put(semconv.MessagingSystemKey.String(a.System))
	s.put(semconv.MessagingOperationNameKey.String(operationProcess))
	s.put(semconv.MessagingOperationTypeProcess)
	s.put(semconv.MessagingDestinationNameKey.String(a.Topic))
	if a.ID != "" {
		s.put(semconv.MessagingMessageIDKey.String(a.ID))
	}
	if a.Partition != "" {
		s.put(semconv.MessagingDestinationPartitionIDKey.String(a.Partition))
		s.put(semconv.MessagingKafkaOffsetKey.Int64(a.Offset))
	}
	if a.Group != "" {
		s.put(semconv.MessagingConsumerGroupNameKey.String(a.Group))
	}
	if a.Listener != "" {
		s.put(attribute.String(catalog.AttrListener, a.Listener))
	}
}

// Discard implements emit.MessageSpan. The SDK learns of no end, so no processor gets
// the span.
func (s *span) Discard() {
	s.ended = true
	s.forget()
	if s.below != nil {
		s.below.settle(false)
	}
}

// outlet is where a span goes when it ends: to proc at once, or to held first.
type outlet struct {
	proc *Processor
	held *held
}

// held are the ended spans below the span of a tentative attempt, until the attempt has
// ended too. All attempts together hold as many as the queue of the processor does.
type held struct {
	mu    sync.Mutex
	state heldState
	spans []*span
	// lost counts the spans that found no room.
	lost uint64
}

// heldState says what becomes of a span that ends.
type heldState uint8

const (
	// undecided: the attempt goes on, and the span waits.
	undecided heldState = iota
	// counted: it was an attempt, and a span that outlasts it is exported as it ends.
	counted
	// discarded: it was none, and so is every span below it.
	discarded
)

// takes reports whether o has taken the ended span s, which is then nothing to export,
// or not yet.
func (o *outlet) takes(s *span) bool {
	h := o.held
	if h == nil {
		return false
	}
	s.stamp()
	h.mu.Lock()
	state := h.state
	kept := state == undecided && o.proc.hold()
	switch {
	case kept:
		h.spans = append(h.spans, s)
	case state == undecided:
		h.lost++
	}
	h.mu.Unlock()
	if state == counted {
		return false
	}
	if !kept {
		s.forget()
	}
	return true
}

// settle ends the wait: the spans are exported when it was an attempt, and forgotten
// when it was none.
func (o *outlet) settle(attempt bool) {
	h := o.held
	h.mu.Lock()
	if h.state != undecided {
		h.mu.Unlock()
		return
	}
	h.state = discarded
	if attempt {
		h.state = counted
	}
	spans, lost := h.spans, h.lost
	h.spans = nil
	h.mu.Unlock()
	o.proc.unhold(len(spans))
	for _, s := range spans {
		if attempt {
			s.export()
		} else {
			s.forget()
		}
	}
	if attempt {
		o.proc.lose(lost)
	}
}

// parent is the SDK's span of a tentative attempt, or of a span below it, in the context
// of its children, which find there where they go.
type parent struct {
	trace.Span
	outlet *outlet
}

// within returns ctx with s as the span that later spans start under.
func (s *span) within(ctx context.Context) context.Context {
	o := s.out
	if s.below != nil {
		o = s.below
	}
	if o.held == nil {
		return trace.ContextWithSpan(ctx, s.sdk)
	}
	return trace.ContextWithSpan(ctx, &parent{Span: s.sdk, outlet: o})
}

// stamp notes when s ended, for the SDK's span that ends later. The SDK takes the end of
// a span by the monotonic clock, from its start on.
func (s *span) stamp() {
	if r, ok := s.sdk.(sdktrace.ReadOnlySpan); ok && s.over.IsZero() {
		start := r.StartTime()
		s.over = start.Add(time.Since(start))
	}
}

// forget drops s and gives the memory of its text back.
func (s *span) forget() {
	if s.content != nil {
		s.content.release()
		s.content = nil
	}
}
