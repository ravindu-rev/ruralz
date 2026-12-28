// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"context"
	"errors"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream/sse"
	"github.com/ravindu-rev/ruralz/internal/phase"
)

// errCoded is why an onChunk Policy cannot decide on an event stream in a
// content coding.
var errCoded = errors.New("executor: the event stream has a content coding")

// Whole implements snapshot.LegHooks: the messages of u's stream pass the
// onChunk Policies of its leg alone. Those of the client chain see the
// client's response, whatever becomes of the steps it is made of.
func (r *Run) Whole(ctx context.Context, u *snapshot.UpstreamResponse) {
	if _, gen := r.whole(ctx, u, nil); gen != nil {
		_ = u.Body.Close()
		u.Body, u.Source, u.Status, u.Generated = nil, nil, gen.Status, gen
	}
}

// Gated is what Gate made of a stream that a Route reads whole.
type Gated struct {
	// Stream passes the messages through their Policies while the response's
	// Body is read, whose Close closes it; nil when no Policy sees them there.
	Stream *stream.Stream
	// Passed says that the client chain's onChunk Policies are done with the
	// stream then. Otherwise they see its events when the gated response
	// commits.
	Passed bool
	// Refused is the answer in the place of a stream that has no room in the
	// buffer budget, or that a closed Policy cannot read; the response is
	// then as it was, and nobody reads its Body.
	Refused *filter.Response
}

// Gate is Whole for the client response of a Route that gates it. The client
// chain's onChunk Policies follow onResponse, so they see the events of a
// gated event stream when it commits. Two streams they are done with once
// they are gated: that of a Source which alone can tell its messages apart, so
// not one that the Route's Decoder reads again (UpstreamResponse.Held), and one
// in a content coding, which nobody can read (Unread).
func (r *Run) Gate(ctx context.Context, u *snapshot.UpstreamResponse) Gated {
	g := Gated{Passed: u.Source != nil && !u.Held || sse.Is(u.Header) && sse.Coded(u.Header)}
	var ofRun []*snapshot.Policy
	if g.Passed {
		ofRun = r.clientChunks()
	}
	g.Stream, g.Refused = r.whole(ctx, u, ofRun)
	return g
}

// whole has u.Body read u's stream as the Policies of its leg and ofRun,
// Policies of the client chain, leave its messages, and returns the stream it
// opened for them, or the answer in u's place.
func (r *Run) whole(ctx context.Context, u *snapshot.UpstreamResponse, ofRun []*snapshot.Policy) (*stream.Stream, *filter.Response) {
	if u == nil || u.Body == nil || u.Generated != nil {
		return nil, nil
	}
	src := u.Source
	switch {
	case src != nil:
	case u.Held, !sse.Is(u.Header):
		// No Policy of the leg waits for the messages of a held stream without
		// a Source.
		return nil, nil
	case sse.Coded(u.Header):
		return nil, r.unread(ctx, r.subscribe(u.Leg, ofRun, nil))
	case u.Leg == nil:
		return nil, nil
	default:
		src = sse.NewSource(u.Body)
	}
	st, err := r.rs.OpenStream(asChain(r.subscribe(u.Leg, ofRun, nil)), src)
	if err != nil {
		return nil, &filter.Response{Status: r.e.budgetStatus, Code: CodeBudget}
	}
	u.Body, u.Source = stream.NewReader(ctx, src, st, u.Body), nil
	// What the Policies leave of the stream may be longer or shorter.
	delete(u.Header, "Content-Length")
	return st, nil
}

// Subscribed reports whether a stream of the request has an onChunk
// subscriber: a Policy of leg, the leg its response came from (nil for one
// that has none), or of the client chain.
func (r *Run) Subscribed(leg *snapshot.LegStream) bool {
	return leg != nil || len(r.clientChunks()) > 0
}

// Unread settles an event stream that arrived in a content coding, although
// its leg asked for none, for the onChunk Policies of leg and of the client
// chain. None of them can read an event, so each that would run on the stream
// cannot decide: a closed one answers in the stream's place, before commit,
// with the response Unread returns, and when all of them fail open the stream
// passes unread, and Unread returns nil.
func (r *Run) Unread(ctx context.Context, leg *snapshot.LegStream) *filter.Response {
	return r.unread(ctx, r.subscribe(leg, r.clientChunks(), nil))
}

// unread is Unread for the subscribers of s, nil for none.
func (r *Run) unread(ctx context.Context, s *chunks) *filter.Response {
	if s == nil {
		return nil
	}
	defer s.Close()
	r.chunkMu.Lock()
	defer r.chunkMu.Unlock()
	for i := range s.subs {
		if gen := s.subs[i].unread(ctx); gen != nil {
			return gen
		}
	}
	return nil
}

// unread has b's Policy, if it runs, fail on a stream it cannot read, and
// returns the response of a closed one.
func (b *subscriber) unread(ctx context.Context) *filter.Response {
	const ph = phase.OnChunk
	e, p, cur := b.c.e, b.p, b.c
	if b.under != nil {
		ctx = e.tracer.ContextWithSpan(ctx, b.under)
	}
	if run, _ := cur.admit(ctx, p, ph); !run {
		return nil
	}
	ctx, b.span = e.startSpan(ctx, p, ph)
	err := b.fail(ctx, filter.Undecided("", errCoded), nil)
	if err == nil {
		return nil
	}
	code, _ := errcode.CodeOf(err)
	return &filter.Response{Status: e.rule(p.Class).respStatus, Code: code}
}
