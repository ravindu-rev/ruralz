// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Chunks returns the onChunk subscribers of one stream of the request, for
// stream.Open. A message to the client passes the Policies of leg, the leg
// the stream's response came from (nil for one that has none), then those of
// the client chain: within the Phase, Policies run by Filter class, scope and
// list position, reversed for a response, and only a custom-class Policy
// subscribes at Upstream scope. A client's message passes them the other way
// round.
//
// deliver, when not nil, gets every message to the client as the leg left it,
// before a Policy of the client chain sees it: the body the Response Cache
// stores. Chunks returns nil when there is neither a subscriber nor deliver.
//
// The calls for one request never overlap, whatever its streams and their
// directions, since they share its exchange. The stream closes the Chain
// before the leg ends, and Log runs after every stream is closed.
func (r *Run) Chunks(leg *snapshot.LegStream, deliver func([]byte)) stream.Chain {
	return asChain(r.subscribe(leg, r.clientChunks(), deliver))
}

// EarlyChunks is Chunks for a stream that is open before the request's leg runs
// (snapshot.StreamConfig.Early). Its messages pass the Policies of the client
// chain and, once an attempt joined it (legRun.Join), those of that attempt's
// leg. When such a leg ends, so does the stream: no message passes by its
// Policies.
func (r *Run) EarlyChunks() stream.Chain {
	ofRun := r.clientChunks()
	if len(ofRun) == 0 && !r.legChunks() {
		return nil
	}
	r.chunkMu.Lock()
	defer r.chunkMu.Unlock()
	s := &chunks{r: r, subs: make([]subscriber, 0, len(ofRun))}
	for _, p := range ofRun {
		s.subs = append(s.subs, subscriber{p: p, c: &r.cursor})
	}
	r.early = s
	return s
}

// legChunks reports whether a Policy of any leg the request may have subscribes
// to onChunk.
func (r *Run) legChunks() bool {
	for _, lc := range r.legs {
		if lc != nil && len(lc.Phases[phase.OnChunk]) > 0 {
			return true
		}
	}
	return false
}

// clientChunks returns the onChunk Policies of the client chain.
func (r *Run) clientChunks() []*snapshot.Policy {
	if r.chain == nil {
		return nil
	}
	return r.chain.Client[phase.OnChunk]
}

// asChain returns s, or a nil Chain for a nil s.
func asChain(s *chunks) stream.Chain {
	if s == nil {
		return nil
	}
	return s
}

// subscribe returns the subscriptions of leg's onChunk Policies and of ofRun,
// Policies of the client chain, and nil when there are none and deliver is
// nil.
func (r *Run) subscribe(leg *snapshot.LegStream, ofRun []*snapshot.Policy, deliver func([]byte)) *chunks {
	var (
		l     *legRun
		ofLeg []*snapshot.Policy
	)
	if leg != nil {
		if l, _ = leg.Run().(*legRun); l != nil && l.chain != nil {
			ofLeg = l.chain.Phases[phase.OnChunk]
		}
	}
	if len(ofLeg)+len(ofRun) == 0 && deliver == nil {
		return nil
	}
	s := &chunks{r: r, leg: leg, deliver: deliver, subs: make([]subscriber, 0, len(ofLeg)+len(ofRun)), ofLeg: len(ofLeg)}
	for _, p := range ofLeg {
		s.subs = append(s.subs, subscriber{p: p, c: &l.cursor, under: l.attempt})
	}
	for _, p := range ofRun {
		s.subs = append(s.subs, subscriber{p: p, c: &r.cursor})
	}
	return s
}

// chunks is the stream.Chain of one stream.
type chunks struct {
	r       *Run
	leg     *snapshot.LegStream
	deliver func([]byte)
	// subs are the subscribers in the order a message to the client passes
	// them, the first ofLeg of them the leg's.
	subs  []subscriber
	ofLeg int
	// over is set once a leg ended whose Policies the messages of an early
	// stream passed.
	over bool
}

// join puts the onChunk Policies of l, whose attempt is about to send, in the
// place of those of the attempt before. The caller holds chunkMu.
func (s *chunks) join(l *legRun) {
	s.leave()
	of := l.chain.Phases[phase.OnChunk]
	subs := make([]subscriber, 0, len(of)+len(s.subs))
	for _, p := range of {
		subs = append(subs, subscriber{p: p, c: &l.cursor, under: l.attempt})
	}
	s.subs, s.ofLeg = append(subs, s.subs...), len(of)
}

// leave ends the subscriptions of the leg. The caller holds chunkMu.
func (s *chunks) leave() {
	for i := range s.subs[:s.ofLeg] {
		s.subs[i].end()
	}
	s.subs, s.ofLeg = s.subs[s.ofLeg:], 0
}

// subscriber is one Policy's subscription to a stream, which has one span
// however many chunks it sees.
type subscriber struct {
	p *snapshot.Policy
	// c is the state the Policy runs on, the leg's or the client's, and
	// under the span its own starts under, nil for the one of the context.
	c     *cursor
	under emit.Span

	span   emit.Span
	called bool
	calls  int64
	spent  time.Duration
	// whenErr is admit's mark for the span of the first call.
	whenErr string
	// failed says which failure modes were applied, and code and errType
	// describe the last failure, for the end of the span.
	failed        [emit.NumModes]bool
	code, errType string
}

