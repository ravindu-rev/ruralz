// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Tests for a stream that is open before the request's leg runs
// (Run.EarlyChunks), and for the attempts that join it (legRun.Join): whose
// Policies a message passes, in which order, what they see and record, and what
// the end of the leg does.

// early opens the early stream of r.
func (h *harness) early(r *Run) *stream.Stream {
	h.t.Helper()
	c := r.EarlyChunks()
	if c == nil {
		h.t.Fatal("no Policy subscribes to the messages of the early stream")
	}
	s, err := h.st.OpenStream(c, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	return s
}

// attempt begins attempt n of the leg l, as the Upstream layer does before the
// attempt of a call goes out, and returns its span.
func attempt(l snapshot.LegRun, n int) *fakeSpan {
	sp := &fakeSpan{name: fmt.Sprintf("attempt %d", n)}
	leg := filter.Leg{Upstream: "up", Attempt: n}
	l.Join(&leg, sp)
	// The Upstream layer reuses its Leg: what the Policies see is a copy.
	leg = filter.Leg{}
	return sp
}

// seen is an onChunk Filter that logs "saw <name><attempt>:<chunk>" and appends
// its name to the chunk.
func (h *harness) seen(name string) *finishFilter {
	return &finishFilter{fakeFilter{name: name, ev: h.ev, script: map[phase.Phase]result{
		phase.OnChunk: func(_ context.Context, x filter.Exchange) filter.Result {
			c, n := x.Chunk(), 0
			if l := x.Leg(); l != nil {
				n = l.Attempt
			}
			h.ev.add(fmt.Sprintf("saw %s%d:%s", name, n, c.Data()))
			if err := c.Replace([]byte(string(c.Data()) + name)); err != nil {
				return filter.Undecided("", err)
			}
			return filter.Next()
		},
	}}}
}

func TestEarlyChunkOrder(t *testing.T) {
	// A message passes the Policies of the client chain alone until an attempt
	// joins the stream. From then on one to the client passes the attempt's
	// first, the last of a list first, and one of the client passes them last.
	h := newHarness(t)
	ps := []*snapshot.Policy{
		chunkPolicy("g", phase.ScopeGateway, h.tag("g")),
		chunkPolicy("r", phase.ScopeRoute, h.tag("r")),
	}
	legs := map[string][]*snapshot.Policy{"up": {
		chunkPolicy("u", phase.ScopeUpstream, h.tag("u")),
		chunkPolicy("v", phase.ScopeUpstream, h.tag("v")),
	}}
	r := h.e.Begin(h.st, chain(ps, legs), nil)
	defer r.Release()
	s := h.early(r)
	defer s.Close()
	l := r.BeginLeg(t.Context(), "up", "")
	if out := send(t, s, stream.ToUpstream, "."); out != ".gr" {
		t.Errorf("a message ahead of the attempt leaves as %q", out)
	}
	attempt(l, 1)
	if out := send(t, s, stream.ToUpstream, "."); out != ".gruv" {
		t.Errorf("a client's message leaves as %q", out)
	}
	if out := send(t, s, stream.ToClient, "."); out != ".vurg" {
		t.Errorf("a message to the client leaves as %q", out)
	}
	l.End(t.Context())
}

func TestEarlyChunksOfTheNextAttempt(t *testing.T) {
	// The attempt that joins takes the place of the one before: a message passes
	// the leg's Policies once, which see the new attempt. Each attempt has spans
	// of its own under its own span, with the messages that it saw; the client
	// chain has one for the whole stream.
	h := newHarness(t)
	up, client := chunkPolicy("u", phase.ScopeUpstream, h.seen("u")), chunkPolicy("c", phase.ScopeRoute, h.seen("c"))
	r := h.e.Begin(h.st, chain([]*snapshot.Policy{client}, map[string][]*snapshot.Policy{"up": {up}}), nil)
	defer r.Release()
	server := &fakeSpan{name: "server"}
	ctx := context.WithValue(t.Context(), spanKey{}, server)
	s := h.early(r)
	l := r.BeginLeg(ctx, "up", "")
	var attempts []*fakeSpan
	for n := range 3 {
		attempts = append(attempts, attempt(l, n+1))
		if n > 0 {
			if sp := h.tr.named("u"); len(sp) != n || sp[n-1].ended != 1 {
				t.Fatalf("spans once attempt %d joined: %+v", n+1, sp)
			}
		}
		for range n + 1 {
			if b, err := s.Half(stream.ToUpstream).Run(ctx, stream.Piece{Data: []byte(".")}); err != nil || string(b) != ".cu" {
				t.Fatalf("a message of attempt %d leaves as %q, %v", n+1, b, err)
			}
			s.Half(stream.ToUpstream).Done()
		}
	}
	want := []string{"saw u1:.c", "saw u2:.c", "saw u2:.c", "saw u3:.c", "saw u3:.c", "saw u3:.c"}
	if evs := h.ev.with("saw u"); !slices.Equal(evs, want) {
		t.Errorf("the leg's Policy: %v, want %v", evs, want)
	}
	s.Close()
	l.End(ctx)
	for n, sp := range h.tr.named("u") {
		if sp.parent != attempts[n] || sp.ended != 1 || sp.attr(catalog.AttrChunkCount) != fmt.Sprint(n+1) || sp.attr(catalog.AttrOutcome) != emit.OutcomeContinue {
			t.Errorf("attempt %d has the span %+v under %+v", n+1, sp, sp.parent)
		}
	}
	if sp := h.tr.named("c"); len(sp) != 1 || sp[0].parent != server || sp[0].ended != 1 || sp[0].attr(catalog.AttrChunkCount) != "6" {
		t.Errorf("the client chain has the spans %+v", sp)
	}
}

func TestEarlyStreamEndsWithItsLeg(t *testing.T) {
	// The end of a leg that joined finishes its Policies, and no message passes
	// by them afterwards: the stream is over in both directions.
	h := newHarness(t)
	client := chunkPolicy("c", phase.ScopeRoute, h.tag("c"))
	r := h.e.Begin(h.st, chain([]*snapshot.Policy{client}, map[string][]*snapshot.Policy{"up": {chunkPolicy("u", phase.ScopeUpstream, h.seen("u"))}}), nil)
	defer r.Release()
	s := h.early(r)
	defer s.Close()
	l := r.BeginLeg(t.Context(), "up", "")
	attempt(l, 1)
	send(t, s, stream.ToUpstream, ".")
	l.End(t.Context())
	if sp := h.tr.named("u"); len(sp) != 1 || sp[0].ended != 1 {
		t.Errorf("the leg's spans after its end: %+v", sp)
	}
	if evs := h.ev.list(); evs[len(evs)-1] != "u.finish" || !h.st.legs[0].released {
		t.Errorf("events %v", evs)
	}
	before := len(h.ev.list())
	for _, d := range []stream.Direction{stream.ToUpstream, stream.ToClient} {
		if b, err := s.Half(d).Run(t.Context(), stream.Piece{Data: []byte("x")}); b != nil || !errors.Is(err, stream.ErrClosed) {
			t.Errorf("a message in direction %v after the leg's end: %q, %v", d, b, err)
		}
	}
	if evs := h.ev.list(); len(evs) != before {
		t.Errorf("a Policy saw a message after the leg's end: %v", evs[before:])
	}
}

func TestEarlyChunkSubscribers(t *testing.T) {
	// An early stream has a Chain when the client chain or any leg that the
	// request may have subscribes to messages, and a leg without such a Policy
	// neither joins nor ends it.
	headers := func(h *harness) *snapshot.Policy {
		return policy(spec{name: "h", class: phase.ClassTransform, scope: phase.ScopeUpstream, phases: []phase.Phase{phase.OnUpstreamRequest}, f: h.filter("h", nil)})
	}
	for _, tc := range []struct {
		name string
		// client, up and other say who has an onChunk Policy.
		client, up, other bool
		// first and joined are what a client's message leaves as before and after
		// an attempt of up, and ended after the end of its leg.
		first, joined, ended string
	}{
		{"nobody", false, false, false, "", "", ""},
		{"the client chain", true, false, false, ".c", ".c", ".c"},
		{"the leg", false, true, false, ".", ".u", "!"},
		{"both", true, true, false, ".c", ".cu", "!"},
		{"the leg of another Upstream", false, false, true, ".", ".", "."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			var ps []*snapshot.Policy
			if tc.client {
				ps = append(ps, chunkPolicy("c", phase.ScopeRoute, h.tag("c")))
			}
			legs := map[string][]*snapshot.Policy{"up": {headers(h)}, "other": {headers(h)}}
			if tc.up {
				legs["up"] = append(legs["up"], chunkPolicy("u", phase.ScopeUpstream, h.tag("u")))
			}
			if tc.other {
				legs["other"] = append(legs["other"], chunkPolicy("o", phase.ScopeUpstream, h.tag("o")))
			}
			r := h.e.Begin(h.st, chain(ps, legs), nil)
			defer r.Release()
			l := r.BeginLeg(t.Context(), "up", "")
			if tc.first == "" {
				if c := r.EarlyChunks(); c != nil {
					t.Fatalf("a Chain without a subscriber: %+v", c)
				}
				// Nothing to join, and nothing to end.
				attempt(l, 1)
				l.End(t.Context())
				return
			}
			s := h.early(r)
			defer s.Close()
			if out := send(t, s, stream.ToUpstream, "."); out != tc.first {
				t.Errorf("ahead of the attempt %q, want %q", out, tc.first)
			}
			attempt(l, 1)
			if out := send(t, s, stream.ToUpstream, "."); out != tc.joined {
				t.Errorf("once the attempt joined %q, want %q", out, tc.joined)
			}
			l.End(t.Context())
			if out := send(t, s, stream.ToUpstream, "."); out != tc.ended {
				t.Errorf("after the leg's end %q, want %q", out, tc.ended)
			}
		})
	}
}

