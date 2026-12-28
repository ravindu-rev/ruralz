// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream/sse"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests for the streams that somebody reads whole (Run.Whole and Run.Gate)
// and those nobody can read (Run.Unread).

// legBody is an Upstream body that records its Close.
type legBody struct {
	io.Reader
	closed int
}

func (b *legBody) Close() error { b.closed++; return nil }

// eventStream returns an event stream whose body is b, with the header
// fields more.
func eventStream(b *legBody, leg *snapshot.LegStream, more ...string) *snapshot.UpstreamResponse {
	h := http.Header{"Content-Type": {sse.MediaType}, "Content-Length": {"99"}}
	for i := 0; i < len(more); i += 2 {
		h.Set(more[i], more[i+1]) //nolint:gosec // G602: the fields come in pairs.
	}
	return &snapshot.UpstreamResponse{Status: 200, Header: h, Body: b, Leg: leg, Upstream: "up"}
}

// halves is a Source whose messages are the halves of an event stream's, so
// a test can tell its messages from events.
type halves struct{ sse.Source }

func (s *halves) Next(ctx context.Context, h *stream.Half) (stream.Piece, error) {
	p, err := s.Source.Next(ctx, h)
	p.Data = p.Data[:len(p.Data)/2]
	return p, err
}

// marks returns a Policy of scope that puts "<name>(<chunk>)" in the place of
// each chunk.
func marks(name string, scope phase.Scope) *snapshot.Policy {
	return chunkPolicy(name, scope, &fakeFilter{name: name, script: map[phase.Phase]result{
		phase.OnChunk: func(_ context.Context, x filter.Exchange) filter.Result {
			c := x.Chunk()
			if err := c.Replace([]byte(name + "(" + strings.TrimSpace(string(c.Data())) + ")\n\n")); err != nil {
				return filter.Undecided("", err)
			}
			return filter.Next()
		},
	}})
}

func TestWholeAndGate(t *testing.T) {
	// A stream read whole passes the Policies of its leg: those of the client
	// chain see the response the client gets, so a gate leaves them to its
	// commit, but for a stream nobody can tell the messages of apart by then. The
	// Decoder of the Route can for one that the Forwarder has held.
	const in = "data: 1\n\ndata: 2\n\n"
	other := func(b *legBody, leg *snapshot.LegStream) *snapshot.UpstreamResponse {
		u := eventStream(b, leg)
		u.Header.Set("Content-Type", "text/plain")
		return u
	}
	for _, tc := range []struct {
		name string
		resp func(b *legBody, leg *snapshot.LegStream) *snapshot.UpstreamResponse
		// noLeg is set for a response whose leg ended.
		noLeg       bool
		whole, gate string
		passed      bool
	}{
		{
			name:  "an event stream",
			resp:  func(b *legBody, leg *snapshot.LegStream) *snapshot.UpstreamResponse { return eventStream(b, leg) },
			whole: "leg(data: 1)\n\nleg(data: 2)\n\n", gate: "leg(data: 1)\n\nleg(data: 2)\n\n",
		},
		{
			name: "a Source",
			resp: func(b *legBody, leg *snapshot.LegStream) *snapshot.UpstreamResponse {
				u := other(b, leg)
				u.Source = &halves{*sse.NewSource(b)}
				return u
			},
			whole: "leg(data)\n\nleg(data)\n\n", gate: "run(leg(data))\n\nrun(leg(data))\n\n", passed: true,
		},
		{
			name: "a Source without Policies on its leg", noLeg: true,
			resp: func(b *legBody, leg *snapshot.LegStream) *snapshot.UpstreamResponse {
				u := other(b, leg)
				u.Source = &halves{*sse.NewSource(b)}
				return u
			},
			whole: "datadata", gate: "run(data)\n\nrun(data)\n\n", passed: true,
		},
		{name: "an event stream without Policies on its leg", noLeg: true, resp: func(b *legBody, leg *snapshot.LegStream) *snapshot.UpstreamResponse {
			return eventStream(b, leg)
		}, whole: in, gate: in},
		{
			name: "a held stream whose leg waits for it",
			resp: func(b *legBody, leg *snapshot.LegStream) *snapshot.UpstreamResponse {
				u := other(b, leg)
				u.Source, u.Held = &halves{*sse.NewSource(b)}, true
				return u
			},
			whole: "leg(data)\n\nleg(data)\n\n", gate: "leg(data)\n\nleg(data)\n\n",
		},
		{name: "a held stream", noLeg: true, resp: func(b *legBody, leg *snapshot.LegStream) *snapshot.UpstreamResponse {
			u := eventStream(b, leg)
			u.Held = true
			return u
		}, whole: in, gate: in},
		{name: "any other response", resp: other, whole: in, gate: in},
	} {
		for _, gate := range []bool{false, true} {
			t.Run(tc.name, func(t *testing.T) {
				h := newHarness(t)
				ch := chain([]*snapshot.Policy{marks("run", phase.ScopeRoute)}, map[string][]*snapshot.Policy{"up": {marks("leg", phase.ScopeUpstream)}})
				r := h.e.Begin(h.st, ch, nil)
				defer r.Release()
				var leg *snapshot.LegStream
				if !tc.noLeg {
					leg, _ = h.keep(r)
				}
				b := &legBody{Reader: strings.NewReader(in)}
				u := tc.resp(b, leg)
				want := tc.whole
				var g Gated
				if gate {
					want = tc.gate
					g = r.Gate(t.Context(), u)
				} else {
					r.Whole(t.Context(), u)
				}
				if g.Passed != (gate && tc.passed) || (g.Stream != nil) != (gate && want != in) || g.Refused != nil {
					t.Errorf("Gate = %+v", g)
				}
				got, err := io.ReadAll(u.Body)
				if g.Stream != nil && g.Stream.Half(stream.ToClient).Count() != 2 {
					t.Errorf("counted %d messages", g.Stream.Half(stream.ToClient).Count())
				}
				if string(got) != want || err != nil {
					t.Errorf("gate %t: read %q, %v; want %q", gate, got, err, want)
				}
				if _, declared := u.Header["Content-Length"]; declared != (want == in) {
					t.Errorf("gate %t: Content-Length declared: %t", gate, declared)
				}
				if u.Source != nil || u.Generated != nil || u.Leg != leg || leg.Ended() {
					t.Errorf("gate %t: %+v", gate, u)
				}
				_ = u.Body.Close()
				if b.closed != 1 {
					t.Errorf("gate %t: the leg's body was closed %d times", gate, b.closed)
				}
				leg.End(t.Context())
			})
		}
	}
}

