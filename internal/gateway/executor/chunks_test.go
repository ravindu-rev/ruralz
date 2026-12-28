// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests for the onChunk subscribers of a stream (Run.Chunks): their order in
// both directions, what each of them sees, the failure modes after commit,
// and the records of a stream.

// maxChunk is the cap of the test streams' chunks.
const maxChunk = 256

// budget is a stream.Budget that covers what a stream opens with and, unless
// spent is set, everything after it.
type budget struct{ spent atomic.Bool }

func (b *budget) ReserveStream(int64, emit.Stripe) error {
	if b.spent.Load() {
		return filter.ErrBudget
	}
	return nil
}

func (*budget) AwaitStream(_ context.Context, _, most int64, _ emit.Stripe) (int64, error) {
	return most, nil
}

func (*budget) ReleaseStream(int64, emit.Stripe) {}

func (*budget) BesideStream(_ int64, _ emit.Stripe, move func()) { move() }

// stream opens a stream of r with the Policies of leg and the client chain.
func (h *harness) stream(r *Run, leg *snapshot.LegStream, deliver func([]byte)) *stream.Stream {
	h.t.Helper()
	s, err := h.st.OpenStream(r.Chunks(leg, deliver), nil)
	if err != nil {
		h.t.Fatal(err)
	}
	return s
}

// send runs one chunk through a direction of s and returns what comes out:
// the bytes, then "!" and the code when the stream ends.
func send(t *testing.T, s *stream.Stream, d stream.Direction, data string) string {
	t.Helper()
	b, err := s.Half(d).Run(t.Context(), stream.Piece{Data: []byte(data)})
	out := string(b)
	if err != nil {
		code, _ := errcode.CodeOf(err)
		out += "!" + code
	}
	s.Half(d).Done()
	return out
}

// tag is an onChunk Filter that appends "<name>" to the chunk, and logs
// "<name>:<chunk it saw>".
func (h *harness) tag(name string) filter.Filter {
	return &fakeFilter{name: name, ev: nil, script: map[phase.Phase]result{
		phase.OnChunk: func(_ context.Context, x filter.Exchange) filter.Result {
			c := x.Chunk()
			h.ev.add(name + ":" + string(c.Data()))
			if err := c.Replace([]byte(string(c.Data()) + name)); err != nil {
				return filter.Undecided("", err)
			}
			return filter.Next()
		},
	}}
}

// chunkPolicy compiles a custom-class onChunk Policy.
func chunkPolicy(name string, scope phase.Scope, f filter.Filter) *snapshot.Policy {
	return policy(spec{name: name, class: phase.ClassCustom, scope: scope, typ: v1alpha1.PolicyTypePlugin, phases: []phase.Phase{phase.OnChunk}, f: f})
}

// keep begins a leg to "up" and keeps it for a stream under an attempt span,
// as the Upstream layer does.
func (h *harness) keep(r *Run) (*snapshot.LegStream, *fakeSpan) {
	h.t.Helper()
	l := r.BeginLeg(context.Background(), "up", "")
	attempt := &fakeSpan{name: "attempt"}
	if !l.Keep(&filter.Leg{Upstream: "up", Attempt: 2}, attempt) {
		h.t.Fatal("the leg has no onChunk Policy")
	}
	return snapshot.NewLegStream(l, nil), attempt
}

func TestChunkOrder(t *testing.T) {
	// A message to the client passes the Policies of Upstream, Route and
	// Gateway scope, the last of a list first; a client's message passes them
	// the other way round. Each sees what the ones before it left.
	h := newHarness(t)
	ps := []*snapshot.Policy{
		chunkPolicy("g", phase.ScopeGateway, h.tag("g")),
		chunkPolicy("r", phase.ScopeRoute, h.tag("r")),
		chunkPolicy("s", phase.ScopeRoute, h.tag("s")),
	}
	legs := map[string][]*snapshot.Policy{"up": {
		chunkPolicy("u", phase.ScopeUpstream, h.tag("u")),
		chunkPolicy("v", phase.ScopeUpstream, h.tag("v")),
	}}
	r := h.e.Begin(h.st, chain(ps, legs), nil)
	defer r.Release()
	leg, _ := h.keep(r)
	s := h.stream(r, leg, nil)
	if out := send(t, s, stream.ToClient, "."); out != ".vusrg" {
		t.Errorf("a message to the client leaves as %q", out)
	}
	if out := send(t, s, stream.ToUpstream, "."); out != ".grsuv" {
		t.Errorf("a client's message leaves as %q", out)
	}
	s.Close()
	leg.End(t.Context())
	want := []string{"v:.", "u:.v", "s:.vu", "r:.vus", "g:.vusr", "g:.", "r:.g", "s:.gr", "u:.grs", "v:.grsu"}
	if evs := h.ev.list(); !slices.Equal(evs, want) {
		t.Errorf("subscribers saw\n %v, want\n %v", evs, want)
	}
	if h.st.chunk != nil || h.st.legs[0].chunk != nil {
		t.Error("a chunk outlived its call")
	}
}