func TestJoinWithoutAnEarlyStream(t *testing.T) {
	// The attempts of a leg whose stream opens behind its response join nothing:
	// its Policies wait for the stream that Keep announces. An Upstream without
	// leg Policies has nothing to join with.
	h := newHarness(t)
	r := h.e.Begin(h.st, chain(nil, map[string][]*snapshot.Policy{"up": {chunkPolicy("u", phase.ScopeUpstream, h.seen("u"))}}), nil)
	defer r.Release()
	l := r.BeginLeg(t.Context(), "up", "")
	attempt(l, 1)
	sp := &fakeSpan{name: "attempt"}
	if !l.Keep(&filter.Leg{Upstream: "up", Attempt: 2}, sp) {
		t.Fatal("the leg has no onChunk Policy")
	}
	leg := snapshot.NewLegStream(l, nil)
	s := h.stream(r, leg, nil)
	if out := send(t, s, stream.ToClient, "."); out != ".u" {
		t.Errorf("a message leaves as %q", out)
	}
	s.Close()
	leg.End(t.Context())
	if evs := h.ev.list(); !slices.Equal(evs, []string{"u.onChunk", "saw u2:.", "u.finish"}) {
		t.Errorf("events %v", evs)
	}
	if got := h.tr.named("u"); len(got) != 1 || got[0].parent != sp {
		t.Errorf("spans %+v", got)
	}
	other := r.BeginLeg(t.Context(), "other", "")
	attempt(other, 1)
	other.End(t.Context())
}