func TestWholeEndsLikeItsStream(t *testing.T) {
	// A Policy that ends or fails the stream ends the body with its error.
	do := func(res func(c filter.Chunk) filter.Result) filter.Filter {
		return &fakeFilter{name: "leg", script: map[phase.Phase]result{phase.OnChunk: func(_ context.Context, x filter.Exchange) filter.Result {
			if !strings.Contains(string(x.Chunk().Data()), "2") {
				return filter.Next()
			}
			return res(x.Chunk())
		}}}
	}
	for _, tc := range []struct {
		name, want, code string
		res              func(c filter.Chunk) filter.Result
		is               error
	}{
		{"fails", "data: 1\n\n", "RZ-PLG-001", func(filter.Chunk) filter.Result { return filter.Undecided("", errUndecidedTest) }, errUndecidedTest},
		{"ends it", "data: 1\n\ndata: 2\n\n", "", func(c filter.Chunk) filter.Result { c.End(""); return filter.Next() }, stream.ErrEnd},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			r := h.e.Begin(h.st, chain(nil, map[string][]*snapshot.Policy{"up": {chunkPolicy("leg", phase.ScopeUpstream, do(tc.res))}}), nil)
			defer r.Release()
			leg, _ := h.keep(r)
			u := eventStream(&legBody{Reader: strings.NewReader("data: 1\n\ndata: 2\n\ndata: 3\n\n")}, leg)
			r.Whole(t.Context(), u)
			got, err := io.ReadAll(u.Body)
			if code, _ := errcode.CodeOf(err); string(got) != tc.want || !errors.Is(err, tc.is) || code != tc.code {
				t.Errorf("read %q, %v; want %q and %v", got, err, tc.want, tc.is)
			}
			_ = u.Body.Close()
			leg.End(t.Context())
			if sp := h.tr.named("leg"); len(sp) != 1 || sp[0].ended != 1 {
				t.Errorf("spans %+v", sp)
			}
		})
	}
}