func TestChunkFailureModes(t *testing.T) {
	// After commit closed ends the stream and open passes the chunk as the
	// failed Filter got it, whatever it had done to it, and asks the Policy
	// again for the next chunk. A chunk over the cap ends the stream under
	// either mode.
	fail := func(code string, err error) result {
		return func(_ context.Context, x filter.Exchange) filter.Result {
			c := x.Chunk()
			if string(c.Data()) != "bad" {
				return filter.Next()
			}
			if e := c.Replace([]byte("half done")); e != nil {
				return filter.Undecided("", e)
			}
			c.End("RZ-AI-010")
			return filter.Undecided(code, err)
		}
	}
	replace := func(b string) result {
		return func(_ context.Context, x filter.Exchange) filter.Result {
			if err := x.Chunk().Replace([]byte(b)); err != nil {
				return filter.Undecided("RZ-PLG-009", err)
			}
			return filter.Next()
		}
	}
	// A Filter that has held back text lets it go on in front of the chunk.
	passed := func(_ context.Context, x filter.Exchange) filter.Result {
		c := x.Chunk()
		if err := c.Replace([]byte("held, " + string(c.Data()))); err != nil {
			return filter.Undecided("", err)
		}
		return filter.Result{Outcome: filter.CannotDecide, Err: errUndecidedTest, Passed: true}
	}
	const open, closed = v1alpha1.FailureModeOpen, v1alpha1.FailureModeClosed
	for _, tc := range []struct {
		name  string
		mode  v1alpha1.FailureMode
		do    result
		spent bool
		// chunk is what goes in after a "ok", and want what comes out.
		chunk, want string
		errType     string
	}{
		{"open", open, fail("", errUndecidedTest), false, "bad", "bad", errTypeInternal},
		{"closed", closed, fail("", errUndecidedTest), false, "bad", "!RZ-PLG-001", errTypeInternal},
		{"closed with a code", closed, fail("RZ-PLG-005", errUndecidedTest), false, "bad", "!RZ-PLG-005", errTypeInternal},
		{"open, left as it goes on", open, passed, false, "bad", "held, bad", errTypeInternal},
		{"closed, left as it goes on", closed, passed, false, "bad", "!RZ-PLG-001", errTypeInternal},
		{"over the cap, closed", closed, replace(strings.Repeat("x", maxChunk+1)), false, "x", "!RZ-RT-013", errTypeTooLarge},
		{"over the cap, open", open, replace(strings.Repeat("x", maxChunk+1)), false, "x", "!RZ-RT-013", errTypeTooLarge},
		{"no budget, closed", closed, replace("y"), true, "x", "!RZ-RT-004", errTypeBudget},
		{"no budget, open", open, replace("y"), true, "x", "x", errTypeBudget},
		{"an outcome onChunk does not have", closed, respondWith(200, ""), false, "x", "!RZ-PLG-001", errTypeBadResult},
		{"a panic, open", open, panics, false, "x", "x", errTypeInternal},
		{"a panic, closed", closed, panics, false, "x", "!RZ-PLG-001", errTypeInternal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			p := chunkPolicy("p", phase.ScopeRoute, h.filter("p", map[phase.Phase]result{phase.OnChunk: tc.do}))
			p.FailureMode = tc.mode
			m, pr := newProbe()
			p.Metrics = m
			r := h.e.Begin(h.st, chain([]*snapshot.Policy{p}, nil), nil)
			defer r.Release()
			b, limit := &budget{}, int64(maxChunk)
			if tc.spent {
				limit = stream.Reservation
			}
			s, err := stream.Open(stream.Config{Budget: b, MaxChunk: limit, Chain: r.Chunks(nil, nil)})
			if err != nil {
				t.Fatal(err)
			}
			if tc.spent {
				// The other direction holds the whole reservation, so what a
				// Filter puts in a chunk's place needs more.
				if err := s.Half(stream.ToUpstream).Hold(t.Context(), stream.Reservation); err != nil {
					t.Fatal(err)
				}
				b.spent.Store(true)
			}
			if out := send(t, s, stream.ToClient, tc.chunk); out != tc.want {
				t.Fatalf("out %q, want %q", out, tc.want)
			}
			ends, calls := strings.Contains(tc.want, "!"), int64(1)
			if !ends {
				// The Policy is asked again.
				calls++
				if out := send(t, s, stream.ToClient, tc.chunk); out != tc.want {
					t.Fatalf("the second chunk: %q, want %q", out, tc.want)
				}
			}
			s.Close()
			mode, applied := emit.ModeOpen, open
			if ends {
				mode, applied = emit.ModeClosed, closed
			}
			if n := pr.failures(phase.OnChunk, mode); n != calls || pr.failures(phase.OnChunk, 1-mode) != 0 {
				t.Errorf("%d failures counted for %d calls", n, calls)
			}
			// The record names the mode once, however often it was applied.
			if !slices.Equal(h.st.fails, []failRec{{"p", phase.OnChunk, applied}}) {
				t.Errorf("RecordFailure: %+v", h.st.fails)
			}
			sp := h.tr.named("p")
			if len(sp) != 1 || sp[0].errType != tc.errType || sp[0].attr(catalog.AttrFailureMode) != string(applied) ||
				sp[0].attr(catalog.AttrOutcome) != emit.OutcomeCannotDecide || sp[0].attr(catalog.AttrChunkCount) != fmt.Sprint(calls) {
				t.Errorf("spans %+v", sp)
			}
			var events []string
			if ends {
				events = []string{catalog.EventStreamEnded + " " + tc.want[strings.Index(tc.want, "!")+1:]}
			}
			if !slices.Equal(sp[0].events, events) {
				t.Errorf("span events %v, want %v", sp[0].events, events)
			}
		})
	}
}