func TestLegPoolForgetsItsEarlyStream(t *testing.T) {
	// The runs of legs and requests are pooled: what one of them did to its early
	// stream does not reach the next request.
	h := newHarness(t)
	ps := chain(nil, map[string][]*snapshot.Policy{"up": {chunkPolicy("u", phase.ScopeUpstream, h.seen("u"))}})
	for n := range 3 {
		h.st = newState()
		r := h.e.Begin(h.st, ps, nil)
		s := h.early(r)
		l := r.BeginLeg(t.Context(), "up", "")
		attempt(l, n+1)
		if out := send(t, s, stream.ToUpstream, "."); out != ".u" {
			t.Errorf("request %d: a message leaves as %q", n+1, out)
		}
		l.End(t.Context())
		s.Close()
		r.Release()
		// A request whose stream opens behind its response.
		h.st = newState()
		r = h.e.Begin(h.st, ps, nil)
		leg, _ := h.keep(r)
		s = h.stream(r, leg, nil)
		if out := send(t, s, stream.ToClient, "."); out != ".u" {
			t.Errorf("a stream after request %d: a message leaves as %q", n+1, out)
		}
		s.Close()
		leg.End(t.Context())
		r.Release()
	}
}

func TestAttemptsJoinBetweenMessages(t *testing.T) {
	// An attempt joins, and the leg ends, between two messages and never while one
	// passes the Policies, whichever goroutine passes it: a message passes those
	// of one attempt.
	h := newHarness(t)
	stamp := func(name string) *snapshot.Policy {
		return chunkPolicy(name, phase.ScopeUpstream, &fakeFilter{name: name, script: map[phase.Phase]result{
			phase.OnChunk: func(_ context.Context, x filter.Exchange) filter.Result {
				if err := x.Chunk().Replace(append(slices.Clone(x.Chunk().Data()), byte(x.Leg().Attempt))); err != nil { //nolint:gosec // G115: a leg makes a few attempts.
					return filter.Undecided("", err)
				}
				return filter.Next()
			},
		}})
	}
	r := h.e.Begin(h.st, chain(nil, map[string][]*snapshot.Policy{"up": {stamp("u"), stamp("v")}}), nil)
	defer r.Release()
	s := h.early(r)
	defer s.Close()
	l := r.BeginLeg(t.Context(), "up", "")
	attempt(l, 1)
	const attempts = 50
	passed := [2]chan struct{}{make(chan struct{}, attempts), make(chan struct{}, attempts)}
	var wg sync.WaitGroup
	for i, d := range []stream.Direction{stream.ToClient, stream.ToUpstream} {
		wg.Go(func() {
			defer close(passed[i])
			for {
				b, err := s.Half(d).Run(context.Background(), stream.Piece{Data: []byte(".")})
				if errors.Is(err, stream.ErrClosed) {
					return
				}
				if err != nil || len(b) != 3 || b[1] != b[2] {
					t.Errorf("one message passed Policies of several attempts: %v, %v", b, err)
					return
				}
				s.Half(d).Done()
				select {
				case passed[i] <- struct{}{}:
				default:
				}
			}
		})
	}
	for n := range attempts {
		<-passed[n%2]
		attempt(l, n+2)
	}
	l.End(context.Background())
	wg.Wait()
}