func TestWholeRefusesAStreamItCannotOpen(t *testing.T) {
	// Without a reservation the stream is refused before a byte of it is
	// read: 503 RZ-RT-004 in the response's place.
	h := newHarness(t)
	h.st.streams.spent.Store(true)
	r := h.e.Begin(h.st, chain(nil, map[string][]*snapshot.Policy{"up": {marks("leg", phase.ScopeUpstream)}}), nil)
	defer r.Release()
	leg, _ := h.keep(r)
	defer leg.End(t.Context())
	b := &legBody{Reader: strings.NewReader("data: 1\n\n")}
	u := eventStream(b, leg)
	// A gate leaves the response as it arrived, for the handler to answer in
	// its place.
	if g := r.Gate(t.Context(), u); g.Refused == nil || g.Refused.Status != 503 || g.Refused.Code != "RZ-RT-004" || g.Stream != nil ||
		u.Generated != nil || u.Status != 200 || u.Body != io.ReadCloser(b) || u.Header.Get("Content-Length") != "99" || b.closed != 0 {
		t.Errorf("Gate = %+v, response %+v, body closed %d times", g, u, b.closed)
	}
	r.Whole(t.Context(), u)
	if u.Generated == nil || u.Generated.Status != 503 || u.Status != 503 || u.Generated.Code != "RZ-RT-004" || u.Body != nil || u.Source != nil || b.closed != 1 {
		t.Errorf("%+v, generated %+v, body closed %d times", u, u.Generated, b.closed)
	}
	// One refused already stays as it is, and so does a response without a
	// body.
	gen := u.Generated
	for _, u := range []*snapshot.UpstreamResponse{u, {Status: 200, Header: http.Header{"Content-Type": {sse.MediaType}}, Leg: leg}, nil} {
		r.Whole(t.Context(), u)
		if u != nil && (u.Body != nil || (u.Generated != nil && u.Generated != gen)) {
			t.Errorf("%+v", u)
		}
	}
}