// TestChunkPassedEnds: a Filter that cannot let the chunk go on under
// failureMode open, as one that has text of earlier chunks and no room for it,
// ends the stream with a code of its own. The mode that is recorded is open.
func TestChunkPassedEnds(t *testing.T) {
	h := newHarness(t)
	p := chunkPolicy("p", phase.ScopeRoute, h.filter("p", map[phase.Phase]result{
		phase.OnChunk: func(_ context.Context, x filter.Exchange) filter.Result {
			c := x.Chunk()
			if err := c.Replace(nil); err != nil {
				return filter.Undecided("", err)
			}
			c.End("RZ-AI-014")
			return filter.Result{Outcome: filter.CannotDecide, Err: errUndecidedTest, Passed: true}
		},
	}))
	p.FailureMode = v1alpha1.FailureModeOpen
	r := h.e.Begin(h.st, chain([]*snapshot.Policy{p}, nil), nil)
	defer r.Release()
	s := h.stream(r, nil, nil)
	if out := send(t, s, stream.ToClient, "x"); out != "!RZ-AI-014" {
		t.Errorf("out %q, want the end with the code of the Filter", out)
	}
	s.Close()
	if !slices.Equal(h.st.fails, []failRec{{"p", phase.OnChunk, v1alpha1.FailureModeOpen}}) {
		t.Errorf("RecordFailure: %+v", h.st.fails)
	}
}