// Run implements stream.Chain.
func (s *chunks) Run(ctx context.Context, c *stream.Chunk) error {
	s.r.chunkMu.Lock()
	defer s.r.chunkMu.Unlock()
	if s.over || s.leg.Ended() {
		return stream.ErrClosed
	}
	if !c.ToClient() {
		for i := range slices.Backward(s.subs) {
			if err := s.call(ctx, &s.subs[i], c); err != nil {
				return err
			}
		}
		return nil
	}
	for i := range s.subs {
		if i == s.ofLeg {
			s.tee(c)
		}
		if err := s.call(ctx, &s.subs[i], c); err != nil {
			return err
		}
	}
	if s.ofLeg == len(s.subs) {
		s.tee(c)
	}
	return nil
}

// tee passes c, as the leg left it, to deliver.
func (s *chunks) tee(c *stream.Chunk) {
	if b := c.Data(); s.deliver != nil && len(b) > 0 {
		s.deliver(b)
	}
}

// call runs b's Filter on c and settles its Result: the failure modes of
// onChunk after commit (foundation pack section 8.10). A non-nil error ends
// the stream in the chunk's place.
func (s *chunks) call(ctx context.Context, b *subscriber, c *stream.Chunk) error {
	const ph = phase.OnChunk
	e, p, cur := s.r.e, b.p, b.c
	if b.under != nil {
		ctx = e.tracer.ContextWithSpan(ctx, b.under)
	}
	run, whenErr := cur.admit(ctx, p, ph)
	if !run {
		return nil
	}
	if !b.called {
		b.called, b.whenErr = true, whenErr
		ctx, b.span = e.startSpan(ctx, p, ph)
	} else if b.span != nil {
		ctx = e.tracer.ContextWithSpan(ctx, b.span)
	}
	cur.rs.Enter(p, ph, b.span)
	cur.rs.SetChunk(c)
	c.Mark()
	t0 := e.clock.Now()
	res := e.handle(ctx, p, ph, cur.x)
	d := e.clock.Since(t0)
	cur.rs.SetChunk(nil)
	b.calls++
	b.spent += max(d, 0)
	if m := p.Metrics; m != nil && m.Duration[ph] != nil {
		m.Duration[ph].Record(cur.stripe, nanos(d))
	}
	switch res.Outcome {
	case filter.Continue:
		return nil
	case filter.CannotDecide:
	default:
		res = filter.Undecided(res.Code, ErrInvalidResult)
	}
	return b.fail(ctx, res, c)
}

// fail applies failureMode to res, a cannot decide on c, or on a stream whose
// chunks nobody can read with a nil c. A chunk over limits.maxChunkBytes ends
// the stream with RZ-RT-013 under either mode. Otherwise closed ends it, with
// the Filter's code, RZ-RT-004 for a replacement the buffer budget has no room
// for, or the default of the Policy's Filter class, and open passes the chunk
// as the Filter got it, or as it has left it where the Filter says so
// (Result.Passed): the Policy is asked again for the next one. The access
// record names a mode once per stream, and the metric counts every failure.
func (b *subscriber) fail(ctx context.Context, res filter.Result, c *stream.Chunk) error {
	const ph = phase.OnChunk
	e, p, cur := b.c.e, b.p, b.c
	mode, code := modeOf(p), res.Code
	switch {
	case errors.Is(res.Err, filter.ErrTooLarge):
		mode, code = emit.ModeClosed, stream.CodeTooLarge
	case errors.Is(res.Err, filter.ErrBudget):
		code = CodeBudget
	case code == "":
		code = e.rule(p.Class).respCode
	}
	if !b.failed[mode] {
		b.failed[mode] = true
		cur.rs.RecordFailure(p, ph, modeValue(mode))
	}
	if m := p.Metrics; m != nil && m.Failures[ph][mode] != nil {
		m.Failures[ph][mode].Add(cur.stripe, 1)
	}
	b.code, b.errType = code, errorType(res.Err)
	e.logUndecided(ctx, p, ph, b.errType, res.Err)
	if mode == emit.ModeOpen {
		if c != nil && !res.Passed {
			c.Restore()
		}
		return nil
	}
	if b.span != nil {
		b.span.Event(catalog.EventStreamEnded, code)
	}
	return errcode.Wrap(code, res.Err)
}

// Close implements stream.Chain: it ends the subscribers' spans, each with
// the chunks its Policy saw and the time its calls took.
func (s *chunks) Close() {
	s.r.chunkMu.Lock()
	defer s.r.chunkMu.Unlock()
	for i := range s.subs {
		s.subs[i].end()
	}
}

// end ends the span of b's subscription.
func (b *subscriber) end() {
	if b.span == nil {
		return
	}
	b.span.SetAttr(catalog.AttrChunkCount, slog.Int64Value(b.calls))
	b.span.SetAttr(catalog.AttrChunkDuration, slog.DurationValue(b.spent))
	switch {
	case b.failed[emit.ModeClosed]:
		endSpan(b.span, emit.OutcomeCannotDecide, string(v1alpha1.FailureModeClosed), 0, b.code, b.errType)
	case b.failed[emit.ModeOpen]:
		endSpan(b.span, emit.OutcomeCannotDecide, string(v1alpha1.FailureModeOpen), 0, b.code, b.errType)
	default:
		endSpan(b.span, emit.OutcomeContinue, whenMode(b.whenErr), 0, "", b.whenErr)
	}
	b.span = nil
}