func TestUnread(t *testing.T) {
	// Nobody can read the events of a coded stream, so every Policy that
	// would run on them cannot decide: the first closed one answers in the
	// stream's place, before commit, with the status of its Filter class, and
	// the stream passes when they all fail open.
	const open, closed = v1alpha1.FailureModeOpen, v1alpha1.FailureModeClosed
	type pol struct {
		name  string
		class phase.Class
		mode  v1alpha1.FailureMode
		when  *constProgram
	}
	for _, tc := range []struct {
		name   string
		leg    *pol
		run    []pol
		status int
		code   string
		// failed are the Policies whose failure is recorded, in the order
		// they are asked: the leg's, then the last of the client chain.
		failed []string
	}{
		{name: "nobody"},
		{name: "open", leg: &pol{"u", phase.ClassCustom, open, nil}, run: []pol{{"a", phase.ClassCustom, open, nil}}, failed: []string{"u", "a"}},
		{name: "a closed one of the leg", leg: &pol{"u", phase.ClassCustom, closed, nil}, run: []pol{{"a", phase.ClassCustom, closed, nil}}, status: 502, code: "RZ-PLG-001", failed: []string{"u"}},
		{name: "a closed one of the client chain", leg: &pol{"u", phase.ClassCustom, open, nil}, run: []pol{{"a", phase.ClassCustom, closed, nil}, {"b", phase.ClassCustom, open, nil}}, status: 502, code: "RZ-PLG-001", failed: []string{"u", "b", "a"}},
		{name: "a built-in one", run: []pol{{"a", phase.ClassTransform, closed, nil}}, status: 502, code: "RZ-RT-012", failed: []string{"a"}},
		{name: "one its when skips", run: []pol{{"a", phase.ClassCustom, closed, &constProgram{}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			never := func(name string) filter.Filter {
				return &fakeFilter{name: name, script: map[phase.Phase]result{phase.OnChunk: func(context.Context, filter.Exchange) filter.Result {
					t.Errorf("%s was called", name)
					return filter.Next()
				}}}
			}
			metrics := map[string]*probe{}
			build := func(p pol, scope phase.Scope) *snapshot.Policy {
				s := spec{name: p.name, class: p.class, scope: scope, mode: p.mode, phases: []phase.Phase{phase.OnChunk}, f: never(p.name)}
				if p.when != nil {
					s.when = p.when
				}
				out := policy(s)
				out.Metrics, metrics[p.name] = newProbe()
				return out
			}
			var ps []*snapshot.Policy
			for _, p := range tc.run {
				ps = append(ps, build(p, phase.ScopeRoute))
			}
			legs := map[string][]*snapshot.Policy{}
			if tc.leg != nil {
				legs["up"] = []*snapshot.Policy{build(*tc.leg, phase.ScopeUpstream)}
			}
			r := h.e.Begin(h.st, chain(ps, legs), nil)
			defer r.Release()
			var leg *snapshot.LegStream
			if tc.leg != nil {
				leg, _ = h.keep(r)
				defer leg.End(t.Context())
			}
			gen := r.Unread(t.Context(), leg)
			if (gen != nil) != (tc.status != 0) || (gen != nil && (gen.Status != tc.status || gen.Code != tc.code)) {
				t.Errorf("Unread = %+v, want %d %s", gen, tc.status, tc.code)
			}
			fails := slices.Clone(h.st.fails)
			for _, l := range h.st.legs {
				fails = append(slices.Clone(l.fails), fails...)
			}
			var failed []string
			for _, f := range fails {
				failed = append(failed, f.policy)
				sp := h.tr.named(f.policy)
				if len(sp) != 1 || sp[0].ended != 1 || sp[0].errType != errTypeInternal || sp[0].attr(catalog.AttrChunkCount) != "0" ||
					sp[0].attr(catalog.AttrOutcome) != emit.OutcomeCannotDecide || sp[0].attr(catalog.AttrFailureMode) != string(f.mode) {
					t.Errorf("%s: spans %+v", f.policy, sp)
				}
				mode := emit.ModeOpen
				if f.mode == closed {
					mode = emit.ModeClosed
				}
				if metrics[f.policy].failures(phase.OnChunk, mode) != 1 {
					t.Errorf("%s: no failure counted", f.policy)
				}
			}
			if !slices.Equal(failed, tc.failed) {
				t.Errorf("failures of %q, want %q", failed, tc.failed)
			}
		})
	}
}

func TestSubscribed(t *testing.T) {
	// A stream has a subscriber when a Policy of the client chain, or of the
	// leg its response came from, runs in onChunk.
	client := []*snapshot.Policy{marks("run", phase.ScopeRoute)}
	upstream := map[string][]*snapshot.Policy{"up": {marks("leg", phase.ScopeUpstream)}}
	other := []*snapshot.Policy{policy(spec{name: "p", f: &fakeFilter{name: "p"}, phases: []phase.Phase{phase.OnResponse}})}
	for _, tc := range []struct {
		name      string
		ps        []*snapshot.Policy
		legs      map[string][]*snapshot.Policy
		run, full bool
	}{
		{"nobody", other, nil, false, false},
		{"the client chain", client, nil, true, true},
		{"the leg", other, upstream, false, true},
		{"both", client, upstream, true, true},
	} {
		h := newHarness(t)
		r := h.e.Begin(h.st, chain(tc.ps, tc.legs), nil)
		var leg *snapshot.LegStream
		if tc.legs != nil {
			leg, _ = h.keep(r)
		}
		if got := r.Subscribed(nil); got != tc.run {
			t.Errorf("%s: Subscribed(nil) = %t, want %t", tc.name, got, tc.run)
		}
		if got := r.Subscribed(leg); got != tc.full {
			t.Errorf("%s: Subscribed(leg) = %t, want %t", tc.name, got, tc.full)
		}
		leg.End(t.Context())
		r.Release()
	}
}

func TestReadWholeInACoding(t *testing.T) {
	// Whole asks the leg's Policies alone about a coded stream, and Gate the
	// client chain's with them, as nobody can read it later either.
	closed := func(name string, scope phase.Scope) *snapshot.Policy {
		return chunkPolicy(name, scope, &fakeFilter{name: name})
	}
	for _, tc := range []struct {
		name string
		ps   []*snapshot.Policy
		legs map[string][]*snapshot.Policy
		// whole and gate say which refuses the stream.
		whole, gate bool
	}{
		{"for the leg", nil, map[string][]*snapshot.Policy{"up": {closed("u", phase.ScopeUpstream)}}, true, true},
		{"for the client chain", []*snapshot.Policy{closed("a", phase.ScopeRoute)}, nil, false, true},
		{"for nobody", nil, nil, false, false},
	} {
		for _, gate := range []bool{false, true} {
			h := newHarness(t)
			r := h.e.Begin(h.st, chain(tc.ps, tc.legs), nil)
			var leg *snapshot.LegStream
			if tc.legs != nil {
				leg, _ = h.keep(r)
			}
			b := &legBody{Reader: strings.NewReader("coded")}
			u := eventStream(b, leg, "Content-Encoding", "gzip")
			refused := tc.whole
			var gen *filter.Response
			if gate {
				refused = tc.gate
				g := r.Gate(t.Context(), u)
				if !g.Passed || g.Stream != nil {
					t.Errorf("%s: Gate = %+v leaves a coded stream to the commit", tc.name, g)
				}
				gen = g.Refused
			} else {
				r.Whole(t.Context(), u)
				if gen = u.Generated; gen != nil && (u.Status != gen.Status || u.Body != nil || b.closed != 1) {
					t.Errorf("%s: %+v in place of the refused stream", tc.name, u)
				}
			}
			if refused != (gen != nil) || (gen != nil && (gen.Status != 502 || gen.Code != "RZ-PLG-001")) {
				t.Errorf("%s, gate %t: answered %+v", tc.name, gate, gen)
			}
			// A stream that passes, or that a gate refused, is as it was.
			if gate || gen == nil {
				if got, err := io.ReadAll(u.Body); u.Generated != nil || string(got) != "coded" || err != nil || u.Header.Get("Content-Length") != "99" {
					t.Errorf("%s, gate %t: %+v read %q, %v", tc.name, gate, u, got, err)
				}
			}
			leg.End(t.Context())
			r.Release()
		}
	}
}