func TestChunkEndIsNoFailure(t *testing.T) {
	// A Filter that ends the stream on purpose, with or without a code, has
	// decided: the Policies after it still see the chunk, and nothing is
	// recorded as a failure.
	for _, tc := range []struct{ code, want string }{{"", "xyz!"}, {"RZ-AI-010", "xyz!RZ-AI-010"}} {
		h := newHarness(t)
		end := chunkPolicy("y", phase.ScopeRoute, &fakeFilter{name: "y", script: map[phase.Phase]result{
			phase.OnChunk: func(_ context.Context, x filter.Exchange) filter.Result {
				c := x.Chunk()
				c.End(tc.code)
				if err := c.Replace([]byte(string(c.Data()) + "y")); err != nil {
					return filter.Undecided("", err)
				}
				return filter.Next()
			},
		}})
		m, pr := newProbe()
		end.Metrics = m
		// In response order the last Policy of a list runs first.
		r := h.e.Begin(h.st, chain([]*snapshot.Policy{chunkPolicy("z", phase.ScopeRoute, h.tag("z")), end}, nil), nil)
		s := h.stream(r, nil, nil)
		if out := send(t, s, stream.ToClient, "x"); out != tc.want {
			t.Errorf("End(%q): %q, want %q", tc.code, out, tc.want)
		}
		s.Close()
		r.Release()
		sp := h.tr.named("y")
		if pr.failures(phase.OnChunk, emit.ModeClosed) != 0 || len(h.st.fails) != 0 || len(sp) != 1 || sp[0].code != "" ||
			sp[0].attr(catalog.AttrOutcome) != emit.OutcomeContinue || len(sp[0].events) != 0 {
			t.Errorf("End(%q) was recorded as a failure: %+v %+v", tc.code, h.st.fails, sp)
		}
	}
}

func TestChunkWhen(t *testing.T) {
	// spec.when decides once, on the first chunk of a Policy that no earlier
	// Phase reached: false skips the Policy for every chunk, and an error
	// applies failureMode, open for the whole request and closed by running
	// the Policy.
	const open, closed = v1alpha1.FailureModeOpen, v1alpha1.FailureModeClosed
	for _, tc := range []struct {
		name  string
		when  *constProgram
		mode  v1alpha1.FailureMode
		calls int64
		fails []failRec
		// outcome and errType are those of the Policy's one span.
		outcome, errType string
	}{
		{"true", &constProgram{ok: true}, closed, 2, nil, emit.OutcomeContinue, ""},
		{"false", &constProgram{}, closed, 0, nil, "", ""},
		{"error, open", &constProgram{err: errUndecidedTest}, open, 0, []failRec{{"p", phase.OnChunk, open}}, emit.OutcomeSkipped, errTypeInternal},
		{"error, closed", &constProgram{err: errUndecidedTest}, closed, 2, []failRec{{"p", phase.OnChunk, closed}}, emit.OutcomeContinue, errTypeInternal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			f := h.filter("p", nil)
			p := chunkPolicy("p", phase.ScopeRoute, f)
			p.When, p.FailureMode = tc.when, tc.mode
			r := h.e.Begin(h.st, chain([]*snapshot.Policy{p}, nil), nil)
			defer r.Release()
			s := h.stream(r, nil, nil)
			for range 2 {
				if out := send(t, s, stream.ToClient, "x"); out != "x" {
					t.Fatalf("out %q", out)
				}
			}
			s.Close()
			if f.callCount() != tc.calls || tc.when.n.Load() != 1 {
				t.Errorf("%d calls and %d evaluations", f.callCount(), tc.when.n.Load())
			}
			if !slices.Equal(h.st.fails, tc.fails) {
				t.Errorf("RecordFailure: %+v", h.st.fails)
			}
			sp := h.tr.named("p")
			if tc.outcome == "" {
				if len(sp) != 0 {
					t.Errorf("a skipped Policy has spans: %+v", sp)
				}
				return
			}
			if len(sp) != 1 || sp[0].ended != 1 || sp[0].errType != tc.errType || sp[0].attr(catalog.AttrOutcome) != tc.outcome {
				t.Errorf("spans %+v", sp)
			}
		})
	}
}

func TestChunkAfterAnEarlierPhase(t *testing.T) {
	// A Policy that failed open before commit stays out of the request, its
	// stream included; one that a false when skipped does too.
	h := newHarness(t)
	phases := []phase.Phase{phase.OnResponse, phase.OnChunk}
	failed := h.filter("failed", map[phase.Phase]result{phase.OnResponse: undecided("")})
	skipped := h.filter("skipped", nil)
	ps := []*snapshot.Policy{
		policy(spec{name: "failed", class: phase.ClassCustom, mode: v1alpha1.FailureModeOpen, phases: phases, f: failed}),
		policy(spec{name: "skipped", class: phase.ClassCustom, when: &constProgram{}, phases: phases, f: skipped}),
	}
	r := h.e.Begin(h.st, chain(ps, nil), nil)
	defer r.Release()
	r.Response(t.Context(), ResponseUpstream)
	s := h.stream(r, nil, nil)
	defer s.Close()
	send(t, s, stream.ToClient, "x")
	if failed.callCount() != 1 || skipped.callCount() != 0 {
		t.Errorf("onChunk ran %v", h.ev.list())
	}
}

func TestChunkSpans(t *testing.T) {
	// A Policy has one span per stream, however many chunks it sees, with
	// their number and the time its calls took: under the attempt's span for
	// the leg's Policies, under the request's for the client chain's. What a
	// call starts is a child of the Policy's span.
	h := newHarness(t)
	clk := clocktest.New(time.Unix(1700000000, 0))
	h.e = New(Deps{Tracer: h.tr, Clock: clk})
	var seen []*fakeSpan
	slow := func(name string, d time.Duration) filter.Filter {
		return &fakeFilter{name: name, script: map[phase.Phase]result{phase.OnChunk: func(ctx context.Context, _ filter.Exchange) filter.Result {
			clk.Advance(d)
			sp, _ := ctx.Value(spanKey{}).(*fakeSpan)
			seen = append(seen, sp)
			return filter.Next()
		}}}
	}
	client, up := chunkPolicy("client", phase.ScopeRoute, slow("client", time.Millisecond)), chunkPolicy("leg", phase.ScopeUpstream, slow("leg", 3*time.Millisecond))
	m, pr := newProbe()
	up.Metrics = m
	r := h.e.Begin(h.st, chain([]*snapshot.Policy{client}, map[string][]*snapshot.Policy{"up": {up}}), nil)
	defer r.Release()
	server := &fakeSpan{name: "server"}
	ctx := context.WithValue(t.Context(), spanKey{}, server)
	leg, attempt := h.keep(r)
	for n := range 2 {
		s := h.stream(r, leg, nil)
		for range 3 {
			if _, err := s.Half(stream.ToClient).Run(ctx, stream.Piece{Data: []byte("x")}); err != nil {
				t.Fatal(err)
			}
		}
		if sp := h.tr.named("leg"); len(sp) != n+1 || sp[n].ended != 0 {
			t.Fatalf("spans during stream %d: %+v", n, sp)
		}
		s.Close()
		for _, tc := range []struct {
			name, spent string
			parent      *fakeSpan
		}{{"leg", "9ms", attempt}, {"client", "3ms", server}} {
			sp := h.tr.named(tc.name)[n]
			if sp.ended != 1 || sp.parent != tc.parent || sp.ph != phase.OnChunk || sp.policyTyp != string(v1alpha1.PolicyTypePlugin) ||
				sp.attr(catalog.AttrChunkCount) != "3" || sp.attr(catalog.AttrChunkDuration) != tc.spent {
				t.Errorf("%s: span %+v", tc.name, sp)
			}
		}
	}
	leg.End(t.Context())
	for i, sp := range seen {
		if want := h.tr.named([]string{"leg", "client"}[i%2])[i/6]; sp != want {
			t.Fatalf("call %d ran under %+v", i, sp)
		}
	}
	if pr.dur[phase.OnChunk].n.Load() != 6 || pr.dur[phase.OnChunk].sum.Load() != uint64(18*time.Millisecond) || pr.dur[phase.OnChunk].stripe.Load() != 3 {
		t.Errorf("duration: %d calls, %d ns", pr.dur[phase.OnChunk].n.Load(), pr.dur[phase.OnChunk].sum.Load())
	}
}

func TestChunkDeliver(t *testing.T) {
	// The Response Cache stores the messages to the client as the leg left
	// them: before a Policy of the client chain sees them, whether there is
	// one or not, nothing of a client's messages, and nothing of a message
	// the leg took out.
	for _, client := range []bool{false, true} {
		h := newHarness(t)
		drop := chunkPolicy("u", phase.ScopeUpstream, &fakeFilter{name: "u", script: map[phase.Phase]result{
			phase.OnChunk: func(_ context.Context, x filter.Exchange) filter.Result {
				b := []byte("u" + string(x.Chunk().Data()))
				if string(b) == "udrop" {
					b = nil
				}
				if err := x.Chunk().Replace(b); err != nil {
					return filter.Undecided("", err)
				}
				return filter.Next()
			},
		}})
		var ps []*snapshot.Policy
		want := "u1"
		if client {
			ps, want = append(ps, chunkPolicy("c", phase.ScopeRoute, h.tag("c"))), "u1c"
		}
		r := h.e.Begin(h.st, chain(ps, map[string][]*snapshot.Policy{"up": {drop}}), nil)
		leg, _ := h.keep(r)
		var stored []string
		s := h.stream(r, leg, func(b []byte) { stored = append(stored, string(b)) })
		if out := send(t, s, stream.ToClient, "1"); out != want {
			t.Errorf("forwarded %q, want %q", out, want)
		}
		send(t, s, stream.ToClient, "drop")
		send(t, s, stream.ToUpstream, "2")
		send(t, s, stream.ToClient, "3")
		s.Close()
		if !slices.Equal(stored, []string{"u1", "u3"}) {
			t.Errorf("stored %q", stored)
		}
		leg.End(t.Context())
		r.Release()
	}
	// Without any Policy the Chain is there for deliver alone.
	h := newHarness(t)
	r := h.e.Begin(h.st, nil, nil)
	defer r.Release()
	var stored []string
	s := h.stream(r, nil, func(b []byte) { stored = append(stored, string(b)) })
	defer s.Close()
	if out := send(t, s, stream.ToClient, "x"); out != "x" || !slices.Equal(stored, []string{"x"}) {
		t.Errorf("forwarded %q, stored %q", out, stored)
	}
}

func TestChunkCallsNeverOverlap(t *testing.T) {
	// The streams of one request share its exchange, so their calls take
	// turns, whatever the stream and the direction.
	h := newHarness(t)
	var inside, calls atomic.Int32
	f := &fakeFilter{name: "p", script: map[phase.Phase]result{phase.OnChunk: func(_ context.Context, x filter.Exchange) filter.Result {
		if inside.Add(1) != 1 {
			t.Error("two calls of one request at once")
		}
		calls.Add(1)
		slot := x.PolicyState()
		n, _ := (*slot).(int)
		*slot = n + 1
		inside.Add(-1)
		return filter.Next()
	}}}
	legs := map[string][]*snapshot.Policy{"up": {chunkPolicy("u", phase.ScopeUpstream, f)}}
	r := h.e.Begin(h.st, chain([]*snapshot.Policy{chunkPolicy("p", phase.ScopeRoute, f)}, legs), nil)
	defer r.Release()
	const streams, chunks = 3, 50
	var wg sync.WaitGroup
	for range streams {
		leg, _ := h.keep(r)
		s := h.stream(r, leg, nil)
		var both sync.WaitGroup
		for _, d := range []stream.Direction{stream.ToClient, stream.ToUpstream} {
			both.Go(func() {
				for range chunks {
					if _, err := s.Half(d).Run(context.Background(), stream.Piece{Data: []byte("x")}); err != nil {
						t.Error(err)
					}
					s.Half(d).Done()
				}
			})
		}
		wg.Go(func() {
			both.Wait()
			s.Close()
			leg.End(context.Background())
		})
	}
	wg.Wait()
	if n := calls.Load(); n != streams*2*chunks*2 {
		t.Errorf("%d calls", n)
	}
	if n := h.st.x.State; n != streams*2*chunks {
		t.Errorf("the client chain's Policy counted %v chunks", n)
	}
}

func TestLegEndsUnderItsStream(t *testing.T) {
	// A Server may close the leg's body, which ends the leg, while the other
	// direction is in a call of one of its Policies: the end waits for the
	// call, and no Policy sees a chunk after it.
	h := newHarness(t)
	in, out := make(chan struct{}), make(chan struct{})
	f := &finishFilter{fakeFilter{name: "u", ev: h.ev, script: map[phase.Phase]result{phase.OnChunk: func(context.Context, filter.Exchange) filter.Result {
		close(in)
		<-out
		return filter.Next()
	}}}}
	r := h.e.Begin(h.st, chain(nil, map[string][]*snapshot.Policy{"up": {chunkPolicy("u", phase.ScopeUpstream, f)}}), nil)
	defer r.Release()
	leg, _ := h.keep(r)
	s := h.stream(r, leg, nil)
	defer s.Close()
	var wg sync.WaitGroup
	wg.Go(func() {
		if b, err := s.Half(stream.ToUpstream).Run(context.Background(), stream.Piece{Data: []byte("x")}); err != nil || string(b) != "x" {
			t.Errorf("the chunk in progress: %q, %v", b, err)
		}
	})
	<-in
	wg.Go(func() { leg.End(context.Background()) })
	for !leg.Ended() {
		time.Sleep(time.Millisecond)
	}
	if evs := h.ev.list(); !slices.Equal(evs, []string{"u.onChunk"}) {
		t.Errorf("the leg finished during a call: %v", evs)
	}
	close(out)
	wg.Wait()
	if b, err := s.Half(stream.ToClient).Run(t.Context(), stream.Piece{Data: []byte("y")}); b != nil || !errors.Is(err, stream.ErrClosed) {
		t.Errorf("a chunk after the leg's end: %q, %v", b, err)
	}
	if evs := h.ev.list(); !slices.Equal(evs, []string{"u.onChunk", "u.finish"}) || !h.st.legs[0].released {
		t.Errorf("events %v", evs)
	}
}

func TestKeepWithoutChunkPolicies(t *testing.T) {
	// A leg whose Policies do not subscribe to onChunk ends with its last
	// attempt.
	h := newHarness(t)
	p := policy(spec{name: "u", class: phase.ClassTransform, scope: phase.ScopeUpstream, phases: []phase.Phase{phase.OnUpstreamRequest}, f: h.filter("u", nil)})
	r := h.e.Begin(h.st, chain(nil, map[string][]*snapshot.Policy{"up": {p}}), nil)
	defer r.Release()
	for _, up := range []string{"up", "other"} {
		l := r.BeginLeg(t.Context(), up, "")
		if l.Keep(&filter.Leg{Upstream: up}, nil) {
			t.Errorf("%s: kept a leg nobody waits for", up)
		}
		l.End(t.Context())
	}
}

func TestChunkCallsTakeNoConsumptiveBatch(t *testing.T) {
	// onChunk never calls the State Store: a Consumptive Filter gets a Handle
	// call for a chunk, like any other.
	h := newHarness(t)
	c := h.consumer("budget")
	p := policy(spec{name: "budget", class: phase.ClassAdmission, phases: []phase.Phase{phase.OnChunk}, f: c})
	r := h.e.Begin(h.st, chain([]*snapshot.Policy{p}, nil), h.store)
	defer r.Release()
	s := h.stream(r, nil, nil)
	defer s.Close()
	send(t, s, stream.ToClient, "x")
	if c.callCount() != 1 || h.store.Trips != 0 {
		t.Fatalf("Handle %d trips %d", c.callCount(), h.store.Trips)
	}
}

func TestAllocsPerChunk(t *testing.T) {
	// A chunk costs a subscriber's call and nothing else: no allocation for
	// an unsampled request.
	st := newState()
	e := New(Deps{Tracer: &noopTracer{}})
	p := chunkPolicy("p", phase.ScopeRoute, &nopFilter{})
	p.Metrics, _ = newProbe()
	r := e.Begin(st, chain([]*snapshot.Policy{p}, nil), nil)
	defer r.Release()
	s, err := stream.Open(stream.Config{Budget: &budget{}, MaxChunk: maxChunk, Chain: r.Chunks(nil, nil)})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	h, piece := s.Half(stream.ToClient), stream.Piece{Data: []byte("x")}
	if n := testing.AllocsPerRun(200, func() {
		if _, err := h.Run(context.Background(), piece); err != nil {
			panic(err)
		}
		h.Done()
	}); n != 0 {
		t.Errorf("%v allocations per chunk, want 0", n)
	}
}
